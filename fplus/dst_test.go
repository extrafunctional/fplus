package fplus

import (
	"archive/tar"
	"bytes"
	"compress/gzip"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"reflect"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	"exfun.app/fplus/api"
	"exfun.app/fplus/fplusconfig"
	"gopkg.in/yaml.v3"
)

// fplus dst -json prints the API's answer as it came; without it, a line a
// person reads; report makes a page of the jobs.
func TestDstPrintsTheAPIsAnswerAndAReport(t *testing.T) {
	answers := map[string]string{
		"/v1/dst/teams/acme/credits":       `{"balance_simulation_hours":199.5,"balance_usd":49.88,"held_simulation_hours":8,"available_simulation_hours":191.5,"held_usd":2,"available_usd":47.88,"open_jobs":1,"grant_simulation_hours":200,"grant_usd":50,"prices":{"spot_usd_per_simulation_hour":0.25,"on_demand_usd_per_simulation_hour":0.6}}`,
		"/v1/dst/teams/acme/jobs":          `{"jobs":[{"job":"task_1","kind":"hunt","state":"done","test":"TestQuiet","image":"img_abc","outcome":"found","findings":["fnd_1"],"meter":{"vcpus":4,"seconds":1800,"simulation_hours":2},"cost_usd":0.5},{"job":"job_2","kind":"check","state":"waiting","test":"TestQuiet","image":"img_abc"},{"job":"job_3","kind":"replay","state":"done","test":"TestQuiet","image":"img_abc","outcome":"replayed","findings":["fnd_1"]}]}`,
		"/v1/dst/teams/acme/jobs/x":        `{"job":"x","kind":"hunt","state":"done","outcome":"found"}`,
		"/v1/dst/teams/acme/jobs/x/result": `{"schema":"result-v1","outcome":"found"}`,
	}
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		a, ok := answers[r.URL.Path]
		if !ok {
			http.Error(w, `{"error":"not found"}`, http.StatusNotFound)
			return
		}
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(a))
	}))
	defer srv.Close()
	client, err := api.NewClient(srv.URL, "acme", api.Token("t"), nil)
	if err != nil {
		t.Fatal(err)
	}
	run := func(args ...string) string {
		var out bytes.Buffer
		if err := dstCmd(context.Background(), client, args, &out); err != nil {
			t.Fatalf("%v: %v", args, err)
		}
		return out.String()
	}
	if got := run("credits", "-json"); strings.TrimSpace(got) != answers["/v1/dst/teams/acme/credits"] {
		t.Fatalf("-json: %s", got)
	}
	if got := run("credits"); !strings.Contains(got, "$49.88 of credit: $2.00 held by 1 open jobs (comes back as they end), $47.88 free to start one.") {
		t.Fatalf("credits: %s", got)
	}
	// Flags go after the arguments too, as the docs write them; a done
	// job's status -json has its result in it.
	if got := run("status", "x", "-json"); !strings.Contains(got, `"result":{"schema":"result-v1"`) || !strings.Contains(got, `"state":"done"`) {
		t.Fatalf("status -json: %s", got)
	}
	var errOut bytes.Buffer
	if err := dstCmd(context.Background(), client, []string{"status", "nope", "-json"}, &errOut); err == nil || !strings.Contains(errOut.String(), `"status":404`) {
		t.Fatalf("a refusal with -json is JSON: %v %s", err, errOut.String())
	}
	md := run("report")
	for _, want := range []string{"3 jobs, 1 finding, 2.00 simulation-hours, $0.50.", "| task_1 | hunt | found | TestQuiet | img_abc |  |  | 2.000 | $0.50 | fnd_1 |"} {
		if !strings.Contains(md, want) {
			t.Fatalf("report lacks %q:\n%s", want, md)
		}
	}
	// The json report's rows have the API's keys, and a job with no
	// findings has [].
	var rep struct {
		Jobs []map[string]any `json:"jobs"`
	}
	if err := json.Unmarshal([]byte(run("report", "-format", "json")), &rep); err != nil || len(rep.Jobs) != 3 {
		t.Fatalf("json report: %v %v", err, rep)
	}
	for _, k := range []string{"job", "kind", "state", "outcome", "test", "image", "queued_at", "simulation_hours", "cost_usd", "findings"} {
		if _, ok := rep.Jobs[0][k]; !ok {
			t.Fatalf("a row lacks %q: %v", k, rep.Jobs[0])
		}
	}
	if f, ok := rep.Jobs[1]["findings"].([]any); !ok || len(f) != 0 {
		t.Fatalf("no findings is [], not %v", rep.Jobs[1]["findings"])
	}
	if csv := run("report", "-format", "csv"); !strings.Contains(csv, "task_1,hunt,done,found,TestQuiet,img_abc,,,2,0.5,fnd_1") {
		t.Fatalf("csv: %s", csv)
	}
}

// Where live events can't be had, status -wait polls until the job is done,
// a failed poll tried again.
func TestDstWaitPollsThroughAFailureUntilDone(t *testing.T) {
	polls := 0
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if strings.HasSuffix(r.URL.Path, "/result") {
			_, _ = w.Write([]byte(`{"schema":"result-v1"}`))
			return
		}
		// No live events here: -wait polls.
		if strings.Contains(r.URL.Path, "/events") {
			http.NotFound(w, r)
			return
		}
		polls++
		if r.URL.Query().Get("wait") != "20" {
			t.Errorf("wait=%s, want 20: under the client's timeout", r.URL.Query().Get("wait"))
		}
		switch polls {
		case 1:
			_, _ = w.Write([]byte(`{"job":"j","kind":"check","state":"waiting"}`))
		case 2, 3:
			http.Error(w, `{"error":"restarting"}`, http.StatusServiceUnavailable)
		default:
			_, _ = w.Write([]byte(`{"job":"j","kind":"check","state":"done","outcome":"preflight-passed"}`))
		}
	}))
	defer srv.Close()
	client, err := api.NewClient(srv.URL, "acme", api.Token("t"), nil)
	if err != nil {
		t.Fatal(err)
	}
	var out bytes.Buffer
	if err := dstCmd(context.Background(), client, []string{"status", "j", "-wait", "-json"}, &out); err != nil {
		t.Fatal(err)
	}
	if lines := strings.Split(strings.TrimSpace(out.String()), "\n"); len(lines) != 1 || !strings.Contains(lines[0], `"state":"done"`) {
		t.Fatalf("-wait -json prints the job once it is done, and nothing else: %q", out.String())
	}
}

// With EXFUN_DST_TOKEN and EXFUN_TEAM, fplus dst needs no config: it calls
// the dst service as that token. token mints, lists and revokes there.
func TestDstEnvTokenCallsTheDstService(t *testing.T) {
	var seen []string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		seen = append(seen, r.Method+" "+r.URL.Path+" "+r.Header.Get("Authorization"))
		w.Header().Set("Content-Type", "application/json")
		switch r.Method + " " + r.URL.Path {
		case "GET /v1/dst/teams/acme/credits":
			_, _ = w.Write([]byte(`{"balance_simulation_hours":1}`))
		case "POST /v1/dst/teams/acme/tokens":
			_, _ = w.Write([]byte(`{"token":"dstt_new","name":"ci","expires_at":"2027-02-22T00:00:00Z"}`))
		case "DELETE /v1/dst/teams/acme/tokens/ci":
			w.WriteHeader(http.StatusNoContent)
		default:
			http.Error(w, `{"error":"not found"}`, http.StatusNotFound)
		}
	}))
	defer srv.Close()
	t.Setenv("EXFUN_DST_TOKEN", "dstt_env")
	t.Setenv("EXFUN_TEAM", "acme")
	t.Setenv("EXFUN_SERVER", srv.URL)
	t.Setenv("FPLUS_CONFIG", t.TempDir()+"/none.yaml") // no config here
	defer func(was fplusconfig.Config) { Target = was }(Target)
	client, err := dstEnvClient("")
	if err != nil {
		t.Fatal(err)
	}
	var out bytes.Buffer
	if err := dstCmd(context.Background(), client, []string{"credits", "-json"}, &out); err != nil {
		t.Fatal(err)
	}
	if seen[0] != "GET /v1/dst/teams/acme/credits Bearer dstt_env" {
		t.Fatalf("called %q", seen[0])
	}
	out.Reset()
	if err := dstCmd(context.Background(), client, []string{"token"}, &out); err != nil {
		t.Fatal(err)
	}
	if !strings.HasPrefix(out.String(), "dstt_new\n") || !strings.Contains(out.String(), "EXFUN_DST_TOKEN") {
		t.Fatalf("token: %q", out.String())
	}
	if err := dstCmd(context.Background(), client, []string{"token", "-revoke", "ci"}, &out); err != nil {
		t.Fatal(err)
	}
}

func TestDstDefaultTeamIsSavedAndUsed(t *testing.T) {
	defer func(was fplusconfig.Config) { Target = was }(Target)
	var seen []string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		seen = append(seen, r.Method+" "+r.URL.Path)
		w.Header().Set("Content-Type", "application/json")
		switch r.Method + " " + r.URL.Path {
		case "GET /v1/dst/teams":
			_, _ = w.Write([]byte(`{"teams":["acme","beta"]}`))
		case "GET /v1/dst/teams/acme/credits", "GET /v1/dst/teams/beta/credits":
			_, _ = w.Write([]byte(`{"balance_usd":1}`))
		default:
			http.Error(w, `{"error":"not found"}`, http.StatusNotFound)
		}
	}))
	defer srv.Close()
	path := filepath.Join(t.TempDir(), "fplus.yaml")
	if err := os.WriteFile(path, []byte("server: "+srv.URL+"\ntenant: acme\ntoken: dev:1:ana\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	t.Setenv("FPLUS_CONFIG", path)
	t.Setenv("EXFUN_DST_TOKEN", "")
	if err := dstRunAs(context.Background(), []string{"team", "use", "beta"}, ""); err != nil {
		t.Fatalf("%v; requests %v", err, seen)
	}
	cfg, err := fplusconfig.Load(path)
	if err != nil || cfg.DstTeam != "beta" {
		t.Fatalf("saved config: %q, %v", cfg.DstTeam, err)
	}
	client, err := NewClient(cfg)
	if err != nil {
		t.Fatal(err)
	}
	var listed bytes.Buffer
	if err := dstCmd(context.Background(), client, []string{"team", "list"}, &listed, &cfg); err != nil || !strings.Contains(listed.String(), "beta (default for fplus dst)") {
		t.Fatalf("default team list: %q, %v", listed.String(), err)
	}
	seen = nil
	if err := dstRunAs(context.Background(), []string{"credits", "-json"}, ""); err != nil {
		t.Fatal(err)
	}
	if err := dstRunAs(context.Background(), []string{"credits", "-json", "-team", "acme"}, ""); err != nil {
		t.Fatal(err)
	}
	if !slices.Contains(seen, "GET /v1/dst/teams/beta/credits") || !slices.Contains(seen, "GET /v1/dst/teams/acme/credits") {
		t.Fatalf("default and override requests: %v", seen)
	}
	if err := dstRunAs(context.Background(), []string{"team", "use", "-none"}, ""); err != nil {
		t.Fatal(err)
	}
	cfg, err = fplusconfig.Load(path)
	if err != nil || cfg.DstTeam != "" {
		t.Fatalf("cleared config: %q, %v", cfg.DstTeam, err)
	}
	seen = nil
	if err := dstRunAs(context.Background(), []string{"credits", "-json"}, ""); err != nil {
		t.Fatal(err)
	}
	if !slices.Contains(seen, "GET /v1/dst/teams/acme/credits") {
		t.Fatalf("after clearing: %v", seen)
	}
	if err := dstRunAs(context.Background(), []string{"team", "use", "nope"}, ""); err == nil || !strings.Contains(err.Error(), "acme, beta") {
		t.Fatalf("a team not theirs should show their teams: %v", err)
	}
}

// A login's client calls the dst service for everything, as a DST token
// does: jobs, images, findings, credits and tokens.
func TestDstLoginCallsTheDstService(t *testing.T) {
	var seen []string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		seen = append(seen, r.Method+" "+r.URL.Path+" "+r.Header.Get("Authorization"))
		w.Header().Set("Content-Type", "application/json")
		switch r.Method + " " + r.URL.Path {
		case "GET /v1/dst/teams/acme/credits":
			_, _ = w.Write([]byte(`{"balance_simulation_hours":1}`))
		case "POST /v1/dst/teams/acme/jobs":
			_, _ = w.Write([]byte(`{"job":"job_1","kind":"replay","state":"waiting","finding":"fnd_1","max_simulation_hours":2.33}`))
		case "GET /v1/dst/teams/acme/images/" + strings.Repeat("ab", 32) + "/parts":
			_, _ = w.Write([]byte(`{"parts":[]}`))
		case "GET /v1/dst/teams/acme/findings":
			_, _ = w.Write([]byte(`{"findings":[{"finding":"fnd_1","status":"open","test":"TestRaft","error":"leader lost","image":"img_abc","job":"task_1"}]}`))
		case "GET /v1/dst/teams/acme/findings/fnd_1":
			_, _ = w.Write([]byte(`{"finding":"fnd_1","status":"open","test":"TestRaft","minimal_schedule":"disk=none stx=1:182351 | run","explanation":{"faults":[{"token":"disk=none","kind":"disk","text":"no disk faults"},{"token":"stx=1:182351","kind":"steal","text":"CPU steal of 182.351 ms at guest time 7.079 s"}]},"jobs":[{"job":"task_1","how":"found","outcome":"found"}]}`))
		case "POST /v1/dst/teams/acme/findings/fnd_1/close":
			_, _ = w.Write([]byte(`{"finding":"fnd_1","status":"closed","test":"TestRaft"}`))
		case "GET /v1/dst/teams/acme/tokens":
			_, _ = w.Write([]byte(`{"tokens":[]}`))
		default:
			http.Error(w, `{"error":"not found"}`, http.StatusNotFound)
		}
	}))
	defer srv.Close()
	login, err := api.NewClient(srv.URL, "acme", api.Token("gho"), nil)
	if err != nil {
		t.Fatal(err)
	}
	var out bytes.Buffer
	for _, args := range [][]string{{"credits"}, {"replay", "fnd_1"}, {"findings"}, {"finding", "fnd_1"}, {"close", "fnd_1"}, {"token", "-list"}} {
		if err := dstCmd(context.Background(), login, args, &out); err != nil {
			t.Fatalf("%v: %v", args, err)
		}
	}
	if parts, err := login.DstImageParts(context.Background(), strings.Repeat("ab", 32)); err != nil || len(parts) != 0 {
		t.Fatalf("parts: %v %v", parts, err)
	}
	for _, s := range seen {
		if !strings.Contains(s, " /v1/dst/teams/acme/") || !strings.HasSuffix(s, " Bearer gho") {
			t.Fatalf("called %q", seen)
		}
	}
	for _, want := range []string{"fnd_1  open  TestRaft  error: leader lost  image: img_abc  job: task_1", "minimal_schedule: disk=none stx=1:182351 | run\n    CPU steal of 182.351 ms at guest time 7.079 s\n  task_1", "task_1  found  found", "fnd_1  closed  TestRaft"} {
		if !strings.Contains(out.String(), want) {
			t.Fatalf("output lacks %q:\n%s", want, out.String())
		}
	}
}

