package fplus

import (
	"bytes"
	"context"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"

	"exfun.app/fplus/api"
)

// fplus dst hypo sends what the API takes, from flags or a JSONL file, with
// the worker's name; next with nothing open says so; attach of a name that
// is no job tries it as a finding; modules done marks them classified.
func TestDstHypoSendsWhatTheAPITakes(t *testing.T) {
	type call struct {
		method, path string
		body         map[string]any
	}
	var calls []call
	h := `{"name":"H1","hypothesis":"hyp_1","status":"claimed","class":"disk","priority":80,"module":"wal","statement":"fsync error ignored","refs":[{"path":"src/wal.ts","start":40,"end":58,"commit":"aaaaaaaaaaaaaaaa"}],"claimant":"ana/w1","lease_until":"2026-11-25T12:30:00.000Z","jobs":[],"findings":[],"notes":[{"at":"2026-11-25T12:00:00.000Z","by":"ana/w1","status":"claimed","text":"claimed by ana/w1"}]}`
	nextEmpty := false
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		b, _ := io.ReadAll(r.Body)
		var m map[string]any
		_ = json.Unmarshal(b, &m)
		calls = append(calls, call{r.Method, strings.TrimPrefix(r.URL.RequestURI(), "/v1/dst/teams/acme"), m})
		w.Header().Set("Content-Type", "application/json")
		switch {
		case r.URL.Path == "/v1/dst/teams/acme/hypotheses/next" && nextEmpty:
			w.WriteHeader(http.StatusNoContent)
		case r.URL.Path == "/v1/dst/teams/acme/hypotheses/H1/attach" && m["job"] == "wal-hunt":
			w.WriteHeader(http.StatusNotFound)
			_, _ = w.Write([]byte(`{"error":"no job wal-hunt in this team: fplus dst jobs"}`))
		case r.URL.Path == "/v1/dst/teams/acme/hypotheses" && r.Method == "POST" && m["hypotheses"] != nil:
			_, _ = w.Write([]byte(`{"added":[` + h + `],"duplicates":[{"index":1,"of":"H1","hypothesis":"hyp_1"}]}`))
		case r.URL.Path == "/v1/dst/teams/acme/hypotheses" && r.Method == "GET":
			_, _ = w.Write([]byte(`{"hypotheses":[` + h + `],"counts":{"claimed":1},"support_counts":{"mock":2,"real":1}}`))
		case strings.HasPrefix(r.URL.Path, "/v1/dst/teams/acme/modules"):
			_, _ = w.Write([]byte(`{"modules":[{"module":"wal","path":"src/wal","classified":true,"total":1,"done":0,"counts":{"claimed":1}}],"total":1,"done":0,"classified":1,"counts":{"claimed":1}}`))
		default:
			_, _ = w.Write([]byte(h))
		}
	}))
	defer srv.Close()
	client, err := api.NewClient(srv.URL, "acme", api.Token("t"), nil)
	if err != nil {
		t.Fatal(err)
	}
	run := func(args ...string) string {
		t.Helper()
		var out bytes.Buffer
		if err := dstCmd(context.Background(), client, args, &out); err != nil {
			t.Fatalf("%v: %v", args, err)
		}
		return out.String()
	}
	last := func() call { return calls[len(calls)-1] }

	run("hypo", "add", "-statement", "fsync error ignored", "-class", "disk", "-ref", "src/wal.ts:40-58", "-ref", "src/wal.ts:90", "-module", "wal", "-priority", "80", "-plan", "-faults disk")
	if c := last(); c.method != "POST" || c.path != "/hypotheses" || c.body["class"] != "disk" || len(c.body["refs"].([]any)) != 2 || c.body["priority"] != 80.0 || c.body["test_plan"] != "-faults disk" {
		t.Fatalf("add: %+v", c)
	}
	dir := t.TempDir()
	f := filepath.Join(dir, "h.jsonl")
	if err := os.WriteFile(f, []byte(`{"statement":"a","class":"time","refs":["x.go:1"]}`+"\n\n"+`{"statement":"b","class":"time","refs":["x.go:2"]}`+"\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	if got := run("hypo", "add", "-file", f); !strings.Contains(got, "skipped line 2: the same as H1") || !strings.Contains(got, "1 added, 1 skipped as repeats") {
		t.Fatalf("add -file: %s", got)
	}
	if c := last(); len(c.body["hypotheses"].([]any)) != 2 {
		t.Fatalf("add -file sends them all: %+v", c)
	}
	if err := os.WriteFile(f, []byte("{bad\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := dstCmd(context.Background(), client, []string{"hypo", "add", "-file", f}, io.Discard); err == nil || !strings.Contains(err.Error(), "line 1") {
		t.Fatalf("a bad line: %v", err)
	}
	if err := dstCmd(context.Background(), client, []string{"hypo", "add", "-statement", "x"}, io.Discard); err == nil || !strings.Contains(err.Error(), "-ref") {
		t.Fatalf("add without refs: %v", err)
	}

	if got := run("hypo", "list", "-module", "wal", "-status", "active"); !strings.Contains(got, "H1  claimed  [disk] p80  wal  held by ana/w1") || !strings.Contains(got, "src/wal.ts:40-58@aaaaaaaaaaaa") || !strings.Contains(got, "1 hypotheses: 1 claimed; supported: 2 mock, 1 real") {
		t.Fatalf("list: %s", got)
	}
	if c := last(); c.path != "/hypotheses?module=wal&status=active" {
		t.Fatalf("list query: %s", c.path)
	}

	t.Setenv("FPLUS_AGENT", "w1")
	if got := run("hypo", "next", "-lease", "45m", "-module", "wal"); !strings.Contains(got, "Renew: fplus dst hypo heartbeat H1 -as w1") || !strings.Contains(got, "claimed by ana/w1") {
		t.Fatalf("next: %s", got)
	}
	if c := last(); c.body["agent"] != "w1" || c.body["lease_min"] != 45.0 || c.body["module"] != "wal" {
		t.Fatalf("next body: %+v", c.body)
	}
	nextEmpty = true
	if got := run("hypo", "next", "-as", "w2"); !strings.Contains(got, "Nothing open to claim") {
		t.Fatalf("next, none: %s", got)
	}
	if c := last(); c.body["agent"] != "w2" {
		t.Fatalf("-as wins over $FPLUS_AGENT: %+v", c.body)
	}

	run("hypo", "heartbeat", "H1")
	if c := last(); c.path != "/hypotheses/H1/heartbeat" || c.body["agent"] != "w1" {
		t.Fatalf("heartbeat: %+v", c)
	}
	run("hypo", "attach", "H1", "wal-hunt", "-note", "disk faults")
	if c := last(); c.path != "/hypotheses/H1/attach" || c.body["finding"] != "wal-hunt" || c.body["note"] != "disk faults" {
		t.Fatalf("attach falls back to a finding: %+v", c)
	}
	run("hypo", "attach", "H1", "fnd_00000000000000000000")
	if c := last(); c.body["finding"] != "fnd_00000000000000000000" || c.body["job"] != nil {
		t.Fatalf("attach fnd_: %+v", c)
	}
	if err := dstCmd(context.Background(), client, []string{"hypo", "close", "H1", "-status", "testing"}, io.Discard); err == nil {
		t.Fatal("close needs a verdict")
	}
	run("hypo", "close", "H1", "-status", "refuted", "-evidence", "3 hunts, nothing")
	if c := last(); c.path != "/hypotheses/H1/update" || c.body["status"] != "refuted" || c.body["evidence"] != "3 hunts, nothing" {
		t.Fatalf("close: %+v", c)
	}
	run("hypo", "dup", "H2", "H1")
	if c := last(); c.path != "/hypotheses/H2/dup" || c.body["of"] != "H1" {
		t.Fatalf("dup: %+v", c)
	}
	run("hypo", "release", "H1")
	if c := last(); c.path != "/hypotheses/H1/release" {
		t.Fatalf("release: %+v", c)
	}
	if got := run("hypo", "show", "H1"); !strings.Contains(got, "(hyp_1)") || !strings.Contains(got, "ana/w1 → claimed: claimed by ana/w1") {
		t.Fatalf("show: %s", got)
	}

	if got := run("modules"); !strings.Contains(got, "wal  0/1 done: 1 claimed  src/wal  classified") {
		t.Fatalf("modules: %s", got)
	}
	run("modules", "add", "wal", "-path", "src/wal", "-notes", "write-ahead log")
	if c := last(); c.method != "POST" || c.body["modules"].([]any)[0].(map[string]any)["notes"] != "write-ahead log" {
		t.Fatalf("modules add: %+v", c)
	}
	run("modules", "done", "wal", "p2p")
	if c := last(); len(c.body["modules"].([]any)) != 2 || c.body["modules"].([]any)[1].(map[string]any)["classified"] != true {
		t.Fatalf("modules done: %+v", c)
	}
	for _, bad := range [][]string{{"hypo"}, {"hypo", "fly"}, {"hypo", "show"}, {"modules", "done"}} {
		if err := dstCmd(context.Background(), client, bad, io.Discard); err == nil || !strings.Contains(err.Error(), "fplus dst hypo") {
			t.Fatalf("%v: %v", bad, err)
		}
	}
}

// A submit with -hypo sends the hypothesis and the agent's name, and says
// what it was attached to.
func TestDstSubmitTagsAHypothesis(t *testing.T) {
	var got map[string]any
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		b, _ := io.ReadAll(r.Body)
		_ = json.Unmarshal(b, &got)
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{"job":"job_1","kind":"hunt","state":"waiting","max_simulation_hours":4,"hypothesis":"H3","hypothesis_status":"testing"}`))
	}))
	defer srv.Close()
	client, err := api.NewClient(srv.URL, "acme", api.Token("t"), nil)
	if err != nil {
		t.Fatal(err)
	}
	var out bytes.Buffer
	if err := dstCmd(context.Background(), client, []string{"hunt", "img_1", "a.test.ts", "-hypo", "H3", "-as", "w1"}, &out); err != nil {
		t.Fatal(err)
	}
	if got["hypothesis"] != "H3" || got["agent"] != "w1" || !strings.Contains(out.String(), "Attached to H3 (now testing).") {
		t.Fatalf("%v %s", got, out.String())
	}
}

// A supported verdict needs -how; -how and -max-claims are sent as the API names them; modules seeded marks them.
func TestDstHypoHowAndSeeded(t *testing.T) {
	var got map[string]any
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		b, _ := io.ReadAll(r.Body)
		got = nil
		_ = json.Unmarshal(b, &got)
		w.Header().Set("Content-Type", "application/json")
		if strings.HasSuffix(r.URL.Path, "/modules") {
			_, _ = w.Write([]byte(`{"modules":[{"module":"wal","total":1,"done":0,"classified":true,"seeded":true,"counts":{"open":1}}],"total":1,"done":0,"classified":1,"seeded":1}`))
			return
		}
		_, _ = w.Write([]byte(`{"name":"H1","hypothesis":"hyp_1","status":"supported","support":"mock","class":"disk","priority":80,"statement":"s","refs":[],"jobs":[],"findings":[]}`))
	}))
	defer srv.Close()
	client, err := api.NewClient(srv.URL, "acme", api.Token("t"), nil)
	if err != nil {
		t.Fatal(err)
	}
	run := func(args ...string) (string, error) {
		var out bytes.Buffer
		err := dstCmd(context.Background(), client, args, &out)
		return out.String(), err
	}
	if _, err := run("hypo", "close", "H1", "-status", "supported", "-evidence", "x", "-as", "w1"); err == nil || !strings.Contains(err.Error(), "needs -how: mock") || !strings.Contains(err.Error(), "real (") {
		t.Fatalf("supported without -how: %v", err)
	}
	if out, err := run("hypo", "close", "H1", "-status", "supported", "-evidence", "x", "-how", "mock", "-as", "w1"); err != nil || got["support"] != "mock" || !strings.Contains(out, "(confirmed: logic, mock)") {
		t.Fatalf("close -how: %v %v %s", err, got, out)
	}
	if _, err := run("hypo", "next", "-as", "w1", "-max-claims", "3"); err != nil || got["max_claims"] != 3.0 {
		t.Fatalf("next -max-claims: %v %v", err, got)
	}
	if out, err := run("modules", "seeded", "wal"); err != nil || got["modules"].([]any)[0].(map[string]any)["seeded"] != true || !strings.Contains(out, "classified, seeded") {
		t.Fatalf("modules seeded: %v %v %s", err, got, out)
	}
}

// start sends this checkout's origin, HEAD and recipe hashes; next prints a
// setup task with what to do; done sends the image with the env's recipe hash;
// a claimed hypothesis names its image.
func TestDstHypoSetupTasks(t *testing.T) {
	dir := t.TempDir()
	t.Chdir(dir)
	for _, c := range [][]string{{"init", "-q"}, {"remote", "add", "origin", "https://github.com/acme/kv"}, {"-c", "user.email=a@b", "-c", "user.name=a", "commit", "-q", "--allow-empty", "-m", "x"}} {
		if err := exec.Command("git", c...).Run(); err != nil {
			t.Fatal(err)
		}
	}
	_ = os.MkdirAll(".fplus/environment", 0o755)
	_ = os.MkdirAll(".fplus/environment-cluster", 0o755)
	_ = os.WriteFile(".fplus/environment/Dockerfile", []byte("FROM debian\n"), 0o644)
	_ = os.WriteFile(".fplus/environment-cluster/services.yaml", []byte("services: []\n"), 0o644)
	var last map[string]any
	var path string
	checked := false
	task := `{"task":"setup","kind":"setup","env":"base","status":"claimed","repo":"https://github.com/acme/kv","commit":"abc123","claimant":"ana/w1","lease_until":"2026-11-25T12:30:00.000Z"}`
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		b, _ := io.ReadAll(r.Body)
		last = nil
		_ = json.Unmarshal(b, &last)
		path = strings.TrimPrefix(r.URL.Path, "/v1/dst/teams/acme")
		switch path {
		case "/jobs":
			if last["kind"] != "check" || last["test"] != "TestA" {
				t.Errorf("done -check submits a check of TestA: %+v", last)
			}
			_, _ = w.Write([]byte(`{"job":"job_1","state":"waiting"}`))
			return
		case "/jobs/job_1":
			checked = true
			_, _ = w.Write([]byte(`{"job":"job_1","state":"done","outcome":"passed"}`))
			return
		case "/hypotheses/start":
			_, _ = w.Write([]byte(`{"tasks":[` + task + `]}`))
		case "/hypotheses/next":
			if last["agent"] == "w2" {
				_, _ = w.Write([]byte(`{"name":"H1","status":"claimed","class":"time","priority":50,"statement":"s","refs":[],"image":"img_0123456789ab"}`))
				return
			}
			_, _ = w.Write([]byte(task))
		case "/hypotheses/env:cluster/done":
			if !checked {
				w.WriteHeader(http.StatusConflict)
				_, _ = w.Write([]byte(`{"error":"img_0123456789ab has no passed check yet: run one first"}`))
				return
			}
			fallthrough
		default:
			_, _ = w.Write([]byte(strings.Replace(task, `"claimed"`, `"done","image":"img_0123456789ab"`, 1)))
		}
	}))
	defer srv.Close()
	client, err := api.NewClient(srv.URL, "acme", api.Token("t"), nil)
	if err != nil {
		t.Fatal(err)
	}
	run := func(args ...string) string {
		t.Helper()
		var out bytes.Buffer
		if err := dstCmd(context.Background(), client, args, &out); err != nil {
			t.Fatalf("%v: %v", args, err)
		}
		return out.String()
	}
	run("hypo", "start")
	rec, _ := last["recipes"].(map[string]any)
	if last["repo"] != "https://github.com/acme/kv" || len(last["commit"].(string)) != 40 || len(rec) != 2 || len(rec["base"].(string)) != 64 || rec["cluster"] == rec["base"] {
		t.Fatalf("start: %+v", last)
	}
	if got := run("hypo", "next", "-as", "w1"); !strings.Contains(got, "fplus dst image push -build") || !strings.Contains(got, "fplus dst hypo done setup -image IMG -check TEST -as w1") || !strings.Contains(got, "https://github.com/acme/kv at abc123") {
		t.Fatalf("next, a setup task: %s", got)
	}
	if got := run("hypo", "done", "env:cluster", "-image", "img_0123456789ab", "-check", "TestA", "-as", "w1"); !strings.Contains(got, "Passed (job_1)") {
		t.Fatalf("done -check: %s", got)
	}
	if path != "/hypotheses/env:cluster/done" || last["image"] != "img_0123456789ab" || last["recipe"] != rec["cluster"] || last["agent"] != "w1" {
		t.Fatalf("done: %s %+v", path, last)
	}
	if got := run("hypo", "next", "-as", "w2"); !strings.Contains(got, "fplus dst hunt img_0123456789ab TEST -hypo H1 -as w2") {
		t.Fatalf("next, a hypothesis: %s", got)
	}
}

// -team reaches hypo and modules too, after the command or (hoisted) before it (F12: "flag provided but not defined").
func TestDstHypoTakesTeam(t *testing.T) {
	var paths []string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		paths = append(paths, r.URL.Path)
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{"hypotheses":[],"counts":{},"modules":[]}`))
	}))
	defer srv.Close()
	client, err := api.NewClient(srv.URL, "acme", api.Token("t"), nil)
	if err != nil {
		t.Fatal(err)
	}
	for _, args := range [][]string{{"hypo", "list", "-team", "agent-x"}, {"modules", "-team", "agent-x"}} {
		if err := dstCmd(context.Background(), client, args, io.Discard); err != nil {
			t.Fatalf("%v: %v", args, err)
		}
	}
	_, hoisted := HoistGlobals([]string{"dst", "-team", "agent-x", "hypo", "list"})
	if err := dstCmd(context.Background(), client, hoisted[1:], io.Discard); err != nil {
		t.Fatalf("%v: %v", hoisted, err)
	}
	want := []string{"/v1/dst/teams/agent-x/hypotheses", "/v1/dst/teams/agent-x/modules", "/v1/dst/teams/agent-x/hypotheses"}
	if strings.Join(paths, " ") != strings.Join(want, " ") {
		t.Fatalf("paths %v, want %v", paths, want)
	}
}
