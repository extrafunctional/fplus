package fplus

import (
	"bytes"
	"context"
	"net/http"
	"net/http/httptest"
	"os/exec"
	"strings"
	"testing"

	"exfun.app/fplus/api"
	"gopkg.in/yaml.v3"
)

func TestDstRejectsEmptyPrimaryArg(t *testing.T) {
	calls := 0
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		calls++
		_, _ = w.Write([]byte(`{"jobs":[]}`))
	}))
	defer srv.Close()
	client, err := api.NewClient(srv.URL, "acme", api.Token("t"), nil)
	if err != nil {
		t.Fatal(err)
	}
	for _, args := range [][]string{
		{"status", ""},
		{"status", "   "},
		{"finding", ""},
		{"replay", ""},
		{"fixcheck", "", "img_1"},
		{"fixcheck", "fnd_1", ""},
		{"logs", ""},
		{"stop", ""},
		{"debug", "", "-at", "failure", "--", "ps"},
		{"causality", ""},
		{"share", ""},
		{"upstream", "show", ""},
		{"upstream", "draft", ""},
		{"upstream", "edit", "", "-set", "title=x"},
		{"upstream", "sent", "", "-url", "https://example.com"},
	} {
		var out bytes.Buffer
		err := dstCmd(context.Background(), client, args, &out)
		if err == nil {
			t.Errorf("%v: expected error on empty arg, got nil (out=%q)", args, out.String())
		}
		if strings.Contains(out.String(), "<nil>") {
			t.Errorf("%v: printed <nil>: %q", args, out.String())
		}
	}
	if calls != 0 {
		t.Fatalf("empty args must fail before HTTP, got %d calls", calls)
	}
}

func TestDstDoctorHintsInlineOnStatus(t *testing.T) {
	cases := []struct {
		name      string
		jobJSON   string
		resJSON   string
		wantCause string
		wantFix   string
	}{
		{
			name:      "exec-format-error",
			jobJSON:   `{"job":"job_1","kind":"check","state":"done","outcome":"harness","reason":"exec format error"}`,
			resJSON:   `{"outcome":"harness","reason":"fork/exec /src/.fplus/environment/verify.sh: exec format error"}`,
			wantCause: "CPU architecture",
			wantFix:   "--platform linux/amd64",
		},
		{
			name:      "missing-bash",
			jobJSON:   `{"job":"job_1","kind":"check","state":"done","outcome":"harness","reason":"/bin/bash: No such file or directory"}`,
			resJSON:   `{"outcome":"harness"}`,
			wantCause: "/bin/bash",
			wantFix:   "Debian/Ubuntu",
		},
		{
			name:      "data-t-wiped",
			jobJSON:   `{"job":"job_1","kind":"check","state":"done","outcome":"fails-without-faults","reason":"missing /data/t status"}`,
			resJSON:   `{"outcome":"fails-without-faults"}`,
			wantCause: "/data/t",
			wantFix:   "/data/run",
		},
		{
			name:      "offline-dns",
			jobJSON:   `{"job":"job_1","kind":"check","state":"done","outcome":"fails-without-faults"}`,
			resJSON:   `{"outcome":"fails-without-faults","findings":[{"error":"dial tcp: lookup proxy.golang.org: no such host"}]}`,
			wantCause: "completely offline",
			wantFix:   "GOPROXY=off",
		},
		{
			name:      "root-refusal",
			jobJSON:   `{"job":"job_1","kind":"check","state":"done","outcome":"fails-without-faults"}`,
			resJSON:   `{"outcome":"fails-without-faults","findings":[{"error":"initdb: error: cannot be run as root"}]}`,
			wantCause: "refused to run as root",
			wantFix:   "unprivileged user",
		},
		{
			name:      "zero-tests-ran",
			jobJSON:   `{"job":"job_1","kind":"check","state":"done","outcome":"harness","reason":"testing: warning: no tests to run"}`,
			resJSON:   `{"outcome":"harness"}`,
			wantCause: "matched zero tests",
			wantFix:   "-build -check",
		},
		{
			name:      "loopback-services",
			jobJSON:   `{"job":"job_1","kind":"check","state":"done","outcome":"fails-without-faults","services":["n1"]}`,
			resJSON:   `{"outcome":"fails-without-faults","findings":[{"error":"dial tcp 127.0.0.1:7000: connect: connection refused"}]}`,
			wantCause: "network namespace",
			wantFix:   "{addr:<service>}",
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				w.Header().Set("Content-Type", "application/json")
				if strings.HasSuffix(r.URL.Path, "/result") {
					_, _ = w.Write([]byte(tc.resJSON))
					return
				}
				_, _ = w.Write([]byte(tc.jobJSON))
			}))
			defer srv.Close()
			client, err := api.NewClient(srv.URL, "acme", api.Token("t"), nil)
			if err != nil {
				t.Fatal(err)
			}
			var out bytes.Buffer
			if err := dstCmd(context.Background(), client, []string{"status", "job_1"}, &out); err != nil {
				t.Fatal(err)
			}
			s := out.String()
			if !strings.Contains(s, "Likely cause:") || !strings.Contains(s, tc.wantCause) || !strings.Contains(s, "Fix:") || !strings.Contains(s, tc.wantFix) {
				t.Fatalf("status output missing doctor hint:\n%s", s)
			}
		})
	}
}