// The workflow's hunt step tells the person reading the run where the hunt's result will appear: it ends after the job.
func TestDstCIWorkflowSummarySaysWhereTheResultIs(t *testing.T) {
	if _, err := exec.LookPath("jq"); err != nil {
		t.Skip("jq not installed")
	}
	client, _ := api.NewClient("https://exfun.app", "acme", nil, nil)
	var out bytes.Buffer
	if err := dstCmd(context.Background(), client, []string{"ci-workflow", "-test", "TestQuiet"}, &out); err != nil {
		t.Fatal(err)
	}
	var wf struct {
		Jobs map[string]struct{ Steps []map[string]string }
	}
	if err := yaml.Unmarshal(out.Bytes(), &wf); err != nil {
		t.Fatal(err)
	}
	script := ""
	for _, s := range wf.Jobs["dst"].Steps {
		if strings.Contains(s["run"], "fplus dst hunt") {
			script = s["run"]
		}
	}
	dir := t.TempDir()
	if err := os.WriteFile(filepath.Join(dir, "fplus"), []byte("#!/bin/sh\necho '{\"job\":\"job_abc\"}'\n"), 0o755); err != nil {
		t.Fatal(err)
	}
	summary := filepath.Join(dir, "summary.md")
	cmd := exec.Command("bash", "-eo", "pipefail", "-c", script)
	cmd.Env = append(os.Environ(), "PATH="+dir+":"+os.Getenv("PATH"), "GITHUB_STEP_SUMMARY="+summary, "EXFUN_TEAM=acme", "IMAGE=img_1", "TEST=TestQuiet")
	if b, err := cmd.CombinedOutput(); err != nil {
		t.Fatalf("%v: %s", err, b)
	}
	got, _ := os.ReadFile(summary)
	for _, want := range []string{"hunt job_abc of TestQuiet is queued", "https://exfun.app/account?team=acme", "fplus dst status job_abc -md"} {
		if !strings.Contains(string(got), want) {
			t.Errorf("summary lacks %q:\n%s", want, got)
		}
	}
}

// ci-workflow prints a GitHub Actions workflow that parses, names the team,
// and builds, pushes, checks and hunts.
func TestDstCIWorkflow(t *testing.T) {
	client, err := api.NewClient("https://exfun.app", "acme", nil, nil)
	if err != nil {
		t.Fatal(err)
	}
	var out bytes.Buffer
	if err := dstCmd(context.Background(), client, []string{"ci-workflow", "-test", "TestQuiet ./cache"}, &out); err != nil {
		t.Fatal(err)
	}
	var wf struct {
		Name string
		On   struct{ Push struct{ Branches []string } }
		Jobs map[string]struct {
			RunsOn string `yaml:"runs-on"`
			Env    map[string]string
			Steps  []map[string]string
		}
	}
	if err := yaml.Unmarshal(out.Bytes(), &wf); err != nil {
		t.Fatalf("%v:\n%s", err, out.String())
	}
	job := wf.Jobs["dst"]
	if wf.Name != "dst" || len(wf.On.Push.Branches) != 1 || job.RunsOn != "ubuntu-latest" || job.Env["EXFUN_TEAM"] != "acme" || job.Env["TEST"] != "TestQuiet ./cache" ||
		job.Env["EXFUN_DST_TOKEN"] != "${{ secrets.EXFUN_DST_TOKEN }}" {
		t.Fatalf("workflow: %+v", wf)
	}
	var runs string
	for _, s := range job.Steps {
		runs += s["run"] + "\n"
	}
	for _, want := range []string{
		"dst.sh | sh",
		`docker build --platform linux/amd64 -f ".fplus/environment/Dockerfile" -t dst-image .`,
		"fplus dst image push -from docker:dst-image -commit ${{ github.sha }} -json | jq -re .image",
		`fplus dst check "$IMAGE" "$TEST" -tier batch -json`,
		`fplus dst hunt "$IMAGE" "$TEST" -budget 60m -tier batch -json | jq -re .job`,
	} {
		if !strings.Contains(runs, want) {
			t.Fatalf("no %q in:\n%s", want, runs)
		}
	}
}

// An image push resolves a short -commit (or refuses one it cannot) before
// sending anything, and sends only the parts the server lacks.
func TestSendImageChecksTheCommitFirstAndSendsOnlyMissingParts(t *testing.T) {
	ctx := context.Background()
	head, err := exec.Command("git", "rev-parse", "HEAD").Output()
	if err != nil {
		t.Skip("not in a git checkout")
	}
	full := strings.TrimSpace(string(head))
	if got, err := imageCommit(ctx, full[:10]); err != nil || got != full {
		t.Fatalf("short commit: %q %v", got, err)
	}
	if _, err := imageCommit(ctx, "0123456789"); err == nil || !strings.Contains(err.Error(), "40 hex digits") {
		t.Fatalf("an unknown short commit: %v", err)
	}
	file := filepath.Join(t.TempDir(), "image.tar")
	if err := os.WriteFile(file, make([]byte, api.ImagePart+5), 0o600); err != nil {
		t.Fatal(err)
	}
	put := func(context.Context, string, int, []byte) error {
		t.Fatal("sent a part before the commit was checked")
		return nil
	}
	if _, _, _, _, _, err := sendImage(ctx, file, "", "0123456789", false, nil, put); err == nil {
		t.Fatal("a bad commit pushed")
	}
	var sent []int
	_, size, parts, commit, _, err := sendImage(ctx, file, "", full[:12], false, func(string) ([]int, error) { return []int{0}, nil }, func(_ context.Context, _ string, n int, b []byte) error {
		sent = append(sent, n)
		return nil
	})
	if err != nil || size != api.ImagePart+5 || parts != 2 || commit != full || len(sent) != 1 || sent[0] != 1 {
		t.Fatalf("size %d parts %d commit %s sent %v: %v", size, parts, commit, sent, err)
	}
}

// team create makes a team for a CI bot or an agent; token -team then mints
// it a token, though no config here names that team.
func TestDstTeamCreateThenATokenForIt(t *testing.T) {
	var seen []string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		seen = append(seen, r.Method+" "+r.URL.Path)
		w.Header().Set("Content-Type", "application/json")
		switch r.Method + " " + r.URL.Path {
		case "POST /v1/dst/teams":
			w.WriteHeader(http.StatusCreated)
			_, _ = w.Write([]byte(`{"team":"agent-qa","admin":"ana"}`))
		case "POST /v1/dst/teams/agent-qa/tokens":
			_, _ = w.Write([]byte(`{"name":"agent","token":"dstt_new","expires_at":"2026-12-24T00:00:00Z"}`))
		default:
			http.Error(w, `{"error":"not found"}`, http.StatusNotFound)
		}
	}))
	defer srv.Close()
	client, err := api.NewClient(srv.URL, "acme", api.Token("t"), nil)
	if err != nil {
		t.Fatal(err)
	}
	var out bytes.Buffer
	if err := dstCmd(context.Background(), client, []string{"team", "create", "agent-qa"}, &out); err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(out.String(), "Team agent-qa is yours") {
		t.Fatalf("team create: %q", out.String())
	}
	out.Reset()
	if err := dstCmd(context.Background(), client, []string{"token", "-team", "agent-qa", "-name", "agent", "-days", "30"}, &out); err != nil {
		t.Fatal(err)
	}
	if !strings.HasPrefix(out.String(), "dstt_new\n") || !strings.Contains(out.String(), "in team agent-qa") {
		t.Fatalf("token: %q", out.String())
	}
	if strings.Join(seen, ",") != "POST /v1/dst/teams,POST /v1/dst/teams/agent-qa/tokens" {
		t.Fatalf("called %q", seen)
	}
}

// fplus dst logs writes a job's gzipped logs to a file and says how to
// open them; a job with none says why.
func TestDstLogsWritesTheJobsLogs(t *testing.T) {
	gz := []byte("a gzipped tar of every run's console")
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/v1/dst/teams/acme/jobs/job_a/logs":
			w.Header().Set("Content-Type", "application/gzip")
			_, _ = w.Write(gz)
		default:
			w.Header().Set("Content-Type", "application/json")
			w.WriteHeader(http.StatusNotFound)
			_, _ = w.Write([]byte(`{"error":"no logs for job_b: they come when it ends"}`))
		}
	}))
	defer srv.Close()
	t.Setenv("EXFUN_DST_TOKEN", "dstt_env")
	t.Setenv("EXFUN_TEAM", "acme")
	t.Setenv("EXFUN_SERVER", srv.URL)
	t.Setenv("FPLUS_CONFIG", t.TempDir()+"/none.yaml")
	defer func(was fplusconfig.Config) { Target = was }(Target)
	client, err := dstEnvClient("")
	if err != nil {
		t.Fatal(err)
	}
	to := filepath.Join(t.TempDir(), "a.tar.gz")
	var out bytes.Buffer
	if err := dstCmd(context.Background(), client, []string{"logs", "job_a", "-o", to}, &out); err != nil {
		t.Fatal(err)
	}
	if got, _ := os.ReadFile(to); string(got) != string(gz) {
		t.Fatalf("wrote %q", got)
	}
	if !strings.Contains(out.String(), "tar -xzf "+to) {
		t.Fatalf("said %q", out.String())
	}
	err = dstCmd(context.Background(), client, []string{"logs", "job_b"}, &out)
	if err == nil || !strings.Contains(err.Error(), "no logs for job_b") {
		t.Fatalf("err %v", err)
	}
}

// On a new machine, before fplus login, version and help answer: a
// customer asks them first.
func TestVersionAndHelpNeedNoConfig(t *testing.T) {
	home := t.TempDir()
	t.Setenv("HOME", home)
	t.Setenv("XDG_CONFIG_HOME", filepath.Join(home, ".config"))
	t.Setenv("EXFUN_DST_TOKEN", "")
	for args, want := range map[string]string{"version": "fplus ", "--version": "fplus ", "help": "fplus login", "-h": "fplus login", "dst": "fplus dst COMMAND", "dst help": "fplus dst COMMAND", "dst help advanced": "fplus dst, the rest"} {
		var err error
		out := printed(t, func() { err = Run(context.Background(), strings.Fields(args)) })
		if err != nil || !strings.Contains(out, want) {
			t.Errorf("fplus %s: %v %q", args, err, out)
		}
	}
}

// fplus lists only f+ DST: login, dst, version, update and help (another
// build's help all lists its own).
func TestOnlyDSTCommandsAreListed(t *testing.T) {
	home := t.TempDir()
	t.Setenv("HOME", home)
	t.Setenv("XDG_CONFIG_HOME", filepath.Join(home, ".config"))
	t.Setenv("EXFUN_DST_TOKEN", "")
	t.Setenv("FPLUS_ALL", "")
	listed := regexp.MustCompile(`(?m)^\s*fplus (?:\[-tenant NAME\] )?([a-z-]+)`)
	for _, args := range [][]string{nil, {"help"}, {"help", "all"}, {"-h"}, {"no-such-command"}, {"-tenant", "x"}} {
		var err error
		out := printed(t, func() { err = Run(context.Background(), args) })
		if err != nil {
			out += err.Error()
		}
		for _, m := range listed.FindAllStringSubmatch(out, -1) {
			switch m[1] {
			case "login", "dst", "version", "update", "help", "COMMAND":
			default:
				t.Errorf("fplus %v lists fplus %s:\n%s", args, m[1], out)
			}
		}
		if !strings.Contains(out, "fplus dst") && !strings.Contains(out, "fplus login") {
			t.Errorf("fplus %v names neither fplus dst nor fplus login:\n%s", args, out)
		}
	}
}

// replay and fixcheck -job name the find of the finding to run as; without
// it they send none, and the service uses the first.
func TestDstReplayAndFixcheckSendTheirControlJob(t *testing.T) {
	var bodies []map[string]any
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var in map[string]any
		_ = json.NewDecoder(r.Body).Decode(&in)
		bodies = append(bodies, in)
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{"job":"job_2","kind":"replay","state":"waiting","finding":"fnd_1","control_job":"job_9","max_simulation_hours":2.33}`))
	}))
	defer srv.Close()
	login, err := api.NewClient(srv.URL, "acme", api.Token("gho"), nil)
	if err != nil {
		t.Fatal(err)
	}
	var out bytes.Buffer
	fix := filepath.Join(t.TempDir(), "fix.diff")
	if err := os.WriteFile(fix, []byte("--- a/x\n+++ b/x\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	for _, args := range [][]string{{"replay", "fnd_1", "-job", "job_9"}, {"fixcheck", "fnd_1", "img_abc", "-job", "job_9", "-patch", fix}, {"replay", "fnd_1"}} {
		if err := dstCmd(context.Background(), login, args, &out); err != nil {
			t.Fatalf("%v: %v", args, err)
		}
	}
	if len(bodies) != 3 || bodies[0]["job"] != "job_9" || bodies[0]["kind"] != "replay" || bodies[1]["job"] != "job_9" || bodies[1]["image"] != "img_abc" {
		t.Fatalf("sent %v", bodies)
	}
	if _, ok := bodies[2]["job"]; ok {
		t.Fatalf("a replay with no -job sends none: %v", bodies[2])
	}
}

// team create -own-credit-only asks for a team whose jobs spend only its own
// credit; without the flag the field is left out.
func TestDstTeamCreateOwnCreditOnly(t *testing.T) {
	var bodies []string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		b, _ := io.ReadAll(r.Body)
		bodies = append(bodies, string(b))
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(http.StatusCreated)
		_, _ = w.Write([]byte(`{"team":"agent-x","admin":"ana"}`))
	}))
	defer srv.Close()
	client, err := api.NewClient(srv.URL, "acme", api.Token("t"), nil)
	if err != nil {
		t.Fatal(err)
	}
	var out bytes.Buffer
	for _, args := range [][]string{{"team", "create", "agent-x", "-own-credit-only"}, {"team", "create", "agent-x"}} {
		if err := dstCmd(context.Background(), client, args, &out); err != nil {
			t.Fatal(err)
		}
	}
	if len(bodies) != 2 || !strings.Contains(bodies[0], `"own_credit_only":true`) || strings.Contains(bodies[1], "own_credit_only") {
		t.Fatalf("bodies: %q", bodies)
	}
}

// fplus dst ask posts the ask to the team's agent and prints its answer, the
// calls it made (flagging those that change what runs) and the cost; it is
// not in the help yet.
func TestDstAskPrintsTheAnswerAndCalls(t *testing.T) {
	var asked map[string]any
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/v1/dst/teams/acme/agent" || r.Method != http.MethodPost {
			w.WriteHeader(http.StatusNotFound)
			return
		}
		_ = json.NewDecoder(r.Body).Decode(&asked)
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{"answer":"job_a found fnd_1; rerun its replay.","calls":[{"method":"GET","path":"/v1/dst/teams/acme/jobs","status":200},{"method":"POST","path":"/v1/dst/teams/acme/jobs","status":200,"mutating":true}],"provider":"workers-ai","cost_usd":0.004}`))
	}))
	defer srv.Close()
	t.Setenv("EXFUN_DST_TOKEN", "dstt_env")
	t.Setenv("EXFUN_TEAM", "acme")
	t.Setenv("EXFUN_SERVER", srv.URL)
	t.Setenv("FPLUS_CONFIG", t.TempDir()+"/none.yaml")
	defer func(was fplusconfig.Config) { Target = was }(Target)
	client, err := dstEnvClient("")
	if err != nil {
		t.Fatal(err)
	}
	var out bytes.Buffer
	if err := dstCmd(context.Background(), client, []string{"ask", "what failed?"}, &out); err != nil {
		t.Fatal(err)
	}
	if asked["ask"] != "what failed?" {
		t.Fatalf("asked %v", asked)
	}
	for _, want := range []string{"job_a found fnd_1", "GET /v1/dst/teams/acme/jobs → 200", "POST /v1/dst/teams/acme/jobs → 200  (changes what runs)", "cost: $0.004 (workers-ai)"} {
		if !strings.Contains(out.String(), want) {
			t.Errorf("missing %q in:\n%s", want, out.String())
		}
	}
	if !strings.Contains(dstAdvancedUsage, "ask \"QUESTION\"") || !strings.Contains(dstAdvancedUsage, "skills install") {
		t.Error("ask and skills install are in the help")
	}
}

