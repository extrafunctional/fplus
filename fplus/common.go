package fplus

import (
	"context"
	"errors"
	"flag"
	"fmt"
	"net"
	"net/http"
	"os"
	"os/exec"
	"strings"

	"exfun.app/fplus/api"
	"exfun.app/fplus/fplusconfig"
	"exfun.app/fplus/login"
)

// Target is the configuration the command runs against, for explain.
var Target fplusconfig.Config

// Explain adds to an error what to do about it.
func Explain(err error) error {
	var se *api.StatusError
	var opErr *net.OpError
	switch {
	case errors.Is(err, login.ErrNotLoggedIn):
		return fmt.Errorf("not logged in to %s: run `fplus login`", Target.Server)
	case errors.As(err, &se) && se.Status == http.StatusUnauthorized && os.Getenv("EXFUN_DST_TOKEN") != "":
		return fmt.Errorf("%s refused EXFUN_DST_TOKEN: %s", Target.Server, se.Message)
	case errors.As(err, &se) && se.Status == http.StatusUnauthorized:
		return fmt.Errorf("%s refused your login: run `fplus login`", Target.Server)
	case errors.As(err, &se) && se.Status == http.StatusNotFound && strings.Contains(se.Message, "not in it"):
		return fmt.Errorf("you are not in team %q on %s, or it does not exist: ask one of its admins to add you", Target.Tenant, Target.Server)
	case errors.As(err, &opErr) && opErr.Op == "dial":
		return fmt.Errorf("cannot reach %s: check this machine's network and try again (%w)", Target.Server, err)
	case errors.As(err, &se) && err == error(se):
		return errors.New(se.Message)
	case errors.As(err, &se):
		// Said with what fplus was doing when it was answered.
		return errors.New(strings.Replace(err.Error(), se.Error(), se.Message, 1))
	}
	return err
}

// writeConfig writes fplus.yaml for a server and tenant.
func writeConfig(path, server, tenant, devToken string) error {
	var b strings.Builder
	fmt.Fprintf(&b, "# f+ settings for this machine.\n")
	fmt.Fprintf(&b, "server: %s\ntenant: %s\n", server, tenant)
	if devToken != "" {
		fmt.Fprintf(&b, "token: %q\n", devToken)
	}
	return fplusconfig.Save(path, b.String())
}

// isHelpArg reports whether s is an explicit help token.
func isHelpArg(s string) bool {
	return s == "-h" || s == "-help" || s == "--help" || s == "help"
}

// ParseInterspersed parses flags wherever they are among the arguments,
// stopping flag parsing after a "--" terminator, and returns the positional
// arguments.
func ParseInterspersed(fs *flag.FlagSet, args []string) ([]string, error) {
	var pos []string
	for {
		if err := fs.Parse(args); err != nil {
			return nil, err
		}
		rem := fs.Args()
		consumed := len(args) - len(rem)
		if sawTerminator(fs, args[:consumed]) {
			return append(pos, rem...), nil
		}
		if len(rem) == 0 {
			return pos, nil
		}
		pos = append(pos, rem[0])
		args = rem[1:]
	}
}

// sawTerminator reports whether a prefix consumed by flag.FlagSet.Parse ended
// with a "--" flag terminator (rather than "--" as a non-bool flag's value).
func sawTerminator(fs *flag.FlagSet, consumed []string) bool {
	for i := 0; i < len(consumed); i++ {
		a := consumed[i]
		if a == "--" {
			return true
		}
		if strings.HasPrefix(a, "-") && !strings.Contains(a, "=") {
			if f := fs.Lookup(strings.TrimLeft(a, "-")); f != nil {
				if bf, ok := f.Value.(interface{ IsBoolFlag() bool }); !ok || !bf.IsBoolFlag() {
					i++ // skip flag value
				}
			}
		}
	}
	return false
}

// gitOut is git ARGS' output here, trimmed; "" when git fails.
func gitOut(ctx context.Context, args ...string) string {
	b, err := exec.CommandContext(ctx, "git", args...).Output()
	if err != nil {
		return ""
	}
	return strings.TrimSpace(string(b))
}
