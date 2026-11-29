package api

import (
	"context"
	"net/http"
	"net/http/httptest"
	"testing"
)

// A process's calls name it, so fplusd tells a restart from a twin.
func TestCallsNameTheirProcess(t *testing.T) {
	var got []string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		got = append(got, r.Header.Get("X-Fplus-Instance"))
		_, _ = w.Write([]byte(`{"worker":{"id":"w1"}}`))
	}))
	defer srv.Close()
	c, err := NewClient(srv.URL, "acme", Token("t"), nil)
	if err != nil {
		t.Fatal(err)
	}
	if err := c.Call(context.Background(), http.MethodPost, "/workers", nil, nil); err != nil {
		t.Fatal(err)
	}
	id := NewInstance()
	if id == NewInstance() || len(id) != 24 {
		t.Fatalf("instance ids are random, 24 hex digits: %q", id)
	}
	c.SetInstance(id)
	if err := c.Call(context.Background(), http.MethodPost, "/workers/w1/heartbeat", nil, nil); err != nil {
		t.Fatal(err)
	}
	if got[0] != "" || got[1] != id {
		t.Fatalf("sent %q, want none and then %q", got, id)
	}
}
