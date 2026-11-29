// Package fplus is fplus, the command line client of f+ DST (exfun.app):
// login, dst, mcp, version and help (Usage). cmd/fplus runs it.
//
// Settings come from fplus.yaml: $FPLUS_CONFIG, else fplus/<tenant>/fplus.yaml in
// the user's configuration directory, one for each tenant this machine works
// for; `fplus -tenant NAME ...` picks one when there are several (see
// fplusconfig.Path).
package fplus

import (
	"cmp"
	"context"
	"errors"
	"flag"
	"fmt"
	"io/fs"
	"net/http"
	"os"
	"os/signal"
	"path/filepath"
	"strings"
	"syscall"
	"time"

	"exfun.app/fplus/api"
	"exfun.app/fplus/fplusconfig"
	"exfun.app/fplus/login"
)

// Usage is what fplus says by itself, to help, or to a command it
// does not know.
const Usage = `usage: fplus COMMAND
  fplus login     sign in with GitHub, and find (or make) your team
  fplus dst ...   deterministic simulation testing: push an image, check, hunt, findings, credits (fplus dst for more)
  fplus version   this build
  fplus update    the newest GitHub release, checked against its SHA256SUMS (it trusts the release; go install is stronger)
  fplus help      this`

// Main runs fplus with the process's arguments, and exits with 1 on an error.
func Main() {
	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()
	newerNotice(ctx, os.Args[1:])
	if err := Run(ctx, os.Args[1:]); err != nil {
		fmt.Fprintln(os.Stderr, "fplus:", Explain(err))
		os.Exit(1)
	}
}

// newerNotice says, in a line, when a newer fplus release exists or the server
// needs one: from what a background check saw, at most once a day, never
// waited on (updateNotice). Not in an agent's
// session, for fplus mcp, or in another build (Variant), which updates itself.
func newerNotice(ctx context.Context, args []string) {
	// Agents too, not only a terminal: they ran a stale fplus for hours (the
	// swarm's "feedback doesn't exist"). The line goes to stderr, apart from
	// any -json on stdout.
	if os.Getenv("FPLUS_SESSION_TOKEN") != "" || Variant != "" || (len(args) > 0 && args[0] == "mcp") {
		return
	}
	server := "https://exfun.app"
	if path, err := fplusconfig.Path(""); err == nil {
		if cfg, err := fplusconfig.Load(path); err == nil && cfg.Server != "" {
			server = cfg.Server
		}
	}
	dir, err := os.UserCacheDir()
	if err != nil {
		return
	}
	state := filepath.Join(dir, "fplus", "update.json")
	line, refresh := updateNotice(ctx, server, state, buildVersion(), time.Now(), fetchUpdate)
	if line != "" {
		fmt.Fprintln(os.Stderr, line)
	}
	if refresh != nil {
		go refresh() // best effort: a command that ends first leaves it to the next one
	}
}

// Run is fplus's commands (login, dst, mcp, version, help), and those of
// another build (First, Rest).
func Run(ctx context.Context, args []string) error {
	if len(args) == 0 {
		return errors.New(Usage)
	}
	if len(args) == 2 && args[0] == "help" && args[1] == "all" {
		fmt.Println(AllUsage())
		return nil
	}
	// Version and help need no config: a new machine asks them first.
	switch args[0] {
	case "version", "-version", "--version", "-v":
		fmt.Println(versionLine())
		return nil
	case "update":
		exe, err := os.Executable()
		if err == nil {
			exe, err = filepath.EvalSymlinks(exe)
		}
		if err != nil {
			return err
		}
		v, err := fplusUpdate(ctx, releases, exe, buildVersion())
		if err == nil && v == "" {
			fmt.Println("fplus is up to date")
		} else if err == nil {
			fmt.Printf("updated fplus to %s (SHA-256 checked against its SHA256SUMS)\n", v)
		}
		return err
	case "help", "-help", "--help", "-h":
		if len(args) == 1 {
			fmt.Println(Usage)
			return nil
		}
	case "dst":
		if len(args) == 1 || (len(args) == 2 && isHelpArg(args[1])) {
			fmt.Println(dstUsage)
			return nil
		}
		if args[1] == "help" && len(args) == 3 && args[2] == "advanced" {
			fmt.Println(dstAdvancedUsage)
			return nil
		}
	case "mcp":
		if len(args) == 2 && isHelpArg(args[1]) {
			fmt.Println(dstMCPUsage)
			return nil
		}
	}
	if done, err := First(ctx, args); done {
		return err
	}
	tenant, args := HoistGlobals(args)
	if len(args) == 0 {
		return errors.New(Usage)
	}
	switch args[0] {
	case "login":
		return loginCmd(ctx, args[1:], tenant)
	case "dst":
		return dstRun(ctx, args[1:], tenant)
	case "mcp":
		return dstMCPRun(ctx, args[1:], tenant)
	}
	return Rest(ctx, args, tenant)
}

