package fplus

import (
	"context"
	"path/filepath"
	"strings"
	"testing"
)

// fplus answers a command it does not know with its usage, needing no config.
func TestUnknownCommandsGetTheUsage(t *testing.T) {
	home := t.TempDir()
	t.Setenv("HOME", home)
	t.Setenv("XDG_CONFIG_HOME", filepath.Join(home, ".config"))
	t.Setenv("EXFUN_DST_TOKEN", "")
	for _, args := range [][]string{{"worker"}, {"audit", "x"}, {"setup", "https://exfun.app"}, {"-tenant", "t", "tasks"}, {"skills"}} {
		err := Run(context.Background(), args)
		if err == nil || err.Error() != Usage {
			t.Errorf("fplus %s: %v, want the usage", strings.Join(args, " "), err)
		}
	}
}
