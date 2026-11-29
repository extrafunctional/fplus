package fplus

import (
	"context"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"exfun.app/fplus/fplusconfig"
)

// Scan reads GitHub as a token the person gave explicitly (GH_TOKEN, then
// GITHUB_TOKEN), else through f+; never as gh's own sign-in, and with
// nothing it says how to sign in.
func TestScanAuthUsesOnlyAnExplicitToken(t *testing.T) {
	t.Setenv("GH_TOKEN", "")
	t.Setenv("GITHUB_TOKEN", "")
	t.Setenv("EXFUN_DST_TOKEN", "")
	if _, _, err := scanAuth(context.Background(), nil, ""); err == nil || !strings.Contains(err.Error(), "fplus login") || strings.Contains(err.Error(), "gh auth") {
		t.Fatalf("no credential: %v", err)
	}
	t.Setenv("GITHUB_TOKEN", "ghp_two")
	t.Setenv("GH_TOKEN", "ghp_one")
	r, signIn, err := scanAuth(context.Background(), nil, "")
	if err != nil || r.auth != "Bearer ghp_one" || r.source != "your token in GH_TOKEN" || signIn != nil {
		t.Fatalf("GH_TOKEN first: %+v %v", r, err)
	}
}

// With no GitHub credential of the person's, scan reads a public
// repository through f+ as the team's DST token, and a private one is
// refused with how to read it.
func TestScanReadsAPublicRepositoryThroughFplus(t *testing.T) {
	var asked []string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		asked = append(asked, r.Header.Get("authorization")+" "+r.URL.RequestURI())
		if strings.Contains(r.URL.Path, "/repos/o/priv/") {
			w.WriteHeader(http.StatusForbidden)
			_, _ = w.Write([]byte(`{"error":"o/priv is private: sign in with fplus login for private repos"}`))
			return
		}
		_, _ = w.Write([]byte(`{"workflows":[{"id":7,"state":"active"}]}`))
	}))
	defer srv.Close()
	t.Setenv("GH_TOKEN", "")
	t.Setenv("GITHUB_TOKEN", "")
	t.Setenv("EXFUN_DST_TOKEN", "dstt_x")
	t.Setenv("EXFUN_TEAM", "acme")
	t.Setenv("EXFUN_SERVER", srv.URL)
	r, _, err := scanAuth(context.Background(), nil, "")
	if err != nil || !strings.HasPrefix(r.source, "f+ (public repos") {
		t.Fatalf("%q %v", r.source, err)
	}
	g := ghClient{base: r.base, auth: r.auth, repo: "o/pub"}
	var wf struct {
		Workflows []struct{ ID int64 } `json:"workflows"`
	}
	if _, err := g.get(context.Background(), "repos/o/pub/actions/workflows?per_page=100", &wf); err != nil || len(wf.Workflows) != 1 {
		t.Fatalf("%v %v", wf, err)
	}
	if asked[0] != "Bearer dstt_x /v1/dst/teams/acme/github/repos/o/pub/actions/workflows?per_page=100" {
		t.Fatalf("asked %q", asked[0])
	}
	g.repo = "o/priv"
	if _, err := g.get(context.Background(), "repos/o/priv/actions/workflows", nil); err == nil || err.Error() != "o/priv is private: sign in with fplus login for private repos" {
		t.Fatalf("private: %v", err)
	}
}

func TestScanPrintsFplusQuotaBeforeReading(t *testing.T) {
	var quotaAsked bool
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if strings.HasSuffix(r.URL.Path, "/github/quota") {
			quotaAsked = true
			_, _ = w.Write([]byte(`{"cap":2000,"used":1958,"left":42,"resets_at":"2026-11-28T00:00:00Z"}`))
			return
		}
		_, _ = w.Write([]byte(`{"workflows":[]}`))
	}))
	defer srv.Close()
	t.Setenv("GH_TOKEN", "")
	t.Setenv("GITHUB_TOKEN", "")
	t.Setenv("EXFUN_DST_TOKEN", "dstt_x")
	t.Setenv("EXFUN_TEAM", "acme")
	t.Setenv("EXFUN_SERVER", srv.URL)
	old := os.Stderr
	r, w, err := os.Pipe()
	if err != nil {
		t.Fatal(err)
	}
	os.Stderr = w
	err = flakeScan(context.Background(), nil, "o/r", t.TempDir(), scanOpts{Days: 1, MaxRequests: 1500})
	_ = w.Close()
	os.Stderr = old
	msg, readErr := io.ReadAll(r)
	_ = r.Close()
	if readErr != nil {
		t.Fatal(readErr)
	}
	if err != nil {
		t.Fatal(err)
	}
	for _, want := range []string{"42 of 2000 reads left today (resets 00:00 UTC); answers already kept are free."} {
		if !strings.Contains(string(msg), want) {
			t.Fatalf("missing %q from %q", want, msg)
		}
	}
	if !quotaAsked {
		t.Fatal("scan did not ask for quota")
	}
}