// fplus dst agents lists the team's agents and what each remembers; agents
// forget clears one; skills install writes the DST skills, or prints them.
func TestDstAgentsAndSkills(t *testing.T) {
	var deleted string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		switch {
		case r.Method == http.MethodGet && r.URL.Path == "/v1/dst/teams/acme/agent":
			_, _ = w.Write([]byte(`{"agents":[{"agent":"triage","about":"findings, replays","asks":2,"memory":"TestRaft fails\nfnd_1"},{"agent":"expert","about":"concepts","asks":0}]}`))
		case r.Method == http.MethodDelete && strings.HasPrefix(r.URL.Path, "/v1/dst/teams/acme/agent/"):
			deleted = strings.TrimPrefix(r.URL.Path, "/v1/dst/teams/acme/agent/")
			_, _ = w.Write([]byte(`{"agent":"triage","forgotten":true}`))
		default:
			w.WriteHeader(http.StatusNotFound)
		}
	}))
	defer srv.Close()
	t.Setenv("EXFUN_DST_TOKEN", "dstt_env")
	t.Setenv("EXFUN_TEAM", "acme")
	t.Setenv("EXFUN_SERVER", srv.URL)
	t.Setenv("FPLUS_CONFIG", t.TempDir()+"/none.yaml")
	defer func(was fplusconfig.Config) { Target = was }(Target)
	client, err := dstEnvClient("")
	if err != nil {
		t.Fatal(err)
	}
	var out bytes.Buffer
	if err := dstCmd(context.Background(), client, []string{"agents"}, &out); err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(out.String(), "triage") || !strings.Contains(out.String(), "remembers: TestRaft fails / fnd_1") {
		t.Fatalf("agents: %q", out.String())
	}
	if err := dstCmd(context.Background(), client, []string{"agents", "forget", "triage"}, &out); err != nil || deleted != "triage" {
		t.Fatalf("forget: %v %q", err, deleted)
	}
	dir := t.TempDir()
	out.Reset()
	_ = os.MkdirAll(filepath.Join(dir, "dst-triage"), 0o755) // installed before the one skill set
	if got := staleSkills(context.Background(), "", dir, time.Now()); !strings.Contains(got, "fplus dst skills install") {
		t.Fatalf("an old install is told to update: %q", got)
	}
	if err := dstCmd(context.Background(), client, []string{"skills", "install", "-dir", dir}, &out); err != nil {
		t.Fatal(err)
	}
	for _, f := range []string{"triage.md", "strategy.md", "expert.md", "reproduce.md", "recipes/transactional.md"} {
		if _, err := os.Stat(filepath.Join(dir, "fplus-dst", f)); err != nil {
			t.Fatalf("a page beside SKILL.md: %v", err)
		}
	}
	if _, err := os.Stat(filepath.Join(dir, "dst-triage")); !os.IsNotExist(err) {
		t.Fatalf("an old skill is still installed: %v", err)
	}
	entries, _ := os.ReadDir(dir)
	if len(entries) != 2 { // fplus-dst and .versions
		t.Fatalf("one skill set: %v", entries)
	}
	for _, f := range []string{"SKILL.md", "triage.md", "strategy.md", "expert.md", "reproduce.md"} {
		b, err := os.ReadFile(filepath.Join(dir, "fplus-dst", f))
		if err != nil {
			t.Fatal(err)
		}
		if strings.Contains(string(b), "<!-- internal") || strings.Contains(strings.ToLower(string(b)), "security finding") {
			t.Fatalf("%s carries internal text", f)
		}
	}
}

// fplus dst credits says where the credit comes from: the team's own, and
// the person's grant, used up by their other teams when it reads 0.
func TestDstCreditsInWords(t *testing.T) {
	for _, c := range []struct {
		m    map[string]any
		want string
	}{
		{map[string]any{"team_usd": 100.0, "welcome_usd": 0.0, "grant_usd": 50.0}, "your grant ($50.00) is used up: it is yours across all your teams"},
		{map[string]any{"team_usd": 100.0, "welcome_usd": 12.5}, "plus $12.50 left of your grant"},
		{map[string]any{"team_usd": 100.0, "welcome_usd": 0.0, "own_credit_only": true}, "team credit only"},
	} {
		if got := creditsInWords(c.m); !strings.Contains(got, c.want) {
			t.Errorf("%v: %q lacks %q", c.m, got, c.want)
		}
	}
}

// debug sends the moments, the command after -- (its own flags untouched,
// quoted back), the service and the files; it waits for the job, prints
// each moment's output, and writes the files.
func TestDstDebugSendsTheRequestWaitsAndPrintsEachMoment(t *testing.T) {
	var sent map[string]any
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch {
		case r.Method == http.MethodPost && r.URL.Path == "/v1/dst/teams/acme/jobs":
			_ = json.NewDecoder(r.Body).Decode(&sent)
			_, _ = w.Write([]byte(`{"job":"job_d","kind":"debug","state":"waiting","finding":"fnd_1","max_simulation_hours":2.5}`))
		case r.URL.Path == "/v1/dst/teams/acme/jobs/job_d":
			_, _ = w.Write([]byte(`{"job":"job_d","kind":"debug","state":"done","outcome":"debugged"}`))
		case r.URL.Path == "/v1/dst/teams/acme/jobs/job_d/result":
			_, _ = w.Write([]byte(`{"schema":"result-v1","outcome":"debugged","files_in_logs":true,"moments":[{"at":"45.9s","landed":{"point":"run:7650","ns":45900004000},"state":"snapshot","status":0,"stdout":"PID 130 deferred\n","state_fp":"17edf190de889c56","files":[{"path":"/tmp/core","bytes":5}],"files_missing":["/nope"]},{"at":"failure","error":{"code":"bad-point","message":"no failure"}}]}`))
		case r.URL.Path == "/v1/dst/teams/acme/jobs/job_d/logs":
			_, _ = w.Write([]byte("gz"))
		default:
			http.Error(w, `{"error":"not found"}`, http.StatusNotFound)
		}
	}))
	defer srv.Close()
	client, err := api.NewClient(srv.URL, "acme", api.Token("t"), nil)
	if err != nil {
		t.Fatal(err)
	}
	dir := t.TempDir()
	var out bytes.Buffer
	args := []string{"debug", "fnd_1", "-tier", "batch", "-name", "capture state", "-at", "45.9s,failure", "-in", "broker", "-file", "/tmp/core", "-file", "/nope", "-o", filepath.Join(dir, "f.tgz"), "--", "sh", "-c", "ps -T; echo 'done'"}
	if err := dstCmd(context.Background(), client, args, &out); err != nil {
		t.Fatal(err)
	}
	want := map[string]any{"kind": "debug", "finding": "fnd_1", "tier": "batch", "name": "capture state", "at": []any{"45.9s", "failure"}, "in": "broker", "files": []any{"/tmp/core", "/nope"}, "script": `sh -c 'ps -T; echo '\''done'\'''`}
	for k, v := range want {
		if got, _ := json.Marshal(sent[k]); string(got) != string(must(json.Marshal(v))) {
			t.Fatalf("%s: sent %s, want %v", k, got, v)
		}
	}
	for _, line := range []string{"== at 45.9s (stop run:7650, guest 45.900 s, snapshot)  exit 0  state_fp 17edf190de889c56", "PID 130 deferred", "file /tmp/core (5 bytes)", "not there: [/nope]", "== at failure", "error: no failure"} {
		if !strings.Contains(out.String(), line) {
			t.Fatalf("output lacks %q:\n%s", line, out.String())
		}
	}
	if b, err := os.ReadFile(filepath.Join(dir, "f.tgz")); err != nil || string(b) != "gz" {
		t.Fatalf("files: %q %v", b, err)
	}
	if err := dstCmd(context.Background(), client, []string{"debug", "fnd_1", "--", "ps"}, &out); err == nil || !strings.Contains(err.Error(), "-at") {
		t.Fatalf("no moments: %v", err)
	}
}

// debug -probe works without -at/-- CMD, formats unperturbed hits cleanly, and
// exits non-zero with zero probe hits printed when the run was perturbed.
func TestDstDebugProbesUnperturbedAndPerturbed(t *testing.T) {
	var sent map[string]any
	var resultBody string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch {
		case r.Method == http.MethodPost && r.URL.Path == "/v1/dst/teams/acme/jobs":
			_ = json.NewDecoder(r.Body).Decode(&sent)
			_, _ = w.Write([]byte(`{"job":"job_p","kind":"debug","state":"waiting","finding":"fnd_1","max_simulation_hours":2.5}`))
		case r.URL.Path == "/v1/dst/teams/acme/jobs/job_p":
			_, _ = w.Write([]byte(`{"job":"job_p","kind":"debug","state":"done","outcome":"debugged"}`))
		case r.URL.Path == "/v1/dst/teams/acme/jobs/job_p/result":
			_, _ = w.Write([]byte(resultBody))
		default:
			http.Error(w, `{"error":"not found"}`, http.StatusNotFound)
		}
	}))
	defer srv.Close()
	client, err := api.NewClient(srv.URL, "acme", api.Token("t"), nil)
	if err != nil {
		t.Fatal(err)
	}

	// Unperturbed run: -probe without -at, repeatable -probe, optional -probe-bin.
	resultBody = `{"schema":"result-v1","outcome":"debugged","probe_fp":"cafe1234","probes_truncated":false,"probes":[{"vtime_ns":1500000000,"file":"raft.go","line":42,"values":{"term":5,"state":"leader"}},{"vtime_ns":2250000000,"file":"raft.go","line":50,"values":{"votedFor":2}}]}`
	var out bytes.Buffer
	args := []string{"debug", "fnd_1", "-probe", "raft.go:42 term state", "-probe", "raft.go:50 votedFor", "-probe-bin", "/usr/local/bin/raft"}
	if err := dstCmd(context.Background(), client, args, &out); err != nil {
		t.Fatalf("unperturbed probe failed: %v", err)
	}
	if _, hasAt := sent["at"]; hasAt {
		t.Fatalf("probes-only debug should omit at: %v", sent)
	}
	if _, hasScript := sent["script"]; hasScript {
		t.Fatalf("probes-only debug should omit script: %v", sent)
	}
	wantProbes := `["raft.go:42 term state","raft.go:50 votedFor"]`
	if got := string(must(json.Marshal(sent["probes"]))); got != wantProbes {
		t.Fatalf("probes: sent %s, want %s", got, wantProbes)
	}
	if sent["probe_bin"] != "/usr/local/bin/raft" {
		t.Fatalf("probe_bin: sent %v", sent["probe_bin"])
	}
	for _, wantLine := range []string{
		"probes (fp=cafe1234, unperturbed):",
		"  1.500000s  raft.go:42  state=leader term=5",
		"  2.250000s  raft.go:50  votedFor=2",
	} {
		if !strings.Contains(out.String(), wantLine) {
			t.Fatalf("unperturbed output lacks %q:\n%s", wantLine, out.String())
		}
	}

	// Control characters (ANSI ESC, OSC BEL, C1 CSI, CR/LF/NUL) in probe output are escaped.
	resultBody = `{"schema":"result-v1","outcome":"debugged","probe_fp":"cafe\u001b[31m","probes_truncated":false,"probes":[{"vtime_ns":1000000000,"file":"raft\u001b[2J.go","line":42,"values":{"k\u0007":"\u001b]0;pwn\u0007\u009b31mhi\r\nfake\u0000"}}]}`
	out.Reset()
	if err := dstCmd(context.Background(), client, []string{"debug", "fnd_1", "-probe", "raft.go:42 k"}, &out); err != nil {
		t.Fatalf("sanitized probe failed: %v", err)
	}
	for _, r := range out.String() {
		if (r < 0x20 && r != '\n') || r == 0x7f || (r >= 0x80 && r <= 0x9f) {
			t.Fatalf("raw control char U+%04X leaked into probe output:\n%q", r, out.String())
		}
	}
	if !strings.Contains(out.String(), `\x1b[2J.go:42`) || !strings.Contains(out.String(), `\x1b]0;pwn\x07\x9b31mhi\x0d\x0afake\x00`) {
		t.Fatalf("expected escaped control chars in probe output:\n%s", out.String())
	}

	// Perturbed run: prints perturbed reason, prints ZERO probe hits (even if present), and returns non-zero error.
	resultBody = `{"schema":"result-v1","outcome":"perturbed","reason":"probe run fingerprint deadbeef != finding fingerprint cafe1234","probe_fp":"deadbeef","probes":[{"vtime_ns":1000000000,"file":"raft.go","line":42,"values":{"secret":999}}]}`
	out.Reset()
	err = dstCmd(context.Background(), client, []string{"debug", "fnd_1", "-probe", "raft.go:42 term"}, &out)
	if err == nil || !strings.Contains(err.Error(), "perturbed:") {
		t.Fatalf("perturbed run must return error, got: %v", err)
	}
	if !strings.Contains(out.String(), "perturbed: probe run fingerprint deadbeef != finding fingerprint cafe1234") {
		t.Fatalf("perturbed output missing reason:\n%s", out.String())
	}
	if strings.Contains(out.String(), "raft.go:42") || strings.Contains(out.String(), "secret") || strings.Contains(out.String(), "unperturbed") {
		t.Fatalf("perturbed output must print ZERO probe hits:\n%s", out.String())
	}

	// Error outcome: never prints "unperturbed" or any probe hits.
	resultBody = `{"schema":"result-v1","outcome":"error","reason":"probe run produced no probes.jsonl; probe output discarded","probe_fp":"cafe1234","probes":[]}`
	out.Reset()
	if err := dstCmd(context.Background(), client, []string{"debug", "fnd_1", "-probe", "raft.go:42 term"}, &out); err != nil {
		t.Fatalf("error outcome print failed: %v", err)
	}
	if strings.Contains(out.String(), "unperturbed") {
		t.Fatalf("error outcome must not print unperturbed:\n%s", out.String())
	}

	// -probe-bin without -probe refused.
	out.Reset()
	if err := dstCmd(context.Background(), client, []string{"debug", "fnd_1", "-at", "1s", "-probe-bin", "/app/bin", "--", "ps"}, &out); err == nil || !strings.Contains(err.Error(), "-probe-bin") {
		t.Fatalf("-probe-bin without -probe should fail: %v", err)
	}
}

func must(b []byte, err error) []byte {
	if err != nil {
		panic(err)
	}
	return b
}

