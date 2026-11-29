package api

import (
	"context"
	"net/http"
	"net/http/httptest"
	"testing"
)

// WithHeader's client sends the header with each call; the client it was made from does not.
func TestWithHeaderLeavesTheOriginal(t *testing.T) {
	var got []string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		got = append(got, r.Header.Get("X-Fplus-Instance"))
	}))
	defer srv.Close()
	c, err := NewClient(srv.URL, "acme", Token("t"), nil)
	if err != nil {
		t.Fatal(err)
	}
	named := c.WithHeader("X-Fplus-Instance", "p1")
	for _, cl := range []*Client{c, named, named.WithHeader("X-Fplus-Instance", "p2"), named} {
		if err := cl.Call(context.Background(), http.MethodPost, "/workers", nil, nil); err != nil {
			t.Fatal(err)
		}
	}
	if want := []string{"", "p1", "p2", "p1"}; len(got) != 4 || got[0] != want[0] || got[1] != want[1] || got[2] != want[2] || got[3] != want[3] {
		t.Fatalf("sent %q, want %q", got, want)
	}
}
