package fplus

import (
	"context"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"net/http/httputil"
	"net/url"
	"os"
	"strings"
	"sync/atomic"
	"testing"
)

// fakeRepo is a public repository behind f+'s reads: one workflow with perDay runs a day (ids unique), each run one
// failing job whose log shows a failing test. It counts every request and the run-jobs reads.
func fakeRepo(t *testing.T, perDay int) (srv *httptest.Server, requests, jobReads *atomic.Int64) {
	requests, jobReads = &atomic.Int64{}, &atomic.Int64{}
	var next atomic.Int64
	srv = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		requests.Add(1)
		p, q := r.URL.Path, r.URL.RawQuery
		switch {
		case strings.HasSuffix(p, "/actions/workflows"):
			_, _ = w.Write([]byte(`{"workflows":[{"id":7,"state":"active"}]}`))
		case strings.Contains(p, "/workflows/7/runs") && strings.Contains(q, "per_page=1&") || strings.Contains(p, "/workflows/7/runs") && strings.HasSuffix(q, "per_page=1"):
			_, _ = fmt.Fprintf(w, `{"total_count":%d,"workflow_runs":[]}`, perDay*3)
		case strings.Contains(p, "/workflows/7/runs"):
			if !strings.HasSuffix(q, "&page=1") {
				_, _ = w.Write([]byte(`{"workflow_runs":[]}`))
				return
			}
			var runs []string
			for range perDay {
				runs = append(runs, fmt.Sprintf(`{"id":%d,"conclusion":"failure","run_attempt":1,"head_sha":"c","created_at":"2026-11-25T00:00:00Z","workflow_id":7}`, next.Add(1)))
			}
			_, _ = fmt.Fprintf(w, `{"workflow_runs":[%s]}`, strings.Join(runs, ","))
		case strings.Contains(p, "/actions/runs/") && strings.HasSuffix(p, "/jobs"):
			jobReads.Add(1)
			id := strings.Split(p, "/")[len(strings.Split(p, "/"))-2]
			_, _ = fmt.Fprintf(w, `{"jobs":[{"id":%s0,"name":"test","conclusion":"failure","run_attempt":1}]}`, id)
		case strings.HasSuffix(p, "/logs"):
			_, _ = w.Write([]byte("--- FAIL: TestX (0.1s)\nFAIL\tpkg\t0.2s\n"))
		default:
			w.WriteHeader(http.StatusNotFound)
		}
	}))
	t.Cleanup(srv.Close)
	t.Setenv("GH_TOKEN", "")
	t.Setenv("GITHUB_TOKEN", "")
	t.Setenv("EXFUN_DST_TOKEN", "dstt_x")
	t.Setenv("EXFUN_TEAM", "acme")
	t.Setenv("EXFUN_SERVER", srv.URL)
	return srv, requests, jobReads
}

// Past -max-runs a workflow's runs are sampled evenly: a big repository's scan reads a bounded share of them.
func TestScanSamplesABigWorkflow(t *testing.T) {
	_, _, jobReads := fakeRepo(t, 20)
	if err := flakeScan(context.Background(), nil, "o/r", t.TempDir(), scanOpts{Days: 2, MaxRuns: 12}); err != nil {
		t.Fatal(err)
	}
	// 60 runs listed over 3 days, stride 5: 12 read, not 60.
	if n := jobReads.Load(); n != 12 {
		t.Fatalf("read the jobs of %d runs, want 12", n)
	}
}

// A scan stops at its request cap, keeping what it read, and once enough jobs show failing tests.
func TestScanStopsAtItsCapAndAtEnoughEvidence(t *testing.T) {
	_, requests, _ := fakeRepo(t, 20)
	if err := flakeScan(context.Background(), nil, "o/r", t.TempDir(), scanOpts{Days: 2, MaxRequests: 15}); err != nil {
		t.Fatal(err)
	}
	if n := requests.Load(); n > 15+4 {
		t.Fatalf("%d requests past a cap of 15", n)
	}
	_, _, jobReads := fakeRepo(t, 20)
	if err := flakeScan(context.Background(), nil, "o/r", t.TempDir(), scanOpts{Days: 2, Enough: 5}); err != nil {
		t.Fatal(err)
	}
	if n := jobReads.Load(); n >= 20 {
		t.Fatalf("read %d runs after 5 already showed failing tests", n)
	}
}

