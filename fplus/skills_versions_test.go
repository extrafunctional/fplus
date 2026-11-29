package fplus

import (
	"bytes"
	"context"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"exfun.app/fplus/skills"
)

// skills install records each skill's version; an older install, or one
// from before versions, is told it is out of date, at most once a day.
func TestStaleSkillsSaysOnceADay(t *testing.T) {
	t.Setenv("HOME", t.TempDir())
	t.Setenv("XDG_CACHE_HOME", t.TempDir())
	dir := t.TempDir()
	if err := installDstSkills(dir, "", io.Discard); err != nil {
		t.Fatal(err)
	}
	var got map[string]int
	b, _ := os.ReadFile(filepath.Join(dir, skillsVersionsFile))
	if err := json.Unmarshal(b, &got); err != nil || got["fplus-dst"] < 1 {
		t.Fatalf("versions recorded: %s", b)
	}
	newer := got["fplus-dst"]
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		_ = json.NewEncoder(w).Encode(map[string]any{"skills": []map[string]any{{"name": "fplus-dst", "version": newer}}})
	}))
	defer srv.Close()
	now := time.Now()
	if note := staleSkills(context.Background(), srv.URL, dir, now); note != "" {
		t.Fatalf("current install: %q", note)
	}
	newer++
	if note := staleSkills(context.Background(), srv.URL, dir, now.Add(time.Hour)); note != "" {
		t.Fatalf("asked twice in a day: %q", note)
	}
	if note := staleSkills(context.Background(), srv.URL, dir, now.Add(25*time.Hour)); note != "your installed skills are out of date: fplus dst skills install" {
		t.Fatalf("a newer one: %q", note)
	}
	// An install from before versions counts as out of date.
	_ = os.Remove(filepath.Join(dir, skillsVersionsFile))
	newer = skills.Version("version: 1")
	if note := staleSkills(context.Background(), srv.URL, dir, now.Add(50*time.Hour)); note == "" {
		t.Fatal("an install with no versions is out of date")
	}
	// No DST skills installed here: nothing to say.
	if note := staleSkills(context.Background(), srv.URL, t.TempDir(), now.Add(75*time.Hour)); note != "" {
		t.Fatalf("nothing installed: %q", note)
	}
}

func TestInstallDstSkillsRewritesServer(t *testing.T) {
	dir := t.TempDir()
	var out bytes.Buffer
	const server = "https://dst.example.test"
	if err := installDstSkills(dir, server+"/", &out); err != nil {
		t.Fatal(err)
	}
	if !strings.HasPrefix(out.String(), "Installing fplus-dst skills into "+dir+"\n") {
		t.Fatalf("install location: %q", out.String())
	}
	for _, name := range []string{"SKILL.md", "hypotheses.md"} {
		b, err := os.ReadFile(filepath.Join(dir, "fplus-dst", name))
		if err != nil {
			t.Fatal(err)
		}
		if strings.Contains(string(b), "https://exfun.app") || !strings.Contains(string(b), server+"/api.md") {
			t.Fatalf("%s did not use %s", name, server)
		}
	}
}

// skills install writes only inside its folder: a link there (a repository's .claude/skills/fplus-dst -> ../..)
// is never followed out of it.
func TestInstallDstSkillsFollowsNoLinkOut(t *testing.T) {
	dir, elsewhere := t.TempDir(), t.TempDir()
	if err := os.Symlink(elsewhere, filepath.Join(dir, "fplus-dst")); err != nil {
		t.Fatal(err)
	}
	if err := installDstSkills(dir, "", io.Discard); err == nil {
		t.Fatal("skills install wrote through a link out of its folder")
	}
	if entries, _ := os.ReadDir(elsewhere); len(entries) != 0 {
		t.Fatalf("wrote %v", entries)
	}
}

// skills install into a folder named relative to here follows no link the repository committed on the way:
// .claude -> a folder outside is refused, nothing written there.
func TestInstallDstSkillsFollowsNoLinkOnTheWay(t *testing.T) {
	repo, elsewhere := t.TempDir(), t.TempDir()
	if err := os.Symlink(elsewhere, filepath.Join(repo, ".claude")); err != nil {
		t.Fatal(err)
	}
	t.Chdir(repo)
	if err := installDstSkills(filepath.Join(".claude", "skills"), "", io.Discard); err == nil {
		t.Fatal("skills install wrote through .claude, a link out of the repository")
	}
	if entries, _ := os.ReadDir(elsewhere); len(entries) != 0 {
		t.Fatalf("wrote %v", entries)
	}
}