// A job's log that can't be read after its tries is skipped, and the scan
// goes on: the job is kept as read with no log.
func TestScanSkipsALogThatWontCome(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		p := r.URL.Path
		switch {
		case strings.HasSuffix(p, "/actions/workflows"):
			_, _ = w.Write([]byte(`{"workflows":[{"id":7,"state":"active"}]}`))
		case strings.Contains(p, "/workflows/7/runs"):
			if !strings.Contains(r.URL.RawQuery, "page=1") {
				_, _ = w.Write([]byte(`{"workflow_runs":[]}`))
				return
			}
			_, _ = w.Write([]byte(`{"workflow_runs":[{"id":1,"conclusion":"failure","run_attempt":1,"head_sha":"c","created_at":"2026-11-25T00:00:00Z","workflow_id":7}]}`))
		case strings.HasSuffix(p, "/runs/1/jobs"):
			_, _ = w.Write([]byte(`{"jobs":[{"id":11,"name":"test","conclusion":"failure","run_attempt":1},{"id":12,"name":"lint","conclusion":"failure","run_attempt":1}]}`))
		case strings.HasSuffix(p, "/jobs/11/logs"):
			w.WriteHeader(http.StatusBadGateway)
		case strings.HasSuffix(p, "/jobs/12/logs"):
			_, _ = w.Write([]byte("--- FAIL: TestX (0.1s)\nFAIL\tpkg\t0.2s\n"))
		default:
			w.WriteHeader(http.StatusNotFound)
		}
	}))
	defer srv.Close()
	t.Setenv("GH_TOKEN", "")
	t.Setenv("GITHUB_TOKEN", "")
	t.Setenv("EXFUN_DST_TOKEN", "dstt_x")
	t.Setenv("EXFUN_TEAM", "acme")
	t.Setenv("EXFUN_SERVER", srv.URL)
	dir := t.TempDir()
	if err := flakeScan(context.Background(), nil, "o/r", dir, scanOpts{Days: 1}); err != nil {
		t.Fatal(err)
	}
	b, _ := os.ReadFile(filepath.Join(dir, "jobs.jsonl"))
	if !strings.Contains(string(b), `"job":11,`) || !strings.Contains(string(b), `"log":false`) || !strings.Contains(string(b), `"log":true`) {
		t.Fatalf("%s", b)
	}
}

// A person signed in with GitHub (fplus login) scans as that sign-in, past f+'s daily share; a team's DST token (an
// agent's, CI's) still reads through f+, never as anyone's GitHub sign-in (coordinator 2026-11-28).
func TestScanPrefersThePersonsOwnSignIn(t *testing.T) {
	t.Setenv("GH_TOKEN", "")
	t.Setenv("GITHUB_TOKEN", "")
	t.Setenv("EXFUN_DST_TOKEN", "")
	cfg := &fplusconfig.Config{Server: "https://f.example", Tenant: "acme", Token: "gho_me"}
	r, _, err := scanAuth(context.Background(), cfg, "")
	if err != nil || r.base != ghAPI || r.auth != "Bearer gho_me" || r.source != "your fplus GitHub sign-in" {
		t.Fatalf("signed in: %+v %v", r, err)
	}
	t.Setenv("EXFUN_DST_TOKEN", "dstt_x")
	t.Setenv("EXFUN_TEAM", "agent-x")
	r, _, err = scanAuth(context.Background(), cfg, "")
	if err != nil || r.base == ghAPI || r.auth != "Bearer dstt_x" {
		t.Fatalf("a team token reads through f+: %+v %v", r, err)
	}
}

type scanRoundTripper func(*http.Request) (*http.Response, error)

func (f scanRoundTripper) RoundTrip(r *http.Request) (*http.Response, error) { return f(r) }

