package fplus

import (
	"bytes"
	"context"
	"flag"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"exfun.app/fplus/api"
)

// status JOB and status JOB -md of two done hunts, from result-v1 as the
// dst service answers it: one from production (nothing found, our defaults
// held), one built from docs/api.md's shapes (two findings, a violated SDK
// assertion, never-reached and never-true ones, lost records, the
// automatic triage). go test ./client -run DstProperties -update writes
// testdata/dst/*.golden afresh.
var update = flag.Bool("update", false, "write the golden files afresh")

func TestDstPropertiesGolden(t *testing.T) {
	dir := filepath.Join("testdata", "dst")
	file := func(name string) []byte {
		b, err := os.ReadFile(filepath.Join(dir, name))
		if err != nil {
			t.Fatal(err)
		}
		return b
	}
	jobs := map[string]string{"job_df189d70ec55f3daabaa": "nothing-found", "job_8a1f2c3d4e5f60718293": "found"}
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		path := strings.TrimPrefix(r.URL.Path, "/v1/dst/teams/acme/")
		w.Header().Set("Content-Type", "application/json")
		if f, ok := strings.CutPrefix(path, "findings/"); ok {
			_, _ = w.Write(file(f + ".json"))
			return
		}
		id, res := strings.CutSuffix(strings.TrimPrefix(path, "jobs/"), "/result")
		name, ok := jobs[id]
		if !ok {
			http.Error(w, `{"error":"not found"}`, http.StatusNotFound)
			return
		}
		if res {
			_, _ = w.Write(file(name + ".result.json"))
		} else {
			_, _ = w.Write(file(name + ".job.json"))
		}
	}))
	defer srv.Close()
	client, err := api.NewClient(srv.URL, "acme", api.Token("gho"), nil)
	if err != nil {
		t.Fatal(err)
	}
	for id, name := range jobs {
		for _, md := range []bool{false, true} {
			args, golden := []string{"status", id}, name+".status.golden"
			if md {
				args, golden = append(args, "-md"), name+".md.golden"
			}
			var out bytes.Buffer
			if err := dstCmd(context.Background(), client, args, &out); err != nil {
				t.Fatalf("%v: %v", args, err)
			}
			if *update {
				if err := os.WriteFile(filepath.Join(dir, golden), out.Bytes(), 0o644); err != nil {
					t.Fatal(err)
				}
				continue
			}
			if want := string(file(golden)); out.String() != want {
				t.Errorf("%v differs from %s:\n%s", args, golden, out.String())
			}
		}
	}
}

// The test-passes property's first failure is the run's failing assertion (its finding's error), not the log line
// the harness summary happened to quote.
func TestFirstFailureIsTheRunnersAssertion(t *testing.T) {
	r := map[string]any{"findings": []any{map[string]any{"error": "● P2P › keeps going :: expect(received).toBe(expected)"}}}
	p := map[string]any{"id": "cold.test_passes"}
	ff := map[string]any{"details": "rc=1 ran=1 failed=1 | FATAL p2p: peer gone"}
	if got := firstFailure(r, p, ff); !strings.Contains(got, "expect(received)") {
		t.Fatal(got)
	}
	if got := firstFailure(r, map[string]any{"id": "x"}, ff); !strings.Contains(got, "FATAL") {
		t.Fatal(got)
	}
}

