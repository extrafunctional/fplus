package login

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/zalando/go-keyring"
)

// fakeGitHub plays the web side of the device flow. Each poll for a token
// gets the next answer in answers; the last one repeats.
type fakeGitHub struct {
	answers []map[string]any
	polls   int
	forms   []string // the grant types asked for, in order
}

func (f *fakeGitHub) flow(t *testing.T) (Flow, *[]time.Duration) {
	t.Helper()
	mux := http.NewServeMux()
	mux.HandleFunc("POST /login/device/code", func(w http.ResponseWriter, r *http.Request) {
		if r.FormValue("client_id") != "Iv1.client" || r.Header.Get("Accept") != "application/json" {
			http.Error(w, "bad request", http.StatusBadRequest)
			return
		}
		_ = json.NewEncoder(w).Encode(map[string]any{
			"device_code": "device-1", "user_code": "WDJB-MJHT",
			"verification_uri": "https://github.com/login/device", "interval": 5, "expires_in": 900,
		})
	})
	mux.HandleFunc("POST /login/oauth/access_token", func(w http.ResponseWriter, r *http.Request) {
		f.forms = append(f.forms, r.FormValue("grant_type"))
		answer := f.answers[min(f.polls, len(f.answers)-1)]
		f.polls++
		_ = json.NewEncoder(w).Encode(answer)
	})
	// fplusd's renewal, which adds the App's secret and asks GitHub.
	mux.HandleFunc("POST /v1/login/renew", func(w http.ResponseWriter, r *http.Request) {
		f.forms = append(f.forms, "renew "+r.FormValue("refresh_token"))
		answer := f.answers[min(f.polls, len(f.answers)-1)]
		f.polls++
		_ = json.NewEncoder(w).Encode(answer)
	})
	srv := httptest.NewServer(mux)
	t.Cleanup(srv.Close)

	var pauses []time.Duration
	return Flow{ClientID: "Iv1.client", GitHub: srv.URL, Server: srv.URL, pause: func(_ context.Context, d time.Duration) bool {
		pauses = append(pauses, d)
		return true
	}}, &pauses
}

var (
	pending = map[string]any{"error": "authorization_pending"}
	granted = map[string]any{"access_token": "ghu_mona", "refresh_token": "ghr_mona", "expires_in": 28800}
)

func TestDeviceShowsTheCodeAndWaitsForItToBeEntered(t *testing.T) {
	gh := &fakeGitHub{answers: []map[string]any{pending, {"error": "slow_down"}, pending, granted}}
	flow, pauses := gh.flow(t)

	var shown []string
	token, err := flow.Device(t.Context(), func(page, code string) { shown = append(shown, page, code) })
	if err != nil {
		t.Fatal(err)
	}
	if token.Access != "ghu_mona" || token.Refresh != "ghr_mona" {
		t.Fatalf("token %+v", token)
	}
	if left := time.Until(token.Expires); left < 7*time.Hour || left > 8*time.Hour {
		t.Fatalf("expires in %v, want about 8h", left)
	}
	if len(shown) != 2 || shown[0] != "https://github.com/login/device" || shown[1] != "WDJB-MJHT" {
		t.Fatalf("showed %q", shown)
	}
	// Told to slow down after the second poll, it waits longer from then on.
	want := []time.Duration{5 * time.Second, 5 * time.Second, 10 * time.Second, 10 * time.Second}
	if len(*pauses) != len(want) {
		t.Fatalf("paused %v, want %v", *pauses, want)
	}
	for i := range want {
		if (*pauses)[i] != want[i] {
			t.Fatalf("paused %v, want %v", *pauses, want)
		}
	}
}

func TestDeviceFailures(t *testing.T) {
	tests := []struct {
		name   string
		answer map[string]any
		want   string
	}{
		{"the person declines", map[string]any{"error": "access_denied", "error_description": "The authorization request was denied."}, "denied"},
		{"the code lapses", map[string]any{"error": "expired_token"}, "expired token"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			gh := &fakeGitHub{answers: []map[string]any{pending, tt.answer}}
			flow, _ := gh.flow(t)
			_, err := flow.Device(t.Context(), func(string, string) {})
			if err == nil || !strings.Contains(err.Error(), tt.want) {
				t.Fatalf("got %v, want an error mentioning %q", err, tt.want)
			}
		})
	}

	t.Run("the wait is interrupted", func(t *testing.T) {
		gh := &fakeGitHub{answers: []map[string]any{pending}}
		flow, _ := gh.flow(t)
		ctx, cancel := context.WithCancel(t.Context())
		flow.pause = func(context.Context, time.Duration) bool { cancel(); return false }
		if _, err := flow.Device(ctx, func(string, string) {}); !errors.Is(err, context.Canceled) {
			t.Fatalf("got %v, want context.Canceled", err)
		}
	})
}

