package fplus

import (
	"context"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"testing"
)

// The fix's diff is the checkout against the finding's commit: a committed fix shows, the recipe's untracked files,
// gitignored files and build output stay out, and each is listed (TS sims 2026-11-27).
func TestWorkingDiffAgainstTheFindingsCommit(t *testing.T) {
	dir := t.TempDir()
	t.Chdir(dir)
	git := func(args ...string) string {
		t.Helper()
		out, err := exec.Command("git", append([]string{"-c", "user.email=t@t", "-c", "user.name=t"}, args...)...).CombinedOutput()
		if err != nil {
			t.Fatalf("git %v: %v %s", args, err, out)
		}
		return strings.TrimSpace(string(out))
	}
	write := func(p, s string) {
		t.Helper()
		_ = os.MkdirAll(filepath.Dir(p), 0o755)
		if err := os.WriteFile(p, []byte(s), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	git("init", "-q")
	write("a.go", "package a\n")
	write(".gitignore", "out/\n")
	git("add", ".")
	git("commit", "-qm", "base")
	base := git("rev-parse", "HEAD")
	write("a.go", "package a\n// fixed\n")
	git("commit", "-qam", "the fix, committed")
	write("b_test.go", "package a\n")
	write(".fplus/environment/verify.sh", "#!/bin/sh\n")
	write("out/x.txt", "ignored\n")
	write("app.bin", "\x00\x01binary")
	diff, _, files, skipped, err := workingDiff(context.Background(), func() string { return base })
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(diff, "+// fixed") || !strings.Contains(diff, "b_test.go") || strings.Contains(diff, "verify.sh") || strings.Contains(diff, "ignored") {
		t.Fatalf("diff:\n%s", diff)
	}
	slices.Sort(files)
	slices.Sort(skipped)
	if !slices.Equal(files, []string{"a.go", "b_test.go"}) || !slices.Equal(skipped, []string{".fplus/environment/verify.sh", "app.bin"}) {
		t.Fatalf("files %v, skipped %v", files, skipped)
	}
	// An unknown base is HEAD: the committed fix no longer shows.
	if diff, _, _, _, _ := workingDiff(context.Background(), func() string { return "0123456789abcdef0123456789abcdef01234567" }); strings.Contains(diff, "+// fixed") {
		t.Fatalf("unknown base diffed against something else:\n%s", diff)
	}
}
