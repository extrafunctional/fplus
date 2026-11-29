package fplus

import (
	"bytes"
	"context"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"exfun.app/fplus/api"
	"github.com/coder/websocket"
)

// status -wait follows the job over the team's live events, from the seq it
// read before the job, and shows it once it ended, with no polling.
func TestDstStatusWaitFollowsLiveEvents(t *testing.T) {
	var since string
	gets := 0
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/v1/dst/teams/acme/events/seq":
			_, _ = w.Write([]byte(`{"seq":7}`))
		case "/v1/dst/teams/acme/events":
			since = r.URL.Query().Get("since")
			c, err := websocket.Accept(w, r, nil)
			if err != nil {
				t.Error(err)
				return
			}
			defer func() { _ = c.CloseNow() }()
			for _, m := range []string{
				`{"type":"hello","seq":7,"oldest":1}`,
				`{"seq":8,"type":"job","job":{"job":"job_other","state":"done"}}`,
				`{"seq":9,"type":"job","job":{"job":"job_1","kind":"hunt","state":"running","live":"searching · 40 schedules run"}}`,
				`{"seq":10,"type":"job","job":{"job":"job_1","kind":"hunt","state":"done","outcome":"found"}}`,
			} {
				_ = c.Write(r.Context(), websocket.MessageText, []byte(m))
			}
			<-r.Context().Done()
		case "/v1/dst/teams/acme/jobs/job_1":
			gets++
			if r.URL.Query().Has("wait") {
				t.Error("polled with ?wait")
			}
			state := `"running","live":"queued, next in line"`
			if gets > 1 {
				state = `"done","outcome":"found"`
			}
			_, _ = w.Write([]byte(`{"job":"job_1","kind":"hunt","state":` + state + `}`))
		default:
			http.NotFound(w, r)
		}
	}))
	defer srv.Close()
	client, err := api.NewClient(srv.URL, "acme", api.Token("gho"), nil)
	if err != nil {
		t.Fatal(err)
	}
	var out bytes.Buffer
	if err := dstCmd(context.Background(), client, []string{"status", "job_1", "-wait"}, &out); err != nil {
		t.Fatal(err)
	}
	if since != "7" || gets != 2 {
		t.Fatalf("since %q, %d GETs", since, gets)
	}
	for _, want := range []string{"queued, next in line", "searching · 40 schedules run", "found"} {
		if !strings.Contains(out.String(), want) {
			t.Fatalf("no %q in %q", want, out.String())
		}
	}
	if strings.Contains(out.String(), "job_other") {
		t.Fatalf("another job's event shown: %q", out.String())
	}
}

// The events said done but the job itself still runs: status -wait goes on (held reads) until the job says done
// (hunting 2026-11-27: -wait returned while the job still ran).
func TestDstStatusWaitConfirmsDoneFromTheJob(t *testing.T) {
	gets := 0
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/v1/dst/teams/acme/events/seq":
			_, _ = w.Write([]byte(`{"seq":7}`))
		case "/v1/dst/teams/acme/events":
			c, err := websocket.Accept(w, r, nil)
			if err != nil {
				return
			}
			defer func() { _ = c.CloseNow() }()
			for _, m := range []string{`{"type":"hello","seq":7,"oldest":1}`, `{"seq":8,"type":"job","job":{"job":"job_1","kind":"hunt","state":"done"}}`} {
				_ = c.Write(r.Context(), websocket.MessageText, []byte(m))
			}
			<-r.Context().Done()
		case "/v1/dst/teams/acme/jobs/job_1":
			gets++
			state := `"running"`
			if gets > 3 {
				state = `"done","outcome":"found"`
			}
			_, _ = w.Write([]byte(`{"job":"job_1","kind":"hunt","state":` + state + `}`))
		default:
			http.NotFound(w, r)
		}
	}))
	defer srv.Close()
	client, err := api.NewClient(srv.URL, "acme", api.Token("gho"), nil)
	if err != nil {
		t.Fatal(err)
	}
	var out bytes.Buffer
	if err := dstCmd(context.Background(), client, []string{"status", "job_1", "-wait"}, &out); err != nil {
		t.Fatal(err)
	}
	if gets < 4 || !strings.Contains(out.String(), "found") {
		t.Fatalf("returned after %d reads: %q", gets, out.String())
	}
}