func TestFileKeepsALoginPerServerPrivately(t *testing.T) {
	path := filepath.Join(t.TempDir(), "fplus", "logins.json")
	store := loginFile(path)

	if _, err := store.Load("https://fplus.example"); !errors.Is(err, ErrNotLoggedIn) {
		t.Fatalf("empty store: got %v, want ErrNotLoggedIn", err)
	}
	if err := store.Save("https://fplus.example", Token{Access: "ghu_a"}); err != nil {
		t.Fatal(err)
	}
	if err := store.Save("https://other.example", Token{Access: "ghu_b"}); err != nil {
		t.Fatal(err)
	}
	if got, err := store.Load("https://fplus.example"); err != nil || got.Access != "ghu_a" {
		t.Fatalf("got %+v err=%v", got, err)
	}
	if info, err := os.Stat(path); err != nil || info.Mode().Perm() != 0o600 {
		t.Fatalf("file mode %v err=%v, want 0600", info.Mode().Perm(), err)
	}

	if err := store.Delete("https://fplus.example"); err != nil {
		t.Fatal(err)
	}
	if _, err := store.Load("https://fplus.example"); !errors.Is(err, ErrNotLoggedIn) {
		t.Fatalf("after delete: got %v, want ErrNotLoggedIn", err)
	}
	if got, err := store.Load("https://other.example"); err != nil || got.Access != "ghu_b" {
		t.Fatalf("the other login: got %+v err=%v", got, err)
	}
}

func TestKeychainKeepsALoginPerServer(t *testing.T) {
	keyring.MockInit() // an in-memory keychain, so the test leaves the real one alone
	var store keychain

	if _, err := store.Load("https://fplus.example"); !errors.Is(err, ErrNotLoggedIn) {
		t.Fatalf("empty keychain: got %v, want ErrNotLoggedIn", err)
	}
	want := Token{Access: "ghu_a", Refresh: "ghr_a", Expires: time.Date(2026, 10, 6, 8, 0, 0, 0, time.UTC)}
	if err := store.Save("https://fplus.example", want); err != nil {
		t.Fatal(err)
	}
	if got, err := store.Load("https://fplus.example"); err != nil || got != want {
		t.Fatalf("got %+v err=%v, want %+v", got, err, want)
	}
	if _, err := store.Load("https://other.example"); !errors.Is(err, ErrNotLoggedIn) {
		t.Fatalf("another server: got %v, want ErrNotLoggedIn", err)
	}
	for range 2 { // deleting what is not there is not an error
		if err := store.Delete("https://fplus.example"); err != nil {
			t.Fatal(err)
		}
	}
	if _, err := store.Load("https://fplus.example"); !errors.Is(err, ErrNotLoggedIn) {
		t.Fatalf("after delete: got %v, want ErrNotLoggedIn", err)
	}
}

// broken is a store that cannot be used at all, like a keychain on a
// machine nobody is logged in at.
type broken struct{}

var errBroken = errors.New("no keychain here")

func (broken) Load(string) (Token, error) { return Token{}, errBroken }
func (broken) Save(string, Token) error   { return errBroken }
func (broken) Delete(string) error        { return errBroken }

func TestPreferringFallsBackWhenTheFirstStoreCannotBeUsed(t *testing.T) {
	const server = "https://fplus.example"
	file := loginFile(filepath.Join(t.TempDir(), "logins.json"))

	headless := preferring{broken{}, file}
	if err := headless.Save(server, Token{Access: "ghu_a"}); err != nil {
		t.Fatal(err)
	}
	if got, err := headless.Load(server); err != nil || got.Access != "ghu_a" {
		t.Fatalf("got %+v err=%v", got, err)
	}
	if err := headless.Delete(server); err != nil {
		t.Fatal(err)
	}
	if _, err := headless.Load(server); !errors.Is(err, ErrNotLoggedIn) {
		t.Fatalf("after delete: got %v, want ErrNotLoggedIn", err)
	}

	// Where the first store works it is the one used, and a copy left in
	// the second from before does not survive.
	keyring.MockInit()
	if err := file.Save(server, Token{Access: "ghu_old"}); err != nil {
		t.Fatal(err)
	}
	desktop := preferring{keychain{}, file}
	if err := desktop.Save(server, Token{Access: "ghu_new"}); err != nil {
		t.Fatal(err)
	}
	if _, err := file.Load(server); !errors.Is(err, ErrNotLoggedIn) {
		t.Fatalf("the file still holds a login: %v", err)
	}
	if got, err := desktop.Load(server); err != nil || got.Access != "ghu_new" {
		t.Fatalf("got %+v err=%v", got, err)
	}
	if err := desktop.Delete(server); err != nil {
		t.Fatal(err)
	}
	if _, err := desktop.Load(server); !errors.Is(err, ErrNotLoggedIn) {
		t.Fatalf("after delete: got %v, want ErrNotLoggedIn", err)
	}
}

