package fplus

import (
	"cmp"
	"context"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"io"
	"io/fs"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"time"

	"exfun.app/fplus/api"
	"exfun.app/fplus/fplusconfig"
	"exfun.app/fplus/login"
)

const loginUsage = `usage: fplus login [-server https://exfun.app] [-team T] [-no-wait]
  sign in with GitHub; on a machine with no settings yet, also find (or make) your team and save them
  (on a terminal, prints the code and waits automatically; non-interactive or -no-wait uses two runs)`

// isInteractiveTTY reports whether stdin and stdout are both interactive terminals.
// Tests replace it to exercise both TTY and non-TTY flows.
var isInteractiveTTY = func() bool {
	in, err1 := os.Stdin.Stat()
	out, err2 := os.Stdout.Stat()
	return err1 == nil && err2 == nil &&
		in.Mode()&os.ModeCharDevice != 0 &&
		out.Mode()&os.ModeCharDevice != 0
}

// loginGitHub overrides GitHub's base URL in tests (empty uses login.DefaultGitHub).
var loginGitHub string

const defaultLoginServer = "https://exfun.app"

// loginCmd is fplus login. On a machine set up for a team it signs in again
// with GitHub. On one with no settings it sets the machine up (newConfig),
// so every later command works.
func loginCmd(ctx context.Context, args []string, tenant string) error {
	fs := flag.NewFlagSet("login", flag.ContinueOnError)
	fs.SetOutput(io.Discard)
	defaultServer := cmp.Or(os.Getenv("EXFUN_SERVER"), defaultLoginServer)
	server := fs.String("server", defaultServer, "the first time: the f+ server")
	team := fs.String("team", tenant, "the first time: your team, if you are in several")
	noWait := fs.Bool("no-wait", false, "print the GitHub code and exit without waiting (run fplus login again to finish)")
	devToken := fs.String("dev-token", "", "the first time: sign in with a dev token, on a server with dev logins")
	rest, err := ParseInterspersed(fs, args)
	if errors.Is(err, flag.ErrHelp) {
		fmt.Println(loginUsage)
		fs.SetOutput(os.Stdout)
		fs.PrintDefaults()
		return nil
	}
	if err != nil || len(rest) != 0 {
		return errors.New(loginUsage)
	}
	serverExplicit := false
	fs.Visit(func(f *flag.Flag) {
		if f.Name == "server" {
			serverExplicit = true
		}
	})
	waitForCode := !*noWait && isInteractiveTTY()
	cfg, ok, err := savedConfig(*team)
	if err != nil {
		return err
	}
	if ok {
		Target = cfg
		if waitForCode {
			return DoLogin(ctx, cfg)
		}
		return doLoginMode(ctx, cfg, false, *noWait)
	}
	srv := *server
	if !serverExplicit {
		if p, ok := loadPendingSignIn(); ok && p.Server != "" {
			srv = p.Server
		}
	}
	_, done, err := newConfig(ctx, srv, *team, *devToken, waitForCode, *noWait)
	if err != nil || !done {
		return err
	}
	fmt.Println("Next: fplus dst   (push an image, check, hunt)")
	return nil
}

func loadPendingSignIn() (pendingSignIn, bool) {
	dir, err := os.UserConfigDir()
	if err != nil {
		return pendingSignIn{}, false
	}
	b, err := os.ReadFile(filepath.Join(dir, "fplus", "sign-in.json"))
	if err != nil {
		return pendingSignIn{}, false
	}
	var p pendingSignIn
	if json.Unmarshal(b, &p) != nil || !time.Now().Before(p.Expires) {
		return pendingSignIn{}, false
	}
	return p, true
}

func loginAgainCmd(server string) string {
	if strings.TrimRight(server, "/") != defaultLoginServer {
		return "fplus login -server " + server
	}
	return "fplus login"
}

// savedConfig is this machine's settings for team (or its only team), if
// it has any.
func savedConfig(team string) (fplusconfig.Config, bool, error) {
	path, err := fplusconfig.Path(team)
	if errors.Is(err, fs.ErrNotExist) {
		return fplusconfig.Config{}, false, nil
	} else if err != nil {
		return fplusconfig.Config{}, false, err
	}
	cfg, err := fplusconfig.Load(path)
	if errors.Is(err, fs.ErrNotExist) {
		return fplusconfig.Config{}, false, nil
	}
	return cfg, err == nil, err
}

// newConfig sets this machine up for its person's team on server: they sign in
// (a dev token, or GitHub's device flow: signIn), their team is found or made
// if they are in none, and fplus.yaml is written. done is false when step 1 of
// a two-step login printed the code and returned cleanly without waiting.
func newConfig(ctx context.Context, server, team, devToken string, waitForCode, noWait bool) (fplusconfig.Config, bool, error) {
	server = strings.TrimRight(server, "/")
	probe := fplusconfig.Config{Server: server, Tenant: "-", Token: devToken}
	Target = probe
	if devToken == "" {
		done, err := signIn(ctx, server, waitForCode, noWait, false)
		if err != nil || !done {
			return fplusconfig.Config{}, false, err
		}
	}
	client, err := NewClient(probe)
	if err != nil {
		return fplusconfig.Config{}, false, err
	}
	teams, err := client.Teams(ctx)
	if err != nil {
		return fplusconfig.Config{}, false, Explain(err)
	}
	switch {
	case team != "" && !slices.Contains(teams, team):
		return fplusconfig.Config{}, false, fmt.Errorf("you are not in a team %s on %s; yours: %s", team, server, strings.Join(teams, ", "))
	case team != "":
	case len(teams) == 0:
		if team, err = client.StartTeam(ctx); err != nil {
			return fplusconfig.Config{}, false, Explain(err)
		}
		fmt.Printf("Made your team on %s: %s.\n", server, team)
	case len(teams) == 1:
		team = teams[0]
	default:
		return fplusconfig.Config{}, false, fmt.Errorf("you are in several teams on %s: %s; say which with -team NAME", server, strings.Join(teams, ", "))
	}
	path, err := fplusconfig.Path(team)
	if err != nil {
		return fplusconfig.Config{}, false, err
	}
	if err := writeConfig(path, server, team, devToken); err != nil {
		return fplusconfig.Config{}, false, err
	}
	fmt.Printf("Working with your team %s on %s.\n", team, server)
	cfg, err := fplusconfig.Load(path)
	return cfg, err == nil, err
}

