package fplus

import (
	"bytes"
	"context"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"testing"
)

// image push -build builds the recipe from the tracked files and the
// recipe's folder, never .git or what git ignores: as f+'s machines do.
func TestBuildRecipeUsesTrackedFilesAndTheRecipe(t *testing.T) {
	if os.Getenv("FPLUS_DOCKER_TESTS") == "" {
		t.Skip("set FPLUS_DOCKER_TESTS=1 to build with docker")
	}
	dir := t.TempDir()
	t.Chdir(dir)
	run := func(args ...string) {
		if out, err := exec.Command(args[0], args[1:]...).CombinedOutput(); err != nil {
			t.Fatalf("%v: %v\n%s", args, err, out)
		}
	}
	write := func(p, s string) {
		_ = os.MkdirAll(filepath.Dir(p), 0o755)
		if err := os.WriteFile(p, []byte(s), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	run("git", "init", "-q")
	write("tracked.txt", "yes\n")
	write("ignored.txt", "no\n")
	write(".gitignore", "ignored.txt\n")
	run("git", "add", "tracked.txt", ".gitignore")
	run("git", "-c", "user.name=x", "-c", "user.email=x", "commit", "-qm", "x")
	write(".fplus/environment/Dockerfile", "FROM busybox\nWORKDIR /src\nCOPY . .\nRUN test -f tracked.txt && test ! -e ignored.txt && test ! -e .git && test -f .fplus/environment/verify.sh\n")
	write(".fplus/environment/verify.sh", "true\n")
	if err := os.Chmod(".fplus/environment/verify.sh", 0o755); err != nil {
		t.Fatal(err)
	}
	// a build: service is built from its folder and carried in the image, at /fplus-images/<name>.tar
	write(".fplus/environment/services.yaml", "services: [{name: web, build: web}]\nworkload: {run: 'true'}\n")
	write("web/Dockerfile", "FROM busybox\nRUN echo built > /built\n")
	tag, err := buildRecipe(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	out, err := exec.Command("docker", "image", "inspect", "--format", "{{.Os}}/{{.Architecture}}", tag).Output()
	if err != nil || string(out) != "linux/amd64\n" {
		t.Fatalf("%s: %s %v", tag, out, err)
	}
	out, err = exec.Command("docker", "run", "--rm", "--platform", "linux/amd64", tag, "tar", "tf", "/fplus-images/web.tar").CombinedOutput()
	if err != nil || !strings.Contains(string(out), "manifest.json") {
		t.Fatalf("web's image in %s: %s %v", tag, out, err)
	}
}

// A repository's submodules are in the build context, initialized first
// when they are not (a fresh clone without --recurse-submodules).
func TestBuildFilesIncludeSubmodules(t *testing.T) {
	root := t.TempDir()
	run := func(dir string, args ...string) {
		t.Helper()
		cmd := exec.Command(args[0], args[1:]...)
		cmd.Dir = dir
		cmd.Env = append(os.Environ(), "GIT_CONFIG_COUNT=1", "GIT_CONFIG_KEY_0=protocol.file.allow", "GIT_CONFIG_VALUE_0=always")
		if out, err := cmd.CombinedOutput(); err != nil {
			t.Fatalf("%v: %v\n%s", args, err, out)
		}
	}
	commit := func(dir string) { run(dir, "git", "-c", "user.name=x", "-c", "user.email=x", "commit", "-qm", "x") }
	lib := filepath.Join(root, "lib")
	_ = os.MkdirAll(filepath.Join(lib, "src"), 0o755)
	run(lib, "git", "init", "-q")
	_ = os.WriteFile(filepath.Join(lib, "src", "lib.rs"), []byte("// lib\n"), 0o644)
	run(lib, "git", "add", ".")
	commit(lib)
	app := filepath.Join(root, "app")
	_ = os.MkdirAll(app, 0o755)
	run(app, "git", "init", "-q")
	_ = os.WriteFile(filepath.Join(app, "main.rs"), []byte("fn main() {}\n"), 0o644)
	run(app, "git", "add", ".")
	run(app, "git", "submodule", "add", "-q", lib, "vendor/lib")
	commit(app)
	// A clone without its submodules, as an agent's often is.
	clone := filepath.Join(root, "clone")
	run(root, "git", "clone", "-q", app, clone)
	t.Chdir(clone)
	t.Setenv("GIT_CONFIG_COUNT", "1")
	t.Setenv("GIT_CONFIG_KEY_0", "protocol.file.allow")
	t.Setenv("GIT_CONFIG_VALUE_0", "always")
	files, err := buildFiles(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	for _, want := range []string{"main.rs", ".gitmodules", "vendor/lib/src/lib.rs"} {
		if !slices.Contains(files, want) {
			t.Fatalf("%s not in the build context: %q", want, files)
		}
	}
	if slices.Contains(files, "vendor/lib") {
		t.Fatalf("the submodule's own entry is in the context: %q", files)
	}
}

// buildRecipe fails fast before checking docker or fetching submodules when
// .fplus/environment/Dockerfile or an executable verify.sh (unless services.yaml
// is present) is missing.
func TestBuildRecipeFailFast(t *testing.T) {
	dir := t.TempDir()
	t.Chdir(dir)
	run := func(args ...string) {
		t.Helper()
		if out, err := exec.Command(args[0], args[1:]...).CombinedOutput(); err != nil {
			t.Fatalf("%v: %v\n%s", args, err, out)
		}
	}
	run("git", "init", "-q")
	if err := os.WriteFile("README.md", []byte("hi\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	run("git", "add", "README.md")
	run("git", "-c", "user.name=x", "-c", "user.email=x", "commit", "-qm", "init")

	// Missing Dockerfile fails immediately with a pointer to exfun.app/dst.md, even with no docker on PATH.
	t.Setenv("PATH", filepath.Dir(mustLookPath(t, "git")))
	if _, err := buildRecipe(context.Background()); err == nil || !strings.Contains(err.Error(), "exfun.app/dst.md") || !strings.Contains(err.Error(), "Dockerfile") {
		t.Fatalf("missing Dockerfile: got %v", err)
	}

	// Dockerfile exists, no services.yaml, no verify.sh -> fails fast.
	if err := os.MkdirAll(".fplus/environment", 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(".fplus/environment/Dockerfile", []byte("FROM busybox\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	if _, err := buildRecipe(context.Background()); err == nil || !strings.Contains(err.Error(), "verify.sh") {
		t.Fatalf("missing verify.sh: got %v", err)
	}

	// Non-executable verify.sh -> fails fast with chmod +x hint.
	if err := os.WriteFile(".fplus/environment/verify.sh", []byte("#!/bin/sh\ntrue\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	if _, err := buildRecipe(context.Background()); err == nil || !strings.Contains(err.Error(), "chmod +x .fplus/environment/verify.sh") {
		t.Fatalf("non-executable verify.sh: got %v", err)
	}

	// Executable verify.sh -> checkRecipeFiles succeeds.
	if err := os.Chmod(".fplus/environment/verify.sh", 0o755); err != nil {
		t.Fatal(err)
	}
	if err := checkRecipeFiles(); err != nil {
		t.Fatalf("executable verify.sh: %v", err)
	}

	// services.yaml present -> verify.sh is not required.
	if err := os.Remove(".fplus/environment/verify.sh"); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(servicesFile, []byte("services: [{name: n1, run: ./kv}]\nworkload: {run: ./client}\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := checkRecipeFiles(); err != nil {
		t.Fatalf("services.yaml without verify.sh: %v", err)
	}
}

// buildRecipe says to install buildx when docker has none, rather than failing the build as the recipe's fault.
func TestBuildRecipeNeedsBuildx(t *testing.T) {
	dir := t.TempDir()
	t.Chdir(dir)
	for _, args := range [][]string{{"init", "-q"}, {"-c", "user.name=x", "-c", "user.email=x", "commit", "-q", "--allow-empty", "-m", "init"}} {
		if out, err := exec.Command("git", args...).CombinedOutput(); err != nil {
			t.Fatalf("git %v: %v\n%s", args, err, out)
		}
	}
	if err := os.MkdirAll(".fplus/environment", 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(".fplus/environment/Dockerfile", []byte("FROM busybox\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(".fplus/environment/verify.sh", []byte("#!/bin/sh\ntrue\n"), 0o755); err != nil {
		t.Fatal(err)
	}
	bin := t.TempDir()
	fake := "#!/bin/sh\ncase $1 in --version) echo Docker version 27.0.0;; buildx) exit 1;; esac\n"
	if err := os.WriteFile(filepath.Join(bin, "docker"), []byte(fake), 0o755); err != nil {
		t.Fatal(err)
	}
	t.Setenv("PATH", bin+string(os.PathListSeparator)+os.Getenv("PATH"))
	if _, err := buildRecipe(context.Background()); err == nil || !strings.Contains(err.Error(), "install docker buildx") {
		t.Fatalf("no buildx: got %v", err)
	}
}

func mustLookPath(t *testing.T, name string) string {
	t.Helper()
	p, err := exec.LookPath(name)
	if err != nil {
		t.Fatal(err)
	}
	return p
}

// warnUntrackedFiles warns concisely about untracked files outside .fplus/ that
// -build omits from the build context, and stays quiet for .fplus/ or gitignored files.
func TestWarnUntrackedFiles(t *testing.T) {
	dir := t.TempDir()
	t.Chdir(dir)
	run := func(args ...string) {
		t.Helper()
		if out, err := exec.Command(args[0], args[1:]...).CombinedOutput(); err != nil {
			t.Fatalf("%v: %v\n%s", args, err, out)
		}
	}
	write := func(p string) {
		t.Helper()
		if err := os.MkdirAll(filepath.Dir(p), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(p, []byte("x\n"), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	run("git", "init", "-q")
	write("tracked.go")
	if err := os.WriteFile(".gitignore", []byte("ignored.log\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	run("git", "add", "tracked.go", ".gitignore")
	run("git", "-c", "user.name=x", "-c", "user.email=x", "commit", "-qm", "init")

	// Untracked files inside .fplus/ and ignored files produce no warning.
	write(".fplus/environment/Dockerfile")
	write("ignored.log")
	var buf bytes.Buffer
	warnUntrackedFiles(context.Background(), &buf)
	if buf.Len() != 0 {
		t.Fatalf("unexpected warning for .fplus/ and ignored files: %q", buf.String())
	}

	// Untracked files outside .fplus/ produce a concise warning listing up to 5 paths.
	for _, p := range []string{"a.go", "b.go", "c.go", "d.go", "e.go", "f.go"} {
		write(p)
	}
	warnUntrackedFiles(context.Background(), &buf)
	got := buf.String()
	for _, want := range []string{
		"warning: 6 untracked file(s) are NOT included in -build",
		"a.go, b.go, c.go, d.go, e.go, ...",
		"run 'git add' to include them",
	} {
		if !strings.Contains(got, want) {
			t.Fatalf("warning %q missing %q", got, want)
		}
	}
	if strings.Contains(got, "f.go") || strings.Contains(got, ".fplus") || strings.Contains(got, "ignored.log") {
		t.Fatalf("warning should list at most 5 untracked non-.fplus files: %q", got)
	}
}