func TestCredentialsRenewATokenAboutToLapse(t *testing.T) {
	const server = "https://fplus.example"
	gh := &fakeGitHub{answers: []map[string]any{{"access_token": "ghu_new", "refresh_token": "ghr_new", "expires_in": 28800}}}
	flow, _ := gh.flow(t)
	flows := 0
	provide := func(context.Context) (Flow, error) { flows++; return flow, nil }
	store := loginFile(filepath.Join(t.TempDir(), "logins.json"))
	creds := Credentials(store, server, provide)

	if _, err := creds(t.Context()); !errors.Is(err, ErrNotLoggedIn) {
		t.Fatalf("no login: got %v, want ErrNotLoggedIn", err)
	}

	// A token with plenty of time left is used as it is.
	if err := store.Save(server, Token{Access: "ghu_old", Refresh: "ghr_old", Expires: time.Now().Add(time.Hour)}); err != nil {
		t.Fatal(err)
	}
	if got, err := creds(t.Context()); err != nil || got != "Bearer ghu_old" || flows != 0 {
		t.Fatalf("fresh token: got %q err=%v after %d renewals", got, err, flows)
	}

	if err := store.Save(server, Token{Access: "ghu_old", Refresh: "ghr_old", Expires: time.Now().Add(time.Minute)}); err != nil {
		t.Fatal(err)
	}
	if got, err := creds(t.Context()); err != nil || got != "Bearer ghu_new" {
		t.Fatalf("lapsing token: got %q err=%v", got, err)
	}
	if kept, _ := store.Load(server); kept.Access != "ghu_new" || kept.Refresh != "ghr_new" {
		t.Fatalf("kept %+v, want the renewed token", kept)
	}
	if len(gh.forms) != 1 || gh.forms[0] != "renew ghr_old" {
		t.Fatalf("fplusd was asked for %v, want one renewal", gh.forms)
	}

	// When GitHub will not renew it, the person is told to log in again.
	gh.answers = []map[string]any{{"error": "bad_refresh_token"}}
	gh.polls = 0
	if err := store.Save(server, Token{Access: "ghu_new", Refresh: "ghr_new", Expires: time.Now().Add(time.Minute)}); err != nil {
		t.Fatal(err)
	}
	if _, err := creds(t.Context()); err == nil || !strings.Contains(err.Error(), "fplus login") {
		t.Fatalf("got %v, want an error pointing at fplus login", err)
	}
}

func TestLoginsUsesTheFileFPLUSLoginsNames(t *testing.T) {
	path := filepath.Join(t.TempDir(), "logins.json")
	t.Setenv("FPLUS_LOGINS", path)
	store, err := Logins()
	if err != nil {
		t.Fatal(err)
	}
	if err := store.Save("https://fplus.example", Token{Access: "ghu_a"}); err != nil {
		t.Fatal(err)
	}
	if got, err := loginFile(path).Load("https://fplus.example"); err != nil || got.Access != "ghu_a" {
		t.Fatalf("got %+v err=%v, want the login in %s", got, err, path)
	}
}

func TestASignInBegunInOneRunFinishesInTheNext(t *testing.T) {
	gh := &fakeGitHub{answers: []map[string]any{pending, granted}}
	flow, _ := gh.flow(t)
	p, err := flow.Begin(t.Context())
	if err != nil {
		t.Fatal(err)
	}
	if p.UserCode != "WDJB-MJHT" || p.Page != "https://github.com/login/device" || time.Until(p.Expires) < 14*time.Minute {
		t.Fatalf("pending %+v", p)
	}
	// Kept as a file between the two runs.
	b, _ := json.Marshal(p)
	var again Pending
	if err := json.Unmarshal(b, &again); err != nil {
		t.Fatal(err)
	}
	token, err := flow.Finish(t.Context(), again)
	if err != nil || token.Access != "ghu_mona" {
		t.Fatalf("token %+v, %v", token, err)
	}
}