// hunt -group sends group: true with the runner's own filter as the test, a
// plain hunt sends none, and a finding prints the tests that failed in it.
func TestDstGroupHuntAndItsFindingsTests(t *testing.T) {
	var bodies []map[string]any
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		if r.Method == http.MethodGet {
			_, _ = w.Write([]byte(`{"finding":"fnd_1","status":"open","test":"--filter TxTests","error":"T.Malformed_list(1): Expected: 1 But was: 2","tests_failed":["T.Malformed_list(1)","T.Trailing_byte(2)"],"jobs":[]}`))
			return
		}
		var in map[string]any
		_ = json.NewDecoder(r.Body).Decode(&in)
		bodies = append(bodies, in)
		_, _ = w.Write([]byte(`{"job":"job_2","kind":"hunt","state":"waiting","max_simulation_hours":2.33}`))
	}))
	defer srv.Close()
	login, err := api.NewClient(srv.URL, "acme", api.Token("gho"), nil)
	if err != nil {
		t.Fatal(err)
	}
	var out bytes.Buffer
	// (a test that starts with "-" comes after --, as flags end there)
	for _, args := range [][]string{{"hunt", "img_abc", "FullyQualifiedName~TxTests", "-group"}, {"hunt", "img_abc", "TestX"}, {"hunt", "-group", "img_abc", "--", "-run=^TestA$|^TestB$"}, {"hunt", "-vcpus", "4", "img_abc", "TestX"}} {
		if err := dstCmd(context.Background(), login, args, &out); err != nil {
			t.Fatalf("%v: %v", args, err)
		}
	}
	if len(bodies) != 4 || bodies[3]["vcpus"] != float64(4) || bodies[1]["vcpus"] != nil || bodies[0]["group"] != true || bodies[0]["test"] != "FullyQualifiedName~TxTests" || bodies[2]["group"] != true || bodies[2]["test"] != "-run=^TestA$|^TestB$" {
		t.Fatalf("sent %v", bodies)
	}
	if _, ok := bodies[1]["group"]; ok {
		t.Fatalf("a plain hunt sends no group: %v", bodies[1])
	}
	out.Reset()
	if err := dstCmd(context.Background(), login, []string{"finding", "fnd_1"}, &out); err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(out.String(), "tests failed: T.Malformed_list(1) T.Trailing_byte(2)") {
		t.Fatalf("printed %q", out.String())
	}
}

// causality sends its finding and size; status -wait of one that ended prints
// its curve and each jump's faults and log lines.
func TestDstCausalitySendsItsSizeAndPrintsTheCurve(t *testing.T) {
	var bodies []map[string]any
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		switch {
		case r.Method == http.MethodPost:
			var in map[string]any
			_ = json.NewDecoder(r.Body).Decode(&in)
			bodies = append(bodies, in)
			_, _ = w.Write([]byte(`{"job":"job_3","kind":"causality","state":"waiting","finding":"fnd_1","max_simulation_hours":16}`))
		case strings.HasSuffix(r.URL.Path, "/result"):
			_, _ = w.Write([]byte(`{"outcome":"analyzed","causality":{"points":[{"t":52,"runs":4,"failures":0},{"t":67.2,"runs":6,"failures":3},{"t":73.4,"runs":4,"failures":4}],` +
				`"jumps":[{"from_t":58.8,"to_t":73.4,"from_b":14500000000,"to_b":19000000000,"delta":1,"faults":[],"log_excerpt":"[ 60.1 s] node 2 joins\n[ 70.0 s] epoch 6"}],` +
				`"cost":{"probes":40,"core_hours":5.2,"budget_core_hours":16}}}`))
		default:
			_, _ = w.Write([]byte(`{"job":"job_3","kind":"causality","state":"done","outcome":"analyzed"}`))
		}
	}))
	defer srv.Close()
	login, err := api.NewClient(srv.URL, "acme", api.Token("gho"), nil)
	if err != nil {
		t.Fatal(err)
	}
	var out bytes.Buffer
	if err := dstCmd(context.Background(), login, []string{"causality", "fnd_1", "-points", "16", "-runs", "8", "-simulation-hours", "8"}, &out); err != nil {
		t.Fatal(err)
	}
	if err := dstCmd(context.Background(), login, []string{"causality", "fnd_1"}, &out); err != nil {
		t.Fatal(err)
	}
	b := bodies[0]
	if len(bodies) != 2 || b["kind"] != "causality" || b["finding"] != "fnd_1" || b["points"] != 16.0 || b["runs"] != 8.0 || b["budget_simulation_hours"] != 8.0 {
		t.Fatalf("sent %v", bodies)
	}
	if _, ok := bodies[1]["points"]; ok {
		t.Fatalf("no -points sends none (the service's default): %v", bodies[1])
	}
	out.Reset()
	if err := dstCmd(context.Background(), login, []string{"status", "job_3", "-wait"}, &out); err != nil {
		t.Fatal(err)
	}
	for _, want := range []string{"67.2 s  3/6", "Jump +1.00 between 58.8 s and 73.4 s (guest branches 14500000000 to 19000000000)", "no fault in this window", "| [ 60.1 s] node 2 joins", "40 probes, 2.6 simulation-hours of a 8 budget."} {
		if !strings.Contains(out.String(), want) {
			t.Fatalf("missing %q in:\n%s", want, out.String())
		}
	}
}

// A services.yaml job's status names the faults that landed on each service.
func TestServicesLineInWords(t *testing.T) {
	m := map[string]any{
		"services":          []any{"n1", "n2"},
		"services_landed":   map[string]any{"n1": map[string]any{"kills": 2.0, "restarts": 2.0, "partitions": 1.0, "power_losses": 1.0}, "n2": map[string]any{}},
		"clock_unavailable": []any{"n2"},
	}
	want := "  services: n1 (2 kills, 2 restarts, 1 partitions, 1 power losses); n2 (no faults)  no clock steps for [n2] (Go or static binaries)"
	if got := servicesLine(m); got != want {
		t.Fatalf("got  %q\nwant %q", got, want)
	}
	m["clock_unavailable_why"] = map[string]any{"n2": "go binary"}
	if got := servicesLine(m); !strings.HasSuffix(got, "no clock steps for n2 (go binary)") {
		t.Fatalf("with fsvc's reason: %q", got)
	}
	if got := servicesLine(map[string]any{"services_error": "services.yaml: n3: no run"}); got != "  SERVICES: services.yaml: n3: no run" {
		t.Fatal(got)
	}
	if servicesLine(map[string]any{}) != "" {
		t.Fatal("a job without services")
	}
}

func TestExercisedLineInWords(t *testing.T) {
	m := map[string]any{"exercised": map[string]any{"schedules": 1882.0, "faults_drawn": 21512.0, "faults_landed": 9751.0, "distinct_fingerprints_min": 440.0, "failed_blind": 23.0, "failed_natively": false}}
	want := "  exercised: 1882 schedules, 9751 of 21512 faults landed in the test, at least 440 distinct outcomes, 23 failed from timing alone; never failed with no fault"
	if got := exercisedLine(m); got != want {
		t.Fatalf("%q", got)
	}
	if got := exercisedLine(map[string]any{"exercised": map[string]any{"schedules": 40.0, "faults_drawn": 300.0, "faults_landed": 0.0}}); got != "  exercised: 40 schedules, 0 of 300 faults landed in the test" {
		t.Fatalf("%q", got)
	}
	if got := exercisedLine(map[string]any{"exercised": map[string]any{"schedules": 0.0}}); got != "  exercised: 0 schedules" {
		t.Fatalf("%q", got)
	}
	if got := exercisedLine(map[string]any{"exercised": map[string]any{"schedules": 46.0, "failures": 0.0}}); got != "  exercised: 46 schedules, 0 failed" {
		t.Fatalf("%q", got)
	}
	if exercisedLine(map[string]any{}) != "" {
		t.Fatal("no exercised: no line")
	}
	if got := exercisedLine(map[string]any{"exercised": map[string]any{"failures": 0.0}}); got != "" {
		t.Fatalf("no schedules: %q", got)
	}
}

// fplus dst codemode: the command that adds code mode to Claude Code with
// the environment's token, or a fresh one only with -new-token (each bare run
// had made another live token), then the template to ask for.
func TestDstCodemodeQuickstart(t *testing.T) {
	var posted map[string]any
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodPost || r.URL.Path != "/v1/dst/teams/acme/tokens" {
			w.WriteHeader(http.StatusNotFound)
			return
		}
		_ = json.NewDecoder(r.Body).Decode(&posted)
		_, _ = w.Write([]byte(`{"token":"dstt_fresh","name":"codemode","expires_at":"2026-12-25T00:00:00Z"}`))
	}))
	defer srv.Close()
	client, err := api.NewClient(srv.URL, "acme", api.Token("t"), nil)
	if err != nil {
		t.Fatal(err)
	}
	t.Setenv("EXFUN_DST_TOKEN", "")
	var out bytes.Buffer
	if err := dstCmd(context.Background(), client, []string{"codemode"}, &out); err != nil || posted != nil || !strings.Contains(out.String(), "Bearer $EXFUN_DST_TOKEN") || !strings.Contains(out.String(), "-new-token") {
		t.Fatalf("bare codemode makes no token: %v %v %s", err, posted, out.String())
	}
	out.Reset()
	if err := dstCmd(context.Background(), client, []string{"codemode", "-new-token"}, &out); err != nil {
		t.Fatal(err)
	}
	if name, _ := posted["name"].(string); !strings.HasPrefix(name, "codemode-") || posted["days"] != 30.0 {
		t.Fatalf("token asked: %v", posted)
	}
	for _, want := range []string{`claude mcp add --transport http fplus-dst https://mcp.agentic.gdn/mcp/acme --header "Authorization: Bearer dstt_fresh"`, `{"template": "dst-dashboard"}`} {
		if !strings.Contains(out.String(), want) {
			t.Fatalf("missing %q in:\n%s", want, out.String())
		}
	}
	// With a token in the environment, no new one is made.
	posted = nil
	t.Setenv("EXFUN_DST_TOKEN", "dstt_env")
	out.Reset()
	if err := dstCmd(context.Background(), client, []string{"codemode"}, &out); err != nil || posted != nil || !strings.Contains(out.String(), "Bearer dstt_env") {
		t.Fatalf("%v %v %s", err, posted, out.String())
	}
}

// A job and a finding print their names first, their IDs beside them; a
// submit sends -name; a name stands in for an ID in a path.
func TestDstNamesFirst(t *testing.T) {
	var posted map[string]any
	var paths []string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		paths = append(paths, r.URL.EscapedPath())
		switch {
		case r.Method == http.MethodPost && r.URL.Path == "/v1/dst/teams/acme/jobs":
			_ = json.NewDecoder(r.Body).Decode(&posted)
			_, _ = w.Write([]byte(`{"name":"nightly","job":"job_00000000000000000001","kind":"hunt","state":"waiting","max_simulation_hours":2}`))
		case r.URL.Path == "/v1/dst/teams/acme/jobs/hunt can-restart #2":
			_, _ = w.Write([]byte(`{"name":"hunt can-restart #2","job":"job_00000000000000000002","kind":"hunt","state":"done","outcome":"found"}`))
		case r.URL.Path == "/v1/dst/teams/acme/findings":
			_, _ = w.Write([]byte(`{"findings":[{"name":"can-restart d5c853","finding":"fnd_00000000000000000003","status":"open","test":"T"}]}`))
		default:
			w.WriteHeader(http.StatusNotFound)
		}
	}))
	defer srv.Close()
	client, err := api.NewClient(srv.URL, "acme", api.Token("t"), nil)
	if err != nil {
		t.Fatal(err)
	}
	run := func(args ...string) string {
		var out bytes.Buffer
		if err := dstCmd(context.Background(), client, args, &out); err != nil {
			t.Fatalf("%v: %v", args, err)
		}
		return out.String()
	}
	if got := run("status", "hunt can-restart #2"); !strings.HasPrefix(got, "hunt can-restart #2 (job_00000000000000000002)  done") {
		t.Fatalf("status: %q", got)
	}
	if !slices.Contains(paths, "/v1/dst/teams/acme/jobs/hunt%20can-restart%20%232") {
		t.Fatalf("the name goes escaped in the path: %v", paths)
	}
	if got := run("findings"); !strings.HasPrefix(got, "can-restart d5c853 (fnd_00000000000000000003)  open") {
		t.Fatalf("findings: %q", got)
	}
	run("hunt", "img_1", "T", "-name", "nightly")
	if posted["name"] != "nightly" {
		t.Fatalf("posted: %v", posted)
	}
}

// stop -test matches a test's exact full ID only (no short name, no other
// test labelled alike), lists what it matches, and stops at once only one
// job of the caller's own: more than one, or another's, needs -yes. stop
// JOB says what it stopped.
func TestDstStop(t *testing.T) {
	var stopped []string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch {
		case r.Method == http.MethodGet && r.URL.Path == "/v1/dst/teams/acme/jobs":
			_, _ = w.Write([]byte(`{"jobs":[
{"job":"job_1","name":"hunt can-restart #2","test":"tests::sync::can_restart","state":"running","mine":true},
{"job":"job_2","name":"hunt can-restart #1","test":"tests::sync::can_restart","state":"done","mine":true},
{"job":"job_3","name":"check script #1","test":"script","state":"waiting","mine":true},
{"job":"job_4","name":"check script #2","test":"script","state":"waiting","mine":false,"login":"w3"},
{"job":"job_5","name":"check mine #1","test":"mine","state":"waiting","mine":true},
{"job":"job_6","name":"check mine #2","test":"mine","state":"running","mine":true}]}`))
		case r.Method == http.MethodPost && strings.HasSuffix(r.URL.Path, "/stop"):
			id := strings.Split(r.URL.Path, "/")[6]
			stopped = append(stopped, id)
			_, _ = w.Write([]byte(`{"job":"` + id + `","name":"hunt x #1","state":"done"}`))
		default:
			w.WriteHeader(http.StatusNotFound)
		}
	}))
	defer srv.Close()
	client, err := api.NewClient(srv.URL, "acme", api.Token("t"), nil)
	if err != nil {
		t.Fatal(err)
	}
	run := func(args ...string) (string, error) {
		stopped = nil
		var out bytes.Buffer
		err := dstCmd(context.Background(), client, append([]string{"stop"}, args...), &out)
		return out.String(), err
	}
	if out, err := run("job_9"); err != nil || out != "Stopped hunt x #1 (job_9).\n" || strings.Join(stopped, ",") != "job_9" {
		t.Fatalf("stop JOB: %v %q %v", err, out, stopped)
	}
	if out, err := run("-test", "tests::sync::can_restart"); err != nil || strings.Join(stopped, ",") != "job_1" || !strings.Contains(out, "Stopped hunt can-restart #2 (job_1).") {
		t.Fatalf("%v %v %s", err, stopped, out)
	}
	if out, err := run("-test", "can-restart"); err != nil || stopped != nil || !strings.Contains(out, "No waiting or running job of can-restart") {
		t.Fatalf("a short name matches nothing: %v %v %s", err, stopped, out)
	}
	out, err := run("-test", "script")
	if err == nil || stopped != nil || !strings.Contains(out, "2 waiting or running job(s) of script") || !strings.Contains(out, "(not yours: w3)") || !strings.Contains(err.Error(), "1 not made with your token") {
		t.Fatalf("another's job needs -yes: %v %v %s", err, stopped, out)
	}
	if _, err := run("-test", "mine"); err == nil || stopped != nil {
		t.Fatalf("two of one's own need -yes: %v %v", err, stopped)
	}
	if _, err := run("-test", "script", "-yes"); err != nil || strings.Join(stopped, ",") != "job_3,job_4" {
		t.Fatalf("-yes: %v %v", err, stopped)
	}
	if _, err := run(); err == nil || !strings.Contains(err.Error(), "usage: fplus dst stop JOB") {
		t.Fatal(err)
	}
}