func TestPropertiesExplainRunsAndSchedules(t *testing.T) {
	r := map[string]any{
		"exercised":  map[string]any{"schedules": 134.0},
		"properties": []any{map[string]any{"id": "p", "kind": "assertion", "status": "violation", "runs": 29.0, "runs_passed": 28.0, "runs_failed": 1.0, "first_failure": map[string]any{"details": "{}", "schedule": "run 4"}}},
		"findings":   []any{map[string]any{"seen": 10.0, "rate": map[string]any{"runs": 29.0, "failing_runs": 1.0}}},
	}
	var out bytes.Buffer
	propertiesOut(r, "job_296d5ce7", &out)
	for _, want := range []string{
		"Properties: 1 violated\n",
		"(counted over the 29 runs whose SDK records were read, of 134 schedules searched; the search itself saw 10 failing schedules: the finding's seen count)",
		"first failure: run 4",
	} {
		if !strings.Contains(out.String(), want) {
			t.Fatalf("missing %q:\n%s", want, out.String())
		}
	}
	var md bytes.Buffer
	triageMD(map[string]any{"job": "job_296d5ce7"}, r, nil, &md)
	if !strings.Contains(md.String(), "failed in 1 of 29 runs (of the runs whose SDK records were read; the search kept 10 failing schedules)") {
		t.Fatal(md.String())
	}
	if strings.Contains(strings.ToLower(md.String()), "antithesis") {
		t.Fatalf("triageMD must not include competitor ad footer:\n%s", md.String())
	}
}

func TestFindingTitleDropsTheBanner(t *testing.T) {
	for in, want := range map[string]string{
		"rc=# ran=# failed=# skipped=# | AssertionError [...]: Expected": "AssertionError [...]: Expected",
		"rc=# ran=# failed=# skipped=# |":                                "rc=# ran=# failed=# skipped=# |",
		"property:kv.lost_write":                                         "property:kv.lost_write",
	} {
		if got := findingTitle(in); got != want {
			t.Errorf("findingTitle(%q) = %q, want %q", in, got, want)
		}
	}
}

func TestJoinTestifyErrorAndStatusFirstFailure(t *testing.T) {
	logBlock := strings.Join([]string{
		"[   12.345 s] cold-test:     watch_test.go:88:",
		"[   12.345 s] cold-test:         \tError Trace:\t/src/watch_test.go:88",
		"[   12.345 s] cold-test:         \tError:      \tReceived unexpected error:",
		"[   12.345 s] cold-test:         \t            \twatch channel cannot send",
		"[   12.345 s] cold-test:         \tTest:       \tTestWatchChannel",
	}, "\n")

	for _, tc := range []struct {
		name, errStr, log, want string
	}{
		{
			name:   "inline received unexpected error",
			errStr: "Received unexpected error:\n\twatch channel cannot send",
			want:   "Received unexpected error: watch channel cannot send",
		},
		{
			name:   "inline bare Error label",
			errStr: "Error:\n    connection reset by peer",
			want:   "Error: connection reset by peer",
		},
		{
			name:   "inline Not equal two lines",
			errStr: "Not equal:\n    expected: 1\n    actual  : 2",
			want:   "Not equal: expected: 1, actual  : 2",
		},
		{
			name:   "from explanation log with location suffix",
			errStr: "Received unexpected error: (watch_test.go:88)",
			log:    logBlock,
			want:   "Received unexpected error: watch channel cannot send (watch_test.go:88)",
		},
		{
			name:   "from explanation log plain label",
			errStr: "Received unexpected error:",
			log:    logBlock,
			want:   "Received unexpected error: watch channel cannot send",
		},
		{
			name:   "unrelated error untouched",
			errStr: "panic: send on closed channel",
			log:    logBlock,
			want:   "panic: send on closed channel",
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			if got := joinTestifyError(tc.errStr, tc.log); got != tc.want {
				t.Errorf("got %q, want %q", got, tc.want)
			}
		})
	}

	// Verify status properties & triageMD display the joined error.
	r := map[string]any{
		"findings": []any{map[string]any{
			"signature":   "Received unexpected error:",
			"error":       "Received unexpected error:",
			"explanation": map[string]any{"log": logBlock},
		}},
	}
	p := map[string]any{"id": "cold.test_passes"}
	ff := map[string]any{"details": "rc=1"}
	if got := firstFailure(r, p, ff); got != "Received unexpected error: watch channel cannot send" {
		t.Fatalf("firstFailure = %q", got)
	}
	var md bytes.Buffer
	triageMD(map[string]any{"job": "job_1"}, r, nil, &md)
	if !strings.Contains(md.String(), "**Error:** Received unexpected error: watch channel cannot send") {
		t.Fatalf("triageMD missing joined error:\n%s", md.String())
	}
}