// GitHub's refresh token is single-use: many fplus processes renewing one
// lapsing login at once renew it once, and every one of them goes on with
// the renewed token, none told the login lapsed.
func TestConcurrentRenewalsRenewOnceAndAllGoOn(t *testing.T) {
	const server, n = "https://fplus.example", 12
	var mu sync.Mutex
	valid, renewals, asked := map[string]bool{"ghr_0": true}, 0, 0
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		mu.Lock()
		defer mu.Unlock()
		asked++
		time.Sleep(20 * time.Millisecond) // a round trip, so the race is real
		if !valid[r.FormValue("refresh_token")] {
			_ = json.NewEncoder(w).Encode(map[string]any{"error": "bad_refresh_token"})
			return
		}
		delete(valid, r.FormValue("refresh_token"))
		renewals++
		next := fmt.Sprintf("ghr_%d", renewals)
		valid[next] = true
		_ = json.NewEncoder(w).Encode(map[string]any{"access_token": "ghu_" + next, "refresh_token": next, "expires_in": 28800})
	}))
	defer srv.Close()
	path := filepath.Join(t.TempDir(), "logins.json")
	if err := loginFile(path).Save(server, Token{Access: "ghu_0", Refresh: "ghr_0", Expires: time.Now().Add(time.Minute)}); err != nil {
		t.Fatal(err)
	}
	var wg sync.WaitGroup
	got := make([]string, n)
	errs := make([]error, n)
	for i := range n {
		wg.Add(1)
		go func() {
			defer wg.Done()
			// Each its own store and lock file handle, as separate processes have.
			creds := Credentials(preferring{failing{}, loginFile(path)}, server, func(context.Context) (Flow, error) { return Flow{Server: srv.URL}, nil })
			got[i], errs[i] = creds(context.Background())
		}()
	}
	wg.Wait()
	for i := range n {
		if errs[i] != nil || got[i] != "Bearer ghu_ghr_1" {
			t.Fatalf("call %d: got %q err=%v, want the one renewed token", i, got[i], errs[i])
		}
	}
	if renewals != 1 || asked != 1 {
		t.Fatalf("%d renewals of %d asked, want 1 of 1: the rest wait and use it", renewals, asked)
	}
}

// failing is a store that cannot be used, as a keychain with nobody at the machine.
type failing struct{}

func (failing) Load(string) (Token, error) { return Token{}, errors.New("no keychain") }
func (failing) Save(string, Token) error   { return errors.New("no keychain") }
func (failing) Delete(string) error        { return errors.New("no keychain") }

// The same across processes: N copies of this test binary, each renewing
// the one lapsing login of a shared file, as N fplus status calls do.
func TestConcurrentRenewalsAcrossProcesses(t *testing.T) {
	const server, n = "https://fplus.example", 8
	if os.Getenv("LOGIN_RENEW_CHILD") != "" {
		creds := Credentials(preferring{failing{}, loginFile(os.Getenv("LOGIN_RENEW_FILE"))}, server, func(context.Context) (Flow, error) { return Flow{Server: os.Getenv("LOGIN_RENEW_SERVER")}, nil })
		got, err := creds(context.Background())
		if err != nil {
			fmt.Println("error:", err)
			os.Exit(1)
		}
		fmt.Println(got)
		return
	}
	var mu sync.Mutex
	valid, asked := map[string]bool{"ghr_0": true}, 0
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		mu.Lock()
		defer mu.Unlock()
		asked++
		time.Sleep(20 * time.Millisecond)
		if !valid[r.FormValue("refresh_token")] {
			_ = json.NewEncoder(w).Encode(map[string]any{"error": "bad_refresh_token"})
			return
		}
		delete(valid, r.FormValue("refresh_token"))
		valid["ghr_1"] = true
		_ = json.NewEncoder(w).Encode(map[string]any{"access_token": "ghu_1", "refresh_token": "ghr_1", "expires_in": 28800})
	}))
	defer srv.Close()
	path := filepath.Join(t.TempDir(), "logins.json")
	if err := loginFile(path).Save(server, Token{Access: "ghu_0", Refresh: "ghr_0", Expires: time.Now().Add(time.Minute)}); err != nil {
		t.Fatal(err)
	}
	cmds := make([]*exec.Cmd, n)
	outs := make([]*strings.Builder, n)
	for i := range n {
		outs[i] = &strings.Builder{}
		cmds[i] = exec.Command(os.Args[0], "-test.run=^TestConcurrentRenewalsAcrossProcesses$")
		cmds[i].Env = append(os.Environ(), "LOGIN_RENEW_CHILD=1", "LOGIN_RENEW_FILE="+path, "LOGIN_RENEW_SERVER="+srv.URL)
		cmds[i].Stdout = outs[i]
		if err := cmds[i].Start(); err != nil {
			t.Fatal(err)
		}
	}
	for i := range n {
		if err := cmds[i].Wait(); err != nil || !strings.Contains(outs[i].String(), "Bearer ghu_1") {
			t.Fatalf("process %d: %v\n%s", i, err, outs[i])
		}
	}
	if asked != 1 {
		t.Fatalf("GitHub was asked to renew %d times, want once", asked)
	}
}

