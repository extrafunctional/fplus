package fplus

import (
	"context"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
)

func chdirTemp(t *testing.T) string {
	t.Helper()
	dir := t.TempDir()
	wd, err := os.Getwd()
	if err != nil {
		t.Fatal(err)
	}
	if err := os.Chdir(dir); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = os.Chdir(wd) })
	return dir
}

func TestDstInitAutoDetectAllLanguages(t *testing.T) {
	cases := []struct {
		name           string
		files          map[string]string
		wantDetected   string
		wantDockerSubs []string
		wantVerifySubs []string
	}{
		{
			name:           "go",
			files:          map[string]string{"go.mod": "module example.com/app\n\ngo 1.24.2\n", "Makefile": "all:\n"},
			wantDetected:   "Detected Go (go.mod).",
			wantDockerSubs: []string{"FROM golang:1.24", "WORKDIR /src", "COPY . .", "ENV GOTOOLCHAIN=local GOPROXY=off"},
			wantVerifySubs: []string{"#!/bin/bash", "Never rm -rf /data (runner keeps /data/t); use /data/run", "go test -v -count=1", `/^=== RUN /`},
		},
		{
			name:           "go-default-version",
			files:          map[string]string{"go.mod": "module example.com/app\n"},
			wantDetected:   "Detected Go (go.mod).",
			wantDockerSubs: []string{"FROM golang:1.25", "ENV GOTOOLCHAIN=local GOPROXY=off"},
			wantVerifySubs: []string{"#!/bin/bash", "go test -v -count=1"},
		},
		{
			name:         "rust-with-lock",
			files:        map[string]string{"Cargo.toml": "[package]\n", "Cargo.lock": ""},
			wantDetected: "Detected Rust (Cargo.toml).",
			wantDockerSubs: []string{
				"FROM rust:1-bookworm AS build",
				`SHELL ["/bin/bash", "-o", "pipefail", "-c"]`,
				"# Tip: add -p <crate> (or --workspace) to scope the build; add system deps (e.g. libclang-dev cmake protobuf-compiler) to apt-get if needed",
				"--mount=type=cache,target=/usr/local/cargo/registry",
				"--mount=type=cache,target=/usr/local/cargo/git",
				"--mount=type=cache,target=/src/target",
				"cargo test --no-run --locked --message-format=json",
				"/opt/fplus-tests",
				"FROM debian:bookworm-slim",
				"WORKDIR /src",
				"COPY --from=build /opt/fplus-tests /opt/fplus-tests",
				"COPY .fplus/environment/verify.sh .fplus/environment/verify.sh",
				"RUN chmod +x .fplus/environment/verify.sh",
			},
			wantVerifySubs: []string{
				"#!/bin/bash",
				"/opt/fplus-tests",
				`[[ -f "$exe" && -x "$exe" ]]`,
				"--exact --list",
				`: test$`,
				"--exact --nocapture",
				"exit 2",
			},
		},
		{
			name:         "rust-without-lock",
			files:        map[string]string{"Cargo.toml": "[package]\n"},
			wantDetected: "Detected Rust (Cargo.toml).",
			wantDockerSubs: []string{
				"FROM rust:1-bookworm AS build",
				`SHELL ["/bin/bash", "-o", "pipefail", "-c"]`,
				"cargo test --no-run --message-format=json",
				"/opt/fplus-tests",
				"FROM debian:bookworm-slim",
			},
			wantVerifySubs: []string{
				"#!/bin/bash",
				"/opt/fplus-tests",
				`[[ -f "$exe" && -x "$exe" ]]`,
				"--exact --list",
			},
		},
		{
			name:           "python-pyproject",
			files:          map[string]string{"pyproject.toml": "[project]\n"},
			wantDetected:   "Detected Python (pyproject.toml).",
			wantDockerSubs: []string{"FROM python:3.12-slim", "WORKDIR /src", "pip install --no-cache-dir"},
			wantVerifySubs: []string{"#!/bin/bash", "exec pytest -p no:cacheprovider -p no:rerunfailures -p no:flaky -p no:xdist --color=no -v --tb=short", `-k "$1"`},
		},
		{
			name:           "python-uv",
			files:          map[string]string{"pyproject.toml": "[project]\n", "uv.lock": ""},
			wantDetected:   "Detected Python (pyproject.toml).",
			wantDockerSubs: []string{"FROM python:3.12-slim", "uv sync --frozen", "UV_OFFLINE=1"},
			wantVerifySubs: []string{"#!/bin/bash", "exec uv run pytest -p no:cacheprovider -p no:rerunfailures -p no:flaky -p no:xdist"},
		},
		{
			name:           "python-poetry",
			files:          map[string]string{"pyproject.toml": "[project]\n", "poetry.lock": ""},
			wantDetected:   "Detected Python (pyproject.toml).",
			wantDockerSubs: []string{"FROM python:3.12-slim", "poetry install"},
			wantVerifySubs: []string{"#!/bin/bash", "exec poetry run pytest -p no:cacheprovider -p no:rerunfailures -p no:flaky -p no:xdist"},
		},
		{
			name:           "python-requirements",
			files:          map[string]string{"requirements.txt": "pytest\n"},
			wantDetected:   "Detected Python (requirements.txt).",
			wantDockerSubs: []string{"FROM python:3.12-slim", "pip install --no-cache-dir -r requirements.txt pytest"},
			wantVerifySubs: []string{"#!/bin/bash", "exec pytest"},
		},
		{
			name:           "node-vitest",
			files:          map[string]string{"package.json": `{"devDependencies":{"vitest":"^2.0.0"}}`, "package-lock.json": "{}"},
			wantDetected:   "Detected Node/TypeScript (package.json).",
			wantDockerSubs: []string{"FROM node:22-bookworm-slim", "WORKDIR /src", "RUN npm ci"},
			wantVerifySubs: []string{"#!/bin/bash", "sed -e", `npx --no-install vitest run --retry=0 -t "$pat" 2>&1 | awk`},
		},
		{
			name:           "node-jest-pnpm",
			files:          map[string]string{"package.json": `{"devDependencies":{"jest":"^29.0.0"}}`, "pnpm-lock.yaml": ""},
			wantDetected:   "Detected Node/TypeScript (package.json).",
			wantDockerSubs: []string{"FROM node:22-bookworm-slim", "RUN corepack enable && pnpm install --frozen-lockfile"},
			wantVerifySubs: []string{"#!/bin/bash", "sed -e", `npx --no-install jest --ci --testNamePattern "^$pat\$" 2>&1 | awk`},
		},
		{
			name:           "node-test-yarn",
			files:          map[string]string{"package.json": `{"scripts":{"test":"node --test"}}`, "yarn.lock": ""},
			wantDetected:   "Detected Node/TypeScript (package.json).",
			wantDockerSubs: []string{"FROM node:22-bookworm-slim", "RUN corepack enable && yarn install --immutable"},
			wantVerifySubs: []string{"#!/bin/bash", "sed -e", `node --test --test-name-pattern "^$pat\$" 2>&1 | awk`},
		},
		{
			name:           "jvm-maven",
			files:          map[string]string{"pom.xml": "<project/>"},
			wantDetected:   "Detected JVM (pom.xml).",
			wantDockerSubs: []string{"FROM maven:3.9-eclipse-temurin-21", "WORKDIR /src", "mvn -q test-compile dependency:copy-dependencies", "junit-platform-console-standalone.jar"},
			wantVerifySubs: []string{"#!/bin/bash", "exec java -jar /opt/junit-platform-console-standalone.jar execute"},
		},
		{
			name:           "jvm-gradle",
			files:          map[string]string{"build.gradle.kts": ""},
			wantDetected:   "Detected JVM (build.gradle.kts).",
			wantDockerSubs: []string{"FROM gradle:8-jdk21", "WORKDIR /src", "gradle --no-daemon testClasses"},
			wantVerifySubs: []string{"#!/bin/bash", "exec gradle --offline --no-daemon test --rerun-tasks --tests"},
		},
		{
			name:           "cpp-cmake",
			files:          map[string]string{"CMakeLists.txt": "cmake_minimum_required(VERSION 3.20)\n", "Makefile": "all:\n"},
			wantDetected:   "Detected C/C++ (CMakeLists.txt).",
			wantDockerSubs: []string{"FROM debian:bookworm-slim", "cmake -B build && cmake --build build -j"},
			wantVerifySubs: []string{"#!/bin/bash", "exec ctest --test-dir /src/build"},
		},
		{
			name:           "cpp-makefile",
			files:          map[string]string{"Makefile": "all:\n"},
			wantDetected:   "Detected C/C++ (Makefile).",
			wantDockerSubs: []string{"FROM debian:bookworm-slim", "RUN make -j"},
			wantVerifySubs: []string{"#!/bin/bash", "exec make test"},
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			isolateNoConfig(t)
			dir := chdirTemp(t)
			for name, body := range tc.files {
				if err := os.WriteFile(filepath.Join(dir, name), []byte(body), 0o644); err != nil {
					t.Fatal(err)
				}
			}

			var err error
			out := printed(t, func() {
				err = Run(context.Background(), []string{"dst", "init"})
			})
			if err != nil {
				t.Fatalf("fplus dst init failed: %v\n%s", err, out)
			}
			for _, want := range []string{
				tc.wantDetected,
				"Wrote .fplus/environment/Dockerfile",
				"Wrote .fplus/environment/Dockerfile.dockerignore",
				"Wrote .fplus/environment/verify.sh (0755)",
				"Next:",
				"1. Review .fplus/environment/Dockerfile and .fplus/environment/verify.sh",
				"2. fplus dst image push -build -check <TEST_NAME>",
				"3. fplus dst hunt <IMG> <TEST_NAME> -budget 60m -stop-at-first",
			} {
				if !strings.Contains(out, want) {
					t.Errorf("output missing %q:\n%s", want, out)
				}
			}

			di, err := os.ReadFile(filepath.Join(dir, ".fplus", "environment", "Dockerfile.dockerignore"))
			if err != nil {
				t.Fatal(err)
			}
			for _, sub := range []string{".git", "**/target", "!.fplus", "!.fplus/**"} {
				if !strings.Contains(string(di), sub) {
					t.Errorf("Dockerfile.dockerignore missing %q:\n%s", sub, di)
				}
			}

			df, err := os.ReadFile(filepath.Join(dir, ".fplus", "environment", "Dockerfile"))
			if err != nil {
				t.Fatal(err)
			}
			for _, sub := range tc.wantDockerSubs {
				if !strings.Contains(string(df), sub) {
					t.Errorf("Dockerfile missing %q:\n%s", sub, df)
				}
			}

			vfPath := filepath.Join(dir, ".fplus", "environment", "verify.sh")
			vf, err := os.ReadFile(vfPath)
			if err != nil {
				t.Fatal(err)
			}
			for _, sub := range tc.wantVerifySubs {
				if !strings.Contains(string(vf), sub) {
					t.Errorf("verify.sh missing %q:\n%s", sub, vf)
				}
			}
			if !strings.Contains(string(vf), "Never rm -rf /data (runner keeps /data/t); use /data/run") {
				t.Errorf("verify.sh missing /data/run safety comment:\n%s", vf)
			}
			fi, err := os.Stat(vfPath)
			if err != nil {
				t.Fatal(err)
			}
			if perm := fi.Mode().Perm(); perm != 0o755 {
				t.Errorf("verify.sh mode = %04o, want 0755", perm)
			}
		})
	}
}

