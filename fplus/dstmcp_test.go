package fplus

import (
	"archive/tar"
	"bytes"
	"compress/gzip"
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"unicode/utf8"

	"exfun.app/fplus/api"
)

func makeMCPTarGz(t *testing.T, files map[string]string) []byte {
	t.Helper()
	var buf bytes.Buffer
	gw := gzip.NewWriter(&buf)
	tw := tar.NewWriter(gw)
	for name, body := range files {
		hdr := &tar.Header{
			Name:     name,
			Mode:     0o644,
			Size:     int64(len(body)),
			Typeflag: tar.TypeReg,
		}
		if err := tw.WriteHeader(hdr); err != nil {
			t.Fatal(err)
		}
		if _, err := tw.Write([]byte(body)); err != nil {
			t.Fatal(err)
		}
	}
	if err := tw.Close(); err != nil {
		t.Fatal(err)
	}
	if err := gw.Close(); err != nil {
		t.Fatal(err)
	}
	return buf.Bytes()
}

type mcpRPCResponse struct {
	JSONRPC string          `json:"jsonrpc"`
	ID      json.RawMessage `json:"id"`
	Result  json.RawMessage `json:"result"`
	Error   *struct {
		Code    int    `json:"code"`
		Message string `json:"message"`
	} `json:"error"`
}

func decodeToolText(t *testing.T, resp mcpRPCResponse) (map[string]any, bool) {
	t.Helper()
	var res struct {
		Content []struct {
			Type string `json:"type"`
			Text string `json:"text"`
		} `json:"content"`
		IsError bool `json:"isError"`
	}
	if err := json.Unmarshal(resp.Result, &res); err != nil {
		t.Fatalf("unmarshal tool result: %v (%s)", err, resp.Result)
	}
	if len(res.Content) != 1 || res.Content[0].Type != "text" {
		t.Fatalf("unexpected content: %+v", res.Content)
	}
	if res.IsError {
		return map[string]any{"error": res.Content[0].Text}, true
	}
	var payload map[string]any
	if err := json.Unmarshal([]byte(res.Content[0].Text), &payload); err != nil {
		t.Fatalf("unmarshal tool payload: %v (%s)", err, res.Content[0].Text)
	}
	return payload, false
}

