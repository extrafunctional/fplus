package fplus

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"exfun.app/fplus/api"
)

// paddedRecipeTar builds a valid recipe tar and extends it to totalSize bytes
// with distinct sentinel bytes at the start and end of every part past the tar
// header so tests can verify exact part slices without slow disk writes.
func paddedRecipeTar(t *testing.T, totalSize int64) (string, string, map[int][sha256.Size]byte) {
	t.Helper()
	file := imageTar(t, "/work", true, map[string]int64{
		"bin/bash":                          0o755,
		"work/.fplus/environment/verify.sh": 0o755,
	})
	f, err := os.OpenFile(file, os.O_RDWR, 0o600)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = f.Close() }()
	st, err := f.Stat()
	if err != nil {
		t.Fatal(err)
	}
	if totalSize > st.Size() {
		if err := f.Truncate(totalSize); err != nil {
			t.Fatal(err)
		}
		parts := int((totalSize + api.ImagePart - 1) / api.ImagePart)
		for n := 1; n < parts; n++ {
			off := int64(n) * api.ImagePart
			partLen := min(int64(api.ImagePart), totalSize-off)
			marker := fmt.Appendf(nil, "part-%03d-start", n)
			if int64(len(marker)) > partLen {
				marker = marker[:partLen]
			}
			if _, err := f.WriteAt(marker, off); err != nil {
				t.Fatal(err)
			}
			tail := fmt.Appendf(nil, "part-%03d-end", n)
			if partLen > int64(len(marker)+len(tail)) {
				if _, err := f.WriteAt(tail, off+partLen-int64(len(tail))); err != nil {
					t.Fatal(err)
				}
			}
		}
	}
	if _, err := f.Seek(0, io.SeekStart); err != nil {
		t.Fatal(err)
	}
	h := sha256.New()
	partSums := map[int][sha256.Size]byte{}
	chunk := make([]byte, 128<<10)
	for n := 0; ; n++ {
		ph := sha256.New()
		k, err := io.CopyBuffer(io.MultiWriter(h, ph), io.LimitReader(f, api.ImagePart), chunk)
		if err != nil {
			t.Fatal(err)
		}
		if k == 0 {
			break
		}
		var ps [sha256.Size]byte
		ph.Sum(ps[:0])
		partSums[n] = ps
	}
	return file, hex.EncodeToString(h.Sum(nil)), partSums
}

func recordMax(dst *atomic.Int32, cur int32) {
	for {
		old := dst.Load()
		if cur <= old || dst.CompareAndSwap(old, cur) {
			return
		}
	}
}