// fplus dst feedback sends the text, kind, job and a file with fplus's
// version and the command, and prints the acknowledgement with its ID.
func TestDstFeedbackSendsItsContextAndPrintsTheID(t *testing.T) {
	var got map[string]any
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		if r.Method == http.MethodPost && r.URL.Path == "/v1/dst/teams/acme/feedback" {
			_ = json.NewDecoder(r.Body).Decode(&got)
			_, _ = w.Write([]byte(`{"id":"fb_1","received_at":"2026-11-25T18:00:00Z","message":"thanks: we read every one; ID fb_1"}`))
			return
		}
		_, _ = w.Write([]byte(`{"feedback":[{"id":"fb_1","received_at":"2026-11-25T18:00:00Z","kind":"missing","text":"t","reply":"soon","replied_at":"2026-11-25T19:00:00Z"}]}`))
	}))
	defer srv.Close()
	client, err := api.NewClient(srv.URL, "acme", api.Token("gho"), nil)
	if err != nil {
		t.Fatal(err)
	}
	note := filepath.Join(t.TempDir(), "notes.txt")
	_ = os.WriteFile(note, []byte("slow test"), 0o644)
	var out bytes.Buffer
	if err := dstCmd(context.Background(), client, []string{"feedback", "-kind", "missing", "-job", "job_a", "-file", note, "a per-test timeout"}, &out); err != nil {
		t.Fatal(err)
	}
	ctx, _ := got["context"].(map[string]any)
	file, _ := got["file"].(map[string]any)
	if got["text"] != "a per-test timeout" || got["kind"] != "missing" || got["job"] != "job_a" || got["source"] != "cli" || file["name"] != "notes.txt" || file["content"] != "slow test" || !strings.HasPrefix(ctx["fplus_version"].(string), "fplus") || !strings.HasPrefix(ctx["command"].(string), "fplus dst feedback") {
		t.Fatalf("sent %v", got)
	}
	if !strings.Contains(out.String(), "ID fb_1") {
		t.Fatalf("printed %q", out.String())
	}
	out.Reset()
	if err := dstCmd(context.Background(), client, []string{"feedback", "list"}, &out); err != nil || !strings.Contains(out.String(), "our reply") {
		t.Fatalf("list: %v %q", err, out.String())
	}
}

// Help and usage need no tenant: on a machine with no fplus set up, they
// are answered (help exits 0), and a command that calls the server says why it can't.
func TestDstHelpNeedsNoTenant(t *testing.T) {
	t.Setenv("HOME", t.TempDir())
	t.Setenv("XDG_CONFIG_HOME", "")
	t.Setenv("EXFUN_DST_TOKEN", "")
	// Asked for, help is a success (agents take a nonzero exit as failure);
	// usage after a wrong invocation stays an error.
	for _, args := range [][]string{{"hypo", "help"}, {"hunt", "-h"}} {
		if err := dstRun(context.Background(), args, ""); err != nil {
			t.Fatalf("%v: %v", args, err)
		}
	}
	for _, args := range [][]string{{"hypo"}, {"hunt"}} {
		if err := dstRun(context.Background(), args, ""); err == nil || !strings.Contains(err.Error(), "usage: fplus dst") {
			t.Fatalf("%v: %v", args, err)
		}
	}
	if err := dstRun(context.Background(), []string{"jobs"}, ""); err == nil || !strings.Contains(err.Error(), "not set up on this machine") {
		t.Fatal(err)
	}
}

func TestDstHelpListsAcceptedFlags(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		t.Errorf("help made a request: %s", r.URL.Path)
		w.WriteHeader(http.StatusBadRequest)
	}))
	defer srv.Close()
	t.Setenv("EXFUN_SERVER", srv.URL)
	t.Setenv("HOME", t.TempDir())
	t.Setenv("XDG_CONFIG_HOME", "")
	t.Setenv("EXFUN_DST_TOKEN", "")
	for _, c := range []struct {
		cmd  string
		want []string
	}{
		{"report", []string{"since", "team"}},
		{"share", []string{"list", "revoke", "team"}},
		{"replay", []string{"budget", "team"}},
		{"debug", []string{"o", "team"}},
		{"status", []string{"team"}},
		{"sample", []string{"json"}},
	} {
		t.Run(c.cmd, func(t *testing.T) {
			f, err := os.CreateTemp(t.TempDir(), "help")
			if err != nil {
				t.Fatal(err)
			}
			defer func() { _ = f.Close() }()
			old := os.Stderr
			os.Stderr = f
			defer func() { os.Stderr = old }()
			if err := Run(context.Background(), []string{"dst", c.cmd, "-h"}); err != nil {
				t.Fatal(err)
			}
			b, err := os.ReadFile(f.Name())
			if err != nil {
				t.Fatal(err)
			}
			for _, flag := range c.want {
				if !regexp.MustCompile(`(?m)^  -` + flag + `(?:[ \t]|$)`).Match(b) {
					t.Errorf("help lacks -%s: %s", flag, b)
				}
			}
		})
	}
}

func TestDstAdvancedArgumentCountUsage(t *testing.T) {
	client, err := api.NewClient("http://fplus.invalid", "acme", api.Token(""), nil)
	if err != nil {
		t.Fatal(err)
	}
	for _, c := range []struct {
		args []string
		want string
	}{
		{[]string{"check", "img_1"}, "check IMAGE TEST"},
		{[]string{"debug"}, "debug FINDING"},
		{[]string{"team"}, "team create"},
		{[]string{"team", "use"}, "team use NAME"},
		{[]string{"skills"}, "skills install"},
		{[]string{"causality"}, "causality FINDING"},
	} {
		err := dstCmd(context.Background(), client, c.args, io.Discard)
		if err == nil || !strings.Contains(err.Error(), c.want) {
			t.Errorf("%v: want usage containing %q, got %v", c.args, c.want, err)
		}
	}
}

func TestDstSampleJSON(t *testing.T) {
	const body = `{"repo":"r","test":"T","failure":"f","extra":"preserved"}`
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/v1/dst/sample" || r.Header.Get("authorization") != "" {
			t.Errorf("unexpected sample request: %s", r.URL.Path)
		}
		_, _ = io.WriteString(w, body)
	}))
	defer srv.Close()
	t.Setenv("EXFUN_SERVER", srv.URL)
	t.Setenv("EXFUN_DST_TOKEN", "")
	var err error
	out := printed(t, func() { err = Run(context.Background(), []string{"dst", "sample", "-json"}) })
	if err != nil || strings.TrimSpace(out) != body {
		t.Fatalf("sample -json: %v %q", err, out)
	}
}

func TestDstHoistTeamEquals(t *testing.T) {
	for _, c := range []struct {
		in, want string
	}{
		{"-team=acme dst jobs", "dst jobs -team acme"},
		{"dst --team=acme jobs", "dst jobs -team acme"},
		{"dst -team=acme debug F -- cmd -team=other", "dst debug F -team acme -- cmd -team=other"},
		{"dst jobs -team=acme", "dst jobs -team=acme"},
	} {
		_, got := HoistGlobals(strings.Fields(c.in))
		if strings.Join(got, " ") != c.want {
			t.Errorf("%s: got %v, want %s", c.in, got, c.want)
		}
	}
}

// A subcommand's -h shows its own flags: those whose help names it, and
// those that name no command.
func TestFlagFor(t *testing.T) {
	for _, c := range []struct {
		usage, cmd string
		want       bool
	}{
		{"hunt, fixcheck: minutes of search", "hunt", true},
		{"hunt, fixcheck: minutes of search", "stop", false},
		{"print the API's answer as it came", "stop", true},
		{"debug: a file to bring back; feedback: a text file to attach", "feedback", true},
		{"image push: the commit it was built from", "image push", true},
		{"image push: the commit it was built from", "hunt", false},
		{"a submit: the job's name", "replay", true},
		{"stop -test: stop them all", "stop", true},
	} {
		if got := flagFor(c.usage, c.cmd); got != c.want {
			t.Errorf("flagFor(%q, %q) = %v", c.usage, c.cmd, got)
		}
	}
}

// Each submit shows the team's spend caps; fplus dst caps reads and sets them.
func TestCapsLine(t *testing.T) {
	if got := capsLine(map[string]any{"daily_usd": 25.0, "job_usd": 10.0, "today_usd": 3.5}); got != "Spend caps: $3.50 of the team's $25.00 daily cap spent or held today; $10.00 per job." {
		t.Fatal(got)
	}
	if got := capsLine(map[string]any{"daily_usd": nil, "job_usd": nil}); !strings.Contains(got, "none") {
		t.Fatal(got)
	}
	if capsLine(nil) != "" || capValue(0) != nil || capValue(25) != 25.0 {
		t.Fatal("caps values")
	}
}

// fixcheck -proof submits the fix check, then makes its proof link at once (it fills in when the check ends), with
// the cause and the diff; without -proof it makes none.
func TestDstFixcheckProof(t *testing.T) {
	var paths []string
	var report, submitted map[string]any
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		paths = append(paths, r.URL.Path)
		w.Header().Set("Content-Type", "application/json")
		if strings.HasSuffix(r.URL.Path, "/report") {
			_ = json.NewDecoder(r.Body).Decode(&report)
			_, _ = w.Write([]byte(`{"report":"abc","url":"https://exfun.app/r/abc","finding":"fnd_1","job":"job_2"}`))
			return
		}
		_ = json.NewDecoder(r.Body).Decode(&submitted)
		_, _ = w.Write([]byte(`{"job":"job_2","kind":"fixcheck","state":"waiting","finding":"fnd_1"}`))
	}))
	defer srv.Close()
	client, err := api.NewClient(srv.URL, "acme", api.Token("t"), nil)
	if err != nil {
		t.Fatal(err)
	}
	patch := filepath.Join(t.TempDir(), "fix.diff")
	if err := os.WriteFile(patch, []byte("+fixed\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	var out bytes.Buffer
	if err := dstCmd(context.Background(), client, []string{"fixcheck", "fnd_1", "img_abc", "-proof", "-cause", "a stall outlives the lease", "-patch", patch}, &out); err != nil {
		t.Fatal(err)
	}
	if len(paths) != 2 || !strings.HasSuffix(paths[1], "/findings/fnd_1/report") || report["job"] != "job_2" || report["cause"] != "a stall outlives the lease" || report["patch"] != "+fixed\n" || submitted["patch"] != "+fixed\n" {
		t.Fatalf("paths %v, report %v", paths, report)
	}
	if !strings.Contains(out.String(), "Proof: https://exfun.app/r/abc") {
		t.Fatalf("output:\n%s", out.String())
	}
	paths = nil
	if err := dstCmd(context.Background(), client, []string{"fixcheck", "fnd_1", "img_abc", "-patch", patch}, &out); err != nil || len(paths) != 1 {
		t.Fatalf("without -proof: %v %v", err, paths)
	}
	if err := dstCmd(context.Background(), client, []string{"fixcheck", "fnd_1"}, &out); err == nil {
		t.Fatal("fixcheck FINDING alone, with no image and no -build, is refused")
	}
}

func TestDstFixcheckRefusesMissingDiffBeforeHTTP(t *testing.T) {
	srvCalls := 0
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		srvCalls++
		_, _ = w.Write([]byte(`{"job":"job_2"}`))
	}))
	defer srv.Close()
	client, err := api.NewClient(srv.URL, "acme", api.Token("t"), nil)
	if err != nil {
		t.Fatal(err)
	}
	old, err := os.Getwd()
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = os.Chdir(old) })

	nonRepo := t.TempDir()
	if err := os.Chdir(nonRepo); err != nil {
		t.Fatal(err)
	}
	var out bytes.Buffer
	err = dstCmd(context.Background(), client, []string{"fixcheck", "fnd_real", "img_abc", "-proof"}, &out)
	if err == nil || !strings.Contains(err.Error(), `dst fixcheck fnd_real: no diff of the fix: this folder is not a git checkout`) || strings.HasPrefix(err.Error(), "fplus") || srvCalls != 0 {
		t.Fatalf("non-repo: err=%v calls=%d", err, srvCalls)
	}

	repo := filepath.Join(t.TempDir(), "repo")
	if err := os.Mkdir(repo, 0o755); err != nil {
		t.Fatal(err)
	}
	git := func(args ...string) {
		t.Helper()
		cmd := exec.Command("git", append([]string{"-C", repo}, args...)...)
		if b, err := cmd.CombinedOutput(); err != nil {
			t.Fatalf("git %v: %v: %s", args, err, b)
		}
	}
	git("init")
	git("config", "user.email", "test@example.com")
	git("config", "user.name", "Test")
	if err := os.WriteFile(filepath.Join(repo, "file.txt"), []byte("original\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	git("add", "file.txt")
	git("commit", "-m", "initial")
	if err := os.Chdir(repo); err != nil {
		t.Fatal(err)
	}
	out.Reset()
	err = dstCmd(context.Background(), client, []string{"fixcheck", "fnd_real", "img_abc"}, &out)
	// The finding's commit is looked up first (its image's), so reads may come before the refusal; no submit does.
	if err == nil || !strings.Contains(err.Error(), "dst fixcheck fnd_real: no diff of the fix: nothing changed in this checkout since the commit the finding was found on") || strings.HasPrefix(err.Error(), "fplus") || srvCalls > 2 {
		t.Fatalf("clean checkout: err=%v calls=%d", err, srvCalls)
	}
	// Only the harness changed (verify.sh): refused with why a fix check can't prove it, not "nothing changed".
	if err := os.MkdirAll(filepath.Join(repo, ".fplus", "environment"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(repo, ".fplus", "environment", "verify.sh"), []byte("exec setpriv go test\n"), 0o755); err != nil {
		t.Fatal(err)
	}
	out.Reset()
	err = dstCmd(context.Background(), client, []string{"fixcheck", "fnd_real", "img_abc", "-proof"}, &out)
	if err == nil || !strings.Contains(err.Error(), "the only change is under .fplus/, and a change under .fplus/ is the test's harness") || srvCalls > 4 {
		t.Fatalf("harness only: err=%v calls=%d", err, srvCalls)
	}
}

func TestDstStatusReceipt(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_, _ = w.Write([]byte(`{"job":"job_2","kind":"fixcheck","state":"done","outcome":"withdrawn","verdict":"REOPENED","verdict_reasons":["first reason","second reason"],"void":true,"exercised":{"schedules":0}}`))
	}))
	defer srv.Close()
	client, err := api.NewClient(srv.URL, "acme", api.Token("t"), nil)
	if err != nil {
		t.Fatal(err)
	}
	var out bytes.Buffer
	if err := dstCmd(context.Background(), client, []string{"status", "job_2"}, &out); err != nil {
		t.Fatal(err)
	}
	for _, want := range []string{"outcome: withdrawn  verdict: REOPENED", "WHY: first reason; second reason", "exercised: 0 schedules"} {
		if !strings.Contains(out.String(), want) {
			t.Fatalf("missing %q: %s", want, out.String())
		}
	}
	if strings.Contains(out.String(), "VOID:") || strings.Contains(out.String(), "EXERCISED NOTHING") {
		t.Fatal(out.String())
	}
}

// stop refuses to stop a running hunt that has seen failures (a stopped hunt files none) unless -yes.
func TestDstStopKeepsAHuntWithFailures(t *testing.T) {
	stopped := 0
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		if strings.HasSuffix(r.URL.Path, "/stop") {
			stopped++
		}
		_, _ = w.Write([]byte(`{"job":"job_1","kind":"hunt","state":"running","progress":{"schedules":40,"failures":28}}`))
	}))
	defer srv.Close()
	client, err := api.NewClient(srv.URL, "acme", api.Token("t"), nil)
	if err != nil {
		t.Fatal(err)
	}
	var out bytes.Buffer
	if err := dstCmd(context.Background(), client, []string{"stop", "job_1"}, &out); err == nil || !strings.Contains(err.Error(), "files no finding") || stopped != 0 {
		t.Fatalf("err %v, stopped %d", err, stopped)
	}
	if err := dstCmd(context.Background(), client, []string{"stop", "job_1", "-yes"}, &out); err != nil || stopped != 1 {
		t.Fatalf("-yes: err %v, stopped %d", err, stopped)
	}
}

// A services hunt that landed partitions never says network did not run.
func TestPartitionsLandedHidesNetworkNotRun(t *testing.T) {
	if !partitionsLanded(map[string]any{"n1": map[string]any{"partitions": 2.0}}) || partitionsLanded(map[string]any{"n1": map[string]any{"kills": 1.0}}) || partitionsLanded(nil) {
		t.Fatal("partitionsLanded")
	}
}