func TestDstMCPProtocolAndAllTools(t *testing.T) {
	var postedJobs []map[string]any
	var postedReport map[string]any
	var gotWait string

	logLines := make([]string, 200)
	for i := range logLines {
		logLines[i] = fmt.Sprintf("line-%03d", i+1)
	}
	logsTarGz := makeMCPTarGz(t, map[string]string{
		"job-1/console.log": strings.Join(logLines, "\n") + "\n",
	})

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.Method + " " + r.URL.Path {
		case "POST /v1/dst/teams/acme/jobs":
			var body map[string]any
			if err := json.NewDecoder(r.Body).Decode(&body); err != nil {
				t.Errorf("decode POST /jobs: %v", err)
			}
			postedJobs = append(postedJobs, body)
			kind, _ := body["kind"].(string)
			_ = json.NewEncoder(w).Encode(map[string]any{
				"job":   "job_" + kind,
				"kind":  kind,
				"state": "waiting",
			})
		case "GET /v1/dst/teams/acme/jobs/job_wait":
			gotWait = r.URL.Query().Get("wait")
			_ = json.NewEncoder(w).Encode(map[string]any{
				"job":   "job_wait",
				"kind":  "hunt",
				"state": "running",
			})
		case "GET /v1/dst/teams/acme/jobs/job_bad":
			_ = json.NewEncoder(w).Encode(map[string]any{
				"job":     "job_bad",
				"kind":    "check",
				"state":   "done",
				"outcome": "fails-without-faults",
			})
		case "GET /v1/dst/teams/acme/jobs/job_bad/result":
			_ = json.NewEncoder(w).Encode(map[string]any{
				"outcome": "fails-without-faults",
				"findings": []map[string]any{
					{"error": "dial tcp: lookup proxy.golang.org: no such host"},
				},
			})
		case "GET /v1/dst/teams/acme/findings/fnd_1":
			_ = json.NewEncoder(w).Encode(map[string]any{
				"finding":          "fnd_1",
				"status":           "open",
				"test":             "TestRace",
				"error":            "store/kv.go:42: assertion failed",
				"minimal_schedule": "stx=1200000:800 | run P=workload/raft@3~100:250",
				"explanation": map[string]any{
					"faults": []map[string]any{
						{"token": "stx=1200000:800", "text": "CPU steal of 0.8 ms at branch 1200000"},
						{"token": "disk=none", "text": "none"},
					},
				},
			})
		case "POST /v1/dst/teams/acme/findings/fnd_1/report":
			_ = json.NewDecoder(r.Body).Decode(&postedReport)
			_ = json.NewEncoder(w).Encode(map[string]any{
				"report": "rep_1",
				"url":    "https://exfun.app/r/rep_1",
			})
		case "GET /v1/dst/teams/acme/jobs/job_logs/logs":
			w.Header().Set("Content-Type", "application/gzip")
			_, _ = w.Write(logsTarGz)
		case "GET /v1/dst/teams/acme/credits":
			_ = json.NewEncoder(w).Encode(map[string]any{
				"balance_usd":   25.5,
				"available_usd": 20.0,
			})
		case "GET /v1/dst/teams/acme/caps":
			_ = json.NewEncoder(w).Encode(map[string]any{
				"daily_usd": 50.0,
				"job_usd":   10.0,
			})
		default:
			http.NotFound(w, r)
		}
	}))
	defer srv.Close()

	client, err := api.NewClient(srv.URL, "acme", api.Token("dstt_test"), nil)
	if err != nil {
		t.Fatal(err)
	}

	// Create a temp Go repo for dst_init.
	repoDir := t.TempDir()
	if err := os.WriteFile(filepath.Join(repoDir, "go.mod"), []byte("module example.com/demo\n\ngo 1.24\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	initArgs, _ := json.Marshal(map[string]any{"dir": repoDir})
	t.Chdir(repoDir) // (fplus mcp runs in the repository it scaffolds)

	reqs := []string{
		`{"jsonrpc":"2.0","id":1,"method":"initialize","params":{"protocolVersion":"2025-06-18"}}`,
		`{"jsonrpc":"2.0","method":"notifications/initialized"}`,
		`{"jsonrpc":"2.0","id":2,"method":"ping"}`,
		`{"jsonrpc":"2.0","id":3,"method":"tools/list"}`,
		`{"jsonrpc":"2.0","id":4,"method":"tools/call","params":{"name":"dst_check","arguments":{"image":"img_1","test":"TestA","memory_mib":4096,"vcpus":2,"group":true,"tier":"live","command":{"argv":["go","test"]}}}}`,
		`{"jsonrpc":"2.0","id":5,"method":"tools/call","params":{"name":"dst_hunt","arguments":{"image":"img_1","test":"TestA","budget_min":30,"faults":["disk","network"],"stop_at_first":true,"tier":"batch","group":true,"fault_plan":{"window":{"from_ms":1000,"to_ms":5000}}}}}`,
		`{"jsonrpc":"2.0","id":6,"method":"tools/call","params":{"name":"dst_status","arguments":{"job":"job_wait","wait_sec":99}}}`,
		`{"jsonrpc":"2.0","id":7,"method":"tools/call","params":{"name":"dst_status","arguments":{"job":"job_bad"}}}`,
		`{"jsonrpc":"2.0","id":8,"method":"tools/call","params":{"name":"dst_finding","arguments":{"finding":"fnd_1"}}}`,
		`{"jsonrpc":"2.0","id":9,"method":"tools/call","params":{"name":"dst_fixcheck","arguments":{"finding":"fnd_1","image":"img_fix","patch":"diff --git a/x b/x\n","budget_min":15,"proof":true,"cause":"missing lock"}}}`,
		`{"jsonrpc":"2.0","id":10,"method":"tools/call","params":{"name":"dst_logs","arguments":{"job":"job_logs","tail_lines":5}}}`,
		`{"jsonrpc":"2.0","id":11,"method":"tools/call","params":{"name":"dst_credits","arguments":{}}}`,
		fmt.Sprintf(`{"jsonrpc":"2.0","id":12,"method":"tools/call","params":{"name":"dst_init","arguments":%s}}`, initArgs),
		`{"jsonrpc":"2.0","id":13,"method":"tools/call","params":{"name":"no_such_tool","arguments":{}}}`,
		`{"jsonrpc":"2.0","id":14,"method":"no_such_method"}`,
	}

	var out bytes.Buffer
	if err := dstMCPServe(t.Context(), client, strings.NewReader(strings.Join(reqs, "\n")+"\n"), &out); err != nil {
		t.Fatal(err)
	}

	lines := strings.Split(strings.TrimSpace(out.String()), "\n")
	if len(lines) != 14 {
		t.Fatalf("got %d replies, want 14 (notification skipped):\n%s", len(lines), out.String())
	}
	resps := make([]mcpRPCResponse, len(lines))
	for i, l := range lines {
		if err := json.Unmarshal([]byte(l), &resps[i]); err != nil {
			t.Fatalf("reply %d invalid JSON: %v (%s)", i+1, err, l)
		}
	}

	// 1. initialize
	if !strings.Contains(string(resps[0].Result), `"protocolVersion":"2025-06-18"`) {
		t.Errorf("initialize result: %s", resps[0].Result)
	}
	// 2. ping
	if string(resps[1].Result) != `{}` {
		t.Errorf("ping result: %s", resps[1].Result)
	}
	// 3. tools/list: all 8 tools + inputSchema
	var listed struct {
		Tools []struct {
			Name        string         `json:"name"`
			Description string         `json:"description"`
			InputSchema map[string]any `json:"inputSchema"`
		} `json:"tools"`
	}
	if err := json.Unmarshal(resps[2].Result, &listed); err != nil {
		t.Fatal(err)
	}
	wantTools := []string{"dst_init", "dst_check", "dst_hunt", "dst_status", "dst_finding", "dst_brief", "dst_fixcheck", "dst_logs", "dst_credits"}
	if len(listed.Tools) != len(wantTools) {
		t.Fatalf("tools/list returned %d tools, want %d", len(listed.Tools), len(wantTools))
	}
	for i, want := range wantTools {
		got := listed.Tools[i]
		if got.Name != want {
			t.Errorf("tool[%d] = %q, want %q", i, got.Name, want)
		}
		if got.Description == "" || got.InputSchema["type"] != "object" {
			t.Errorf("tool %q missing description or object schema: %+v", got.Name, got)
		}
	}

	// 4. dst_check
	if payload, isErr := decodeToolText(t, resps[3]); isErr || payload["job"] != "job_check" {
		t.Errorf("dst_check: isErr=%v payload=%v", isErr, payload)
	}
	// 5. dst_hunt
	if payload, isErr := decodeToolText(t, resps[4]); isErr || payload["job"] != "job_hunt" {
		t.Errorf("dst_hunt: isErr=%v payload=%v", isErr, payload)
	}
	if len(postedJobs) < 2 || postedJobs[0]["kind"] != "check" || postedJobs[0]["memory_mib"] != float64(4096) || postedJobs[1]["kind"] != "hunt" || postedJobs[1]["stop_at_first"] != true {
		t.Errorf("unexpected posted check/hunt jobs: %+v", postedJobs)
	}

	// 6. dst_status with wait_sec=99 clamped to 25
	if payload, isErr := decodeToolText(t, resps[5]); isErr || payload["state"] != "running" {
		t.Errorf("dst_status wait: isErr=%v payload=%v", isErr, payload)
	}
	if gotWait != "25" {
		t.Errorf("wait query param = %q, want 25 (clamped)", gotWait)
	}

	// 7. dst_status done with merged result + doctor_hints
	statusDone, isErr := decodeToolText(t, resps[6])
	if isErr {
		t.Fatalf("dst_status done error: %v", statusDone)
	}
	if statusDone["result"] == nil {
		t.Errorf("dst_status done missing merged result: %v", statusDone)
	}
	hints := asList(statusDone["doctor_hints"])
	if len(hints) == 0 || !strings.Contains(fmt.Sprint(hints[0]["cause"]), "offline") {
		t.Errorf("dst_status done missing offline doctor_hints: %v", statusDone["doctor_hints"])
	}

	// 8. dst_finding with computed location, faults_in_words, fixcheck_cmd
	fnd, isErr := decodeToolText(t, resps[7])
	if isErr {
		t.Fatalf("dst_finding error: %v", fnd)
	}
	if fnd["location"] != "store/kv.go:42" {
		t.Errorf("finding location = %v, want store/kv.go:42", fnd["location"])
	}
	if fnd["fixcheck_cmd"] != "fplus dst fixcheck fnd_1 -build -proof" {
		t.Errorf("fixcheck_cmd = %v", fnd["fixcheck_cmd"])
	}
	fiw, _ := fnd["faults_in_words"].([]any)
	if len(fiw) != 1 || !strings.Contains(fmt.Sprint(fiw[0]), "CPU steal") {
		t.Errorf("faults_in_words = %v", fnd["faults_in_words"])
	}

	// 9. dst_fixcheck with proof
	fc, isErr := decodeToolText(t, resps[8])
	if isErr || fc["job"] != "job_fixcheck" {
		t.Errorf("dst_fixcheck: isErr=%v payload=%v", isErr, fc)
	}
	proof, _ := fc["proof"].(map[string]any)
	if proof["url"] != "https://exfun.app/r/rep_1" || postedReport["cause"] != "missing lock" {
		t.Errorf("dst_fixcheck proof=%v postedReport=%v", proof, postedReport)
	}

	// 10. dst_logs in-memory tar.gz extraction
	logsPayload, isErr := decodeToolText(t, resps[9])
	if isErr {
		t.Fatalf("dst_logs error: %v", logsPayload)
	}
	logFiles := asList(logsPayload["files"])
	if len(logFiles) != 1 || logFiles[0]["name"] != "job-1/console.log" {
		t.Fatalf("dst_logs files = %v", logFiles)
	}
	tailText, _ := logFiles[0]["tail"].(string)
	if want := "line-196\nline-197\nline-198\nline-199\nline-200\n"; tailText != want {
		t.Errorf("dst_logs tail = %q, want %q", tailText, want)
	}

	// 11. dst_credits merged with caps
	cred, isErr := decodeToolText(t, resps[10])
	if isErr {
		t.Fatalf("dst_credits error: %v", cred)
	}
	caps, _ := cred["caps"].(map[string]any)
	if cred["balance_usd"] != float64(25.5) || caps["daily_usd"] != float64(50) {
		t.Errorf("dst_credits merged = %v", cred)
	}

	// 12. dst_init created files in repoDir
	initPayload, isErr := decodeToolText(t, resps[11])
	if isErr {
		t.Fatalf("dst_init error: %v", initPayload)
	}
	for _, rel := range []string{"Dockerfile", "verify.sh"} {
		if _, err := os.Stat(filepath.Join(repoDir, ".fplus", "environment", rel)); err != nil {
			t.Errorf("dst_init did not create %s: %v", rel, err)
		}
	}
	if _, ok := initPayload["next_steps"].([]any); !ok {
		t.Errorf("dst_init missing next_steps: %v", initPayload)
	}

	// 13. unknown tool -> isError true
	if _, isErr := decodeToolText(t, resps[12]); !isErr {
		t.Errorf("unknown tool expected isError=true")
	}

	// 14. unknown JSON-RPC method -> -32601
	if resps[13].Error == nil || resps[13].Error.Code != -32601 {
		t.Errorf("unknown method error = %+v, want -32601", resps[13].Error)
	}
}

func TestDstMCPLogsCappedAt64KB(t *testing.T) {
	big := strings.Repeat("abcdefghij0123456789\n", 5000) // ~105 KB
	logsTarGz := makeMCPTarGz(t, map[string]string{"huge.log": big})
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/v1/dst/teams/acme/jobs/job_big/logs" {
			_, _ = w.Write(logsTarGz)
			return
		}
		http.NotFound(w, r)
	}))
	defer srv.Close()

	client, err := api.NewClient(srv.URL, "acme", api.Token("dstt_test"), nil)
	if err != nil {
		t.Fatal(err)
	}
	res, err := dstMCPLogs(t.Context(), client, "job_big", 5000)
	if err != nil {
		t.Fatal(err)
	}
	if res["truncated"] != true {
		t.Errorf("expected truncated=true, got %v", res["truncated"])
	}
	files := res["files"].([]mcpLogFile)
	if len(files) != 1 {
		t.Fatalf("expected 1 file, got %d", len(files))
	}
	if len(files[0].Tail) > dstMCPMaxLogsBytes {
		t.Errorf("tail length %d exceeds 64 KB cap %d", len(files[0].Tail), dstMCPMaxLogsBytes)
	}
	if !utf8.ValidString(files[0].Tail) {
		t.Error("tail is not valid UTF-8")
	}
}

