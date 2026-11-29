package fplus

import (
	"bytes"
	"compress/gzip"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"
)

func outcomes(obs []testObs) map[string]string {
	m := map[string]string{}
	for _, o := range obs {
		m[o.Test] = o.Outcome + "|" + o.Error
	}
	return m
}

func TestParseNextestLog(t *testing.T) {
	log := "2026-11-20T10:00:00.1234567Z \x1b[32m        PASS\x1b[0m [   0.10s] mycrate::tests ok_test\n" +
		"2026-11-20T10:00:01.0000000Z    TRY 1 FAIL [   1.20s] mycrate::tests sync::can_restart\n" +
		"thread 'sync::can_restart' panicked at tests/sync.rs:150:13:\n" +
		"network advanced 4 epochs before without the new validator catching up\n" +
		"2026-11-20T10:00:03.0000000Z    TRY 2 PASS [   1.10s] mycrate::tests sync::can_restart\n" +
		"         FLAKY 2/3 [   1.10s] mycrate::tests sync::can_restart\n" +
		"        FAIL [   2.00s] mycrate::tests always_fails\n" +
		"assertion `left == right` failed\n" +
		"        FAIL [   2.00s] mycrate::tests always_fails\n"
	got := outcomes(parseTestOutput([]byte(log)))
	if got["mycrate::tests sync::can_restart"] != "flaky|network advanced 4 epochs before without the new validator catching up" {
		t.Fatalf("%q", got)
	}
	if got["mycrate::tests always_fails"] != "fail|assertion `left == right` failed" || got["mycrate::tests ok_test"] != "pass|" {
		t.Fatalf("%q", got)
	}
}

func TestParseGoLog(t *testing.T) {
	log := "=== RUN   TestRaft\n    raft_test.go:41: log line\n    raft_test.go:120: leader lost\n--- FAIL: TestRaft (0.40s)\n=== RUN   TestOK\n--- PASS: TestOK (0.01s)\n" +
		"FAIL\texample.com/raft\t1.2s\n" +
		"=== RUN   TestRaft\n--- PASS: TestRaft (0.30s)\n" +
		"=== RUN   TestSub\n=== RUN   TestSub/case1\n    sub_test.go:9: boom\n    --- FAIL: TestSub/case1 (0.00s)\n--- FAIL: TestSub (0.00s)\nFAIL\texample.com/sub\t0.1s\n"
	got := outcomes(parseTestOutput([]byte(log)))
	if got["example.com/raft TestRaft"] != "flaky|raft_test.go:120: leader lost" {
		t.Fatalf("%q", got)
	}
	if got["example.com/sub TestSub"] != "fail|sub_test.go:9: boom" {
		t.Fatalf("%q", got)
	}
}

func TestParseGotestsumSummary(t *testing.T) {
	log := "=== FAIL: pkg/watch TestV3WatchCurrent (3.10s)\n    watch_test.go:77: expected 1 events, got 0\n=== FAIL: pkg/watch TestV3WatchCurrent (re-run 1) (0.2s)\nDONE 10 tests\n"
	got := outcomes(parseTestOutput([]byte(log)))
	if got["pkg/watch TestV3WatchCurrent"] != "fail|watch_test.go:77: expected 1 events, got 0" {
		t.Fatalf("%q", got)
	}
}

func TestParseJestLog(t *testing.T) {
	log := " FAIL  src/beat.test.ts\n  ● Beat › stops a connect that is backing off\n\n    expect(received).toBe(expected)\n\n    RETRY 1\n Tests: 1 failed\n PASS  src/ok.test.ts\n"
	got := outcomes(parseTestOutput([]byte(log)))
	if got["src/beat.test.ts Beat › stops a connect that is backing off"] != "fail|expect(received).toBe(expected)" {
		t.Fatalf("%q", got)
	}
}

func TestParseJUnit(t *testing.T) {
	nextest := `<testsuites><testsuite name="mycrate"><testcase classname="mycrate::tests" name="sync::can_restart"><flakyFailure message="panicked">thread 'x' panicked at a.rs:1:1:
boom</flakyFailure></testcase><testcase classname="org.apache.ratis.LeaderTest" name="tracksLeader"><failure message="expected 3 but was 2"/></testcase><testcase classname="x" name="y"><skipped/></testcase></testsuite></testsuites>`
	obs := parseTestOutput([]byte(nextest))
	got := outcomes(obs)
	if got["mycrate::tests sync::can_restart"] != "flaky|boom" || got["org.apache.ratis.LeaderTest tracksLeader"] != "fail|expected 3 but was 2" {
		t.Fatalf("%q", got)
	}
	if _, ok := got["x y"]; ok {
		t.Fatal("a skipped test is no outcome")
	}
}

