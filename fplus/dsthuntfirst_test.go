package fplus

import (
	"bytes"
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"exfun.app/fplus/api"
)

// An image's first hunt stops at its first failure, said in one line; a later hunt of it, -full, or an
// explicit -stop-at-first is as asked; when f+ can't list the jobs nothing changes.
func TestHuntStopsAtFirstOnAnImagesFirstHunt(t *testing.T) {
	var posted map[string]any
	jobsUp := true
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch {
		case r.Method == http.MethodGet && r.URL.Path == "/v1/dst/teams/acme/jobs":
			if !jobsUp {
				w.WriteHeader(http.StatusInternalServerError)
				return
			}
			_, _ = w.Write([]byte(`{"jobs":[{"kind":"hunt","image":"img_seen00000000"},{"kind":"check","image":"img_new000000000"}]}`))
		case r.Method == http.MethodPost && r.URL.Path == "/v1/dst/teams/acme/jobs":
			posted = nil
			_ = json.NewDecoder(r.Body).Decode(&posted)
			_, _ = w.Write([]byte(`{"job":"job_00000000000000000001","kind":"hunt","state":"waiting"}`))
		default:
			w.WriteHeader(http.StatusNotFound)
		}
	}))
	defer srv.Close()
	client, err := api.NewClient(srv.URL, "acme", api.Token("t"), nil)
	if err != nil {
		t.Fatal(err)
	}
	const line = "This image's first hunt: stopping at the first failure (pass -full to search the whole budget)."
	for _, c := range []struct {
		args       []string
		stop, says bool
	}{
		{[]string{"hunt", "img_new000000000", "T"}, true, true},   // checked, never hunted
		{[]string{"hunt", "img_seen00000000", "T"}, false, false}, // hunted before
		{[]string{"hunt", "img_seen", "T"}, false, false},         // by a prefix of its ID
		{[]string{"hunt", "img_new000000000", "T", "-full"}, false, false},
		{[]string{"hunt", "img_seen00000000", "T", "-stop-at-first"}, true, false},
	} {
		var out bytes.Buffer
		if err := dstCmd(context.Background(), client, c.args, &out); err != nil {
			t.Fatalf("%v: %v", c.args, err)
		}
		if got := posted["stop_at_first"] == true; got != c.stop {
			t.Errorf("%v: stop_at_first %v, want %v (%v)", c.args, got, c.stop, posted)
		}
		if got := strings.Contains(out.String(), line); got != c.says {
			t.Errorf("%v: says %v, want %v:\n%s", c.args, got, c.says, out.String())
		}
	}
	var out bytes.Buffer
	if err := dstCmd(context.Background(), client, []string{"hunt", "img_new000000000", "T", "-full", "-stop-at-first"}, &out); err == nil || !strings.Contains(err.Error(), "-stop-at-first or -full, not both") {
		t.Errorf("both: %v", err)
	}
	jobsUp = false
	if err := dstCmd(context.Background(), client, []string{"hunt", "img_new000000000", "T"}, &out); err != nil || posted["stop_at_first"] == true {
		t.Errorf("jobs unreadable: %v %v", err, posted)
	}
}
