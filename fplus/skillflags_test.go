package fplus

import (
	"context"
	"io"
	"io/fs"
	"maps"
	"os"
	"regexp"
	"slices"
	"strings"
	"testing"

	"exfun.app/fplus/skills"
)

// Every `fplus dst COMMAND … -flag` the skill tells an agent to run is a flag that command takes today: a flag the
// CLI refuses (its help doesn't name the command) or renamed makes an agent following the skill fail.
func TestSkillDstFlagsAreTheCommandsFlags(t *testing.T) {
	cmds := append(slices.Collect(maps.Keys(dstArgs)), "image push", "stop", "share")
	slices.SortFunc(cmds, func(a, b string) int { return len(b) - len(a) }) // longest first: "image push" before "image"
	takes := map[string]map[string]bool{}
	flagsOf := func(cmd string) map[string]bool {
		if f, ok := takes[cmd]; ok {
			return f
		}
		r, w, _ := os.Pipe()
		old := os.Stderr
		os.Stderr = w
		_ = dstCmd(context.Background(), nil, append(strings.Fields(cmd), "-h"), io.Discard)
		os.Stderr = old
		_ = w.Close()
		b, _ := io.ReadAll(r)
		f := map[string]bool{}
		for _, m := range regexp.MustCompile(`(?m)^  -([a-z][a-z0-9-]*)`).FindAllStringSubmatch(string(b), -1) {
			f[m[1]] = true
		}
		takes[cmd] = f
		return f
	}
	use := regexp.MustCompile("fplus dst ([a-z][^`\\n|;&]*)")
	checked := 0
	_ = fs.WalkDir(skills.FS, "fplus-dst", func(path string, d fs.DirEntry, err error) error {
		if err != nil || d.IsDir() || !strings.HasSuffix(path, ".md") {
			return err
		}
		b, _ := skills.FS.ReadFile(path)
		for i, line := range strings.Split(string(b), "\n") {
			for _, m := range use.FindAllStringSubmatch(line, -1) {
				rest := m[1]
				cmd := ""
				for _, c := range cmds {
					if strings.HasPrefix(rest, c) && (len(rest) == len(c) || !isLetter(rest[len(c)])) {
						cmd = c
						break
					}
				}
				if cmd == "" {
					continue
				}
				seg, _, _ := strings.Cut(rest[len(cmd):], " -- ") // after --, the test's own arguments
				seg, _, _ = strings.Cut(seg, "  ")
				for _, f := range regexp.MustCompile(`(?:^|\s)-([a-z][a-z0-9-]*)`).FindAllStringSubmatch(seg, -1) {
					checked++
					if f[1] != "h" && !flagsOf(cmd)[f[1]] {
						t.Errorf("%s:%d: fplus dst %s takes no -%s", path, i+1, cmd, f[1])
					}
				}
			}
		}
		return nil
	})
	if checked < 20 {
		t.Fatalf("checked only %d flags: the skill's commands were not found", checked)
	}
}

func isLetter(b byte) bool { return b >= 'a' && b <= 'z' }