// Multi-part push uploads parts concurrently (observing >1 in-flight part upload
// simultaneously), delivers every part's exact bytes, and calls POST /images
// only after all parts have arrived.
func TestSendImageParallelMultipartUpload(t *testing.T) {
	const wantParts = 5
	totalSize := int64(wantParts-1)*api.ImagePart + 1234
	file, wantSHA, wantPartSums := paddedRecipeTar(t, totalSize)

	var (
		inFlight    atomic.Int32
		maxInFlight atomic.Int32
		completed   atomic.Int32
		bothArrived = make(chan struct{})
		closeOnce   sync.Once

		mu         sync.Mutex
		gotSums    = map[int][sha256.Size]byte{}
		gotLens    = map[int]int{}
		completeIn map[string]any
	)

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		switch {
		case r.Method == http.MethodGet && strings.HasSuffix(r.URL.Path, "/parts"):
			_, _ = w.Write([]byte(`{"parts":[]}`))
		case r.Method == http.MethodPut && strings.Contains(r.URL.Path, "/parts/"):
			n, err := strconv.Atoi(r.URL.Path[strings.LastIndex(r.URL.Path, "/")+1:])
			if err != nil {
				http.Error(w, `{"error":"bad part"}`, http.StatusBadRequest)
				return
			}
			cur := inFlight.Add(1)
			recordMax(&maxInFlight, cur)
			if cur >= 2 {
				closeOnce.Do(func() { close(bothArrived) })
			} else {
				select {
				case <-bothArrived:
				case <-time.After(5 * time.Second):
				}
			}
			body, err := io.ReadAll(r.Body)
			inFlight.Add(-1)
			if err != nil {
				http.Error(w, `{"error":"read"}`, http.StatusInternalServerError)
				return
			}
			mu.Lock()
			gotSums[n] = sha256.Sum256(body)
			gotLens[n] = len(body)
			mu.Unlock()
			_, _ = fmt.Fprintf(w, `{"part":%d,"size":%d}`, n, len(body))
		case r.Method == http.MethodPost && r.URL.Path == "/v1/dst/teams/acme/images":
			mu.Lock()
			haveParts := len(gotSums)
			mu.Unlock()
			if haveParts != wantParts {
				http.Error(w, `{"error":"complete called before all parts uploaded"}`, http.StatusConflict)
				return
			}
			var in map[string]any
			if err := json.NewDecoder(r.Body).Decode(&in); err != nil {
				http.Error(w, `{"error":"bad json"}`, http.StatusBadRequest)
				return
			}
			mu.Lock()
			completeIn = in
			mu.Unlock()
			completed.Add(1)
			_, _ = fmt.Fprintf(w, `{"image":"img_%s","sha256":"%s","size":%d}`, wantSHA[:12], wantSHA, totalSize)
		default:
			http.Error(w, `{"error":"not found"}`, http.StatusNotFound)
		}
	}))
	defer srv.Close()

	client, err := api.NewClient(srv.URL, "acme", api.Token("t"), nil)
	if err != nil {
		t.Fatal(err)
	}
	var out bytes.Buffer
	if err := dstCmd(context.Background(), client, []string{"image", "push", "-commit", "-", file}, &out); err != nil {
		t.Fatalf("image push failed: %v", err)
	}

	if got := maxInFlight.Load(); got < 2 || got > uploadConcurrency {
		t.Fatalf("max in-flight part uploads = %d, want in [2, %d]", got, uploadConcurrency)
	}
	if completed.Load() != 1 {
		t.Fatalf("POST /images called %d times, want 1", completed.Load())
	}
	mu.Lock()
	defer mu.Unlock()
	if len(gotSums) != wantParts {
		t.Fatalf("received %d parts, want %d", len(gotSums), wantParts)
	}
	for n := range wantParts {
		wantLen := int(min(int64(api.ImagePart), totalSize-int64(n)*api.ImagePart))
		if gotLens[n] != wantLen {
			t.Fatalf("part %d length = %d, want %d", n, gotLens[n], wantLen)
		}
		if gotSums[n] != wantPartSums[n] {
			t.Fatalf("part %d sha256 mismatch", n)
		}
	}
	if completeIn["sha256"] != wantSHA {
		t.Fatalf("complete sha256 = %v, want %s", completeIn["sha256"], wantSHA)
	}
}

// An error uploading one part cancels remaining workers cleanly and returns the
// error without calling POST /images (complete).
func TestSendImageErrorCancelsRemainingWorkersAndSkipsComplete(t *testing.T) {
	const totalParts = 10
	totalSize := int64(totalParts-1)*api.ImagePart + 17
	file, _, _ := paddedRecipeTar(t, totalSize)

	var (
		putCount    atomic.Int32
		inFlight    atomic.Int32
		completed   atomic.Bool
		allBusy     = make(chan struct{})
		allBusyOnce sync.Once
		part0Failed = make(chan struct{})
		part0Once   sync.Once
	)

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		switch {
		case r.Method == http.MethodGet && strings.HasSuffix(r.URL.Path, "/parts"):
			_, _ = w.Write([]byte(`{"parts":[]}`))
		case r.Method == http.MethodPut && strings.Contains(r.URL.Path, "/parts/"):
			putCount.Add(1)
			if inFlight.Add(1) >= uploadConcurrency {
				allBusyOnce.Do(func() { close(allBusy) })
			}
			defer inFlight.Add(-1)
			n, _ := strconv.Atoi(r.URL.Path[strings.LastIndex(r.URL.Path, "/")+1:])
			_, _ = io.Copy(io.Discard, r.Body)
			if n == 0 {
				select {
				case <-allBusy:
				case <-time.After(2 * time.Second):
				}
				http.Error(w, `{"error":"storage full"}`, http.StatusRequestEntityTooLarge)
				if f, ok := w.(http.Flusher); ok {
					f.Flush()
				}
				// Give the client worker time to receive the 413 and cancel uploadCtx
				// before the other in-flight requests return.
				time.AfterFunc(50*time.Millisecond, func() {
					part0Once.Do(func() { close(part0Failed) })
				})
				return
			}
			select {
			case <-part0Failed:
			case <-time.After(5 * time.Second):
			}
			_, _ = fmt.Fprintf(w, `{"part":%d,"size":1}`, n)
		case r.Method == http.MethodPost && r.URL.Path == "/v1/dst/teams/acme/images":
			completed.Store(true)
			_, _ = w.Write([]byte(`{"image":"img_bad"}`))
		default:
			http.Error(w, `{"error":"not found"}`, http.StatusNotFound)
		}
	}))
	defer srv.Close()

	client, err := api.NewClient(srv.URL, "acme", api.Token("t"), nil)
	if err != nil {
		t.Fatal(err)
	}
	var out bytes.Buffer
	err = dstCmd(context.Background(), client, []string{"image", "push", "-commit", "-", file}, &out)
	if err == nil || !strings.Contains(err.Error(), "send part 1 of 10") {
		t.Fatalf("got err = %v, want error for part 1 of 10", err)
	}
	if completed.Load() {
		t.Fatal("POST /images (complete) was called after a part upload error")
	}
	if got := putCount.Load(); got >= totalParts {
		t.Fatalf("uploaded %d of %d parts after part 0 failed; remaining workers were not cancelled", got, totalParts)
	}
}

