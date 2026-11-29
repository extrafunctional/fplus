package fplus

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"time"

	"exfun.app/fplus/skills"
)

// dstSkills are the DST skills a customer's own agent follows (the same text
// our hosted agents follow; GET /v1/dst/skills serves it too).
var dstSkills = skills.Versioned

// oldSkills were installed as skills of their own before fplus-dst held
// them all: an install
// removes them, so one copy of each page remains.
var oldSkills = []string{"dst-triage", "dst-strategy", "dst-expert", "dst-reproduce"}

// skillsVersionsFile, beside the installed skills, says which version of
// each was installed, so fplus can tell when exfun.app has a newer one.
const skillsVersionsFile = ".versions"

// installDstSkills writes the DST skills under dir (a project's
// .claude/skills).
func installDstSkills(dir, server string, out io.Writer) error {
	// Written through a root: for a folder named relative to here (.claude/skills, the default), a root here, so a
	// link the repository committed anywhere on the way (.claude -> ~/.ssh, .claude/skills/fplus-dst -> ../..) is
	// never followed out of it; a folder named absolute is the person's own choice, its links theirs.
	base, sub := ".", filepath.Clean(dir)
	if filepath.IsAbs(dir) {
		base, sub = sub, "."
		if err := os.MkdirAll(base, 0o755); err != nil {
			return err
		}
	}
	shown, err := filepath.Abs(dir)
	if err != nil {
		return err
	}
	_, _ = fmt.Fprintf(out, "Installing fplus-dst skills into %s\n", shown)
	server = strings.TrimRight(strings.TrimSpace(server), "/")
	versions := map[string]int{}
	root, err := os.OpenRoot(base)
	if err != nil {
		return err
	}
	defer func() { _ = root.Close() }()
	if err := root.MkdirAll(sub, 0o755); err != nil {
		return err
	}
	for _, old := range oldSkills {
		if err := root.RemoveAll(filepath.Join(sub, old)); err != nil {
			return err
		}
	}
	for _, name := range dstSkills {
		b, err := skills.FS.ReadFile(name + "/SKILL.md")
		if err != nil {
			return err
		}
		versions[name] = skills.Version(string(b))
		files, err := skills.Files(name)
		if err != nil {
			return err
		}
		for _, f := range files {
			b, err := skills.FS.ReadFile(name + "/" + f)
			if err != nil {
				return err
			}
			if filepath.Ext(f) == ".md" && server != "" && server != "https://exfun.app" {
				b = []byte(strings.ReplaceAll(string(b), "https://exfun.app", server))
			}
			rel := filepath.Join(name, filepath.FromSlash(f))
			if err := root.MkdirAll(filepath.Join(sub, filepath.Dir(rel)), 0o755); err != nil {
				return err
			}
			if err := root.WriteFile(filepath.Join(sub, rel), b, 0o644); err != nil {
				return err
			}
			_, _ = fmt.Fprintf(out, "wrote %s\n", filepath.Join(shown, rel))
		}
	}
	b, _ := json.Marshal(versions)
	return root.WriteFile(filepath.Join(sub, skillsVersionsFile), b, 0o644)
}

// staleSkills is the notice that the DST skills installed under dir are
// older than exfun.app's (empty: none installed there, or all current).
// It asks at most once a day (a stamp in fplus's cache folder), within a
// second, so no command waits on it.
func staleSkills(ctx context.Context, server, dir string, now time.Time) string {
	for _, old := range oldSkills {
		if _, err := os.Stat(filepath.Join(dir, old)); err == nil {
			return "Your DST skills here are from before they became one skill set, fplus-dst: fplus dst skills install updates them."
		}
	}
	if _, err := os.Stat(filepath.Join(dir, dstSkills[0])); err != nil {
		return "" // no DST skills installed here
	}
	cache, err := os.UserCacheDir()
	if err != nil {
		return ""
	}
	stamp := filepath.Join(cache, "fplus", "skills-checked")
	if fi, err := os.Stat(stamp); err == nil && now.Sub(fi.ModTime()) < 24*time.Hour {
		return ""
	}
	_ = os.MkdirAll(filepath.Dir(stamp), 0o755)
	_ = os.WriteFile(stamp, nil, 0o644)
	_ = os.Chtimes(stamp, now, now)
	installed := map[string]int{}
	if b, err := os.ReadFile(filepath.Join(dir, skillsVersionsFile)); err == nil {
		_ = json.Unmarshal(b, &installed)
	}
	ctx, cancel := context.WithTimeout(ctx, time.Second)
	defer cancel()
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, strings.TrimRight(server, "/")+"/v1/dst/skills", nil)
	if err != nil {
		return ""
	}
	res, err := http.DefaultClient.Do(req)
	if err != nil {
		return ""
	}
	defer func() { _ = res.Body.Close() }()
	var list struct {
		Skills []struct {
			Name    string `json:"name"`
			Version int    `json:"version"`
		} `json:"skills"`
	}
	if res.StatusCode != http.StatusOK || json.NewDecoder(res.Body).Decode(&list) != nil {
		return ""
	}
	for _, s := range list.Skills {
		if s.Version > installed[s.Name] {
			return "your installed skills are out of date: fplus dst skills install"
		}
	}
	return ""
}