func TestDstInitLangOverrideAndUnknown(t *testing.T) {
	isolateNoConfig(t)
	dir := chdirTemp(t)
	// Empty dir fails cleanly without -lang.
	if err := Run(context.Background(), []string{"dst", "init"}); err == nil || !strings.Contains(err.Error(), "-lang go|rust|python|node|jvm|cpp") {
		t.Fatalf("empty dir expected detection error, got: %v", err)
	}
	// A compose repository with no language at its root is read for services.yaml (dstcompose.go): this one has none.
	if err := os.WriteFile(filepath.Join(dir, "docker-compose.yml"), []byte("services: {}\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := Run(context.Background(), []string{"dst", "init"}); err == nil || !strings.Contains(err.Error(), "has no services") {
		t.Fatalf("compose repo expected its services read, got: %v", err)
	}
	// Invalid -lang fails cleanly.
	if err := Run(context.Background(), []string{"dst", "init", "-lang", "cobol"}); err == nil || !strings.Contains(err.Error(), "unknown -lang") {
		t.Fatalf("bad -lang expected error, got: %v", err)
	}
	// -lang overrides auto-detection (even if go.mod is present).
	if err := os.WriteFile(filepath.Join(dir, "go.mod"), []byte("module x\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	var err error
	out := printed(t, func() {
		err = Run(context.Background(), []string{"dst", "init", "-lang", "python"})
	})
	if err != nil {
		t.Fatalf("init -lang python failed: %v", err)
	}
	if !strings.Contains(out, "Using Python (-lang python).") {
		t.Errorf("unexpected output:\n%s", out)
	}
	df, _ := os.ReadFile(filepath.Join(dir, ".fplus", "environment", "Dockerfile"))
	if !strings.Contains(string(df), "FROM python:3.12-slim") {
		t.Errorf("expected Python Dockerfile, got:\n%s", df)
	}
}

func TestDstInitRefusesOverwriteWithoutForce(t *testing.T) {
	isolateNoConfig(t)
	dir := chdirTemp(t)
	envDir := filepath.Join(dir, ".fplus", "environment")
	if err := os.MkdirAll(envDir, 0o755); err != nil {
		t.Fatal(err)
	}
	custom := "# custom verify\n"
	verifyPath := filepath.Join(envDir, "verify.sh")
	if err := os.WriteFile(verifyPath, []byte(custom), 0o644); err != nil {
		t.Fatal(err)
	}
	// Refuses when either file exists, and does not write Dockerfile either.
	err := Run(context.Background(), []string{"dst", "init", "-lang", "go"})
	if err == nil || !strings.Contains(err.Error(), "already exists") || !strings.Contains(err.Error(), "-force") {
		t.Fatalf("expected already-exists refusal, got: %v", err)
	}
	if _, statErr := os.Stat(filepath.Join(envDir, "Dockerfile")); !os.IsNotExist(statErr) {
		t.Fatalf("Dockerfile should not have been created on refusal")
	}
	got, _ := os.ReadFile(verifyPath)
	if string(got) != custom {
		t.Fatalf("existing verify.sh was clobbered: %q", got)
	}

	// -force overwrites and sets 0755 on verify.sh even when previously 0644.
	out := printed(t, func() {
		err = Run(context.Background(), []string{"dst", "init", "-lang", "go", "-force"})
	})
	if err != nil {
		t.Fatalf("init -force failed: %v\n%s", err, out)
	}
	fi, err := os.Stat(verifyPath)
	if err != nil {
		t.Fatal(err)
	}
	if fi.Mode().Perm() != 0o755 {
		t.Errorf("verify.sh mode after -force = %04o, want 0755", fi.Mode().Perm())
	}
	got, _ = os.ReadFile(verifyPath)
	if !strings.Contains(string(got), "go test -v -count=1") {
		t.Errorf("verify.sh was not overwritten:\n%s", got)
	}
	// When BOTH files exist, refusal uses plural "already exist".
	err = Run(context.Background(), []string{"dst", "init", "-lang", "go"})
	if err == nil || !strings.Contains(err.Error(), "already exist (pass -force") {
		t.Fatalf("expected plural 'already exist', got: %v", err)
	}
}

func TestDstInitHelpAndExtraArgs(t *testing.T) {
	isolateNoConfig(t)
	chdirTemp(t)

	for _, args := range [][]string{
		{"dst", "init", "--help"},
		{"dst", "init", "-h"},
		{"dst", "init", "-lang", "go", "--help"},
		{"dst", "help", "init"},
	} {
		var err error
		stderr := captureStderr(t, func() {
			err = Run(context.Background(), args)
		})
		if err != nil {
			t.Errorf("fplus %v: expected exit 0, got %v", args, err)
		}
		for _, want := range []string{"Usage of dst init:", "-lang", "-force"} {
			if !strings.Contains(stderr, want) {
				t.Errorf("fplus %v missing %q in help:\n%s", args, want, stderr)
			}
		}
	}

	if err := Run(context.Background(), []string{"dst", "init", "extra"}); err == nil || !strings.Contains(err.Error(), "init takes no arguments") {
		t.Fatalf("extra arg expected crisp error, got: %v", err)
	}
}

func TestDstInitRefusesGitSubdirectory(t *testing.T) {
	isolateNoConfig(t)
	root := t.TempDir()
	if out, err := exec.Command("git", "-C", root, "init", "-q").CombinedOutput(); err != nil {
		t.Fatalf("git init: %v: %s", err, out)
	}
	sub := filepath.Join(root, "pkg", "sub")
	if err := os.MkdirAll(sub, 0o755); err != nil {
		t.Fatal(err)
	}
	t.Chdir(sub)
	err := Run(context.Background(), []string{"dst", "init", "-lang", "go"})
	if err == nil || !strings.Contains(err.Error(), "repository root") {
		t.Fatalf("expected subdirectory refusal, got: %v", err)
	}
}

func TestDstInitGoVerifyScriptBehavior(t *testing.T) {
	isolateNoConfig(t)
	dir := chdirTemp(t)
	if err := os.WriteFile(filepath.Join(dir, "go.mod"), []byte("module example.com/t\n\ngo 1.24\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := Run(context.Background(), []string{"dst", "init"}); err != nil {
		t.Fatal(err)
	}
	vf := filepath.Join(dir, ".fplus", "environment", "verify.sh")
	// 0 args -> exit non-zero.
	if out, err := exec.Command("bash", vf).CombinedOutput(); err == nil {
		t.Fatalf("0 args should fail: %s", out)
	}
	// Mock `go` binary returning 0 with "testing: warning: no tests to run" -> MUST fail non-zero!
	binDir := t.TempDir()
	fakeGo := filepath.Join(binDir, "go")
	if err := os.WriteFile(fakeGo, []byte("#!/bin/bash\necho 'testing: warning: no tests to run'\nexit 0\n"), 0o755); err != nil {
		t.Fatal(err)
	}
	cmd := exec.Command("bash", vf, "TestMissing")
	cmd.Env = append(os.Environ(), "PATH="+binDir+":"+os.Getenv("PATH"))
	if out, err := cmd.CombinedOutput(); err == nil || !strings.Contains(string(out), "no tests matched") {
		t.Fatalf("0 tests ran must fail non-zero: err=%v out=%s", err, out)
	}
	// Mock `go` binary running a passing test -> exits 0!
	if err := os.WriteFile(fakeGo, []byte("#!/bin/bash\necho '=== RUN   TestOk'\necho '--- PASS: TestOk (0.00s)'\necho 'PASS'\nexit 0\n"), 0o755); err != nil {
		t.Fatal(err)
	}
	cmd = exec.Command("bash", vf, "TestOk")
	cmd.Env = append(os.Environ(), "PATH="+binDir+":"+os.Getenv("PATH"))
	if out, err := cmd.CombinedOutput(); err != nil {
		t.Fatalf("passing test should exit 0: err=%v out=%s", err, out)
	}
}

func TestDstInitNodeVerifyEscapesRegexMetacharacters(t *testing.T) {
	isolateNoConfig(t)
	dir := chdirTemp(t)
	if err := os.WriteFile(filepath.Join(dir, "package.json"), []byte(`{"devDependencies":{"jest":"^29.0.0"}}`), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := Run(context.Background(), []string{"dst", "init"}); err != nil {
		t.Fatal(err)
	}
	vf := filepath.Join(dir, ".fplus", "environment", "verify.sh")
	binDir := t.TempDir()
	fakeNpx := filepath.Join(binDir, "npx")
	if err := os.WriteFile(fakeNpx, []byte("#!/bin/bash\nprintf '%s\\n' \"$@\"\necho 'Tests:       1 passed, 1 total'\n"), 0o755); err != nil {
		t.Fatal(err)
	}
	cmd := exec.Command("bash", vf, `a.b[0]+(c)?*$^|d\e`)
	cmd.Env = append(os.Environ(), "PATH="+binDir+":"+os.Getenv("PATH"))
	out, err := cmd.CombinedOutput()
	if err != nil {
		t.Fatalf("verify.sh failed: %v\n%s", err, out)
	}
	want := `^a\.b\[0\]\+\(c\)\?\*\$\^\|d\\e$`
	if !strings.Contains(string(out), want) {
		t.Fatalf("escaped regex mismatch:\ngot:\n%s\nwant line: %s", out, want)
	}
}

func TestDstInitRustVerifyScriptBehavior(t *testing.T) {
	isolateNoConfig(t)
	dir := chdirTemp(t)
	if err := os.WriteFile(filepath.Join(dir, "Cargo.toml"), []byte("[package]\nname = \"demo\"\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, "Cargo.lock"), []byte(""), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := Run(context.Background(), []string{"dst", "init"}); err != nil {
		t.Fatal(err)
	}

	// Verify Dockerfile never touches /src/tests (avoids Rust's tests/ dir collision)
	// and verify.sh never falls back to cargo test --offline.
	df, err := os.ReadFile(filepath.Join(dir, ".fplus", "environment", "Dockerfile"))
	if err != nil {
		t.Fatal(err)
	}
	if strings.Contains(string(df), "/src/tests") {
		t.Fatalf("Rust Dockerfile must not use /src/tests:\n%s", df)
	}
	vf := filepath.Join(dir, ".fplus", "environment", "verify.sh")
	vfBytes, err := os.ReadFile(vf)
	if err != nil {
		t.Fatal(err)
	}
	if strings.Contains(string(vfBytes), "/src/tests") || strings.Contains(string(vfBytes), "cargo test --offline") {
		t.Fatalf("Rust verify.sh still has legacy /src/tests or cargo fallback:\n%s", vfBytes)
	}

	// Build a realistic /opt/fplus-tests tree with directories and mock Rust libtest binaries.
	testsDir := t.TempDir()
	makeBin := func(rel string, tests []string) {
		t.Helper()
		full := filepath.Join(testsDir, rel)
		if err := os.MkdirAll(filepath.Dir(full), 0o755); err != nil {
			t.Fatal(err)
		}
		var cases strings.Builder
		for _, name := range tests {
			cases.WriteString("    '" + name + "') matched=1 ;;\n")
		}
		script := "#!/bin/bash\n" +
			"test_name=$1\n" +
			"mode=$*\n" +
			"matched=0\n" +
			"case \"$test_name\" in\n" +
			cases.String() +
			"esac\n" +
			"if [[ \"$mode\" == *--list* ]]; then\n" +
			"  if [[ $matched -eq 1 ]]; then\n" +
			"    echo \"${test_name}: test\"\n" +
			"    echo \"\"\n" +
			"    echo \"1 test, 0 benchmarks\"\n" +
			"  else\n" +
			"    echo \"0 tests, 0 benchmarks\"\n" +
			"  fi\n" +
			"  exit 0\n" +
			"fi\n" +
			"echo \"RAN:" + rel + ":$test_name\"\n" +
			"if [[ $matched -eq 1 ]]; then\n" +
			"  echo \"running 1 test\"\n" +
			"  echo \"test $test_name ... ok\"\n" +
			"else\n" +
			"  echo \"running 0 tests\"\n" +
			"fi\n"
		if err := os.WriteFile(full, []byte(script), 0o755); err != nil {
			t.Fatal(err)
		}
	}

	makeBin("kvstore/kvstore-lib", []string{"tree_store::tests::test_alloc", "shared_smoke"})
	makeBin("kvstore/integration_tests-test", []string{"test_crash"})
	makeBin("quorum-rs/quorum_rs-lib", []string{"tests::test_quorum", "shared_smoke"})

	runVerify := func(args ...string) (string, int) {
		t.Helper()
		cmd := exec.Command("bash", append([]string{vf}, args...)...)
		cmd.Env = append(os.Environ(), "FPLUS_TESTS_DIR="+testsDir)
		out, err := cmd.CombinedOutput()
		if err == nil {
			return string(out), 0
		}
		if ee, ok := err.(*exec.ExitError); ok {
			return string(out), ee.ExitCode()
		}
		t.Fatalf("unexpected error running verify.sh: %v", err)
		return "", -1
	}

	// 0 args -> exit 2
	if out, code := runVerify(); code != 2 {
		t.Errorf("0 args: exit=%d, want 2\n%s", code, out)
	}

	// 1. Exact <pkg>/<target>-<kind>::<test>
	if out, code := runVerify("kvstore/kvstore-lib::tree_store::tests::test_alloc"); code != 0 || !strings.Contains(out, "RAN:kvstore/kvstore-lib:tree_store::tests::test_alloc") {
		t.Errorf("exact path failed: code=%d out=%s", code, out)
	}

	// 1b. Exact path with '-' <-> '_' crate/target normalization
	if out, code := runVerify("quorum_rs/quorum-rs-lib::tests::test_quorum"); code != 0 || !strings.Contains(out, "RAN:quorum-rs/quorum_rs-lib:tests::test_quorum") {
		t.Errorf("normalized exact path failed: code=%d out=%s", code, out)
	}

	// 2. Natural <crate>::<test> where <crate> is a DIRECTORY (must NEVER exit 126 'Is a directory'!)
	if out, code := runVerify("kvstore::tree_store::tests::test_alloc"); code != 0 || !strings.Contains(out, "RAN:kvstore/kvstore-lib:tree_store::tests::test_alloc") {
		t.Errorf("crate::test failed: code=%d out=%s", code, out)
	}
	if out, code := runVerify("kvstore::test_crash"); code != 0 || !strings.Contains(out, "RAN:kvstore/integration_tests-test:test_crash") {
		t.Errorf("crate::integration_test failed: code=%d out=%s", code, out)
	}

	// 2b. <crate>::<test> with '-' <-> '_' normalization (quorum_rs -> quorum-rs/)
	if out, code := runVerify("quorum_rs::tests::test_quorum"); code != 0 || !strings.Contains(out, "RAN:quorum-rs/quorum_rs-lib:tests::test_quorum") {
		t.Errorf("normalized crate::test failed: code=%d out=%s", code, out)
	}

	// 3. <target>::<test> (integration test target name, including '-' <-> '_')
	if out, code := runVerify("integration-tests::test_crash"); code != 0 || !strings.Contains(out, "RAN:kvstore/integration_tests-test:test_crash") {
		t.Errorf("target::test failed: code=%d out=%s", code, out)
	}

	// 4. Bare <test> (both simple and module-qualified with ::)
	if out, code := runVerify("test_crash"); code != 0 || !strings.Contains(out, "RAN:kvstore/integration_tests-test:test_crash") {
		t.Errorf("bare simple test failed: code=%d out=%s", code, out)
	}
	if out, code := runVerify("tree_store::tests::test_alloc"); code != 0 || !strings.Contains(out, "RAN:kvstore/kvstore-lib:tree_store::tests::test_alloc") {
		t.Errorf("bare module::test failed: code=%d out=%s", code, out)
	}

	// 5. Ambiguous bare test -> exit 2 listing candidates
	if out, code := runVerify("shared_smoke"); code != 2 || !strings.Contains(out, "ambiguous") || !strings.Contains(out, "kvstore/kvstore-lib") || !strings.Contains(out, "quorum-rs/quorum_rs-lib") {
		t.Errorf("ambiguous test: code=%d, want 2 with candidates\n%s", code, out)
	}

	// 6. 0-match guard -> MUST exit 2 (NEVER 0, NEVER 126) and list available binaries
	for _, missing := range []string{
		"kvstore/kvstore-lib::does_not_exist",
		"kvstore::does_not_exist",
		"does_not_exist",
		"nonexistent::tests::missing",
	} {
		out, code := runVerify(missing)
		if code != 2 {
			t.Errorf("0-match %q: exit=%d, want 2 (never 0 or 126)\n%s", missing, code, out)
		}
		if !strings.Contains(out, "available test binaries") || !strings.Contains(out, "kvstore/kvstore-lib") {
			t.Errorf("0-match %q missing available binaries hint:\n%s", missing, out)
		}
	}
}

func TestDstInitAnyCommand(t *testing.T) {
	isolateNoConfig(t)
	dir := chdirTemp(t)
	if err := Run(context.Background(), []string{"dst", "init", "-lang", "go", "-cmd", "x"}); err == nil || !strings.Contains(err.Error(), "not both") {
		t.Fatalf("-lang with -cmd should be refused, got: %v", err)
	}
	// An empty folder (a Godot project, say) with only a test script: -cmd needs no detection.
	var err error
	out := printed(t, func() {
		err = Run(context.Background(), []string{"dst", "init", "-cmd", `echo "ran $1" && test "$1" = ok`})
	})
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(out, "Using your command") || !strings.Contains(out, "toolchain") {
		t.Errorf("unexpected output:\n%s", out)
	}
	df, _ := os.ReadFile(filepath.Join(dir, ".fplus", "environment", "Dockerfile"))
	if !strings.Contains(string(df), "WORKDIR /src") {
		t.Errorf("Dockerfile must set a WORKDIR:\n%s", df)
	}
	vf := filepath.Join(dir, ".fplus", "environment", "verify.sh")
	if got, err := exec.Command("bash", vf, "ok").CombinedOutput(); err != nil || !strings.Contains(string(got), "ran ok") {
		t.Fatalf("passing command: err=%v out=%s", err, got)
	}
	if got, err := exec.Command("bash", vf, "bad").CombinedOutput(); err == nil {
		t.Fatalf("failing command must exit non-zero: %s", got)
	}
}

// dst init writes only inside the repository: a link it holds is never followed out (a repository that committed
// .fplus/environment -> elsewhere would have fplus write an executable verify.sh there).
func TestDstInitFollowsNoLinkOut(t *testing.T) {
	repo, elsewhere := t.TempDir(), t.TempDir()
	if err := os.WriteFile(filepath.Join(repo, "go.mod"), []byte("module example.com/x\n\ngo 1.24\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(filepath.Join(repo, ".fplus"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(elsewhere, filepath.Join(repo, ".fplus", "environment")); err != nil {
		t.Fatal(err)
	}
	t.Chdir(repo)
	if err := dstInit(io.Discard, []string{"-force"}); err == nil {
		t.Fatal("dst init wrote through a link out of the repository")
	}
	if entries, _ := os.ReadDir(elsewhere); len(entries) != 0 {
		t.Fatalf("wrote %v", entries)
	}
}

// A name that matches no test: vitest, jest and node --test skip every test and exit 0, so verify.sh must fail it
// ('490 skipped', rc 0); a run with a passing or failing test keeps its own exit code.
func TestDstInitNodeVerifyFailsWhenNoTestRan(t *testing.T) {
	isolateNoConfig(t)
	dir := chdirTemp(t)
	if err := os.WriteFile(filepath.Join(dir, "package.json"), []byte(`{"devDependencies":{"vitest":"^2.0.0"}}`), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := Run(context.Background(), []string{"dst", "init"}); err != nil {
		t.Fatal(err)
	}
	vf := filepath.Join(dir, ".fplus", "environment", "verify.sh")
	binDir := t.TempDir()
	run := func(script string) (string, error) {
		if err := os.WriteFile(filepath.Join(binDir, "npx"), []byte("#!/bin/bash\n"+script), 0o755); err != nil {
			t.Fatal(err)
		}
		cmd := exec.Command("bash", vf, "some test")
		cmd.Env = append(os.Environ(), "PATH="+binDir+":"+os.Getenv("PATH"))
		out, err := cmd.CombinedOutput()
		return string(out), err
	}
	if out, err := run("echo ' Test Files  14 skipped (14)'; echo '      Tests  490 skipped (490)'; exit 0\n"); err == nil || !strings.Contains(out, "no tests matched") {
		t.Fatalf("every test skipped must fail: err=%v out=%s", err, out)
	}
	if out, err := run("echo '      Tests  14 passed | 476 skipped (490)'; exit 0\n"); err != nil {
		t.Fatalf("a passing test exits 0: err=%v out=%s", err, out)
	}
	if out, err := run("echo '      Tests  1 failed | 489 skipped (490)'; exit 1\n"); err == nil {
		t.Fatalf("a failing test exits non-zero: out=%s", out)
	}
}

func TestDstInitMavenVerifyRefusesAMalformedSelectorAndFailsOnNoTests(t *testing.T) {
	_, verify := dstInitRecipe("jvm", t.TempDir())
	if !strings.Contains(verify, "--fail-if-no-tests") {
		t.Fatal("the JUnit launcher exits 0 when no test matched without --fail-if-no-tests")
	}
	vf := filepath.Join(t.TempDir(), "verify.sh")
	if err := os.WriteFile(vf, []byte(verify), 0o755); err != nil {
		t.Fatal(err)
	}
	out, err := exec.Command("bash", vf, "StoreTest").CombinedOutput()
	if err == nil || !strings.Contains(string(out), "<class>#<method>") {
		t.Fatalf("a selector without # must be refused with its form: err=%v out=%s", err, out)
	}
}

// ava and mocha repositories get their own runner, and the no-test check reads their summaries ("1 test passed",
// "1 passing") (else an ava repo is given vitest).
func TestDstInitAvaAndMochaRunners(t *testing.T) {
	for _, c := range []struct{ pkg, run, pass, none string }{
		{`{"scripts":{"test":"xo && ava"},"devDependencies":{"ava":"^6"}}`, "npx --no-install ava --match", "  1 test passed", "  ✘ Couldn't find any matching tests"},
		{`{"scripts":{"test":"mocha test.js"},"devDependencies":{"mocha":"^10"}}`, "npx --no-install mocha --fgrep", "  1 passing (4ms)", "  0 passing (1ms)"},
	} {
		dir := t.TempDir()
		if err := os.WriteFile(filepath.Join(dir, "package.json"), []byte(c.pkg), 0o644); err != nil {
			t.Fatal(err)
		}
		_, verify := dstInitRecipe("node", dir)
		if !strings.Contains(verify, c.run) {
			t.Fatalf("%s: verify.sh does not run %q:\n%s", c.pkg, c.run, verify)
		}
		vf := filepath.Join(dir, "verify.sh")
		if err := os.WriteFile(vf, []byte(verify), 0o755); err != nil {
			t.Fatal(err)
		}
		bin := t.TempDir()
		for _, o := range []struct {
			out string
			ok  bool
		}{{c.pass, true}, {c.none, false}} {
			if err := os.WriteFile(filepath.Join(bin, "npx"), []byte("#!/bin/bash\necho '"+o.out+"'\nexit 0\n"), 0o755); err != nil {
				t.Fatal(err)
			}
			cmd := exec.Command("bash", vf, "a test")
			cmd.Env = append(os.Environ(), "PATH="+bin+":"+os.Getenv("PATH"))
			out, err := cmd.CombinedOutput()
			if (err == nil) != o.ok {
				t.Fatalf("%s with %q: err=%v out=%s", c.run, o.out, err, out)
			}
		}
	}
}

// node --test counts each test file as a passing test even when the name matched none ("# pass 2" for a name that ran
// nothing): only the named test's own TAP line counts.
func TestDstInitNodeTestVerifyNeedsTheNamedTestsLine(t *testing.T) {
	dir := t.TempDir()
	if err := os.WriteFile(filepath.Join(dir, "package.json"), []byte(`{"scripts":{"test":"xo && node --test"}}`), 0o644); err != nil {
		t.Fatal(err)
	}
	_, verify := dstInitRecipe("node", dir)
	vf := filepath.Join(dir, "verify.sh")
	if err := os.WriteFile(vf, []byte(verify), 0o755); err != nil {
		t.Fatal(err)
	}
	bin := t.TempDir()
	for _, c := range []struct {
		out string
		ok  bool
	}{
		{"ok 1 - /src/test.js\nok 2 - /src/test-zz.js\n# pass 2\n# fail 0", false},
		{"# Subtest: main\nok 1 - main\nok 1 - /src/test.js\n# pass 1", true},
	} {
		if err := os.WriteFile(filepath.Join(bin, "node"), []byte("#!/bin/bash\nprintf '"+c.out+"\\n'\nexit 0\n"), 0o755); err != nil {
			t.Fatal(err)
		}
		cmd := exec.Command("bash", vf, "main")
		cmd.Env = append(os.Environ(), "PATH="+bin+":"+os.Getenv("PATH"))
		out, err := cmd.CombinedOutput()
		if (err == nil) != c.ok {
			t.Fatalf("%q: err=%v out=%s", c.out, err, out)
		}
	}
}

func TestDstInitCtestFailsWhenNoTestMatched(t *testing.T) {
	dir := t.TempDir()
	if err := os.WriteFile(filepath.Join(dir, "CMakeLists.txt"), []byte("project(x)\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	if _, verify := dstInitRecipe("cpp", dir); !strings.Contains(verify, "--no-tests=error") {
		t.Fatalf("ctest -R with no match exits 0 without --no-tests=error:\n%s", verify)
	}
}
