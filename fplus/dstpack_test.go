package fplus

import (
	"archive/tar"
	"bytes"
	"compress/gzip"
	"context"
	"crypto/sha256"
	"encoding/binary"
	"encoding/hex"
	"encoding/json"
	"errors"
	"io"
	"maps"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"
)

// fakeRegistry serves a Registry v2 API with Bearer auth, a multi-arch manifest
// list, a linux/amd64 manifest, config JSON, and a tiny gzipped rootfs with /bin/bash.
type fakeRegistry struct {
	srv      *httptest.Server
	requests atomic.Int32
	corrupt  bool
	status   int // if non-zero, returns this HTTP status for manifest requests
}

func newFakeRegistry(t *testing.T, corrupt bool, forceStatus int) *fakeRegistry {
	t.Helper()
	// Build tiny uncompressed base tar containing bin/bash.
	var baseTar bytes.Buffer
	tw := tar.NewWriter(&baseTar)
	bash := []byte("#!/bin/sh\n")
	if err := tw.WriteHeader(&tar.Header{Name: "bin/bash", Mode: 0o755, Size: int64(len(bash)), Typeflag: tar.TypeReg}); err != nil {
		t.Fatal(err)
	}
	if _, err := tw.Write(bash); err != nil {
		t.Fatal(err)
	}
	if err := tw.Close(); err != nil {
		t.Fatal(err)
	}
	uncompSum := sha256.Sum256(baseTar.Bytes())
	uncompDigest := "sha256:" + hex.EncodeToString(uncompSum[:])

	var baseGz bytes.Buffer
	zw := gzip.NewWriter(&baseGz)
	if _, err := zw.Write(baseTar.Bytes()); err != nil {
		t.Fatal(err)
	}
	if err := zw.Close(); err != nil {
		t.Fatal(err)
	}
	layerBytes := baseGz.Bytes()
	layerSum := sha256.Sum256(layerBytes)
	layerDigest := "sha256:" + hex.EncodeToString(layerSum[:])

	cfgBytes, _ := json.Marshal(map[string]any{
		"architecture": "amd64",
		"os":           "linux",
		"config":       map[string]any{"Env": []string{"PATH=/usr/bin:/bin"}},
		"rootfs":       map[string]any{"type": "layers", "diff_ids": []string{uncompDigest}},
	})
	cfgSum := sha256.Sum256(cfgBytes)
	cfgDigest := "sha256:" + hex.EncodeToString(cfgSum[:])

	amd64Manifest, _ := json.Marshal(map[string]any{
		"schemaVersion": 2,
		"config":        map[string]any{"digest": cfgDigest},
		"layers":        []map[string]any{{"digest": layerDigest}},
	})
	amd64Sum := sha256.Sum256(amd64Manifest)
	amd64Digest := "sha256:" + hex.EncodeToString(amd64Sum[:])

	indexBytes, _ := json.Marshal(map[string]any{
		"schemaVersion": 2,
		"manifests": []map[string]any{
			{"digest": "sha256:" + strings.Repeat("a", 64), "platform": map[string]string{"os": "linux", "architecture": "arm64"}},
			{"digest": amd64Digest, "platform": map[string]string{"os": "linux", "architecture": "amd64"}},
		},
	})

	fr := &fakeRegistry{corrupt: corrupt, status: forceStatus}
	var srv *httptest.Server
	srv = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		fr.requests.Add(1)
		if r.URL.Path == "/token" {
			_ = json.NewEncoder(w).Encode(map[string]string{"token": "test-bearer-tok"})
			return
		}
		if fr.status != 0 {
			http.Error(w, "forced error", fr.status)
			return
		}
		if r.Header.Get("Authorization") != "Bearer test-bearer-tok" {
			w.Header().Set("WWW-Authenticate", `Bearer realm="`+srv.URL+`/token",service="fake",scope="repository:library/debian:pull"`)
			w.WriteHeader(http.StatusUnauthorized)
			return
		}
		switch r.URL.Path {
		case "/v2/library/debian/manifests/bookworm-slim":
			_, _ = w.Write(indexBytes)
		case "/v2/library/debian/manifests/" + amd64Digest:
			_, _ = w.Write(amd64Manifest)
		case "/v2/library/debian/blobs/" + cfgDigest:
			_, _ = w.Write(cfgBytes)
		case "/v2/library/debian/blobs/" + layerDigest:
			if fr.corrupt {
				_, _ = w.Write([]byte("corrupted-bytes"))
				return
			}
			_, _ = w.Write(layerBytes)
		default:
			http.NotFound(w, r)
		}
	}))
	fr.srv = srv
	t.Cleanup(srv.Close)
	return fr
}