// Another build of fplus, with more commands, sets these before Main: First
// runs before any config is read and says whether it took the command,
// Rest takes the commands fplus does not know, AllUsage is help all, and
// Variant (update.go) names its downloads.
var (
	First    = func(context.Context, []string) (bool, error) { return false, nil }
	Rest     = func(context.Context, []string, string) error { return errors.New(Usage) }
	AllUsage = func() string { return Usage }
)

// dstRun is fplus dst: as CI's DST token (EXFUN_DST_TOKEN), else as the
// sign-in of tenant's (or this machine's only) config.
func dstRun(ctx context.Context, args []string, tenant string) error {
	if len(args) == 0 {
		fmt.Println(dstUsage)
		return nil
	}
	if args[0] == "help" {
		if len(args) == 1 {
			fmt.Println(dstUsage)
			return nil
		}
		if len(args) == 2 && args[1] == "advanced" {
			fmt.Println(dstAdvancedUsage)
			return nil
		}
		args = append(append([]string(nil), args[1:]...), "-h")
	} else if isHelpArg(args[0]) {
		fmt.Println(dstUsage)
		return nil
	}
	return helped(args, dstRunAs(ctx, args, tenant))
}

// helped is a command's answer to an explicit help request (dstHelp) as a
// success, printed: agents take a nonzero exit as failure. Usage after a
// wrong invocation stays an error.
func helped(args []string, err error) error {
	if err == nil || !dstHelp(args) {
		return err
	}
	if errors.Is(err, flag.ErrHelp) {
		return nil // the flags were printed already
	}
	if strings.HasPrefix(err.Error(), "usage: ") {
		fmt.Println(err)
		return nil
	}
	return err
}

func dstRunAs(ctx context.Context, args []string, tenant string) error {
	// scan reads GitHub, not DST: as the fplus sign-in where there is one,
	// else the person's own GitHub token (scanAuth), even beside a DST token.
	// The sample flake, init, and skills install need no sign-in: they are step one, before anything is set up.
	if len(args) > 0 && args[0] == "sample" {
		return dstSample(ctx, os.Stdout, args[1:]...)
	}
	if len(args) > 0 && args[0] == "init" {
		return dstInit(os.Stdout, args[1:])
	}
	if len(args) > 0 && args[0] == "skills" {
		server := cmp.Or(os.Getenv("EXFUN_SERVER"), "https://exfun.app")
		if os.Getenv("EXFUN_DST_TOKEN") == "" {
			if cfg, _, err := LoadConfig(tenant); err == nil && cfg.Server != "" {
				server = cfg.Server
			}
		}
		client, err := api.NewClient(server, "none", api.Token(""), &http.Client{Transport: noServer{errors.New("not set up on this machine yet")}})
		if err != nil {
			return err
		}
		return dstCmd(ctx, client, args, os.Stdout)
	}
	if len(args) > 0 && args[0] == "scan" {
		var cfg *fplusconfig.Config
		if os.Getenv("EXFUN_DST_TOKEN") == "" {
			if c, _, err := LoadConfig(tenant); err == nil {
				cfg = &c
				if cfg.DstTeam != "" && !hasTeamFlag(args[1:]) {
					args = append(args, "-team", cfg.DstTeam)
				}
			}
		}
		return dstScan(ctx, cfg, args[1:], os.Stdout)
	}
	if os.Getenv("EXFUN_DST_TOKEN") != "" {
		// The token wins over a sign-in: say so when one was asked for.
		if tenant != "" {
			fmt.Fprintf(os.Stderr, "fplus: EXFUN_DST_TOKEN is set, so this calls as that token in team %s, not as your sign-in for -tenant %s (unset EXFUN_DST_TOKEN to use the sign-in)\n", cmp.Or(os.Getenv("EXFUN_TEAM"), "(EXFUN_TEAM unset)"), tenant)
		}
		client, err := dstEnvClient(teamFlag(args[1:]))
		if err != nil {
			return err
		}
		return dstCmd(ctx, client, args, os.Stdout)
	}
	cfg, _, err := LoadConfig(tenant)
	if err != nil && (dstHelp(args) || !needsConfigBeforeCmd(args)) {
		// Help, unknown commands, and bad argument counts never need a tenant:
		// the command runs with a client whose every call fails with why there
		// is none (except commands that do local work or print tenant-specific
		// output without hitting the server first).
		client, cerr := api.NewClient("http://fplus.invalid", "none", api.Token(""), &http.Client{Transport: noServer{err}})
		if cerr != nil {
			return cerr
		}
		if err := dstCmd(ctx, client, args, os.Stdout); err != nil {
			var n noServer
			if errors.As(err, &n) {
				return n.err
			}
			return err
		}
		return nil
	}
	if err != nil {
		return err
	}
	client, err := NewClient(cfg)
	if err != nil {
		return err
	}
	if cfg.DstTeam != "" {
		client = client.ForTeam(cfg.DstTeam)
	}
	return dstCmd(ctx, client, args, os.Stdout, &cfg)
}