func TestDstMCPLogsLargeEntryReturnsEOFTail(t *testing.T) {
	// Entry larger than dstMCPMaxEntryRead (4 MiB): must return actual EOF tail, not bytes 0..4 MiB.
	var sb strings.Builder
	chunk := strings.Repeat("early-noise-line-0123456789abcdef\n", 1024) // ~34 KB
	for sb.Len() < dstMCPMaxEntryRead+512<<10 {
		sb.WriteString(chunk)
	}
	sb.WriteString("final-eof-line-1\nfinal-eof-line-2\nfinal-eof-line-3\n")
	logsTarGz := makeMCPTarGz(t, map[string]string{"huge.log": sb.String()})
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/v1/dst/teams/acme/jobs/job_huge/logs" {
			_, _ = w.Write(logsTarGz)
			return
		}
		http.NotFound(w, r)
	}))
	defer srv.Close()

	client, err := api.NewClient(srv.URL, "acme", api.Token("dstt_test"), nil)
	if err != nil {
		t.Fatal(err)
	}
	res, err := dstMCPLogs(t.Context(), client, "job_huge", 3)
	if err != nil {
		t.Fatal(err)
	}
	files := res["files"].([]mcpLogFile)
	if len(files) != 1 {
		t.Fatalf("expected 1 file, got %d", len(files))
	}
	want := "final-eof-line-1\nfinal-eof-line-2\nfinal-eof-line-3\n"
	if files[0].Tail != want {
		t.Fatalf("tail = %q, want %q", files[0].Tail, want)
	}
	// Direct ring-buffer edge cases: exact cap, wrap-around, single chunk larger than cap.
	for _, tc := range []struct {
		in  string
		cap int
	}{
		{"abcdef", 10},
		{"abcdefghij", 10},
		{"abcdefghijklmnopqrstuvwxyz", 10},
		{strings.Repeat("x", 100) + "TAIL123456", 10},
	} {
		got, err := readTailBytes(strings.NewReader(tc.in), tc.cap)
		if err != nil {
			t.Fatal(err)
		}
		wantBytes := tc.in
		if len(wantBytes) > tc.cap {
			wantBytes = wantBytes[len(wantBytes)-tc.cap:]
		}
		if string(got) != wantBytes {
			t.Errorf("readTailBytes(%d bytes, cap %d) = %q, want %q", len(tc.in), tc.cap, got, wantBytes)
		}
	}
}