func TestScanFallsBackToSignInOnQuota(t *testing.T) {
	for _, stage := range []string{"discovery", "counting"} {
		t.Run(stage, func(t *testing.T) {
			t.Setenv("GH_TOKEN", "")
			t.Setenv("GITHUB_TOKEN", "")
			t.Setenv("EXFUN_DST_TOKEN", "dstt_x")
			t.Setenv("EXFUN_TEAM", "acme")
			t.Setenv("EXFUN_SERVER", "https://f.example")
			var refused, listed int
			old := ghHTTP
			t.Cleanup(func() { ghHTTP = old })
			ghHTTP = &http.Client{Transport: scanRoundTripper(func(r *http.Request) (*http.Response, error) {
				w := httptest.NewRecorder()
				discovery := strings.HasSuffix(r.URL.Path, "/actions/workflows")
				counting := r.URL.Query().Get("per_page") == "1"
				if r.URL.Host == "f.example" {
					if r.Header.Get("Authorization") != "Bearer dstt_x" {
						t.Errorf("wrong f+ auth: %s", r.Header.Get("Authorization"))
					}
					switch {
					case strings.HasSuffix(r.URL.Path, "/github/quota"):
						_, _ = w.WriteString(`{"cap":2000,"left":0}`)
					case (stage == "discovery" && discovery) || (stage == "counting" && counting):
						refused++
						w.Header().Set("Retry-After", "60")
						w.WriteHeader(http.StatusTooManyRequests)
						_, _ = w.WriteString(`{"error":"shared quota exhausted"}`)
					case discovery:
						_, _ = w.WriteString(`{"workflows":[{"id":7,"state":"active"}]}`)
					default:
						t.Errorf("unexpected f+ request: %s", r.URL)
						w.WriteHeader(http.StatusNotFound)
					}
				} else {
					if r.URL.Host != "api.github.com" || r.Header.Get("Authorization") != "Bearer gho_me" {
						t.Errorf("wrong sign-in request: %s %s", r.URL, r.Header.Get("Authorization"))
					}
					switch {
					case discovery:
						_, _ = w.WriteString(`{"workflows":[{"id":7,"state":"active"}]}`)
					case counting:
						_, _ = w.WriteString(`{"total_count":10,"workflow_runs":[]}`)
					default:
						listed++
						_, _ = w.WriteString(`{"workflow_runs":[]}`)
					}
				}
				return w.Result(), nil
			})}
			cfg := &fplusconfig.Config{Server: "https://f.example", Tenant: "acme", Token: "gho_me"}
			var partial string
			if err := flakeScan(context.Background(), cfg, "o/r", t.TempDir(), scanOpts{Days: 1, Partial: &partial}); err != nil {
				t.Fatal(err)
			}
			if refused != 1 || listed == 0 || partial != "" {
				t.Fatalf("refused=%d listed=%d partial=%q; f+ quota must not cap the sign-in", refused, listed, partial)
			}
		})
	}
}

func TestScanEarlyQuotaWithoutSignIn(t *testing.T) {
	for _, stage := range []string{"discovery", "counting"} {
		t.Run(stage, func(t *testing.T) {
			srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				if strings.HasSuffix(r.URL.Path, "/github/quota") {
					_, _ = w.Write([]byte(`{"cap":2000,"left":0}`))
					return
				}
				if stage == "counting" && strings.HasSuffix(r.URL.Path, "/actions/workflows") {
					_, _ = w.Write([]byte(`{"workflows":[{"id":7,"state":"active"}]}`))
					return
				}
				w.Header().Set("Retry-After", "60")
				w.WriteHeader(http.StatusTooManyRequests)
				_, _ = w.Write([]byte(`{"error":"shared quota exhausted"}`))
			}))
			defer srv.Close()
			t.Setenv("GH_TOKEN", "")
			t.Setenv("GITHUB_TOKEN", "")
			t.Setenv("EXFUN_DST_TOKEN", "dstt_x")
			t.Setenv("EXFUN_TEAM", "acme")
			t.Setenv("EXFUN_SERVER", srv.URL)
			for _, cache := range []string{"missing", "empty", "nonempty"} {
				t.Run(cache, func(t *testing.T) {
					dir := t.TempDir()
					path := filepath.Join(dir, "runs.jsonl")
					var data string
					if cache == "nonempty" {
						data = "{\"id\":1}\n"
					}
					if cache != "missing" {
						if err := os.WriteFile(path, []byte(data), 0o644); err != nil {
							t.Fatal(err)
						}
					}
					var partial string
					err := flakeScan(context.Background(), nil, "o/r", dir, scanOpts{Days: 1, Partial: &partial})
					if cache == "nonempty" {
						if err != nil || !strings.Contains(partial, "shared quota exhausted") || !strings.Contains(partial, "cached runs") {
							t.Fatalf("cached scan: err=%v partial=%q", err, partial)
						}
						got, err := os.ReadFile(path)
						if err != nil || string(got) != data {
							t.Fatalf("cached runs changed: %q %v", got, err)
						}
					} else if err == nil || !strings.Contains(err.Error(), "shared quota exhausted") || !strings.Contains(err.Error(), "GH_TOKEN") || !strings.Contains(err.Error(), "fplus login") || partial != "" {
						t.Fatalf("no cached runs: err=%v partial=%q", err, partial)
					}
				})
			}
		})
	}
}