func makeELF(class, data byte, machine uint16) []byte {
	b := make([]byte, 64)
	copy(b[:4], "\x7fELF")
	b[4] = class
	b[5] = data
	if data == 2 {
		binary.BigEndian.PutUint16(b[18:20], machine)
	} else {
		binary.LittleEndian.PutUint16(b[18:20], machine)
	}
	return b
}

func TestPackBinELFPassesRecipeCheck(t *testing.T) {
	reg := newFakeRegistry(t, false, 0)
	work := t.TempDir()
	bin := filepath.Join(work, "mytool")
	if err := os.WriteFile(bin, makeELF(2, 1, 0x3e), 0o755); err != nil {
		t.Fatal(err)
	}
	rev := strings.Repeat("b", 40)
	opts := packOpts{
		cacheDir:   filepath.Join(t.TempDir(), "cache"),
		registries: []string{reg.srv.URL},
		httpClient: reg.srv.Client(),
		workDir:    work,
		stderr:     io.Discard,
	}
	tarPath, err := packBinImage(context.Background(), bin, rev, opts)
	if err != nil {
		t.Fatalf("packBinImage: %v", err)
	}
	defer func() { _ = os.Remove(tarPath) }()

	hasSvc, err := checkRecipeImage(tarPath)
	if err != nil {
		t.Fatalf("checkRecipeImage failed: %v", err)
	}
	if hasSvc {
		t.Fatalf("expected services=false")
	}

	// Verify config fields, diff_ids, revision label, and app.tar entries (no leading ./).
	cfg, appEntries, appRaw := inspectPackedTar(t, tarPath)
	if cfg.OS != "linux" || cfg.Architecture != "amd64" || cfg.Config.WorkingDir != "/work" {
		t.Fatalf("unexpected config: %+v", cfg)
	}
	if cfg.Config.Labels["org.opencontainers.image.revision"] != rev {
		t.Fatalf("revision label = %q, want %q", cfg.Config.Labels["org.opencontainers.image.revision"], rev)
	}
	if len(cfg.RootFS.DiffIDs) != 2 {
		t.Fatalf("expected 2 diff_ids, got %v", cfg.RootFS.DiffIDs)
	}
	if appSum := sha256.Sum256(appRaw); cfg.RootFS.DiffIDs[1] != "sha256:"+hex.EncodeToString(appSum[:]) {
		t.Fatalf("app diff_id mismatch: got %s, want sha256:%x", cfg.RootFS.DiffIDs[1], appSum)
	}
	if mode, ok := appEntries["work/mytool"]; !ok || mode&0o111 == 0 {
		t.Fatalf("work/mytool missing or not executable: ok=%v mode=%o", ok, mode)
	}
	if mode, ok := appEntries["work/.fplus/environment/verify.sh"]; !ok || mode&0o111 == 0 {
		t.Fatalf("verify.sh missing or not executable: ok=%v mode=%o", ok, mode)
	}
	for name := range appEntries {
		if strings.HasPrefix(name, "./") || strings.HasPrefix(name, "/") {
			t.Fatalf("app layer entry %q has forbidden prefix", name)
		}
	}

	// Second call must hit the cache with zero HTTP requests.
	before := reg.requests.Load()
	tarPath2, err := packBinImage(context.Background(), bin, rev, opts)
	if err != nil {
		t.Fatalf("cached packBinImage: %v", err)
	}
	defer func() { _ = os.Remove(tarPath2) }()
	if got := reg.requests.Load(); got != before {
		t.Fatalf("expected cache hit with 0 new requests, got %d", got-before)
	}
}