func TestDstMCPHelpExitsZero(t *testing.T) {
	home := t.TempDir()
	t.Setenv("HOME", home)
	t.Setenv("XDG_CONFIG_HOME", filepath.Join(home, ".config"))
	t.Setenv("EXFUN_DST_TOKEN", "")
	t.Setenv("FPLUS_SESSION_TOKEN", "")

	for _, args := range [][]string{
		{"mcp", "--help"},
		{"mcp", "-h"},
		{"mcp", "help"},
		{"-team", "acme", "mcp", "--help"},
		{"mcp", "-team", "acme", "--help"},
	} {
		var runErr error
		out := printed(t, func() {
			runErr = Run(context.Background(), args)
		})
		if runErr != nil {
			t.Errorf("fplus %s returned error: %v", strings.Join(args, " "), runErr)
		}
		if !strings.Contains(out, "claude mcp add fplus -- fplus mcp") {
			t.Errorf("fplus %s output missing setup 1-liner:\n%s", strings.Join(args, " "), out)
		}
	}
}

// An argument a tool does not take is refused with the ones it does, never dropped (dst_hunt
// dropped memory_mib and vcpus, so a hunt after an 8 GiB check ran at 4 GiB and queued another check at that size).
func TestDstMCPArgumentsAreSentOrRefused(t *testing.T) {
	var posted []map[string]any
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var body map[string]any
		_ = json.NewDecoder(r.Body).Decode(&body)
		posted = append(posted, body)
		_ = json.NewEncoder(w).Encode(map[string]any{"job": "job_1", "state": "waiting"})
	}))
	defer srv.Close()
	client, err := api.NewClient(srv.URL, "acme", api.Token("dstt_test"), nil)
	if err != nil {
		t.Fatal(err)
	}
	clientFn := func() (*api.Client, error) { return client, nil }
	ctx := context.Background()
	if _, err := dstMCPCall(ctx, clientFn, "dst_hunt", json.RawMessage(`{"image":"img_1","test":"T","memory_mib":8192,"vcpus":4}`)); err != nil {
		t.Fatal(err)
	}
	if len(posted) != 1 || posted[0]["memory_mib"] != 8192.0 || posted[0]["vcpus"] != 4.0 {
		t.Fatalf("hunt sent %v, want memory_mib 8192 and vcpus 4", posted)
	}
	_, err = dstMCPCall(ctx, clientFn, "dst_hunt", json.RawMessage(`{"image":"img_1","test":"T","budget":30}`))
	if err == nil || !strings.Contains(err.Error(), "budget") || !strings.Contains(err.Error(), "budget_min") {
		t.Fatalf("an unknown argument: %v, want it refused naming the ones dst_hunt takes", err)
	}
	if len(posted) != 1 {
		t.Fatalf("a refused call submitted a job: %v", posted)
	}
	// an argument another tool takes is not this one's: dst_check has no budget_min
	if _, err = dstMCPCall(ctx, clientFn, "dst_check", json.RawMessage(`{"image":"img_1","test":"T","budget_min":30}`)); err == nil {
		t.Fatal("dst_check took budget_min silently")
	}
}

