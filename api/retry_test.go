package api

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"
	"time"
)

// A 5xx (a release rolling out) is tried once more; a second 5xx, or a 4xx,
// is the answer.
func TestCallRetriesA5xxOnce(t *testing.T) {
	RetryAfter = time.Millisecond
	var n atomic.Int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch n.Add(1) {
		case 1:
			http.Error(w, `{"error":"restarting"}`, http.StatusServiceUnavailable)
		default:
			_, _ = w.Write([]byte(`{"ok":true}`))
		}
	}))
	defer srv.Close()
	c := &Client{http: srv.Client()}
	var out struct{ OK bool }
	if err := c.call(context.Background(), http.MethodPost, srv.URL, map[string]int{"a": 1}, &out); err != nil || !out.OK || n.Load() != 2 {
		t.Fatalf("err %v, out %+v, %d calls", err, out, n.Load())
	}
	n.Store(10)
	srv.Config.Handler = http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) { n.Add(1); http.Error(w, "{}", http.StatusBadRequest) })
	if err := c.call(context.Background(), http.MethodGet, srv.URL, nil, &out); err == nil || n.Load() != 11 {
		t.Fatalf("a 4xx is not tried again: %v, %d calls", err, n.Load())
	}
}

// A job submitted is sent with an idempotency_key, the same on call's retry after a 5xx.
func TestDstJobSubmitRetriesWithItsKey(t *testing.T) {
	RetryAfter = time.Millisecond
	var keys []string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var b map[string]any
		_ = json.NewDecoder(r.Body).Decode(&b)
		k, _ := b["idempotency_key"].(string)
		keys = append(keys, k)
		if len(keys) == 1 {
			http.Error(w, `{"error":"restarting"}`, http.StatusServiceUnavailable)
			return
		}
		_, _ = w.Write([]byte(`{"job":"job_1"}`))
	}))
	defer srv.Close()
	c := &Client{http: srv.Client(), dst: srv.URL}
	if _, err := c.Dst(context.Background(), http.MethodPost, "/jobs", map[string]any{"kind": "check"}); err != nil {
		t.Fatal(err)
	}
	if len(keys) != 2 || keys[0] == "" || keys[0] != keys[1] {
		t.Fatalf("keys sent: %q", keys)
	}
	// A typed body too, each submit its own key.
	keys = nil
	if _, err := c.Dst(context.Background(), http.MethodPost, "/jobs", struct {
		Kind string `json:"kind"`
	}{"hunt"}); err != nil {
		t.Fatal(err)
	}
	if len(keys) != 2 || keys[0] == "" || keys[0] != keys[1] {
		t.Fatalf("typed body: keys sent: %q", keys)
	}
}

// An answer over MaxReply is refused, not read whole: a server's endless answer never fills memory.
func TestCallRefusesAnEndlessAnswer(t *testing.T) {
	old := MaxReply
	MaxReply = 1 << 10
	defer func() { MaxReply = old }()
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_, _ = w.Write(make([]byte, 4<<10))
	}))
	defer srv.Close()
	c := &Client{http: srv.Client(), dst: srv.URL}
	if _, err := c.DstLogs(context.Background(), "job_1"); err == nil || !strings.Contains(err.Error(), "the answer is over") {
		t.Fatalf("err %v", err)
	}
}