func TestPackRegistryFallbackAndDigestCheck(t *testing.T) {
	rateLimited := newFakeRegistry(t, false, http.StatusTooManyRequests)
	good := newFakeRegistry(t, false, 0)
	corrupt := newFakeRegistry(t, true, 0)
	work := t.TempDir()
	bin := filepath.Join(work, "srv")
	if err := os.WriteFile(bin, makeELF(2, 1, 0x3e), 0o755); err != nil {
		t.Fatal(err)
	}

	// Corrupted blob must fail SHA-256 verification and not populate cache.
	badCache := filepath.Join(t.TempDir(), "badcache")
	_, err := packBinImage(context.Background(), bin, "", packOpts{
		cacheDir:   badCache,
		registries: []string{corrupt.srv.URL},
		httpClient: corrupt.srv.Client(),
		workDir:    work,
		stderr:     io.Discard,
	})
	if err == nil || !strings.Contains(err.Error(), "digest mismatch") {
		t.Fatalf("want digest mismatch error, got %v", err)
	}
	if _, statErr := os.Stat(filepath.Join(badCache, "layer.tar.gz")); !errors.Is(statErr, os.ErrNotExist) {
		t.Fatalf("corrupted layer must not be cached")
	}

	// Fallback from 429 primary registry to mirror succeeds.
	tarPath, err := packBinImage(context.Background(), bin, "", packOpts{
		cacheDir:   filepath.Join(t.TempDir(), "okcache"),
		registries: []string{rateLimited.srv.URL, good.srv.URL},
		httpClient: good.srv.Client(),
		workDir:    work,
		stderr:     io.Discard,
	})
	if err != nil {
		t.Fatalf("fallback packBinImage: %v", err)
	}
	defer func() { _ = os.Remove(tarPath) }()
	if _, err := checkRecipeImage(tarPath); err != nil {
		t.Fatalf("checkRecipeImage after fallback: %v", err)
	}
}

func TestValidateLinuxAMD64ELFRejectsBadBinaries(t *testing.T) {
	dir := t.TempDir()
	cases := []struct {
		name string
		data []byte
		want string
	}{
		{"mach-o 64 LE", []byte{0xcf, 0xfa, 0xed, 0xfe, 0, 0, 0, 0, 0, 0, 0, 0, 0, 0, 0, 0, 0, 0, 0, 0}, "macOS Mach-O"},
		{"mach-o fat", []byte{0xca, 0xfe, 0xba, 0xbe, 0, 0, 0, 0, 0, 0, 0, 0, 0, 0, 0, 0, 0, 0, 0, 0}, "macOS Mach-O"},
		{"linux arm64 ELF", makeELF(2, 1, 0xb7), "linux/arm64"},
		{"linux x86 32-bit ELF", makeELF(1, 1, 0x03), "not a 64-bit"},
		{"plain script", []byte("#!/bin/sh\necho hi\n"), "not an ELF binary"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			p := filepath.Join(dir, strings.ReplaceAll(tc.name, " ", "_"))
			if err := os.WriteFile(p, tc.data, 0o755); err != nil {
				t.Fatal(err)
			}
			err := validateLinuxAMD64ELF(p)
			if err == nil || !strings.Contains(err.Error(), tc.want) {
				t.Fatalf("got %v, want substring %q", err, tc.want)
			}
		})
	}
}