func TestDstFindingEnhancements(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{
			"finding": "fnd_0123456789abcdef0123",
			"status": "open",
			"test": "TestRaft",
			"error": "raft/election_test.go:142: split brain detected",
			"minimal_schedule": "disk=none stx=1200000:800 | run P=raftd@1~44000:900",
			"explanation": {
				"failure": {"text": "failure (exit) at guest 45.003 s", "what": "split brain"}
			},
			"jobs": [{"job": "job_1", "how": "found", "outcome": "found"}]
		}`))
	}))
	defer srv.Close()
	client, err := api.NewClient(srv.URL, "acme", api.Token("t"), nil)
	if err != nil {
		t.Fatal(err)
	}
	var out bytes.Buffer
	if err := dstCmd(context.Background(), client, []string{"finding", "fnd_0123456789abcdef0123"}, &out); err != nil {
		t.Fatal(err)
	}
	s := out.String()
	for _, want := range []string{
		"Location: raft/election_test.go:142",
		"CPU steal for 800 µs at branch 1200000",
		"pause raftd@1 for 900 ms at 44000 ms",
		"Failure: failure (exit) at guest 45.003 s: split brain",
		"Next: fplus dst fixcheck fnd_0123456789abcdef0123 -build -proof",
	} {
		if !strings.Contains(s, want) {
			t.Errorf("finding output missing %q:\n%s", want, s)
		}
	}
}

func TestDstStatusDetailPrefixAndEmptyListsAndTokenCreate(t *testing.T) {
	var created int
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		switch r.Method + " " + r.URL.Path {
		case "GET /v1/dst/teams/acme/jobs/job_b":
			_, _ = w.Write([]byte(`{"job":"job_b","kind":"hunt","state":"waiting","tier":"batch","live":"waits for check"}`))
		case "GET /v1/dst/teams/acme/jobs":
			_, _ = w.Write([]byte(`{"jobs":[]}`))
		case "GET /v1/dst/teams/acme/findings":
			_, _ = w.Write([]byte(`{"findings":[]}`))
		case "POST /v1/dst/teams/acme/tokens":
			created++
			_, _ = w.Write([]byte(`{"token":"dstt_created","name":"ci","expires_at":"2027-01-01T00:00:00Z"}`))
		default:
			http.NotFound(w, r)
		}
	}))
	defer srv.Close()
	client, err := api.NewClient(srv.URL, "acme", api.Token("t"), nil)
	if err != nil {
		t.Fatal(err)
	}

	var out bytes.Buffer
	if err := dstCmd(context.Background(), client, []string{"status", "job_b"}, &out); err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(out.String(), "detail: waits for check") || strings.Contains(out.String(), "live:") {
		t.Fatalf("status should print detail:, not live:: %q", out.String())
	}

	out.Reset()
	if err := dstCmd(context.Background(), client, []string{"jobs"}, &out); err != nil || strings.TrimSpace(out.String()) != "No jobs yet." {
		t.Fatalf("empty jobs: err=%v out=%q", err, out.String())
	}
	out.Reset()
	if err := dstCmd(context.Background(), client, []string{"jobs", "-json"}, &out); err != nil || strings.TrimSpace(out.String()) != `{"jobs":[]}` {
		t.Fatalf("empty jobs -json: err=%v out=%q", err, out.String())
	}
	out.Reset()
	if err := dstCmd(context.Background(), client, []string{"findings"}, &out); err != nil || strings.TrimSpace(out.String()) != "No findings yet." {
		t.Fatalf("empty findings: err=%v out=%q", err, out.String())
	}

	out.Reset()
	if err := dstCmd(context.Background(), client, []string{"token", "create", "-name", "ci"}, &out); err != nil || created != 1 || !strings.HasPrefix(out.String(), "dstt_created\n") {
		t.Fatalf("token create: err=%v created=%d out=%q", err, created, out.String())
	}
	if err := dstCmd(context.Background(), client, []string{"token", "bogus"}, &out); err == nil || !strings.Contains(err.Error(), "fplus dst token [create]") || !strings.Contains(err.Error(), "-revoke NAME") {
		t.Fatalf("token bad arg should show full token usage: %v", err)
	}
}

func TestDstCIWorkflowOfflineWithTeamFlag(t *testing.T) {
	isolateNoConfig(t)
	dir := chdirTemp(t)
	if out, err := exec.Command("git", "-C", dir, "init", "-q", "-b", "trunk").CombinedOutput(); err != nil {
		t.Fatalf("git init: %v: %s", err, out)
	}
	var err error
	out := printed(t, func() {
		err = Run(context.Background(), []string{"dst", "ci-workflow", "-team", "acme", "-test", "TestA"})
	})
	if err != nil {
		t.Fatalf("offline ci-workflow -team failed: %v\n%s", err, out)
	}
	var wf map[string]any
	if err := yaml.Unmarshal([]byte(out), &wf); err != nil {
		t.Fatalf("invalid yaml: %v\n%s", err, out)
	}
	for _, want := range []string{
		`branches: ["trunk"]`,
		"workflow_dispatch:",
		`if [ -z "$EXFUN_DST_TOKEN" ]; then`,
		`EXFUN_TEAM: "acme"`,
		`TEST: "TestA"`,
	} {
		if !strings.Contains(out, want) {
			t.Errorf("ci-workflow missing %q:\n%s", want, out)
		}
	}
}

func TestImagePushNoCommitWarningSuppressedOnValidationFailure(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		t.Errorf("unexpected server call on invalid image: %s", r.URL.Path)
		w.WriteHeader(http.StatusInternalServerError)
	}))
	defer srv.Close()
	client, err := api.NewClient(srv.URL, "acme", api.Token("t"), nil)
	if err != nil {
		t.Fatal(err)
	}
	badTar := imageTar(t, "", true, map[string]int64{".fplus/environment/verify.sh": 0o755})
	var pushErr error
	stderr := captureStderr(t, func() {
		var out bytes.Buffer
		pushErr = dstCmd(context.Background(), client, []string{"image", "push", badTar}, &out)
	})
	if pushErr == nil || !strings.Contains(pushErr.Error(), "sets no WORKDIR") {
		t.Fatalf("expected WORKDIR error, got %v", pushErr)
	}
	if strings.Contains(stderr, "pushed without one") {
		t.Fatalf("should NOT warn 'pushed without one' when validation fails:\n%s", stderr)
	}
}