// Single-part uploads (parts == 1) continue working identically.
func TestSendImageSinglePart(t *testing.T) {
	file := imageTar(t, "/work", true, map[string]int64{
		"bin/bash":                          0o755,
		"work/.fplus/environment/verify.sh": 0o755,
	})
	raw, err := os.ReadFile(file)
	if err != nil {
		t.Fatal(err)
	}
	sum := sha256.Sum256(raw)
	wantSHA := hex.EncodeToString(sum[:])

	var (
		puts      atomic.Int32
		completed atomic.Int32
		mu        sync.Mutex
		gotPart0  []byte
	)
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		switch {
		case r.Method == http.MethodGet && strings.HasSuffix(r.URL.Path, "/parts"):
			_, _ = w.Write([]byte(`{"parts":[]}`))
		case r.Method == http.MethodPut && strings.HasSuffix(r.URL.Path, "/parts/0"):
			puts.Add(1)
			b, _ := io.ReadAll(r.Body)
			mu.Lock()
			gotPart0 = b
			mu.Unlock()
			_, _ = fmt.Fprintf(w, `{"part":0,"size":%d}`, len(b))
		case r.Method == http.MethodPost && r.URL.Path == "/v1/dst/teams/acme/images":
			completed.Add(1)
			_, _ = fmt.Fprintf(w, `{"image":"img_%s","sha256":"%s","size":%d}`, wantSHA[:12], wantSHA, len(raw))
		default:
			http.Error(w, `{"error":"not found"}`, http.StatusNotFound)
		}
	}))
	defer srv.Close()

	client, err := api.NewClient(srv.URL, "acme", api.Token("t"), nil)
	if err != nil {
		t.Fatal(err)
	}
	var out bytes.Buffer
	if err := dstCmd(context.Background(), client, []string{"image", "push", "-commit", "-", file}, &out); err != nil {
		t.Fatalf("single-part push failed: %v", err)
	}
	if puts.Load() != 1 || completed.Load() != 1 {
		t.Fatalf("puts=%d completed=%d, want 1 and 1", puts.Load(), completed.Load())
	}
	mu.Lock()
	defer mu.Unlock()
	if !bytes.Equal(gotPart0, raw) {
		t.Fatalf("part 0 bytes mismatch (got %d bytes, want %d)", len(gotPart0), len(raw))
	}
}