// A running hunt's first failure shows in its status line, provisional, with its test and error.
func TestFirstFailureLine(t *testing.T) {
	m := map[string]any{"progress": map[string]any{"first_failure": map[string]any{"provisional_id": "p1", "arm": "flake-repro", "test": "TestRaft_LeaderFail", "error": "raft_test.go:797: err: node is not the leader", "seen_at": 1.764e9}}}
	l := firstFailureLine(m)
	for _, want := range []string{"FIRST FAILURE (provisional p1, seen ", "arm flake-repro", "TestRaft_LeaderFail: raft_test.go:797", "-stop-at-first ends here"} {
		if !strings.Contains(l, want) {
			t.Fatalf("%q lacks %q", l, want)
		}
	}
	if firstFailureLine(map[string]any{}) != "" {
		t.Fatal("none without one")
	}
}

// replay -schedule sends the schedule to replay: found (the finding's found schedule) or a literal line; none: the
// smallest, as before.
func TestDstReplaySchedule(t *testing.T) {
	var bodies []map[string]any
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var b map[string]any
		_ = json.NewDecoder(r.Body).Decode(&b)
		bodies = append(bodies, b)
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{"job":"job_1","kind":"replay","state":"waiting","finding":"fnd_1"}`))
	}))
	defer srv.Close()
	login, err := api.NewClient(srv.URL, "acme", api.Token("gho"), nil)
	if err != nil {
		t.Fatal(err)
	}
	for _, args := range [][]string{{"replay", "fnd_1"}, {"replay", "fnd_1", "-schedule", "found"}, {"replay", "fnd_1", "-schedule", "stx=1:500 | run"}} {
		if err := dstCmd(context.Background(), login, args, io.Discard); err != nil {
			t.Fatalf("%v: %v", args, err)
		}
	}
	got := []any{bodies[0]["schedule"], bodies[1]["schedule"], bodies[2]["schedule"]}
	if want := []any{nil, "found", "stx=1:500 | run"}; !reflect.DeepEqual(got, want) {
		t.Fatalf("schedules %v, want %v", got, want)
	}
}

func TestDstReplayImageReconfirms(t *testing.T) {
	var calls int
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		calls++
		var body map[string]any
		_ = json.NewDecoder(r.Body).Decode(&body)
		if body["kind"] != "fixcheck" || body["finding"] != "fnd_1" || body["image"] != "img_0123456789ab" || body["reconfirm"] != true || body["job"] != "job_9" || body["budget_min"] != float64(30) {
			t.Errorf("body: %v", body)
		}
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{"job":"job_1","kind":"fixcheck","state":"waiting"}`))
	}))
	defer srv.Close()
	client, err := api.NewClient(srv.URL, "acme", api.Token("gho"), nil)
	if err != nil {
		t.Fatal(err)
	}
	if err := dstCmd(context.Background(), client, []string{"replay", "fnd_1", "-image", "img_0123456789ab", "-job", "job_9", "-budget", "30m"}, io.Discard); err != nil {
		t.Fatal(err)
	}
	if calls != 1 {
		t.Fatalf("HTTP calls: %d", calls)
	}
	err = dstCmd(context.Background(), client, []string{"replay", "fnd_1", "-image", "img_0123456789ab", "-schedule", "found"}, io.Discard)
	if err == nil || err.Error() != "replay -image re-confirms by searching nearby schedules on that image; -schedule replays one exact schedule on the finding's own image: use one or the other" || calls != 1 {
		t.Fatalf("error %v, HTTP calls %d", err, calls)
	}
}

func TestNoTestsRan(t *testing.T) {
	for out, want := range map[string]bool{
		"testing: warning: no tests to run\nPASS\n": true,
		"collected 0 items\n":                       true,
		"Ran 0 tests in 0.000s\n":                   true,
		"--- PASS: TestX (0.01s)\nPASS\n":           false,
		"1 passing\n":                               false,
		"0 passing\n":                               true,
		"running 0 tests\n\ntest result: ok. 0 passed; 0 failed; 0 ignored\n":                        true,
		"running 0 tests\n\nrunning 0 tests\n\ntest result: ok. 0 passed; 0 failed\n":                true,
		"running 0 tests\n\nrunning 1 test\ntest foo::bar ... ok\n\nrunning 0 tests\n":               false,
		"running 1 test\ntest a ... ok\n\nDoc-tests mycrate\nrunning 0 tests\n":                      false,
		"running 0 tests\n\nrunning 12 tests\ntest a ... ok\ntest result: ok. 12 passed; 0 failed\n": false,
	} {
		if got := noTestsRan(out); got != want {
			t.Errorf("noTestsRan(%q) = %v, want %v", out, got, want)
		}
	}
}

// A test that ran and failed under push -check never keeps the image from f+ (scoreboard #6, F096: a real race read
// "fix the recipe before pushing"); a test that did not run still refuses.
func TestLocalCheckOutcome(t *testing.T) {
	warn, err := localCheckOutcome("TestX", 2, "panic: send on closed channel\nFAIL\n")
	if err != nil || !strings.Contains(warn, "pushing it anyway") || !strings.Contains(warn, "fails without faults") {
		t.Fatalf("a failing test: warn %q, err %v", warn, err)
	}
	for _, c := range []struct {
		code int
		out  string
	}{
		{127, ""},
		{126, ""},
		{0, "testing: warning: no tests to run\n"},
		{1, "collected 0 items\n"},
		{0, "running 0 tests\n\ntest result: ok. 0 passed; 0 failed\n"},
	} {
		if _, err := localCheckOutcome("TestX", c.code, c.out); err == nil {
			t.Errorf("exit %d %q: pushed, want a refusal", c.code, c.out)
		}
	}
	if warn, err := localCheckOutcome("TestX", 0, "--- PASS: TestX\n"); warn != "" || err != nil {
		t.Errorf("a pass: warn %q, err %v", warn, err)
	}
	// Multi-crate Rust workspace: sibling crates/doc-tests print `running 0 tests`,
	// while the target crate prints `running 1 test` -> MUST NOT be refused.
	if warn, err := localCheckOutcome("crate::test_ok", 0, "running 0 tests\nrunning 1 test\ntest test_ok ... ok\nrunning 0 tests\n"); warn != "" || err != nil {
		t.Errorf("multi-crate Rust pass: warn %q, err %v", warn, err)
	}
}

// A finding's whole ID without -team: f+ says its team (GET /v1/dst/findings/{id}) and the command runs there.
func TestDstFindingResolvesItsTeam(t *testing.T) {
	const id = "fnd_0123456789abcdef0123"
	var paths []string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		paths = append(paths, r.URL.Path)
		w.Header().Set("Content-Type", "application/json")
		if r.URL.Path == "/v1/dst/findings/"+id {
			_, _ = w.Write([]byte(`{"team":"agent-qa"}`))
			return
		}
		_, _ = w.Write([]byte(`{"finding":"` + id + `","status":"open","test":"T","jobs":[]}`))
	}))
	defer srv.Close()
	client, err := api.NewClient(srv.URL, "acme", api.Token("t"), nil)
	if err != nil {
		t.Fatal(err)
	}
	if err := dstCmd(context.Background(), client, []string{"finding", id}, io.Discard); err != nil {
		t.Fatal(err)
	}
	want := []string{"/v1/dst/findings/" + id, "/v1/dst/teams/agent-qa/findings/" + id}
	if strings.Join(paths, " ") != strings.Join(want, " ") {
		t.Fatalf("paths %v, want %v", paths, want)
	}
}

// fplus dst finding delete FINDING: DELETE findings/{f}, in its team (found by its whole ID without -team).
func TestDstFindingDelete(t *testing.T) {
	const id = "fnd_0123456789abcdef0123"
	var calls []string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		calls = append(calls, r.Method+" "+r.URL.Path)
		w.Header().Set("Content-Type", "application/json")
		if r.URL.Path == "/v1/dst/findings/"+id {
			_, _ = w.Write([]byte(`{"team":"acme"}`))
			return
		}
		_, _ = w.Write([]byte(`{"deleted":"` + id + `","job":"job_1","evidence":"its evidence is being deleted on our simulation hosts and in the archive"}`))
	}))
	defer srv.Close()
	client, err := api.NewClient(srv.URL, "acme", api.Token("t"), nil)
	if err != nil {
		t.Fatal(err)
	}
	var out bytes.Buffer
	if err := dstCmd(context.Background(), client, []string{"finding", "delete", id}, &out); err != nil {
		t.Fatal(err)
	}
	if calls[len(calls)-1] != "DELETE /v1/dst/teams/acme/findings/"+id || !strings.Contains(out.String(), "Deleted "+id) {
		t.Fatalf("calls %v out %q", calls, out.String())
	}
}

// An internal team's credits: not billed, its metered use, never "$<nil>" or a used-up grant (sims #2).
func TestDstCreditsInternal(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{"team":"fplus-x","internal":true,"billing":"none: an internal team holds and pays nothing","metered_usd":1.5,"metered_today_usd":0.25}`))
	}))
	defer srv.Close()
	client, err := api.NewClient(srv.URL, "fplus-x", api.Token("t"), nil)
	if err != nil {
		t.Fatal(err)
	}
	var out bytes.Buffer
	if err := dstCmd(context.Background(), client, []string{"credits"}, &out); err != nil {
		t.Fatal(err)
	}
	if got := out.String(); got != "Internal team: not billed; metered $0.25 today, $1.50 in 30 days.\n" || strings.Contains(got, "<nil>") {
		t.Fatalf("got %q", got)
	}
}

// An unbilled team's job: status shows its metered figure, not charged, never "$0".
func TestDstStatusMetered(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{"job":"job_1","kind":"hunt","state":"done","cost_usd":0,"metered_usd":0.25}`))
	}))
	defer srv.Close()
	client, err := api.NewClient(srv.URL, "agent-x", api.Token("t"), nil)
	if err != nil {
		t.Fatal(err)
	}
	var out bytes.Buffer
	if err := dstCmd(context.Background(), client, []string{"status", "job_1"}, &out); err != nil {
		t.Fatal(err)
	}
	if got := out.String(); !strings.Contains(got, "cost: metered $0.25, not charged") || strings.Contains(got, "cost: $0") {
		t.Fatalf("got %q", got)
	}
}

// A file that grows while it is pushed (podman save -o returned before the tar was whole) is refused, not
// recorded under a sha256 its parts don't have; each part sent is exactly its share of the size first read.
func TestSendImageRefusesAFileThatChanged(t *testing.T) {
	ctx := context.Background()
	file := filepath.Join(t.TempDir(), "image.tar")
	if err := os.WriteFile(file, make([]byte, api.ImagePart+5), 0o600); err != nil {
		t.Fatal(err)
	}
	var mu sync.Mutex
	lens := make([]int, 2)
	_, _, _, _, _, err := sendImage(ctx, file, "", "-", false, nil, func(_ context.Context, _ string, n int, b []byte) error {
		mu.Lock()
		lens[n] = len(b)
		mu.Unlock()
		if n == 0 { // the rest of the archive lands after the size and sha256 were read
			f, _ := os.OpenFile(file, os.O_APPEND|os.O_WRONLY, 0o600)
			_, _ = f.Write(make([]byte, 1000))
			_ = f.Close()
		}
		return nil
	})
	if err == nil || !strings.Contains(err.Error(), "changed while it was sent") {
		t.Fatalf("a file that grew was pushed: %v", err)
	}
	if len(lens) != 2 || lens[0] != api.ImagePart || lens[1] != 5 {
		t.Fatalf("part sizes %v, want %d and 5", lens, api.ImagePart)
	}
}

// A fix check the per-job cap bound says what a full verdict needs and how to raise the cap (fix-check width).
func TestDstStatusSaysWhatAFullVerdictNeeds(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{"job":"job_1","kind":"fixcheck","state":"done","needs":{"simulation_hours":40,"usd":10,"could_spend_simulation_hours":33.3,"confidence_at_cap":91,"raise":"raise the per-job cap (fplus dst caps -per-job N, signed in, or on the account page) and check again"}}`))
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
	if got := out.String(); !strings.Contains(got, "needs: 40 simulation-hours ($10) for a 95 % verdict; this check could spend 33.3 (about 91 % confidence)") || !strings.Contains(got, "fplus dst caps -per-job N") {
		t.Fatalf("%q", got)
	}
}

// team close asks for the team's name before it closes anything, then closes it (deletion after 30 days).
func TestDstTeamCloseConfirms(t *testing.T) {
	var posted map[string]any
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/v1/dst/teams/acme/close" {
			w.WriteHeader(http.StatusNotFound)
			return
		}
		posted = nil
		_ = json.NewDecoder(r.Body).Decode(&posted)
		w.Header().Set("Content-Type", "application/json")
		if posted["now"] == true {
			_, _ = w.Write([]byte(`{"team":"acme","purge_at":"2026-11-27T00:00:00Z","purged_at":"2026-11-27T00:00:00Z","deleted_now":["DST tokens"],"remains":"billing ledger, 35-day encrypted database backups, queued host/S3 purge"}`))
			return
		}
		_, _ = w.Write([]byte(`{"team":"acme","purge_at":"2026-12-27T00:00:00Z","deleted_now":[],"remains":"billing ledger, 35-day encrypted database backups, queued host/S3 purge"}`))
	}))
	defer srv.Close()
	client, err := api.NewClient(srv.URL, "acme", api.Token("t"), nil)
	if err != nil {
		t.Fatal(err)
	}
	var out bytes.Buffer
	if err := dstCmd(context.Background(), client, []string{"team", "close"}, &out); err != nil || posted != nil {
		t.Fatalf("closed without -confirm: err=%v posted=%v %q", err, posted, out.String())
	}
	for _, want := range []string{"30 days", "fplus dst team close -confirm acme", "fplus dst team close -confirm acme -delete-now", "fplus login", "usage ledger", "35-day encrypted database backups", "copies on our machines and in the archive"} {
		if !strings.Contains(out.String(), want) {
			t.Fatalf("dry run lacks %q: %s", want, out.String())
		}
	}
	// A DST token can't close a team: said at once, before the steps it couldn't take.
	t.Setenv("EXFUN_DST_TOKEN", "x")
	if err := dstCmd(context.Background(), client, []string{"team", "close"}, &out); err == nil || !strings.Contains(err.Error(), "requires a signed-in person") || posted != nil {
		t.Fatalf("token close: err=%v posted=%v", err, posted)
	}
	t.Setenv("EXFUN_DST_TOKEN", "")
	out.Reset()
	if err := dstCmd(context.Background(), client, []string{"team", "close", "-delete-now", "-confirm", "Acme"}, &out); err != nil || posted != nil {
		t.Fatalf("immediate deletion without exact confirmation: err=%v posted=%v %q", err, posted, out.String())
	}
	out.Reset()
	if err := dstCmd(context.Background(), client, []string{"team", "close", "-confirm", "acme"}, &out); err != nil || !reflect.DeepEqual(posted, map[string]any{"confirm": "acme"}) || !strings.Contains(out.String(), "scheduled for deletion at 2026-12-27") || !strings.Contains(out.String(), "Remains after live deletion: billing ledger") {
		t.Fatalf("err=%v posted=%v %q", err, posted, out.String())
	}
	out.Reset()
	if err := dstCmd(context.Background(), client, []string{"team", "close", "-confirm", "acme", "-delete-now"}, &out); err != nil || !reflect.DeepEqual(posted, map[string]any{"confirm": "acme", "now": true}) || !strings.Contains(out.String(), "was deleted at 2026-11-27") || !strings.Contains(out.String(), "Remains after live deletion: billing ledger") || strings.Contains(out.String(), "team reopen") {
		t.Fatalf("err=%v posted=%v %q", err, posted, out.String())
	}
	out.Reset()
	if err := dstCmd(context.Background(), client, []string{"team", "close", "-confirm", "acme", "-delete-now=false"}, &out); err != nil || !reflect.DeepEqual(posted, map[string]any{"confirm": "acme"}) {
		t.Fatalf("explicit false: err=%v posted=%v %q", err, posted, out.String())
	}
}

// fplus dst topup USD prints the Stripe page a person pays on (a token-only team had no way to pay).
func TestDstTopupPrintsTheCheckoutURL(t *testing.T) {
	var got map[string]any
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodPost || r.URL.Path != "/v1/dst/teams/acme/credits/checkout" {
			w.WriteHeader(http.StatusNotFound)
			return
		}
		_ = json.NewDecoder(r.Body).Decode(&got)
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{"team":"acme","usd":20,"url":"https://checkout.stripe.com/c/pay/cs_1"}`))
	}))
	defer srv.Close()
	client, err := api.NewClient(srv.URL, "acme", api.Token("t"), nil)
	if err != nil {
		t.Fatal(err)
	}
	var out bytes.Buffer
	if err := dstCmd(context.Background(), client, []string{"topup", "20"}, &out); err != nil {
		t.Fatal(err)
	}
	if got["usd"] != float64(20) || !strings.Contains(out.String(), "https://checkout.stripe.com/c/pay/cs_1") {
		t.Fatalf("sent %v, printed %q", got, out.String())
	}
	if err := dstCmd(context.Background(), client, []string{"topup", "4"}, &out); err == nil || !strings.Contains(err.Error(), "between 5 and 500") {
		t.Fatalf("$4: %v", err)
	}
}

