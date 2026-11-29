package fplus

import (
	"context"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"

	"exfun.app/fplus/api"
	"exfun.app/fplus/fplusconfig"
)

func captureStderr(t *testing.T, fn func()) string {
	t.Helper()
	f, err := os.CreateTemp(t.TempDir(), "stderr")
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = f.Close() }()
	old := os.Stderr
	os.Stderr = f
	defer func() { os.Stderr = old }()
	fn()
	b, err := os.ReadFile(f.Name())
	if err != nil {
		t.Fatal(err)
	}
	return string(b)
}

func isolateNoConfig(t *testing.T) {
	t.Helper()
	home := t.TempDir()
	t.Setenv("HOME", home)
	t.Setenv("XDG_CONFIG_HOME", filepath.Join(home, ".config"))
	t.Setenv("FPLUS_CONFIG", "")
	t.Setenv("FPLUS_LOGINS", filepath.Join(home, "logins.json"))
	t.Setenv("EXFUN_DST_TOKEN", "")
	t.Setenv("EXFUN_TEAM", "")
	t.Setenv("EXFUN_SERVER", "")
	defer func(was fplusconfig.Config) { Target = was }(Target)
	t.Cleanup(func() { Target = fplusconfig.Config{} })
}

// 1. fplus dst skills install works WITHOUT auth or config (using default exfun.app or EXFUN_SERVER).
func TestDstSkillsInstallWithoutAuth(t *testing.T) {
	isolateNoConfig(t)
	dir := filepath.Join(t.TempDir(), "skills")
	var err error
	out := printed(t, func() {
		err = Run(context.Background(), []string{"dst", "skills", "install", "-dir", dir})
	})
	if err != nil {
		t.Fatalf("skills install without auth failed: %v\n%s", err, out)
	}
	b, err := os.ReadFile(filepath.Join(dir, "fplus-dst", "SKILL.md"))
	if err != nil || !strings.Contains(string(b), "https://exfun.app") {
		t.Fatalf("SKILL.md missing or bad: %v", err)
	}

	// Custom EXFUN_SERVER is respected without auth too.
	dir2 := filepath.Join(t.TempDir(), "skills-custom")
	t.Setenv("EXFUN_SERVER", "https://custom.dst.test")
	out = printed(t, func() {
		err = Run(context.Background(), []string{"dst", "skills", "install", "-dir", dir2})
	})
	if err != nil {
		t.Fatalf("skills install with EXFUN_SERVER failed: %v\n%s", err, out)
	}
	b2, err := os.ReadFile(filepath.Join(dir2, "fplus-dst", "SKILL.md"))
	if err != nil || !strings.Contains(string(b2), "https://custom.dst.test/api.md") {
		t.Fatalf("SKILL.md did not rewrite to custom server: %v", err)
	}
}

// 2. Primary fplus dst --help table includes check, logs, and stop.
func TestDstHelpPrimaryTableIncludesCheckLogsStop(t *testing.T) {
	isolateNoConfig(t)
	var err error
	out := printed(t, func() { err = Run(context.Background(), []string{"dst", "--help"}) })
	if err != nil {
		t.Fatalf("dst --help: %v", err)
	}
	for _, want := range []string{"image push", "check IMAGE TEST", "hunt IMAGE TEST", "status JOB", "logs JOB", "stop JOB", "finding FINDING", "fixcheck FINDING"} {
		if !strings.Contains(out, want) {
			t.Errorf("dst --help missing %q:\n%s", want, out)
		}
	}
}