// dst_init writes only inside the directory fplus mcp runs in: an agent's call never scaffolds a verify.sh elsewhere,
// directly or through a link.
func TestDstMCPInitStaysInItsDirectory(t *testing.T) {
	wd, elsewhere := t.TempDir(), t.TempDir()
	if err := os.Symlink(elsewhere, filepath.Join(wd, "link")); err != nil {
		t.Fatal(err)
	}
	t.Chdir(wd)
	for _, dir := range []string{elsewhere, filepath.Join(wd, "link"), ".."} {
		if _, err := dstMCPInit(dir, "go", "", true); err == nil || !strings.Contains(err.Error(), "outside") {
			t.Errorf("dir %s: err %v", dir, err)
		}
	}
	if entries, _ := os.ReadDir(elsewhere); len(entries) != 0 {
		t.Fatalf("wrote %v", entries)
	}
	if _, err := dstMCPInit(".", "go", "", false); err != nil {
		t.Fatalf("its own directory: %v", err)
	}
}

// An agent retrying a submit after a timeout sets the same idempotency_key: one job, not two (charged once).
func TestDstMCPRetryWithTheSameKeyIsOneJob(t *testing.T) {
	jobs := map[string]string{} // idempotency_key -> job, as fplusd answers a key it has seen
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var body map[string]any
		_ = json.NewDecoder(r.Body).Decode(&body)
		k, _ := body["idempotency_key"].(string)
		if _, ok := jobs[k]; !ok {
			jobs[k] = fmt.Sprintf("job_%d", len(jobs)+1)
		}
		_ = json.NewEncoder(w).Encode(map[string]any{"job": jobs[k], "state": "waiting"})
	}))
	defer srv.Close()
	client, err := api.NewClient(srv.URL, "acme", api.Token("dstt_test"), nil)
	if err != nil {
		t.Fatal(err)
	}
	clientFn := func() (*api.Client, error) { return client, nil }
	call := func(name, args string) string {
		out, err := dstMCPCall(context.Background(), clientFn, name, json.RawMessage(args))
		if err != nil {
			t.Fatal(err)
		}
		var m map[string]any
		_ = json.Unmarshal([]byte(out), &m)
		return fmt.Sprint(m["job"])
	}
	a := call("dst_hunt", `{"image":"img_1","test":"T","idempotency_key":"retry-1"}`)
	b := call("dst_hunt", `{"image":"img_1","test":"T","idempotency_key":"retry-1"}`)
	if a != b || len(jobs) != 1 {
		t.Fatalf("the same key twice: jobs %s and %s (%d made), want one", a, b, len(jobs))
	}
	if _, ok := jobs["retry-1"]; !ok {
		t.Fatalf("the key was not sent as given: %v", jobs)
	}
	call("dst_fixcheck", `{"finding":"fnd_1","image":"img_2","idempotency_key":"fc-1"}`)
	call("dst_check", `{"image":"img_1","test":"T","idempotency_key":"ck-1"}`)
	if _, ok := jobs["fc-1"]; !ok || jobs["ck-1"] == "" {
		t.Fatalf("fixcheck and check keys: %v", jobs)
	}
}