// A hunt whose faults the quiet period mostly dropped says so first, with fsvc's note and fix
// (else a clean durability hunt that never cut looks like a pass); below the warning threshold it says nothing.
func TestDstStatusWarnsOfQuietDroppedFaults(t *testing.T) {
	warn := true
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		body := `{"job":"job_1","kind":"hunt","state":"running","quiet_dropped":{"dropped":9,"planned":10,"share":0.9,"warn":WARN,"by_kind":{"disk":9},"fix":"add J=0 to the schedule","note":"9 of 10 power cuts fell after the test ended"}}`
		_, _ = w.Write([]byte(strings.Replace(body, "WARN", strconv.FormatBool(warn), 1)))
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
	if got := out.String(); !strings.HasPrefix(got, "WARNING: 9 of 10 power cuts fell after the test ended Fix: add J=0 to the schedule\n") {
		t.Fatalf("%q", got)
	}
	warn = false
	out.Reset()
	if err := dstCmd(context.Background(), client, []string{"status", "job_1"}, &out); err != nil || strings.Contains(out.String(), "WARNING") {
		t.Fatalf("err=%v %q", err, out.String())
	}
}

func TestDstStatusSaysWhichFaultsDidNotRun(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{"job":"job_1","kind":"hunt","state":"done","outcome":"preflight-passed","faults_not_run":["disk"]}`))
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
	if got := out.String(); !strings.Contains(got, "NOT RUN: [disk] (the machines had no such fault; the search ran without it)") {
		t.Fatalf("a hunt whose disk faults never ran must say so: %q", got)
	}
}

func TestDstStatusPrintsResultWarnings(t *testing.T) {
	const quiet = "9 of 10 power cuts fell after the test ended"
	const fix = " Fix: add J=0"
	for _, tc := range []struct {
		name, warnings string
		want           []string
	}{
		{"warnings", `,"warnings":["a fault had no effect","` + quiet + fix + `"]`, []string{"a fault had no effect", quiet + fix}},
		{"empty", `,"warnings":[]`, []string{quiet + fix}},
		{"absent", "", []string{quiet + fix}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				w.Header().Set("Content-Type", "application/json")
				if strings.HasSuffix(r.URL.Path, "/result") {
					_, _ = w.Write([]byte(`{"schema":"result-v1","outcome":"nothing-found"}`))
					return
				}
				_, _ = w.Write([]byte(`{"job":"job_1","kind":"hunt","state":"done","quiet_dropped":{"warn":true,"note":"` + quiet + `","fix":"add J=0"}` + tc.warnings + `}`))
			}))
			defer srv.Close()
			client, err := api.NewClient(srv.URL, "acme", api.Token("t"), nil)
			if err != nil {
				t.Fatal(err)
			}
			for _, md := range []bool{false, true} {
				args := []string{"status", "job_1"}
				prefix, suffix := "WARNING: ", "\n"
				if md {
					args = append(args, "-md")
					prefix, suffix = "> **Warning:** ", "\n\n"
				}
				var out bytes.Buffer
				if err := dstCmd(context.Background(), client, args, &out); err != nil {
					t.Fatal(err)
				}
				var want strings.Builder
				for _, warning := range tc.want {
					want.WriteString(prefix + warning + suffix)
				}
				got := out.String()
				if !strings.HasPrefix(got, want.String()) || strings.Count(got, prefix) != len(tc.want) {
					t.Errorf("%v: want exactly %q at the start, got %q", args, want.String(), got)
				}
			}
		})
	}
}

// Money reads in cents, but an amount under a cent keeps its digits: a short check's $0.004 is not "$0.00" (pay sim).
// The report names each job's tier and its price a simulation-hour.
func TestMoneyAndReportTierColumns(t *testing.T) {
	for in, want := range map[float64]string{0: "$0.00", 0.004: "$0.004", 0.0123: "$0.01", 6.666666: "$6.67", 0.3: "$0.30"} {
		if got := money(in); got != want {
			t.Errorf("money(%v) = %q, want %q", in, got, want)
		}
	}
	raw := json.RawMessage(`{"jobs":[{"name":"n","job":"job_1","kind":"check","state":"done","outcome":"passed","test":"T","image":"img_1","cost_usd":0.004,"tier":"live","price_usd_per_simulation_hour":0.3,"meter":{"simulation_hours":0.013}}]}`)
	var out bytes.Buffer
	if err := dstReport(raw, "md", "7d", &out); err != nil {
		t.Fatal(err)
	}
	if got := out.String(); !strings.Contains(got, "| Tier | Per sim-hour |") || !strings.Contains(got, "| live | $0.30 | 0.013 | $0.004 |") || !strings.Contains(got, "$0.004.") {
		t.Fatalf("%s", got)
	}
}

// fplus dst payments lists the team's paid top-ups with their Stripe reference and the credit after each; topup names
// the reference it will show under (a person who paid had no record but the balance).
func TestDstPaymentsAndTopupReference(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		switch r.URL.Path {
		case "/v1/dst/teams/acme/credits/payments":
			_, _ = w.Write([]byte(`{"team":"acme","payments":[{"kind":"top-up","usd":20,"reference":"cs_one","at":"2026-11-27T12:00:00.000Z","team_credit_after_usd":20}]}`))
		case "/v1/dst/teams/acme/credits/checkout":
			_, _ = w.Write([]byte(`{"team":"acme","usd":20,"url":"https://checkout.stripe.com/c/pay/cs_two","reference":"cs_two"}`))
		default:
			w.WriteHeader(http.StatusNotFound)
		}
	}))
	defer srv.Close()
	client, err := api.NewClient(srv.URL, "acme", api.Token("t"), nil)
	if err != nil {
		t.Fatal(err)
	}
	var out bytes.Buffer
	if err := dstCmd(context.Background(), client, []string{"payments"}, &out); err != nil || !strings.Contains(out.String(), "2026-11-27T12:00:00.000Z  top-up     $20.00  cs_one  team credit after: $20.00") {
		t.Fatalf("err=%v %q", err, out.String())
	}
	out.Reset()
	if err := dstCmd(context.Background(), client, []string{"topup", "20"}, &out); err != nil || !strings.Contains(out.String(), "fplus dst payments lists it as cs_two") {
		t.Fatalf("err=%v %q", err, out.String())
	}
}

// A job flag the command takes no part of is refused before anything is sent, and an unknown command says so even with
// -h.
func TestDstRefusesFlagsItWouldDrop(t *testing.T) {
	sent := false
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) { sent = true; w.WriteHeader(http.StatusNotFound) }))
	defer srv.Close()
	client, err := api.NewClient(srv.URL, "acme", api.Token("t"), nil)
	if err != nil {
		t.Fatal(err)
	}
	for _, c := range []struct {
		args []string
		want string
	}{
		{[]string{"check", "img_1", "T", "-faults", "network"}, "fplus dst check takes no -faults"},
		// flags of other commands, once dropped silently: the help's command list is now the one rule
		{[]string{"hunt", "img_1", "T", "-format", "csv"}, "fplus dst hunt takes no -format"},
		{[]string{"check", "img_1", "T", "-days", "3"}, "fplus dst check takes no -days"},
		{[]string{"replay", "fnd_1", "-revoke", "x"}, "fplus dst replay takes no -revoke"},
		{[]string{"hunt", "img_1", "T", "-delete-now"}, "fplus dst hunt takes no -delete-now"},
		{[]string{"check", "img_1", "T", "-budget", "30m"}, "fplus dst check takes no -budget"},
		{[]string{"fixcheck", "fnd_1", "img_1", "-faults", "disk"}, "fplus dst fixcheck takes no -faults"},
		{[]string{"fixcheck", "fnd_1", "img_1", "-fault-plan", "phase=restart"}, "fplus dst fixcheck takes no -fault-plan"},
		{[]string{"fixcheck", "fnd_1", "img_1", "-schedule", "found"}, "fplus dst fixcheck takes no -schedule"},
		{[]string{"hunt", "img_1", "T", "-image", "img_2"}, "fplus dst hunt takes no -image"},
		{[]string{"hunt", "img_1", "T", "-patch", "x.diff"}, "fplus dst hunt takes no -patch"},
		{[]string{"replay", "fnd_1", "-budget", "30m"}, "-budget goes with -image"},
	} {
		var out bytes.Buffer
		if err := dstCmd(context.Background(), client, c.args, &out); err == nil || !strings.Contains(err.Error(), c.want) {
			t.Errorf("%v: %v", c.args, err)
		}
	}
	if sent {
		t.Fatal("a refused command reached the API")
	}
	var out bytes.Buffer
	if err := dstCmd(context.Background(), client, []string{"buy", "-h"}, &out); err == nil || !strings.Contains(err.Error(), `unknown command "buy" (try "topup")`) {
		t.Fatalf("buy -h: %v", err)
	}
}

func TestNoTestsRanMultiPackageGo(t *testing.T) {
	multiPkgOK := "?   \texample.com/cmd\t[no test files]\ntesting: warning: no tests to run\nPASS\nok  \texample.com/pkg/a\t0.01s\n=== RUN   TestRaft\n--- PASS: TestRaft (0.01s)\nPASS\nok  \texample.com/pkg/b\t0.02s\n"
	if noTestsRan(multiPkgOK) {
		t.Fatal("multi-package Go output with === RUN falsely reported as no tests ran")
	}
	if warn, err := localCheckOutcome("TestRaft", 0, multiPkgOK); err != nil || warn != "" {
		t.Fatalf("localCheckOutcome multi-package Go = (%q, %v), want empty", warn, err)
	}
	noMatch := "testing: warning: no tests to run\nPASS\nok  \texample.com/pkg/a\t0.01s\ntesting: warning: no tests to run\nPASS\nok  \texample.com/pkg/b\t0.01s\n"
	if !noTestsRan(noMatch) {
		t.Fatal("Go output with only 'no tests to run' should report no tests ran")
	}
	if _, err := localCheckOutcome("TestNope", 0, noMatch); err == nil {
		t.Fatal("localCheckOutcome should refuse when no Go test ran")
	}
}

func makeTarGz(t *testing.T, files map[string]string) []byte {
	t.Helper()
	var buf bytes.Buffer
	zw := gzip.NewWriter(&buf)
	tw := tar.NewWriter(zw)
	names := make([]string, 0, len(files))
	for k := range files {
		names = append(names, k)
	}
	slices.Sort(names)
	for _, name := range names {
		body := files[name]
		if err := tw.WriteHeader(&tar.Header{Name: name, Mode: 0o644, Size: int64(len(body))}); err != nil {
			t.Fatal(err)
		}
		if _, err := tw.Write([]byte(body)); err != nil {
			t.Fatal(err)
		}
	}
	if err := tw.Close(); err != nil {
		t.Fatal(err)
	}
	if err := zw.Close(); err != nil {
		t.Fatal(err)
	}
	return buf.Bytes()
}

func TestDstLogsStdoutDefaultAndArchiveFlag(t *testing.T) {
	var failLog strings.Builder
	for i := 1; i <= 250; i++ {
		if i == 240 {
			failLog.WriteString("--- FAIL: TestWatch (0.12s)\n")
		} else {
			_, _ = fmt.Fprintf(&failLog, "line %03d\n", i)
		}
	}
	gzMain := makeTarGz(t, map[string]string{
		"job-1/base-pre/engine.log": strings.Repeat("engine debug\n", 400),
		"job-1/base-pre/one.log":    "--- PASS: TestWatch\nPASS\n",
		"job-1/run-3/one.log":       failLog.String(),
	})
	gzGeneric := makeTarGz(t, map[string]string{
		"job-2/small.log": "small\n",
		"job-2/big.log":   "first line\nsecond line\nthird line\n",
	})
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/gzip")
		switch r.URL.Path {
		case "/v1/dst/teams/acme/jobs/job_a/logs":
			_, _ = w.Write(gzMain)
		case "/v1/dst/teams/acme/jobs/job_b/logs":
			_, _ = w.Write(gzGeneric)
		default:
			http.NotFound(w, r)
		}
	}))
	defer srv.Close()
	client, err := api.NewClient(srv.URL, "acme", api.Token("t"), nil)
	if err != nil {
		t.Fatal(err)
	}
	wd := t.TempDir()
	old, err := os.Getwd()
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = os.Chdir(old) })
	if err := os.Chdir(wd); err != nil {
		t.Fatal(err)
	}

	// Default: prints last 200 lines of the failing one.log to stdout, drops no file in CWD.
	var out bytes.Buffer
	if err := dstCmd(context.Background(), client, []string{"logs", "job_a"}, &out); err != nil {
		t.Fatal(err)
	}
	if entries, err := os.ReadDir(wd); err != nil || len(entries) != 0 {
		t.Fatalf("default logs must not write files to CWD, got %v (err=%v)", entries, err)
	}
	got := out.String()
	for _, want := range []string{
		"== job-1/run-3/one.log ==",
		"… 50 earlier lines omitted (pass -all for full log)",
		"line 051",
		"--- FAIL: TestWatch (0.12s)",
		"line 250",
		"Saved? Pass -o logs.tar.gz to download the full archive.",
	} {
		if !strings.Contains(got, want) {
			t.Fatalf("stdout missing %q:\n%s", want, got)
		}
	}
	if strings.Contains(got, "line 001") {
		t.Fatalf("default logs should tail last 200 lines, found line 001:\n%s", got)
	}

	// -all: prints full log with no truncation notice.
	out.Reset()
	if err := dstCmd(context.Background(), client, []string{"logs", "job_a", "-all"}, &out); err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(out.String(), "line 001") || !strings.Contains(out.String(), "line 250") || strings.Contains(out.String(), "earlier lines omitted") {
		t.Fatalf("-all output unexpected:\n%s", out.String())
	}

	// -o FILE: preserves exact tarball download behavior.
	to := filepath.Join(wd, "saved.tar.gz")
	out.Reset()
	if err := dstCmd(context.Background(), client, []string{"logs", "job_a", "-o", to}, &out); err != nil {
		t.Fatal(err)
	}
	if raw, err := os.ReadFile(to); err != nil || !bytes.Equal(raw, gzMain) {
		t.Fatalf("-o wrote wrong bytes: err=%v len=%d", err, len(raw))
	}
	if !strings.Contains(out.String(), "tar -xzf") {
		t.Fatalf("-o output missing tar hint: %q", out.String())
	}

	// Generic archive with no one.log picks the largest .log.
	out.Reset()
	if err := dstCmd(context.Background(), client, []string{"logs", "job_b"}, &out); err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(out.String(), "== job-2/big.log ==") || !strings.Contains(out.String(), "third line") {
		t.Fatalf("generic archive should pick largest .log:\n%s", out.String())
	}
}

func TestDstStatusWatchAndDedupedWait(t *testing.T) {
	polls := 0
	responses := []string{
		`{"job":"job_1","kind":"hunt","state":"queued"}`,
		`{"job":"job_1","kind":"hunt","state":"queued"}`,
		`{"job":"job_1","kind":"hunt","state":"building"}`,
		`{"job":"job_1","kind":"hunt","state":"building"}`,
		`{"job":"job_1","kind":"hunt","state":"running","progress":{"schedules":412,"runs_per_min":62.4,"failures":0}}`,
		`{"job":"job_1","kind":"hunt","state":"running","progress":{"schedules":412,"runs_per_min":62.9,"failures":0}}`,
		`{"job":"job_1","kind":"hunt","state":"running","progress":{"schedules":412,"runs_per_min":62.4,"failures":1,"first_failure":{"test":"TestWatch","error":"Received unexpected error:\n\twatch channel cannot send"}}}`,
		`{"job":"job_1","kind":"hunt","state":"running","progress":{"schedules":412,"runs_per_min":62.4,"failures":1,"first_failure":{"test":"TestWatch","error":"Received unexpected error:\n\twatch channel cannot send"}}}`,
		`{"job":"job_1","kind":"hunt","state":"done","outcome":"found"}`,
	}
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if strings.Contains(r.URL.Path, "/events") {
			http.NotFound(w, r)
			return
		}
		if strings.HasSuffix(r.URL.Path, "/result") {
			_, _ = w.Write([]byte(`{"schema":"result-v1"}`))
			return
		}
		idx := min(polls, len(responses)-1)
		polls++
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(responses[idx]))
	}))
	defer srv.Close()
	client, err := api.NewClient(srv.URL, "acme", api.Token("t"), nil)
	if err != nil {
		t.Fatal(err)
	}
	var out bytes.Buffer
	if err := dstCmd(context.Background(), client, []string{"status", "job_1", "-watch"}, &out); err != nil {
		t.Fatal(err)
	}
	got := out.String()
	lines := strings.Split(strings.TrimSpace(got), "\n")
	wantLines := []string{
		"queued",
		"building",
		"running · 412 sched (62.4/min)",
		"FIRST FAILURE: TestWatch: Received unexpected error: watch channel cannot send",
		"running · 412 sched (62.4/min) · 1 fail",
	}
	if len(lines) != len(wantLines)+1 {
		t.Fatalf("got %d lines, want %d:\n%s", len(lines), len(wantLines)+1, got)
	}
	for i, w := range wantLines {
		if lines[i] != w {
			t.Errorf("line %d = %q, want %q", i, lines[i], w)
		}
	}
	if !strings.Contains(lines[len(lines)-1], "done  outcome: found") {
		t.Fatalf("final line = %q", lines[len(lines)-1])
	}

	// TTY mode redraws in-place with \r\x1b[K and emits permanent newlines on phase/state transitions & first failure.
	var ttyBuf bytes.Buffer
	wp := &waitPrinter{out: &ttyBuf, tty: true}
	wp.update(map[string]any{"state": "queued"})
	wp.update(map[string]any{"state": "queued"}) // deduped
	wp.update(map[string]any{"state": "running", "progress": map[string]any{"phase": "baseline", "schedules": 10.0, "runs_per_min": 50.0}})
	wp.update(map[string]any{"state": "running", "progress": map[string]any{"phase": "baseline", "schedules": 20.0, "runs_per_min": 52.0}})
	wp.update(map[string]any{"state": "running", "progress": map[string]any{"phase": "nearby", "schedules": 30.0, "runs_per_min": 55.0, "failures": 1.0, "first_failure": map[string]any{"test": "TestA", "error": "boom"}}})
	wp.finish()
	ttyOut := ttyBuf.String()
	wantTTY := "\r\x1b[Kqueued\n" +
		"\r\x1b[Krunning · baseline · 10 sched (50.0/min)" +
		"\r\x1b[Krunning · baseline · 20 sched (52.0/min)" +
		"\r\x1b[KFIRST FAILURE: TestA: boom\n" +
		"\r\x1b[Krunning · nearby · 30 sched (55.0/min) · 1 fail\n"
	if ttyOut != wantTTY {
		t.Fatalf("TTY output mismatch:\ngot:  %q\nwant: %q", ttyOut, wantTTY)
	}
}

func TestDstFollowItPreservesTeamAndShowsUSDEstimate(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var in map[string]any
		_ = json.NewDecoder(r.Body).Decode(&in)
		tier, _ := in["tier"].(string)
		hours := 2.5
		if tier != "batch" {
			hours = 2.0
		}
		w.Header().Set("Content-Type", "application/json")
		_, _ = fmt.Fprintf(w, `{"job":"job_7","kind":"hunt","state":"waiting","tier":%q,"max_simulation_hours":%v}`, tier, hours)
	}))
	defer srv.Close()
	client, err := api.NewClient(srv.URL, "acme", api.Token("t"), nil)
	if err != nil {
		t.Fatal(err)
	}
	for _, tc := range []struct {
		args []string
		want string
	}{
		{
			args: []string{"hunt", "-team", "alpha", "-tier", "batch", "img_1", "TestX"},
			want: "It may use up to 2.5 batch simulation-hours (~$0.63) (held now; charged what it uses). Follow it: fplus dst -team alpha status job_7 -wait",
		},
		{
			args: []string{"hunt", "-tier", "live", "img_1", "TestX"},
			want: "It may use up to 2 live simulation-hours (~$0.60) (held now; charged what it uses). Follow it: fplus dst status job_7 -wait",
		},
		{
			args: []string{"hunt", "-tier", "on-demand", "img_1", "TestX"},
			want: "It may use up to 2 on-demand simulation-hours (~$1.20) (held now; charged what it uses). Follow it: fplus dst status job_7 -wait",
		},
	} {
		var out bytes.Buffer
		if err := dstCmd(context.Background(), client, tc.args, &out); err != nil {
			t.Fatalf("%v: %v", tc.args, err)
		}
		if !strings.Contains(out.String(), tc.want) {
			t.Fatalf("%v:\ngot:  %q\nwant: %q", tc.args, out.String(), tc.want)
		}
	}
}

func TestDstFindingJoinsTestifyMultilineError(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		switch r.URL.Path {
		case "/v1/dst/teams/acme/findings/fnd_1":
			_, _ = w.Write([]byte(`{"finding":"fnd_1","status":"open","test":"TestWatch","error":"Received unexpected error:","explanation":{"log":"    watch_test.go:42:\n        \tError Trace:\t/src/watch_test.go:42\n        \tError:      \tReceived unexpected error:\n        \t            \twatch channel cannot send\n        \tTest:       \tTestWatch\n"},"jobs":[]}`))
		case "/v1/dst/teams/acme/findings/fnd_2":
			_, _ = w.Write([]byte(`{"finding":"fnd_2","status":"open","test":"TestEq","error":"Not equal:\n\texpected: 1\n\tactual  : 2","jobs":[]}`))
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
	if err := dstCmd(context.Background(), client, []string{"finding", "fnd_1"}, &out); err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(out.String(), "error: Received unexpected error: watch channel cannot send") {
		t.Fatalf("fnd_1:\n%s", out.String())
	}
	out.Reset()
	if err := dstCmd(context.Background(), client, []string{"finding", "fnd_2"}, &out); err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(out.String(), "error: Not equal: expected: 1, actual  : 2") {
		t.Fatalf("fnd_2:\n%s", out.String())
	}
}

// fplus dst logs prints the failing run's service consoles' tails after its console: a services job's cause is often
// in one service's own log (they were only in the -o archive).
func TestDstLogsPrintsTheRunsServiceConsoles(t *testing.T) {
	var db strings.Builder
	for i := 1; i <= 30; i++ {
		_, _ = fmt.Fprintf(&db, "db line %02d\n", i)
	}
	gz := makeTarGz(t, map[string]string{
		"job-3/hunt/c0/one.log":           "cold-test: LOST VOTES\ncold-test: end rc=1\n",
		"job-3/hunt/c0/logs/db.log":       db.String(),
		"job-3/hunt/c0/logs/workload.log": "",
		"job-3/fr/base-pre/one.log":       "ok\n",
		"job-3/fr/base-pre/logs/db.log":   "other run\n",
	})
	var out bytes.Buffer
	if err := printLogsFromTarGz(gz, false, &out); err != nil {
		t.Fatal(err)
	}
	got := out.String()
	for _, want := range []string{"== job-3/hunt/c0/one.log ==", "== job-3/hunt/c0/logs/db.log ==", "db line 30", "db line 11"} {
		if !strings.Contains(got, want) {
			t.Fatalf("missing %q:\n%s", want, got)
		}
	}
	for _, not := range []string{"db line 10", "other run", "workload.log"} {
		if strings.Contains(got, not) {
			t.Fatalf("has %q:\n%s", not, got)
		}
	}
}

// image pull names its file by the image's ID, and only an ID: a server's answer never makes it a path.
func TestDstImagePullRefusesAPathForAName(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{"image":"../../evil","size":1,"parts":1}`))
	}))
	defer srv.Close()
	client, err := api.NewClient(srv.URL, "acme", api.Token("gho"), nil)
	if err != nil {
		t.Fatal(err)
	}
	base := t.TempDir()
	dir := filepath.Join(base, "a", "b")
	if err := os.MkdirAll(dir, 0o700); err != nil {
		t.Fatal(err)
	}
	t.Chdir(dir)
	err = dstCmd(context.Background(), client, []string{"image", "pull", "img_0123456789ab"}, io.Discard)
	if err == nil || !strings.Contains(err.Error(), "not an image ID") {
		t.Fatalf("err %v", err)
	}
	if _, err := os.Stat(filepath.Join(base, "evil.tar")); err == nil {
		t.Fatal("wrote ../../evil.tar")
	}
}