// 3. Help and subcommand routing: login --help, sample --help, parent subcommands,
// unknown subcommands (with or without --help), team create flags, share -job,
// flags before --help, crisp argument errors, and "--" flag terminator.
func TestHelpAndSubcommandRouting(t *testing.T) {
	isolateNoConfig(t)

	// fplus login --help and flags before --help exit 0 and print usage.
	for _, args := range [][]string{{"login", "--help"}, {"login", "-h"}, {"login", "-server", "https://example.test", "--help"}} {
		var err error
		out := printed(t, func() { err = Run(context.Background(), args) })
		if err != nil || !strings.Contains(out, "usage: fplus login") || !strings.Contains(out, "-no-wait") {
			t.Errorf("fplus %v: err=%v out=%q", args, err, out)
		}
	}

	// fplus dst sample --help never hits the network and exits 0.
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		t.Errorf("help unexpectedly called server: %s", r.URL.Path)
		w.WriteHeader(http.StatusInternalServerError)
	}))
	defer srv.Close()
	t.Setenv("EXFUN_SERVER", srv.URL)
	for _, args := range [][]string{{"dst", "sample", "--help"}, {"dst", "sample", "-json", "--help"}} {
		var err error
		stderr := captureStderr(t, func() { err = Run(context.Background(), args) })
		if err != nil || !strings.Contains(stderr, "-json") {
			t.Errorf("fplus %v: err=%v stderr=%q", args, err, stderr)
		}
	}

	// Parent subcommands with --help print their OWN help (not top-level dstUsage) and exit 0.
	for _, tc := range []struct {
		args []string
		want []string
		no   string
	}{
		{[]string{"dst", "image", "--help"}, []string{"image push", "image rm", "image pull"}, "ci-workflow"},
		{[]string{"dst", "team", "--help"}, []string{"team create", "team list", "team use", "team close", "team reopen"}, "ci-workflow"},
		{[]string{"dst", "skills", "--help"}, []string{"skills install"}, "ci-workflow"},
		{[]string{"dst", "upstream", "--help"}, []string{"upstream draft", "upstream show", "upstream edit", "upstream sent"}, "ci-workflow"},
	} {
		var err error
		out := printed(t, func() { err = Run(context.Background(), tc.args) })
		if err != nil {
			t.Errorf("fplus %v: err=%v", tc.args, err)
		}
		for _, w := range tc.want {
			if !strings.Contains(out, w) {
				t.Errorf("fplus %v missing %q in:\n%s", tc.args, w, out)
			}
		}
		if strings.Contains(out, tc.no) {
			t.Errorf("fplus %v printed top-level dstUsage:\n%s", tc.args, out)
		}
	}

	// Bare parent subcommands exit non-zero with their OWN help (not top-level dstUsage).
	for _, tc := range []struct {
		args []string
		want []string
	}{
		{[]string{"dst", "image"}, []string{"image push", "image rm", "image pull"}},
		{[]string{"dst", "team"}, []string{"team create", "team list", "team use", "team close", "team reopen"}},
		{[]string{"dst", "skills"}, []string{"skills install"}},
	} {
		err := Run(context.Background(), tc.args)
		if err == nil {
			t.Errorf("bare fplus %v: expected error", tc.args)
			continue
		}
		for _, w := range tc.want {
			if !strings.Contains(err.Error(), w) {
				t.Errorf("bare fplus %v missing %q in: %v", tc.args, w, err)
			}
		}
		if strings.Contains(err.Error(), "ci-workflow") {
			t.Errorf("bare fplus %v printed top-level dstUsage: %v", tc.args, err)
		}
	}

	// Unknown subcommands (with or without --help) exit non-zero with "unknown command".
	for _, tc := range []struct {
		args []string
		want string
	}{
		{[]string{"dst", "cancel"}, `unknown command "cancel" (try "stop")`},
		{[]string{"dst", "cancel", "--help"}, `unknown command "cancel" (try "stop")`},
		{[]string{"dst", "balance"}, `unknown command "balance" (try "credits")`},
		{[]string{"dst", "balance", "--help"}, `unknown command "balance" (try "credits")`},
		{[]string{"dst", "diff"}, `unknown command "diff"`},
		{[]string{"dst", "diff", "--help"}, `unknown command "diff"`},
		{[]string{"dst", "image", "ls"}, `unknown command "image ls"`},
		{[]string{"dst", "image", "ls", "--help"}, `unknown command "image ls"`},
		{[]string{"dst", "team", "bogus"}, `unknown command "team bogus"`},
		{[]string{"dst", "team", "bogus", "--help"}, `unknown command "team bogus"`},
		{[]string{"dst", "skills", "bogus"}, `unknown command "skills bogus"`},
		{[]string{"dst", "skills", "bogus", "--help"}, `unknown command "skills bogus"`},
		{[]string{"dst", "hypo", "bogus"}, `unknown command "hypo bogus"`},
		{[]string{"dst", "hypo", "bogus", "--help"}, `unknown command "hypo bogus"`},
	} {
		var err error
		stderr := captureStderr(t, func() { err = Run(context.Background(), tc.args) })
		if err == nil || !strings.Contains(err.Error(), tc.want) {
			t.Errorf("fplus %v: got err=%v (stderr=%q), want %q", tc.args, err, stderr, tc.want)
		}
		if strings.Contains(stderr, "Usage of dst") {
			t.Errorf("fplus %v printed fake flagset:\n%s", tc.args, stderr)
		}
	}

	// fplus dst team create --help prints team create flags, NOT team close's -confirm/-delete-now.
	{
		var err error
		stderr := captureStderr(t, func() { err = Run(context.Background(), []string{"dst", "team", "create", "--help"}) })
		if err != nil {
			t.Fatalf("team create --help: %v", err)
		}
		if !strings.Contains(stderr, "-own-credit-only") {
			t.Errorf("team create --help missing -own-credit-only:\n%s", stderr)
		}
		for _, bad := range []string{"-confirm", "-delete-now"} {
			if strings.Contains(stderr, bad) {
				t.Errorf("team create --help leaked %s:\n%s", bad, stderr)
			}
		}
	}

	// fplus dst share --help documents -job.
	{
		var err error
		stderr := captureStderr(t, func() { err = Run(context.Background(), []string{"dst", "share", "--help"}) })
		if err != nil {
			t.Fatalf("share --help: %v", err)
		}
		for _, want := range []string{"-job", "-cause", "-patch", "-list", "-revoke"} {
			if !strings.Contains(stderr, want) {
				t.Errorf("share --help missing %s:\n%s", want, stderr)
			}
		}
	}

	// Flags before --help print that subcommand's help and exit 0.
	for _, tc := range []struct {
		args []string
		want string
	}{
		{[]string{"dst", "hunt", "-budget", "60m", "--help"}, "Usage of dst hunt:"},
		{[]string{"dst", "-team", "acme", "hunt", "-budget", "60m", "--help"}, "Usage of dst hunt:"},
		{[]string{"dst", "scan", "-days", "7", "--help"}, "Usage of dst scan:"},
		{[]string{"dst", "skills", "install", "-dir", "/tmp", "--help"}, "Usage of dst skills install:"},
	} {
		var err error
		stderr := captureStderr(t, func() { err = Run(context.Background(), tc.args) })
		if err != nil || !strings.Contains(stderr, tc.want) {
			t.Errorf("fplus %v: err=%v stderr=%q", tc.args, err, stderr)
		}
	}
	for _, args := range [][]string{{"-tenant", "acme", "dst", "--help"}, {"-team", "acme", "dst", "--help"}} {
		var err error
		out := printed(t, func() { err = Run(context.Background(), args) })
		if err != nil || !strings.Contains(out, "usage: fplus dst COMMAND") {
			t.Errorf("fplus %v: err=%v out=%q", args, err, out)
		}
	}

	// Crisp 1-line argument errors instead of dumping full usage.
	for _, tc := range []struct {
		args []string
		want string
	}{
		{[]string{"dst", "hunt"}, "hunt takes IMAGE TEST"},
		{[]string{"dst", "check", "img_1"}, "check takes IMAGE TEST"},
		{[]string{"dst", "credits", "extra"}, "credits takes no arguments"},
	} {
		err := Run(context.Background(), tc.args)
		if err == nil || !strings.Contains(err.Error(), tc.want) {
			t.Errorf("fplus %v: got %v, want %q", tc.args, err, tc.want)
		}
		if err != nil && strings.Count(err.Error(), "\n") > 3 {
			t.Errorf("fplus %v dumped too many lines:\n%v", tc.args, err)
		}
	}
}