func TestGeneratedGoVerifyScript(t *testing.T) {
	root := t.TempDir()
	for _, d := range []string{"tests", "pkg/sub"} {
		if err := os.MkdirAll(filepath.Join(root, d), 0o755); err != nil {
			t.Fatal(err)
		}
	}
	// Fake test binaries that understand -test.run "^(<expr>)$" via bash regex matching.
	writeFakeTest := func(name, knownTest string) {
		script := `#!/bin/bash
pat=""
for a in "$@"; do
  if [ "$prev" = "-test.run" ]; then pat="$a"; fi
  prev="$a"
done
if [[ "` + knownTest + `" =~ $pat ]]; then
  echo "=== RUN   ` + knownTest + ` (cwd=$(pwd))"
  if [ "` + knownTest + `" = "TestFail" ]; then
    echo "--- FAIL: ` + knownTest + ` (0.00s)"
    exit 1
  fi
  echo "--- PASS: ` + knownTest + ` (0.00s)"
  echo "PASS"
  exit 0
fi
echo "testing: warning: no tests to run"
echo "PASS"
`
		if err := os.WriteFile(filepath.Join(root, "tests", name), []byte(script), 0o755); err != nil {
			t.Fatal(err)
		}
	}
	writeFakeTest("root.test", "TestRoot")
	writeFakeTest("pkg__sub.test", "TestSub")
	writeFakeTest("fail.test", "TestFail")

	bins := []goTestBin{
		{relDir: ".", binName: "root.test"},
		{relDir: "pkg/sub", binName: "pkg__sub.test"},
		{relDir: "fail", binName: "fail.test"},
	}
	if err := os.MkdirAll(filepath.Join(root, "fail"), 0o755); err != nil {
		t.Fatal(err)
	}
	verifyPath := filepath.Join(root, "verify.sh")
	if err := os.WriteFile(verifyPath, []byte(generateGoVerifyScript(bins)), 0o755); err != nil {
		t.Fatal(err)
	}

	run := func(arg string) (string, error) {
		cmd := exec.Command("/bin/bash", verifyPath, arg)
		cmd.Env = append(os.Environ(), "FPLUS_WORK="+root)
		out, err := cmd.CombinedOutput()
		return string(out), err
	}

	// Bare TestName matches across binaries.
	if out, err := run("TestRoot"); err != nil || !strings.Contains(out, "=== RUN   TestRoot") {
		t.Fatalf("bare TestRoot failed: err=%v out=%s", err, out)
	}
	// DIR::TestName runs in the package's directory.
	if out, err := run("pkg/sub::TestSub"); err != nil || !strings.Contains(out, "=== RUN   TestSub") || !strings.Contains(out, "/pkg/sub)") {
		t.Fatalf("pkg/sub::TestSub failed: err=%v out=%s", err, out)
	}
	// Zero tests matched (anchored: TestRo must not match TestRoot) exits non-zero.
	if out, err := run("TestRo"); err == nil || !strings.Contains(out, "no tests matched") {
		t.Fatalf("expected non-zero on 0 matched tests, err=%v out=%s", err, out)
	}
	if out, err := run("pkg/sub::TestRoot"); err == nil || !strings.Contains(out, "no tests matched") {
		t.Fatalf("expected non-zero when test is in different pkg, err=%v out=%s", err, out)
	}
	// Failing test exits non-zero.
	if _, err := run("TestFail"); err == nil {
		t.Fatalf("expected failing test to exit non-zero")
	}
	// Unknown package exits non-zero.
	if out, err := run("bogus::TestRoot"); err == nil || !strings.Contains(out, "unknown package") {
		t.Fatalf("expected unknown package error, err=%v out=%s", err, out)
	}
}