// Concurrency is bounded to uploadConcurrency and already-uploaded parts are
// skipped cleanly on resume.
func TestSendImageBoundedConcurrencyAndResume(t *testing.T) {
	const totalParts = 10
	totalSize := int64(totalParts-1)*api.ImagePart + 99
	file, wantSHA, wantPartSums := paddedRecipeTar(t, totalSize)

	var (
		inFlight    atomic.Int32
		maxInFlight atomic.Int32
		reachedTwo  = make(chan struct{})
		closeOnce   sync.Once
		mu          sync.Mutex
		gotSums     = map[int][sha256.Size]byte{}
	)

	gotSHA, gotSize, gotParts, _, _, err := sendImage(
		context.Background(),
		file,
		"",
		"-",
		false,
		func(string) ([]int, error) { return []int{1, 5}, nil },
		func(_ context.Context, sha string, n int, b []byte) error {
			if sha != wantSHA {
				return fmt.Errorf("unexpected sha %s", sha)
			}
			cur := inFlight.Add(1)
			recordMax(&maxInFlight, cur)
			if cur >= 2 {
				closeOnce.Do(func() { close(reachedTwo) })
			} else {
				select {
				case <-reachedTwo:
				case <-time.After(5 * time.Second):
				}
			}
			ps := sha256.Sum256(b)
			inFlight.Add(-1)
			mu.Lock()
			gotSums[n] = ps
			mu.Unlock()
			return nil
		},
	)
	if err != nil {
		t.Fatalf("sendImage failed: %v", err)
	}
	if gotSHA != wantSHA || gotSize != totalSize || gotParts != totalParts {
		t.Fatalf("got (%s, %d, %d), want (%s, %d, %d)", gotSHA, gotSize, gotParts, wantSHA, totalSize, totalParts)
	}
	if got := maxInFlight.Load(); got < 2 || got > uploadConcurrency {
		t.Fatalf("maxInFlight = %d, want in [2, %d]", got, uploadConcurrency)
	}
	mu.Lock()
	defer mu.Unlock()
	if _, ok := gotSums[1]; ok {
		t.Fatal("part 1 was already up but got re-uploaded")
	}
	if _, ok := gotSums[5]; ok {
		t.Fatal("part 5 was already up but got re-uploaded")
	}
	if len(gotSums) != totalParts-2 {
		t.Fatalf("uploaded %d parts, want %d", len(gotSums), totalParts-2)
	}
	for n, ps := range gotSums {
		if ps != wantPartSums[n] {
			t.Fatalf("part %d sha256 mismatch", n)
		}
	}
}

// Modifying bytes in-place (keeping file size identical) while parts are being
// sent is caught by the per-part sha256 check before the corrupted part is sent.
func TestSendImageRefusesInPlaceMutation(t *testing.T) {
	// 7 parts (> uploadConcurrency=6): parts 0..5 start first, and part 0 mutates
	// part 6 before any worker finishes and picks up part 6.
	totalSize := int64(6)*api.ImagePart + 256
	file := filepath.Join(t.TempDir(), "image.tar")
	f, err := os.Create(file)
	if err != nil {
		t.Fatal(err)
	}
	if err := f.Truncate(totalSize); err != nil {
		_ = f.Close()
		t.Fatal(err)
	}
	_ = f.Close()

	mutated := make(chan struct{})
	var mutatedOnce sync.Once
	var sentPart6 atomic.Bool

	_, _, _, _, _, err = sendImage(context.Background(), file, "", "-", false, nil, func(_ context.Context, _ string, n int, _ []byte) error {
		if n == 6 {
			sentPart6.Store(true)
			return nil
		}
		if n == 0 {
			w, werr := os.OpenFile(file, os.O_WRONLY, 0o600)
			if werr != nil {
				return werr
			}
			_, werr = w.WriteAt([]byte("corrupted"), int64(6)*api.ImagePart)
			_ = w.Close()
			mutatedOnce.Do(func() { close(mutated) })
			return werr
		}
		select {
		case <-mutated:
		case <-time.After(5 * time.Second):
		}
		return nil
	})
	if err == nil || !strings.Contains(err.Error(), "changed while it was sent") {
		t.Fatalf("expected changed-while-sent error, got: %v", err)
	}
	if sentPart6.Load() {
		t.Fatal("corrupted part 6 was uploaded instead of refused")
	}
}

func TestSendImageCancelsInFlightWorkersOnError(t *testing.T) {
	totalSize := int64(3)*api.ImagePart + 128
	file, _, _ := paddedRecipeTar(t, totalSize)

	workerStarted := make(chan struct{})
	var startOnce sync.Once
	cancelled := make(chan struct{})
	var cancelOnce sync.Once

	_, _, _, _, _, err := sendImage(context.Background(), file, "", "-", false, nil, func(putCtx context.Context, _ string, n int, _ []byte) error {
		if n == 0 {
			select {
			case <-workerStarted:
			case <-time.After(5 * time.Second):
				return errors.New("timed out waiting for peer worker")
			}
			return errors.New("boom part 0")
		}
		startOnce.Do(func() { close(workerStarted) })
		select {
		case <-putCtx.Done():
			cancelOnce.Do(func() { close(cancelled) })
			return putCtx.Err()
		case <-time.After(5 * time.Second):
			return errors.New("putCtx was not cancelled when sibling failed")
		}
	})
	if err == nil || !strings.Contains(err.Error(), "boom part 0") {
		t.Fatalf("expected boom part 0 error, got: %v", err)
	}
	select {
	case <-cancelled:
	default:
		t.Fatal("in-flight sibling worker context was not cancelled")
	}
}
