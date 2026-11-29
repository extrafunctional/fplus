package skills

import (
	"strings"
	"testing"
)

// The setup skill (fplus-dst, also /dst.md) gives the image layout
// f+ DST accepts: a WORKDIR always set, never "leave it unset", and a path
// for a machine without Docker.
func TestTheSetupSkillSaysToSetWorkdir(t *testing.T) {
	b, err := FS.ReadFile("fplus-dst/SKILL.md")
	if err != nil {
		t.Fatal(err)
	}
	s := string(b)
	for _, want := range []string{"sets a `WORKDIR`", "<WORKDIR>/.fplus/environment/verify.sh", "fplus dst image push -go", "fplus dst image push -bin", "fplus mcp", "Check the platform"} {
		if !strings.Contains(s, want) {
			t.Errorf("fplus-dst lacks %q", want)
		}
	}
	for _, bad := range []string{"WORKDIR stays", "leave WORKDIR unset", "no WORKDIR is needed"} {
		if strings.Contains(s, bad) {
			t.Errorf("fplus-dst says %q", bad)
		}
	}
}