func TestPackGoCrossCompilesAndPassesRecipeCheck(t *testing.T) {
	reg := newFakeRegistry(t, false, 0)
	modDir := t.TempDir()
	files := map[string]string{
		"go.mod":            "module example.com/packdemo\n\ngo 1.22\n",
		"demo_test.go":      "package packdemo\nimport \"testing\"\nfunc TestHello(t *testing.T) {}\n",
		"testdata/msg.txt":  "hello\n",
		"sub/sub_test.go":   "package sub\nimport \"testing\"\nfunc TestSubPkg(t *testing.T) {}\n",
		"sub/testdata/a.in": "payload\n",
	}
	for rel, body := range files {
		p := filepath.Join(modDir, rel)
		if err := os.MkdirAll(filepath.Dir(p), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(p, []byte(body), 0o644); err != nil {
			t.Fatal(err)
		}
	}

	tarPath, err := packGoImage(context.Background(), "./...", strings.Repeat("c", 40), packOpts{
		cacheDir:   filepath.Join(t.TempDir(), "cache"),
		registries: []string{reg.srv.URL},
		httpClient: reg.srv.Client(),
		workDir:    modDir,
		stderr:     io.Discard,
	})
	if err != nil {
		t.Fatalf("packGoImage: %v", err)
	}
	defer func() { _ = os.Remove(tarPath) }()

	if _, err := checkRecipeImage(tarPath); err != nil {
		t.Fatalf("checkRecipeImage failed on -go tar: %v", err)
	}
	_, appEntries, _ := inspectPackedTar(t, tarPath)
	for _, want := range []string{
		"work/tests/root.test",
		"work/tests/sub.test",
		"work/testdata/msg.txt",
		"work/sub/testdata/a.in",
		"work/.fplus/environment/verify.sh",
	} {
		if _, ok := appEntries[want]; !ok {
			t.Fatalf("missing expected entry %q in app.tar (have %v)", want, appEntries)
		}
	}
	// Verify compiled test binary inside app.tar is a real linux/amd64 ELF.
	elfBytes := readAppLayerEntry(t, tarPath, "work/tests/root.test")
	tmpElf := filepath.Join(t.TempDir(), "root.test")
	if err := os.WriteFile(tmpElf, elfBytes, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := validateLinuxAMD64ELF(tmpElf); err != nil {
		t.Fatalf("compiled root.test is not valid linux/amd64 ELF: %v", err)
	}
}

func TestResolveImagePushInputValidation(t *testing.T) {
	ctx := context.Background()
	if _, _, _, err := resolveImagePushInput(ctx, nil, "", false, "", "", "", ""); err == nil || !strings.Contains(err.Error(), "-go PKG") {
		t.Fatalf("empty input should show usage with -go/-bin, got %v", err)
	}
	if _, _, _, err := resolveImagePushInput(ctx, nil, "", false, "./...", "./bin", "", ""); err == nil || !strings.Contains(err.Error(), "choose only one") {
		t.Fatalf("mutually exclusive -go and -bin should error, got %v", err)
	}
	if _, _, _, err := resolveImagePushInput(ctx, nil, "", false, "./...", "", "TestX", ""); err == nil || !strings.Contains(err.Error(), "-check runs with -build") {
		t.Fatalf("-check with -go should error, got %v", err)
	}
}

type packedCfg struct {
	OS           string `json:"os"`
	Architecture string `json:"architecture"`
	Config       struct {
		WorkingDir string            `json:"WorkingDir"`
		Labels     map[string]string `json:"Labels"`
	} `json:"config"`
	RootFS struct {
		Type    string   `json:"type"`
		DiffIDs []string `json:"diff_ids"`
	} `json:"rootfs"`
}

func inspectPackedTar(t *testing.T, tarPath string) (packedCfg, map[string]int64, []byte) {
	t.Helper()
	f, err := os.Open(tarPath)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = f.Close() }()
	blobs := map[string][]byte{}
	tr := tar.NewReader(f)
	for {
		h, err := tr.Next()
		if errors.Is(err, io.EOF) {
			break
		}
		if err != nil {
			t.Fatal(err)
		}
		b, err := io.ReadAll(tr)
		if err != nil {
			t.Fatal(err)
		}
		blobs[h.Name] = b
	}
	var man []struct {
		Config string   `json:"Config"`
		Layers []string `json:"Layers"`
	}
	if err := json.Unmarshal(blobs["manifest.json"], &man); err != nil || len(man) != 1 {
		t.Fatalf("bad manifest.json: %v", err)
	}
	var cfg packedCfg
	if err := json.Unmarshal(blobs[man[0].Config], &cfg); err != nil {
		t.Fatalf("bad config json: %v", err)
	}
	entries := map[string]int64{}
	atr := tar.NewReader(bytes.NewReader(blobs["app.tar"]))
	for {
		h, err := atr.Next()
		if errors.Is(err, io.EOF) {
			break
		}
		if err != nil {
			t.Fatal(err)
		}
		entries[h.Name] = h.Mode
	}
	return cfg, entries, blobs["app.tar"]
}

func readAppLayerEntry(t *testing.T, tarPath, want string) []byte {
	t.Helper()
	f, err := os.Open(tarPath)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = f.Close() }()
	tr := tar.NewReader(f)
	for {
		h, err := tr.Next()
		if errors.Is(err, io.EOF) {
			t.Fatalf("app.tar not found in %s", tarPath)
		}
		if err != nil {
			t.Fatal(err)
		}
		if h.Name != "app.tar" {
			continue
		}
		atr := tar.NewReader(tr)
		for {
			ah, err := atr.Next()
			if errors.Is(err, io.EOF) {
				t.Fatalf("%s not found in app.tar", want)
			}
			if err != nil {
				t.Fatal(err)
			}
			if ah.Name == want {
				b, err := io.ReadAll(atr)
				if err != nil {
					t.Fatal(err)
				}
				return b
			}
		}
	}
}