// needsConfigBeforeCmd reports whether args (after dst) would do local work
// (building an image, reading git diff) or print tenant-dependent output
// without making an API call first, so they must fail with "not set up" before
// running without a config.
func needsConfigBeforeCmd(args []string) bool {
	if len(args) == 0 {
		return false
	}
	switch args[0] {
	case "ci-workflow":
		return !hasTeamFlag(args[1:])
	case "codemode":
		return true
	case "fixcheck":
		return len(args) >= 2
	case "image":
		return len(args) >= 3 && args[1] == "push"
	}
	return false
}

// teamFlag is the value of -team in args (-team T or -team=T), "" without one.
func teamFlag(args []string) string {
	for i, arg := range args {
		if v, ok := strings.CutPrefix(arg, "-team="); ok {
			return v
		}
		if arg == "-team" && i+1 < len(args) {
			return args[i+1]
		}
	}
	return ""
}

func hasTeamFlag(args []string) bool {
	for _, arg := range args {
		if arg == "-team" || strings.HasPrefix(arg, "-team=") {
			return true
		}
	}
	return false
}

// dstHelp is whether args (after dst) ask for help: help as the command or
// its subcommand (hypo help), or -h, -help or --help before any "--".
func dstHelp(args []string) bool {
	for i, a := range args {
		if a == "--" {
			return false
		}
		if a == "-h" || a == "-help" || a == "--help" || a == "help" && i <= 1 {
			return true
		}
	}
	return false
}

// noServer is a transport that never reaches a server, and its error: each
// request fails with err, why fplus has no server to call.
type noServer struct{ err error }

func (n noServer) Error() string { return n.err.Error() }

func (n noServer) RoundTrip(*http.Request) (*http.Response, error) { return nil, n }

// LoadConfig is tenant's config (this machine's only one for ""), and its
// file, made the commands' target.
func LoadConfig(tenant string) (fplusconfig.Config, string, error) {
	notSetUp := errors.New("not set up on this machine yet: fplus login (it finds or makes your team), or set EXFUN_DST_TOKEN and EXFUN_TEAM for a DST token")
	path, err := fplusconfig.Path(tenant)
	if errors.Is(err, fs.ErrNotExist) {
		return fplusconfig.Config{}, "", notSetUp
	} else if err != nil {
		return fplusconfig.Config{}, "", err
	}
	cfg, err := fplusconfig.Load(path)
	if errors.Is(err, fs.ErrNotExist) {
		return fplusconfig.Config{}, "", notSetUp
	} else if err != nil {
		return fplusconfig.Config{}, "", err
	}
	Target = cfg
	return cfg, path, nil
}