func TestParseGoJSONAndJestJSON(t *testing.T) {
	gj := `{"Action":"run","Package":"p","Test":"TestA"}
{"Action":"output","Package":"p","Test":"TestA","Output":"    a_test.go:5: flaked\n"}
{"Action":"fail","Package":"p","Test":"TestA"}
{"Action":"run","Package":"p","Test":"TestA"}
{"Action":"pass","Package":"p","Test":"TestA"}`
	if got := outcomes(parseTestOutput([]byte(gj))); got["p TestA"] != "flaky|a_test.go:5: flaked" {
		t.Fatalf("%q", got)
	}
	jj, _ := json.Marshal(map[string]any{"testResults": []any{map[string]any{"name": "/r/src/a.test.js", "assertionResults": []any{
		map[string]any{"status": "passed", "fullName": "A retried", "invocations": 2.0, "retryReasons": []any{"TimeoutError: waited 5000ms"}},
		map[string]any{"status": "failed", "fullName": "A broke", "failureMessages": []any{"Error: nope"}},
	}}}})
	got := outcomes(parseTestOutput(jj))
	if got["a.test.js A retried"] != "flaky|TimeoutError: waited 5000ms" || got["a.test.js A broke"] != "fail|Error: nope" {
		t.Fatalf("%q", got)
	}
}

func TestCorrelateAndReport(t *testing.T) {
	f := testObs{Test: "p TestRaft", Outcome: "fail", Error: "raft_test.go:120: leader lost", Fmt: "go-log", Tries: 1}
	jobs := []ciJob{
		{Key: "1/test", Commit: "c1", Conclusion: "failure", URL: "u1", Created: "2026-11-01T00:00:00Z", Obs: []testObs{f}},
		{Key: "1/test", Commit: "c1", Conclusion: "success", URL: "u2", Created: "2026-11-01T01:00:00Z", Attempt: 2},
		{Key: "1/test", Commit: "c2", Conclusion: "failure", URL: "u3", Created: "2026-11-03T00:00:00Z", Obs: []testObs{{Test: "p TestOther", Outcome: "fail", Error: "x", Fmt: "go-log"}}},
		{Key: "1/test", Commit: "c3", Conclusion: "failure", URL: "u4", Created: "2026-11-04T00:00:00Z", Obs: []testObs{{Test: "p TestOther", Outcome: "fail", Error: "x", Fmt: "go-log"}}},
	}
	recs := correlate(jobs, 2)
	kinds := map[string]string{}
	for _, r := range recs {
		kinds[r.Test] += r.Kind + ","
	}
	if kinds["p TestRaft"] != "rerun-passed," || kinds["p TestOther"] != "suspect,suspect," {
		t.Fatalf("%v", kinds)
	}
	if recs[0].PassedURL != "u2" || recs[0].Runner != "gotest" || recs[0].ErrorRegex != `raft_test\.go:\d+: leader lost` {
		t.Fatalf("%+v", recs[0])
	}
	rows := rollup(recs)
	if rows[0].Test != "p TestRaft" || !rows[0].Flaked || rows[1].Flaked {
		t.Fatalf("%+v", rows)
	}
	out := formatFlaky(rows, 4, 4, 30)
	for _, want := range []string{"1 flaky test(s) in 4 runs (4 jobs) over 30 days", "1. TestRaft  (flaked 1 time(s) on 1 commit(s), 2026-11-01 to 2026-11-01)", "package p", "CI: raft_test.go:#: leader lost", "suspect: failed on 2 commits", "fplus dst hunt IMAGE TEST"} {
		if !strings.Contains(out, want) {
			t.Fatalf("missing %q in:\n%s", want, out)
		}
	}
	if !strings.HasPrefix(formatFlaky(nil, 7, 20, 30), "No proved flaky tests in 7 runs (20 jobs) over 30 days") {
		t.Fatal(formatFlaky(nil, 7, 20, 30))
	}
	if got, _ := huntTest(flakyTest{Test: "org.apache.ratis.LeaderTest tracksLeader", Runner: "junit"}); got != "org.apache.ratis.LeaderTest#tracksLeader" {
		t.Fatal(got)
	}
	if got, note := huntTest(flakyTest{Test: "mycrate::tests sync::can_restart", Runner: "nextest"}); got != "sync::can_restart" || note != "test binary mycrate::tests" {
		t.Fatal(got, note)
	}
}