// -team picks whose f+ reads these are; f+'s own refusal (not this team's, no such public repository) reads as itself,
// never as "GitHub shows no repository … to this sign-in".
func TestScanTeamAndFplusRefusals(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if strings.HasPrefix(r.URL.Path, "/v1/dst/teams/acme/") {
			w.WriteHeader(http.StatusNotFound)
			_, _ = w.Write([]byte(`{"error":"you aren't in team acme: its admin adds you"}`))
			return
		}
		w.WriteHeader(http.StatusNotFound)
		_, _ = w.Write([]byte(`{"error":"GitHub has no public repository o/nope: check the name; for a private one, sign in with fplus login"}`))
	}))
	defer srv.Close()
	t.Setenv("GH_TOKEN", "")
	t.Setenv("GITHUB_TOKEN", "")
	t.Setenv("EXFUN_DST_TOKEN", "dstt_x")
	t.Setenv("EXFUN_TEAM", "acme")
	t.Setenv("EXFUN_SERVER", srv.URL)
	r, _, err := scanAuth(context.Background(), nil, "flakes")
	if err != nil || !strings.Contains(r.base, "/v1/dst/teams/flakes/github/") {
		t.Fatalf("-team: %+v %v", r, err)
	}
	err = flakeScan(context.Background(), nil, "o/r", t.TempDir(), scanOpts{Days: 1})
	if err == nil || err.Error() != "you aren't in team acme: its admin adds you" {
		t.Fatalf("not this team's: %v", err)
	}
	err = flakeScan(context.Background(), nil, "o/nope", t.TempDir(), scanOpts{Days: 1, Team: "flakes"})
	if err == nil || !strings.Contains(err.Error(), "no public repository o/nope") || strings.Contains(err.Error(), "to this sign-in") {
		t.Fatalf("no such repository: %v", err)
	}
}

// With its defaults (no -max-runs given), scan applies the 400-run cap across workflows: 900 runs listed, one in 3 read.
func TestScanDefaultCapIsApplied(t *testing.T) {
	_, _, jobReads := fakeRepo(t, 300)
	if err := dstScan(context.Background(), nil, []string{"o/r", "-days", "2", "-enough", "0", "-max-requests", "0", "-dir", t.TempDir()}, io.Discard); err != nil {
		t.Fatal(err)
	}
	if n := jobReads.Load(); n != 300 {
		t.Fatalf("read the jobs of %d runs of 900, want 300 (the default -max-runs 400: one in 3)", n)
	}
}

// The cost up front is sized from sampled runs' jobs: a run with 10 failing jobs costs about 11 reads (its jobs, and
// each job's log), not 2, and a cap it will reach first is said.
func TestScanEstimatesFromSampledRuns(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		p, q := r.URL.Path, r.URL.RawQuery
		switch {
		case strings.HasSuffix(p, "/actions/workflows"):
			_, _ = w.Write([]byte(`{"workflows":[{"id":7,"state":"active"}]}`))
		case strings.Contains(p, "/workflows/7/runs") && strings.HasSuffix(q, "per_page=1"):
			_, _ = w.Write([]byte(`{"total_count":100,"workflow_runs":[{"id":5}]}`))
		case strings.HasSuffix(p, "/runs/5/jobs"):
			var jobs []string
			for i := range 10 {
				jobs = append(jobs, fmt.Sprintf(`{"id":%d,"conclusion":"failure"}`, 50+i))
			}
			_, _ = fmt.Fprintf(w, `{"jobs":[%s]}`, strings.Join(jobs, ","))
		default:
			_, _ = w.Write([]byte(`{"workflow_runs":[]}`))
		}
	}))
	defer srv.Close()
	t.Setenv("GH_TOKEN", "")
	t.Setenv("GITHUB_TOKEN", "")
	t.Setenv("EXFUN_DST_TOKEN", "dstt_x")
	t.Setenv("EXFUN_TEAM", "acme")
	t.Setenv("EXFUN_SERVER", srv.URL)
	r, w, _ := os.Pipe()
	old := os.Stderr
	os.Stderr = w
	err := flakeScan(context.Background(), nil, "o/r", t.TempDir(), scanOpts{Days: 1, MaxRequests: 500})
	os.Stderr = old
	_ = w.Close()
	said, _ := io.ReadAll(r)
	if err != nil {
		t.Fatal(err)
	}
	// 100 runs at 11 reads each, plus 2 days' run lists: about 1102, past the cap of 500 (about 45 runs read).
	for _, want := range []string{"about 1102 reads of GitHub (11.0 a run, from 1 sampled)", "past -max-requests 500: about 45 runs will be read"} {
		if !strings.Contains(string(said), want) {
			t.Fatalf("lacks %q:\n%s", want, said)
		}
	}
}