// dstEnvClient is CI's and agents' way in, with no config or login: the DST token in EXFUN_DST_TOKEN, for the team
// EXFUN_TEAM or else flagTeam (the command's -team: an agent handed only a token and its team's name passes -team),
// on EXFUN_SERVER (exfun.app by default).
func dstEnvClient(flagTeam string) (*api.Client, error) {
	team, server := cmp.Or(os.Getenv("EXFUN_TEAM"), flagTeam), cmp.Or(os.Getenv("EXFUN_SERVER"), "https://exfun.app")
	if team == "" {
		return nil, errors.New("EXFUN_DST_TOKEN is set: name its team with EXFUN_TEAM or -team TEAM")
	}
	Target = fplusconfig.Config{Server: server, Tenant: team}
	return api.NewClient(server, team, api.Token(os.Getenv("EXFUN_DST_TOKEN")), nil)
}

// NewClient is a client of cfg's server and team, signed in as cfg says (Auth).
func NewClient(cfg fplusconfig.Config) (*api.Client, error) {
	a, err := Auth(cfg)
	if err != nil {
		return nil, err
	}
	return api.NewClient(cfg.Server, cfg.Tenant, a, nil)
}

// Auth is how fplus signs in: fplus.yaml's token, or `fplus login`'s.
func Auth(cfg fplusconfig.Config) (api.Auth, error) {
	if cfg.Token != "" {
		return api.Token(cfg.Token), nil
	}
	store, err := login.Logins()
	if err != nil {
		return nil, err
	}
	flow := func(ctx context.Context) (login.Flow, error) {
		info, err := api.GetLoginInfo(ctx, cfg.Server, nil)
		return login.Flow{ClientID: info.GitHubClientID, Server: cfg.Server}, err
	}
	return api.Auth(login.Credentials(store, cfg.Server, flow)), nil
}

// versionLine is this build as fplus prints it: the sha256 of its binary,
// which is what exfun.app publishes beside each download.
func versionLine() string {
	if sha := ThisSHA(); sha != "" {
		return "fplus " + cmp.Or(buildVersion(), sha[:min(12, len(sha))]) + " (sha256 " + sha + ")"
	}
	return "fplus (a development build)"
}

// HoistGlobals takes -tenant NAME out of args wherever it is (before or after the command, or -tenant=NAME), and moves
// a -team NAME (or -team=NAME) that comes before the dst command's own words (fplus -team T dst ..., fplus dst -team T findings) to
// the end of them, where dst takes it: the flags work in either position.
func HoistGlobals(args []string) (tenant string, out []string) {
	var team string
	end := len(args)
	for i, a := range args {
		if a == "--" {
			end = i
			break
		}
	}
	for i := 0; i < len(args); i++ {
		a := args[i]
		if i >= end {
			out = append(out, args[i:]...)
			break
		}
		switch {
		case (a == "-tenant" || a == "--tenant") && i+1 < end:
			tenant, i = args[i+1], i+1
		case strings.HasPrefix(a, "-tenant=") || strings.HasPrefix(a, "--tenant="):
			tenant = a[strings.Index(a, "=")+1:]
		// -team before the command, or straight after dst: only these are moved (later, a command's own flag).
		case (a == "-team" || a == "--team") && i+1 < end && (len(out) == 0 || (len(out) == 1 && out[0] == "dst")):
			team, i = args[i+1], i+1
		case (strings.HasPrefix(a, "-team=") || strings.HasPrefix(a, "--team=")) && (len(out) == 0 || (len(out) == 1 && out[0] == "dst")):
			team = a[strings.Index(a, "=")+1:]
		default:
			out = append(out, a)
		}
	}
	if team != "" && len(out) > 0 && (out[0] == "dst" || out[0] == "mcp") {
		tail := []string{}
		for j, a := range out {
			if a == "--" {
				tail = append([]string(nil), out[j:]...)
				out = out[:j]
				break
			}
		}
		out = append(append(out, "-team", team), tail...)
	}
	return tenant, out
}