type pendingSignIn struct {
	login.Pending
	Server string `json:"server,omitempty"`
}

// signIn signs this machine's person in to server with GitHub's device flow.
// When waitForCode is true (interactive TTY without -no-wait), it prints the
// code and polls until authorized in one run. Otherwise (non-TTY or -no-wait),
// step 1 prints the code, saves sign-in.json, and returns (false, nil) so
// agents can show the code without blocking or treating it as an error; step 2
// polls until authorized and returns (true, nil).
func signIn(ctx context.Context, server string, waitForCode, noWait, force bool) (bool, error) {
	store, err := login.Logins()
	if err != nil {
		return false, err
	}
	if !force {
		if _, err := store.Load(server); err == nil {
			return true, nil
		}
	}
	info, err := api.GetLoginInfo(ctx, server, nil)
	if err != nil {
		return false, fmt.Errorf("cannot reach %s: %w", server, err)
	}
	if info.GitHubClientID == "" {
		if force {
			return false, errors.New("the server has no GitHub App set up; use token in fplus.yaml")
		}
		return false, fmt.Errorf("%s has no GitHub sign-in; sign in with -dev-token", server)
	}
	flow := login.Flow{ClientID: info.GitHubClientID, GitHub: loginGitHub, Server: server}
	dir, err := os.UserConfigDir()
	if err != nil {
		return false, err
	}
	pending := filepath.Join(dir, "fplus", "sign-in.json")
	var p pendingSignIn
	if b, err := os.ReadFile(pending); err == nil && json.Unmarshal(b, &p) == nil && time.Now().Before(p.Expires) && (p.Server == "" || p.Server == server) {
		if noWait {
			fmt.Printf("Sign in with GitHub: open %s and enter the code %s\n", p.Page, p.UserCode)
			fmt.Printf("Then run `%s` again to finish (it will wait until the code is entered).\n", loginAgainCmd(server))
			return false, nil
		}
		fmt.Printf("Waiting for the code %s to be entered at %s...\n", p.UserCode, p.Page)
		wait, cancel := context.WithDeadline(ctx, p.Expires)
		defer cancel()
		t, err := flow.Finish(wait, p.Pending)
		_ = os.Remove(pending)
		if err != nil {
			if ctx.Err() != nil {
				return false, errors.New("sign-in cancelled")
			}
			return false, fmt.Errorf("the sign-in did not finish (%w): run this again for a new code", err)
		}
		if err := store.Save(server, t); err != nil {
			return false, err
		}
		fmt.Println("Signed in.")
		return true, nil
	}
	begun, err := flow.Begin(ctx)
	if err != nil {
		return false, err
	}
	if waitForCode {
		fmt.Printf("Open %s and enter the code %s\n", begun.Page, begun.UserCode)
		fmt.Println("Waiting for GitHub authorization... (Ctrl-C to cancel)")
		wait, cancel := context.WithDeadline(ctx, begun.Expires)
		defer cancel()
		t, err := flow.Finish(wait, begun)
		if err != nil {
			if ctx.Err() != nil {
				return false, errors.New("sign-in cancelled")
			}
			return false, fmt.Errorf("the sign-in did not finish (%w): run this again for a new code", err)
		}
		if err := store.Save(server, t); err != nil {
			return false, err
		}
		fmt.Println("Signed in.")
		return true, nil
	}
	b, _ := json.Marshal(pendingSignIn{Pending: begun, Server: server})
	if err := os.MkdirAll(filepath.Dir(pending), 0o700); err != nil {
		return false, err
	}
	if err := os.WriteFile(pending, b, 0o600); err != nil {
		return false, err
	}
	fmt.Printf("Sign in with GitHub: open %s and enter the code %s\n", begun.Page, begun.UserCode)
	fmt.Printf("Then run `%s` again to finish (it will wait until the code is entered).\n", loginAgainCmd(server))
	return false, nil
}

// DoLogin signs in again, on a machine set up for a team, with GitHub's
// device flow, waiting for the code.
func DoLogin(ctx context.Context, cfg fplusconfig.Config) error {
	return doLoginMode(ctx, cfg, true, false)
}

func doLoginMode(ctx context.Context, cfg fplusconfig.Config, waitForCode, noWait bool) error {
	if cfg.Token != "" {
		return errors.New("fplus.yaml sets token, so there is nothing to log in to")
	}
	done, err := signIn(ctx, strings.TrimRight(cfg.Server, "/"), waitForCode, noWait, true)
	if err != nil || !done {
		return err
	}
	fmt.Println("Logged in.")
	return nil
}