// capped is fakeRepo behind f+'s quota: github/quota says left (binding: team), and past refuseAfter requests (0:
// never) f+ refuses with its 429, as the team's daily cap does.
func capped(t *testing.T, perDay, left int, refuseAfter int64) {
	srv, _, _ := fakeRepo(t, perDay)
	target, _ := url.Parse(srv.URL)
	proxy := httputil.NewSingleHostReverseProxy(target)
	var n atomic.Int64
	front := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if strings.HasSuffix(r.URL.Path, "/github/quota") {
			_, _ = fmt.Fprintf(w, `{"cap":2000,"used":0,"left":%d,"binding":"team","shared_left":null}`, left)
			return
		}
		if refuseAfter > 0 && n.Add(1) > refuseAfter {
			w.Header().Set("retry-after", "3600")
			w.WriteHeader(http.StatusTooManyRequests)
			_, _ = w.Write([]byte(`{"error":"this team's own limit: its 300 reads of GitHub through f+ today are used","retry_after":3600}`))
			return
		}
		proxy.ServeHTTP(w, r)
	}))
	t.Cleanup(front.Close)
	t.Setenv("EXFUN_SERVER", front.URL)
}

// A big repository's scan through f+ budgets itself to the reads f+ has left today, and says it is partial (GTM
// 2026-11-28: it ran into a cap it never mentioned and printed nothing).
func TestScanBudgetsToFplusReadsLeft(t *testing.T) {
	capped(t, 30, 20, 0)
	dir, partial := t.TempDir(), ""
	if err := flakeScan(context.Background(), nil, "o/r", dir, scanOpts{Days: 2, Partial: &partial}); err != nil {
		t.Fatal(err)
	}
	if !strings.HasPrefix(partial, "partial: this scan read ") || !strings.Contains(partial, "of the 90 new runs it set out to read (f+'s 20 reads left for this team today are used)") || !strings.Contains(partial, "run `fplus login` or set GH_TOKEN to finish now") {
		t.Fatalf("partial %q", partial)
	}
	if b, _ := os.ReadFile(dir + "/runs.jsonl"); len(b) == 0 {
		t.Fatal("nothing kept of the runs read")
	}
}

// f+'s refusal for today's quota mid-scan ends it as a cap does: what was read is kept and reported, with f+'s words.
func TestScanStopsAtFplusRefusalAndKeepsWhatItRead(t *testing.T) {
	capped(t, 30, -1, 12)
	dir, partial := t.TempDir(), ""
	if err := flakeScan(context.Background(), nil, "o/r", dir, scanOpts{Days: 2, Partial: &partial}); err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(partial, "this team's own limit") || !strings.Contains(partial, "fplus login") {
		t.Fatalf("partial %q", partial)
	}
	jobs, _, err := loadScan(dir, "2000-01-01", os.ReadFile)
	if err != nil || len(jobs) == 0 {
		t.Fatalf("no jobs kept: %d %v", len(jobs), err)
	}
}

// A scan stopped by -max-requests says to raise it or scan again, never to sign in (GTM 2026-11-28: a signed-in scan was
// told to run fplus login).
func TestScanStoppedByMaxRequestsSaysRaiseIt(t *testing.T) {
	fakeRepo(t, 30)
	partial := ""
	if err := flakeScan(context.Background(), nil, "o/r", t.TempDir(), scanOpts{Days: 2, MaxRequests: 15, Partial: &partial}); err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(partial, "(stopped at the request cap (-max-requests 15)); raise -max-requests, or scan again to go on from here") || strings.Contains(partial, "fplus login") {
		t.Fatalf("partial %q", partial)
	}
}
