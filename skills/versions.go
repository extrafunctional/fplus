package skills

import (
	"io/fs"
	"regexp"
	"sort"
	"strconv"
)

// Versioned are the skills a customer's own agent installs (fplus dst
// skills install) and our agents follow: one skill set, fplus-dst, whose
// SKILL.md links its other pages. Its SKILL.md says its version, bumped
// whenever any of its files changes (versions_test.go holds us to it).
var Versioned = []string{"fplus-dst"}

var versionLine = regexp.MustCompile(`(?m)^version: (\d+)$`)

// Version is the version a SKILL.md's text says it is (0: none).
func Version(text string) int {
	m := versionLine.FindStringSubmatch(text)
	if m == nil {
		return 0
	}
	n, _ := strconv.Atoi(m[1])
	return n
}

// Files are a skill's files, SKILL.md first, then the rest (a skill's
// recipes, say) by path, relative to the skill's folder.
func Files(name string) ([]string, error) {
	var out []string
	err := fs.WalkDir(FS, name, func(p string, d fs.DirEntry, err error) error {
		if err != nil || d.IsDir() {
			return err
		}
		if rel := p[len(name)+1:]; rel != "SKILL.md" {
			out = append(out, rel)
		}
		return nil
	})
	sort.Strings(out)
	return append([]string{"SKILL.md"}, out...), err
}