// One package pushed from the module's root (-go ./expirable) and from its own directory (-go ./) is one image
// layout: the same verify.sh, test binaries and folders, or a fix check judges a changed harness.
func TestPackGoLayoutIsTheModulesWhereverPushedFrom(t *testing.T) {
	reg := newFakeRegistry(t, false, 0)
	modDir := t.TempDir()
	for rel, body := range map[string]string{
		"go.mod":                      "module example.com/cache\n\ngo 1.22\n",
		"expirable/lru_test.go":       "package expirable\nimport \"testing\"\nfunc TestEvict(t *testing.T) {}\n",
		"expirable/testdata/seed.txt": "seed\n",
		"other/other_test.go":         "package other\nimport \"testing\"\nfunc TestOther(t *testing.T) {}\n",
	} {
		p := filepath.Join(modDir, rel)
		if err := os.MkdirAll(filepath.Dir(p), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(p, []byte(body), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	push := func(dir, pkg string) (map[string]bool, string) {
		t.Helper()
		tarPath, err := packGoImage(context.Background(), pkg, strings.Repeat("c", 40), packOpts{
			cacheDir: filepath.Join(t.TempDir(), "cache"), registries: []string{reg.srv.URL},
			httpClient: reg.srv.Client(), workDir: dir, stderr: io.Discard,
		})
		if err != nil {
			t.Fatalf("-go %s in %s: %v", pkg, dir, err)
		}
		defer func() { _ = os.Remove(tarPath) }()
		_, entries, _ := inspectPackedTar(t, tarPath)
		names := map[string]bool{}
		for n := range entries {
			names[n] = true
		}
		return names, string(readAppLayerEntry(t, tarPath, "work/.fplus/environment/verify.sh"))
	}
	rootNames, rootVerify := push(modDir, "./expirable")
	for _, c := range []struct{ dir, pkg string }{{filepath.Join(modDir, "expirable"), "./"}, {filepath.Join(modDir, "other"), "../expirable"}, {modDir, "example.com/cache/expirable"}} {
		names, verify := push(c.dir, c.pkg)
		if verify != rootVerify {
			t.Errorf("-go %s in %s: verify.sh differs from the root's:\n%s\nvs\n%s", c.pkg, c.dir, verify, rootVerify)
		}
		if !maps.Equal(names, rootNames) {
			t.Errorf("-go %s in %s: entries %v, the root's %v", c.pkg, c.dir, names, rootNames)
		}
	}
	if !rootNames["work/tests/expirable.test"] || !rootNames["work/expirable/testdata/seed.txt"] {
		t.Errorf("entries: %v", rootNames)
	}
}