// fplus dst findings lists closed findings only with -all, and counts them; close sends -note as why
// (closed findings filled the list, and a close could not say why).
func TestDstFindingsHidesClosedAndCloseSaysWhy(t *testing.T) {
	var posted map[string]any
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		switch {
		case r.Method == http.MethodGet && r.URL.Path == "/v1/dst/teams/acme/findings":
			_, _ = w.Write([]byte(`{"findings":[{"finding":"fnd_open1","status":"open","test":"TestA"},{"finding":"fnd_shut1","status":"closed","test":"TestB","closed_why":"a duplicate"}]}`))
		case r.Method == http.MethodPost && r.URL.Path == "/v1/dst/teams/acme/findings/fnd_shut1/close":
			_ = json.NewDecoder(r.Body).Decode(&posted)
			_, _ = w.Write([]byte(`{"finding":"fnd_shut1","status":"closed","test":"TestB","closed_why":"a duplicate"}`))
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
	if err := dstCmd(context.Background(), client, []string{"findings"}, &out); err != nil {
		t.Fatal(err)
	}
	if got := out.String(); !strings.Contains(got, "fnd_open1") || strings.Contains(got, "fnd_shut1") || !strings.Contains(got, "1 closed, not listed (fplus dst findings -all lists them).") {
		t.Fatalf("findings:\n%s", got)
	}
	out.Reset()
	if err := dstCmd(context.Background(), client, []string{"findings", "-all"}, &out); err != nil {
		t.Fatal(err)
	}
	if got := out.String(); !strings.Contains(got, "fnd_shut1") || !strings.Contains(got, "closed: a duplicate") || strings.Contains(got, "not listed") {
		t.Fatalf("findings -all:\n%s", got)
	}
	out.Reset()
	if err := dstCmd(context.Background(), client, []string{"close", "fnd_shut1", "-note", "a duplicate"}, &out); err != nil || posted["why"] != "a duplicate" {
		t.Fatalf("close: err=%v posted=%v", err, posted)
	}
}

// brief reads a finding's bug brief and prints the failure, the faults, the decisive moment and the steps.
func TestDstBriefPrintsTheBrief(t *testing.T) {
	var paths []string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		paths = append(paths, r.Method+" "+r.URL.Path)
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{"finding":"fnd_1","name":"raft-leader-lost","test":"TestRaft","failure":{"test":"TestRaft","error":"leader lost","location":"raft_test.go:120"},` +
			`"schedule":"P=workload@1200~5:300 | run","faults":[{"text":"pauses the test 300 ms at 1.2 s"}],` +
			`"decisive":{"job":"job_9","text":"The failure's probability goes from 0.00 to 1.00 between 1.2 s and 1.5 s","window":{"from_s":1.2,"to_s":1.5}},` +
			`"next":["Write a test aimed at the mechanism.","Show it fails before."]}`))
	}))
	defer srv.Close()
	login, err := api.NewClient(srv.URL, "acme", api.Token("gho"), nil)
	if err != nil {
		t.Fatal(err)
	}
	var out bytes.Buffer
	if err := dstCmd(context.Background(), login, []string{"brief", "fnd_1"}, &out); err != nil {
		t.Fatal(err)
	}
	if len(paths) != 1 || !strings.HasSuffix(paths[0], "/findings/fnd_1/brief") || !strings.HasPrefix(paths[0], "GET ") {
		t.Fatalf("calls %v", paths)
	}
	for _, want := range []string{"raft-leader-lost", "raft_test.go:120", "leader lost", "pauses the test 300 ms", "between 1.2 s and 1.5 s", "1. Write a test aimed at the mechanism.", "2. Show it fails before."} {
		if !strings.Contains(out.String(), want) {
			t.Fatalf("missing %q in\n%s", want, out.String())
		}
	}
}

// An agent handed only a DST token and its team's name passes -team: that names the token's team, no EXFUN_TEAM
// needed; with neither, the refusal says both ways.
func TestDstTokenTakesItsTeamFromTheTeamFlag(t *testing.T) {
	var seen []string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		seen = append(seen, r.Method+" "+r.URL.Path+" "+r.Header.Get("Authorization"))
		_, _ = w.Write([]byte(`{"balance_simulation_hours":1}`))
	}))
	defer srv.Close()
	t.Setenv("EXFUN_DST_TOKEN", "dstt_env")
	t.Setenv("EXFUN_TEAM", "")
	t.Setenv("EXFUN_SERVER", srv.URL)
	t.Setenv("FPLUS_CONFIG", t.TempDir()+"/none.yaml")
	defer func(was fplusconfig.Config) { Target = was }(Target)
	if err := Run(context.Background(), []string{"dst", "credits", "-team", "acme", "-json"}); err != nil {
		t.Fatal(err)
	}
	if len(seen) == 0 || seen[0] != "GET /v1/dst/teams/acme/credits Bearer dstt_env" {
		t.Fatalf("called %q", seen)
	}
	if err := Run(context.Background(), []string{"dst", "credits"}); err == nil || !strings.Contains(err.Error(), "EXFUN_TEAM or -team TEAM") {
		t.Fatalf("no team: %v", err)
	}
}