// A scan directory as ghscan writes it: runs, jobs and what each log read
// showed, read back into jobs.
func TestLoadScan(t *testing.T) {
	dir := t.TempDir()
	_ = os.MkdirAll(filepath.Join(dir, "obs"), 0o755)
	_ = os.WriteFile(filepath.Join(dir, "runs.jsonl"), []byte(`{"id":1,"head_branch":"main","head_sha":"c1","created_at":"2026-11-20T00:00:00Z","event":"push","workflow_id":9}
{"id":2,"head_branch":"main","head_sha":"c0","created_at":"2020-01-01T00:00:00Z","event":"push","workflow_id":9}
`), 0o644)
	_ = os.WriteFile(filepath.Join(dir, "jobs.jsonl"), []byte(`{"run":1,"job":11,"attempt":1,"name":"test","conclusion":"failure","html_url":"u11","log":true}
{"run":1,"job":12,"attempt":2,"name":"test","conclusion":"success","html_url":"u12","log":false}
{"run":2,"job":21,"attempt":1,"name":"test","conclusion":"failure","html_url":"u21","log":false}
`), 0o644)
	var gz bytes.Buffer
	z := gzip.NewWriter(&gz)
	_, _ = z.Write([]byte("=== RUN   TestRaft\n    raft_test.go:120: leader lost\n--- FAIL: TestRaft (0.40s)\nFAIL\texample.com/raft\t1.2s\n"))
	_ = z.Close()
	if err := writeObs(filepath.Join(dir, "obs", "11.json"), failedObs(gz.Bytes())); err != nil {
		t.Fatal(err)
	}
	jobs, runs, err := loadScan(dir, "2026-11-01", os.ReadFile)
	if err != nil || runs != 1 || len(jobs) != 2 {
		t.Fatalf("%v %d %+v", err, runs, jobs)
	}
	recs := correlate(jobs, 2)
	if len(recs) != 1 || recs[0].Kind != "rerun-passed" || recs[0].Test != "example.com/raft TestRaft" || recs[0].Job != "9/test" {
		t.Fatalf("%+v", recs)
	}
}

// The scan cache removes whole repositories' scans: those not scanned
// within the age, then the least recently scanned past the cap, never the
// one just scanned.
func TestPruneScanCache(t *testing.T) {
	root := t.TempDir()
	now := time.Now()
	mk := func(repo string, size int, ago time.Duration) string {
		d := filepath.Join(root, repo)
		_ = os.MkdirAll(filepath.Join(d, "obs"), 0o755)
		_ = os.WriteFile(filepath.Join(d, "obs", "1.json"), make([]byte, size), 0o644)
		_ = os.Chtimes(d, now.Add(-ago), now.Add(-ago))
		return d
	}
	stale := mk("a/stale", 10, 40*24*time.Hour)
	old := mk("a/old", 600, 2*time.Hour)
	recent := mk("b/recent", 300, time.Hour)
	keep := mk("b/keep", 500, 3*time.Hour)
	left, err := pruneScanCache(root, keep, 1000, 30*24*time.Hour, now)
	if err != nil || left != 800 {
		t.Fatal(left, err)
	}
	for d, want := range map[string]bool{stale: false, old: false, recent: true, keep: true} {
		if _, err := os.Stat(d); (err == nil) != want {
			t.Fatal(d, want)
		}
	}
}

