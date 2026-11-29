package api

import (
	"context"
	"net/http"
	"net/http/httptest"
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