// Stopping flag parsing after "--" lets arguments starting with "-" follow "--" without error.
func TestDstStopsFlagParsingAfterDoubleDash(t *testing.T) {
	var sent map[string]any
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_ = json.NewDecoder(r.Body).Decode(&sent)
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{"job":"job_1","kind":"hunt","state":"waiting","max_simulation_hours":2}`))
	}))
	defer srv.Close()
	client, err := api.NewClient(srv.URL, "acme", api.Token("t"), nil)
	if err != nil {
		t.Fatal(err)
	}
	// Two positional args after "--", second starts with "-".
	if err := dstCmd(context.Background(), client, []string{"hunt", "--", "img_1", "-run=^TestA$"}, io.Discard); err != nil {
		t.Fatalf("hunt -- img_1 -run=^TestA$: %v", err)
	}
	if sent["image"] != "img_1" || sent["test"] != "-run=^TestA$" {
		t.Fatalf("sent %v", sent)
	}
	// Flag before "--", then two positional args after "--".
	sent = nil
	if err := dstCmd(context.Background(), client, []string{"hunt", "-group", "--", "img_2", "-run=^TestB$"}, io.Discard); err != nil {
		t.Fatalf("hunt -group -- img_2 -run=^TestB$: %v", err)
	}
	if sent["group"] != true || sent["image"] != "img_2" || sent["test"] != "-run=^TestB$" {
		t.Fatalf("sent %v", sent)
	}
	// "--" as a non-bool flag's value does not prematurely stop interspersed parsing.
	sent = nil
	if err := dstCmd(context.Background(), client, []string{"hunt", "-name", "--", "img_3", "TestC", "-group"}, io.Discard); err != nil {
		t.Fatalf("hunt -name -- img_3 TestC -group: %v", err)
	}
	if sent["name"] != "--" || sent["group"] != true || sent["image"] != "img_3" || sent["test"] != "TestC" {
		t.Fatalf("sent %v", sent)
	}
}

func fakeLoginServers(t *testing.T, pendingPolls int32) (fplusSrv *httptest.Server, ghSrv *httptest.Server, polls *atomic.Int32) {
	t.Helper()
	var p atomic.Int32
	ghSrv = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		switch r.URL.Path {
		case "/login/device/code":
			_, _ = w.Write([]byte(`{"device_code":"dev_123","user_code":"ABCD-1234","verification_uri":"https://github.com/login/device","interval":0,"expires_in":900}`))
		case "/login/oauth/access_token":
			n := p.Add(1)
			if n <= pendingPolls {
				_, _ = w.Write([]byte(`{"error":"authorization_pending"}`))
				return
			}
			_, _ = w.Write([]byte(`{"access_token":"ghu_test_token","refresh_token":"ghr_test_refresh","expires_in":28800}`))
		default:
			w.WriteHeader(http.StatusNotFound)
		}
	}))
	fplusSrv = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		switch r.URL.Path {
		case "/v1/login-info":
			_, _ = w.Write([]byte(`{"github_client_id":"Iv1.test"}`))
		case "/v1/teams":
			if r.Header.Get("Authorization") != "Bearer ghu_test_token" {
				w.WriteHeader(http.StatusUnauthorized)
				return
			}
			_, _ = w.Write([]byte(`["acme"]`))
		default:
			w.WriteHeader(http.StatusNotFound)
		}
	}))
	t.Cleanup(func() {
		ghSrv.Close()
		fplusSrv.Close()
	})
	return fplusSrv, ghSrv, &p
}

// 4a. On an interactive TTY (without -no-wait), fplus login completes in ONE command.
func TestLoginInteractiveTTYOneCommand(t *testing.T) {
	isolateNoConfig(t)
	fplusSrv, ghSrv, polls := fakeLoginServers(t, 1)
	oldTTY, oldGH := isInteractiveTTY, loginGitHub
	isInteractiveTTY = func() bool { return true }
	loginGitHub = ghSrv.URL
	t.Cleanup(func() { isInteractiveTTY, loginGitHub = oldTTY, oldGH })

	var err error
	out := printed(t, func() {
		err = Run(context.Background(), []string{"login", "-server", fplusSrv.URL})
	})
	if err != nil {
		t.Fatalf("TTY login failed: %v\n%s", err, out)
	}
	for _, want := range []string{"https://github.com/login/device", "ABCD-1234", "Waiting for GitHub authorization", "Signed in.", "Working with your team acme", "Next: fplus dst"} {
		if !strings.Contains(out, want) {
			t.Errorf("TTY login output missing %q:\n%s", want, out)
		}
	}
	if polls.Load() != 2 {
		t.Errorf("expected 2 polls (1 pending + 1 authorized), got %d", polls.Load())
	}
	path, err := fplusconfig.Path("acme")
	if err != nil {
		t.Fatalf("config path: %v", err)
	}
	cfg, err := fplusconfig.Load(path)
	if err != nil || cfg.Tenant != "acme" || cfg.Server != fplusSrv.URL {
		t.Fatalf("saved config: %+v %v", cfg, err)
	}
}

// 4b. On an interactive TTY, Ctrl-C cancels cleanly during polling.
func TestLoginInteractiveTTYCtrlC(t *testing.T) {
	isolateNoConfig(t)
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()

	ghSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		switch r.URL.Path {
		case "/login/device/code":
			_, _ = w.Write([]byte(`{"device_code":"dev_123","user_code":"CTRL-C123","verification_uri":"https://github.com/login/device","interval":0,"expires_in":900}`))
		case "/login/oauth/access_token":
			cancel()
			_, _ = w.Write([]byte(`{"error":"authorization_pending"}`))
		}
	}))
	defer ghSrv.Close()
	fplusSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		if r.URL.Path == "/v1/login-info" {
			_, _ = w.Write([]byte(`{"github_client_id":"Iv1.test"}`))
			return
		}
		w.WriteHeader(http.StatusNotFound)
	}))
	defer fplusSrv.Close()

	oldTTY, oldGH := isInteractiveTTY, loginGitHub
	isInteractiveTTY = func() bool { return true }
	loginGitHub = ghSrv.URL
	t.Cleanup(func() { isInteractiveTTY, loginGitHub = oldTTY, oldGH })

	var err error
	_ = printed(t, func() {
		err = Run(ctx, []string{"login", "-server", fplusSrv.URL})
	})
	if err == nil || !strings.Contains(err.Error(), "cancelled") {
		t.Fatalf("expected cancelled error, got: %v", err)
	}
}

// 4c. On non-TTY (and with -no-wait on TTY), step 1 prints the code and exits 0,
// and step 2 polls and finishes login.
func TestLoginNonTTYAndNoWaitTwoStep(t *testing.T) {
	for _, tc := range []struct {
		name      string
		tty       bool
		step1Args []string
	}{
		{"non-tty", false, []string{"login", "-server"}},
		{"tty-no-wait", true, []string{"login", "-no-wait", "-server"}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			isolateNoConfig(t)
			fplusSrv, ghSrv, polls := fakeLoginServers(t, 0)
			oldTTY, oldGH := isInteractiveTTY, loginGitHub
			isInteractiveTTY = func() bool { return tc.tty }
			loginGitHub = ghSrv.URL
			t.Cleanup(func() { isInteractiveTTY, loginGitHub = oldTTY, oldGH })

			// Step 1: prints code, does NOT poll, exits 0!
			var err error
			out1 := printed(t, func() {
				err = Run(context.Background(), append(tc.step1Args, fplusSrv.URL))
			})
			if err != nil {
				t.Fatalf("step 1 must exit 0, got error: %v\n%s", err, out1)
			}
			if !strings.Contains(out1, "ABCD-1234") || !strings.Contains(out1, "https://github.com/login/device") || !strings.Contains(out1, "fplus login -server "+fplusSrv.URL) {
				t.Fatalf("step 1 missing code/url/-server prompt:\n%s", out1)
			}
			if strings.Contains(out1, "Next: fplus dst") {
				t.Fatalf("step 1 should not say setup is done yet:\n%s", out1)
			}
			if polls.Load() != 0 {
				t.Fatalf("step 1 polled GitHub (%d times)", polls.Load())
			}

			// Step 2: runs bare `fplus login` (WITHOUT -server), resumes pending server from sign-in.json!
			out2 := printed(t, func() {
				err = Run(context.Background(), []string{"login"})
			})
			if err != nil {
				t.Fatalf("step 2 failed: %v\n%s", err, out2)
			}
			if !strings.Contains(out2, "Signed in.") || !strings.Contains(out2, "Working with your team acme") || !strings.Contains(out2, "Next: fplus dst") {
				t.Fatalf("step 2 output:\n%s", out2)
			}
			if polls.Load() != 1 {
				t.Fatalf("expected 1 poll on step 2, got %d", polls.Load())
			}
			// Fresh fplus.yaml omits legacy worker: sandbox: docker block and stale worker comment.
			cfgPath, err := fplusconfig.Path("acme")
			if err != nil {
				t.Fatalf("config path: %v", err)
			}
			rawCfg, err := os.ReadFile(cfgPath)
			if err != nil {
				t.Fatalf("read config: %v", err)
			}
			for _, unwanted := range []string{"worker:", "sandbox: docker", "exfun.app/fplus/worker"} {
				if strings.Contains(string(rawCfg), unwanted) {
					t.Errorf("fresh login fplus.yaml should omit %q:\n%s", unwanted, rawCfg)
				}
			}
		})
	}
}

// 4d. fplus login defaults -server from EXFUN_SERVER.
func TestLoginDefaultsServerFromEnv(t *testing.T) {
	isolateNoConfig(t)
	fplusSrv, ghSrv, _ := fakeLoginServers(t, 0)
	t.Setenv("EXFUN_SERVER", fplusSrv.URL)
	oldTTY, oldGH := isInteractiveTTY, loginGitHub
	isInteractiveTTY = func() bool { return true }
	loginGitHub = ghSrv.URL
	t.Cleanup(func() { isInteractiveTTY, loginGitHub = oldTTY, oldGH })

	var err error
	out := printed(t, func() {
		err = Run(context.Background(), []string{"login"})
	})
	if err != nil {
		t.Fatalf("login with EXFUN_SERVER failed: %v\n%s", err, out)
	}
	path, err := fplusconfig.Path("acme")
	if err != nil {
		t.Fatal(err)
	}
	cfg, err := fplusconfig.Load(path)
	if err != nil || cfg.Server != fplusSrv.URL {
		t.Fatalf("saved server = %q, want %q (%v)", cfg.Server, fplusSrv.URL, err)
	}
}