// One error line that is no test's own failing many tests at once (prometheus's React tests on a lone console.error)
// is one suite-level failure, ranked below the real test flakes, not six "top flakes".
func TestSharedNonTestErrorIsOneSuiteLevelFailure(t *testing.T) {
	var jobs []ciJob
	var noise []testObs
	for i := range 6 {
		noise = append(noise, testObs{Test: fmt.Sprintf("web/ui Component%d renders", i), Outcome: "fail", Error: "console.error", Fmt: "jest-json", Tries: 1})
	}
	real := testObs{Test: "p TestRaft", Outcome: "fail", Error: "raft_test.go:120: leader lost", Fmt: "go-log", Tries: 1}
	jobs = append(jobs,
		ciJob{Key: "1/ui", Commit: "c1", Conclusion: "failure", URL: "u1", Created: "2026-11-01T00:00:00Z", Obs: noise},
		ciJob{Key: "1/ui", Commit: "c1", Conclusion: "success", URL: "u2", Created: "2026-11-01T01:00:00Z", Attempt: 2},
		ciJob{Key: "1/ui", Commit: "c2", Conclusion: "failure", URL: "u3", Created: "2026-11-02T00:00:00Z", Obs: noise},
		ciJob{Key: "1/ui", Commit: "c2", Conclusion: "success", URL: "u4", Created: "2026-11-02T01:00:00Z", Attempt: 2},
		ciJob{Key: "2/go", Commit: "c1", Conclusion: "failure", URL: "u5", Created: "2026-11-01T00:00:00Z", Obs: []testObs{real}},
		ciJob{Key: "2/go", Commit: "c1", Conclusion: "success", URL: "u6", Created: "2026-11-01T01:00:00Z", Attempt: 2},
	)
	rows := rollup(correlate(jobs, 2))
	if len(rows) != 2 || rows[0].Test != "p TestRaft" || rows[0].Suite || !rows[1].Suite || rows[1].Tests != 6 || rows[1].Commits != 2 {
		t.Fatalf("%+v", rows)
	}
	out := formatFlaky(rows, 3, 6, 14)
	for _, want := range []string{"1 flaky test(s) in 3 runs", "1 suite-level failure(s)", "1. TestRaft", "2. suite-level failure: one error line in 6 tests", "CI: console.error", "and 1 more"} {
		if !strings.Contains(out, want) {
			t.Fatalf("missing %q in:\n%s", want, out)
		}
	}
	// Fewer tests than suiteMinTests sharing a line stay each its own row.
	few := rollup(correlate(jobs[:2], 2))
	if len(few) != 1 || !few[0].Suite {
		t.Fatalf("6 tests fold: %+v", few)
	}
	jobs[0].Obs = noise[:4]
	if four := rollup(correlate(jobs[:2], 2)); len(four) != 4 || four[0].Suite {
		t.Fatalf("4 tests stay their own: %+v", four)
	}
}

// A test whose only CI line is console output (console.error, jest's "Console" block) is listed as console noise,
// ranked below real test flakes and the suite-level failures, and not counted as a flaky test.
func TestConsoleOnlyTestIsConsoleNoise(t *testing.T) {
	noise := testObs{Test: "src/pages/graph/HistorgramHelpers.test.tsx Console", Outcome: "fail", Error: "console.error", Fmt: "jest-json", Tries: 1}
	warn := testObs{Test: "web/ui Legend renders", Outcome: "fail", Error: "console.warn: deprecated prop", Fmt: "jest-json", Tries: 1}
	real := testObs{Test: "p TestRaft", Outcome: "fail", Error: "raft_test.go:120: leader lost", Fmt: "go-log", Tries: 1}
	jobs := []ciJob{
		{Key: "1/ui", Commit: "c1", Conclusion: "failure", URL: "u1", Created: "2026-11-01T00:00:00Z", Obs: []testObs{noise, warn}},
		{Key: "1/ui", Commit: "c1", Conclusion: "success", URL: "u2", Created: "2026-11-01T01:00:00Z", Attempt: 2},
		{Key: "2/go", Commit: "c1", Conclusion: "failure", URL: "u3", Created: "2026-11-01T00:00:00Z", Obs: []testObs{real}},
		{Key: "2/go", Commit: "c1", Conclusion: "success", URL: "u4", Created: "2026-11-01T01:00:00Z", Attempt: 2},
	}
	rows := rollup(correlate(jobs, 2))
	if len(rows) != 3 || rows[0].Test != "p TestRaft" || rows[0].Noise || !rows[1].Noise || !rows[2].Noise {
		t.Fatalf("%+v", rows)
	}
	out := formatFlaky(rows, 2, 4, 14)
	for _, want := range []string{"1 flaky test(s) in 2 runs", "2 test(s) whose only CI line is console output", "1. TestRaft", "console noise: only console output in CI"} {
		if !strings.Contains(out, want) {
			t.Fatalf("missing %q in:\n%s", want, out)
		}
	}
}

// Two scans of one repository at once write the same job's observations: each through its own temp file, so neither
// fails its rename and the file ends whole.
func TestWriteObsConcurrent(t *testing.T) {
	path := filepath.Join(t.TempDir(), "11.json")
	var wg sync.WaitGroup
	errs := make(chan error, 16)
	for range 16 {
		wg.Add(1)
		go func() {
			defer wg.Done()
			errs <- writeObs(path, []testObs{{}})
		}()
	}
	wg.Wait()
	close(errs)
	for err := range errs {
		if err != nil {
			t.Fatal(err)
		}
	}
	if left, _ := filepath.Glob(path + ".*.tmp"); len(left) != 0 {
		t.Fatalf("temp files left: %v", left)
	}
}