// A renewal that hangs fails the command fast, saying to sign in again,
// and so does waiting for another process's renewal that hangs.
func TestAHangingRenewalFailsFast(t *testing.T) {
	const server = "https://fplus.example"
	was := RenewWait
	RenewWait = 200 * time.Millisecond
	defer func() { RenewWait = was }()
	release := make(chan struct{})
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		select {
		case <-release:
		case <-r.Context().Done():
		}
	}))
	defer srv.Close()
	defer close(release)
	path := filepath.Join(t.TempDir(), "logins.json")
	if err := loginFile(path).Save(server, Token{Access: "ghu_0", Refresh: "ghr_0", Expires: time.Now().Add(-time.Hour)}); err != nil {
		t.Fatal(err)
	}
	creds := Credentials(loginFile(path), server, func(context.Context) (Flow, error) { return Flow{Server: srv.URL}, nil })
	start := time.Now()
	_, err := creds(context.Background())
	if !errors.Is(err, ErrLapsed) || !strings.Contains(err.Error(), "the GitHub sign-in has lapsed: run fplus login") || time.Since(start) > 2*time.Second {
		t.Fatalf("got %v after %s, want ErrLapsed within the bound", err, time.Since(start))
	}
	unlock, err := loginFile(path).lock()
	if err != nil {
		t.Fatal(err)
	}
	defer unlock()
	start = time.Now()
	if _, err := creds(context.Background()); !errors.Is(err, ErrLapsed) || time.Since(start) > 2*time.Second {
		t.Fatalf("behind a held lock: got %v after %s, want ErrLapsed within the bound", err, time.Since(start))
	}
}

// A copy of a home's logins (cp -R, or onto another machine) holds the same
// single-use refresh token: it may use the access token, but never renews
// it, which would end the original's login.
func TestACopiedLoginIsNotRenewed(t *testing.T) {
	const server = "https://fplus.example"
	asked := 0
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		asked++
		_ = json.NewEncoder(w).Encode(map[string]any{"access_token": "ghu_1", "refresh_token": "ghr_1", "expires_in": 28800})
	}))
	defer srv.Close()
	flow := func(context.Context) (Flow, error) { return Flow{Server: srv.URL}, nil }
	dir := t.TempDir()
	orig := filepath.Join(dir, "a", "logins.json")
	if err := loginFile(orig).Save(server, Token{Access: "ghu_0", Refresh: "ghr_0", Expires: time.Now().Add(time.Hour)}); err != nil {
		t.Fatal(err)
	}
	b, err := os.ReadFile(orig)
	if err != nil {
		t.Fatal(err)
	}
	copied := filepath.Join(dir, "b", "logins.json")
	if err := os.MkdirAll(filepath.Dir(copied), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(copied, b, 0o600); err != nil {
		t.Fatal(err)
	}
	if got, err := Credentials(loginFile(copied), server, flow)(context.Background()); err != nil || got != "Bearer ghu_0" {
		t.Fatalf("a fresh copied token: got %q err=%v, want it used", got, err)
	}
	// Lapsing: the copy says to sign in here, and GitHub is never asked.
	for _, p := range []string{orig, copied} {
		var logins map[string]Token
		b, _ := os.ReadFile(p)
		_ = json.Unmarshal(b, &logins)
		tk := logins[server]
		tk.Expires = time.Now().Add(time.Minute)
		logins[server] = tk
		b, _ = json.Marshal(logins)
		_ = os.WriteFile(p, b, 0o600)
	}
	if _, err := Credentials(loginFile(copied), server, flow)(context.Background()); !errors.Is(err, ErrCopied) || asked != 0 {
		t.Fatalf("a lapsing copy: got %v with %d renewals, want ErrCopied and none", err, asked)
	}
	// The original renews as ever.
	if got, err := Credentials(loginFile(orig), server, flow)(context.Background()); err != nil || got != "Bearer ghu_1" || asked != 1 {
		t.Fatalf("the original: got %q err=%v after %d renewals", got, err, asked)
	}
}