// dst_brief answers the finding's bug brief (GET /findings/:id/brief) as it is.
func TestDstMCPBrief(t *testing.T) {
	var got string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		got = r.Method + " " + r.URL.Path
		_, _ = w.Write([]byte(`{"finding":"fnd_1","next":["Write a test aimed at the mechanism."]}`))
	}))
	defer srv.Close()
	client, err := api.NewClient(srv.URL, "acme", api.Token("gho"), nil)
	if err != nil {
		t.Fatal(err)
	}
	var out bytes.Buffer
	req := `{"jsonrpc":"2.0","id":1,"method":"tools/call","params":{"name":"dst_brief","arguments":{"finding":"fnd_1"}}}`
	if err := dstMCPServe(t.Context(), client, strings.NewReader(req+"\n"), &out); err != nil {
		t.Fatal(err)
	}
	var resp mcpRPCResponse
	if err := json.Unmarshal(bytes.TrimSpace(out.Bytes()), &resp); err != nil {
		t.Fatal(err)
	}
	b, isErr := decodeToolText(t, resp)
	if isErr || got != "GET /v1/dst/teams/acme/findings/fnd_1/brief" || b["finding"] != "fnd_1" {
		t.Fatalf("call %q, reply %v (error %v)", got, b, isErr)
	}
}
