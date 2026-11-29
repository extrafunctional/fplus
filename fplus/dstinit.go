package fplus

import (
	"cmp"
	"encoding/json"
	"flag"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"strings"
)

var initLangNames = map[string]string{
	"go":     "Go",
	"rust":   "Rust",
	"python": "Python",
	"node":   "Node/TypeScript",
	"jvm":    "JVM",
	"cpp":    "C/C++",
}

var goModVersionRE = regexp.MustCompile(`(?m)^go\s+(\d+\.\d+)`)

// dstInit is fplus dst init: scaffolds .fplus/environment/{Dockerfile,verify.sh}
// for the repository in the current directory, offline and without login.
func dstInit(out io.Writer, args []string) error {
	fs := flag.NewFlagSet("dst init", flag.ContinueOnError)
	langFlag := fs.String("lang", "", "language/toolchain override: go, rust, python, node, jvm, or cpp")
	cmdFlag := fs.String("cmd", "", `any test command, run from the repository root with the test's name as "$1" (e.g. 'tools/test.sh "$1"'): a plain Debian Dockerfile to add its toolchain to`)
	force := fs.Bool("force", false, "overwrite existing .fplus/environment/{Dockerfile,verify.sh}")
	k8sFlag := fs.String("k8s", "", "Kubernetes manifests (a file or folder), a Helm chart or a Kustomize folder: write .fplus/environment/services.yaml from them, each pod from its own image (default: the repository's when no language or compose file is detected)")
	composeFlag := fs.String("compose", "", "a docker-compose file: write .fplus/environment/services.yaml from it, each service from its own image (default: the repository's compose file when no language is detected)")
	fs.Usage = func() {
		w := fs.Output()
		_, _ = fmt.Fprintln(w, "Usage of dst init: fplus dst init [-lang go|rust|python|node|jvm|cpp | -cmd COMMAND] [-force]")
		_, _ = fmt.Fprintln(w, "  Scaffold .fplus/environment/{Dockerfile,verify.sh} for this repository (offline, no login).")
		fs.PrintDefaults()
	}
	rest, err := ParseInterspersed(fs, args)
	if err != nil {
		return err
	}
	if len(rest) != 0 {
		return fmt.Errorf("init takes no arguments\nusage: fplus dst init [-lang go|rust|python|node|jvm|cpp | -cmd COMMAND] [-force]")
	}

	dir, err := os.Getwd()
	if err != nil {
		return err
	}
	if err := checkInitRepoRoot(dir); err != nil {
		return err
	}
	lang := strings.ToLower(strings.TrimSpace(*langFlag))
	var detectedBy string
	if *cmdFlag != "" {
		if lang != "" {
			return fmt.Errorf("give -lang or -cmd, not both")
		}
		lang = "cmd"
	} else if lang != "" {
		if _, ok := initLangNames[lang]; !ok {
			return fmt.Errorf("unknown -lang %q: choose one of go, rust, python, node, jvm, cpp", *langFlag)
		}
	} else {
		lang, detectedBy = detectRepoLang(dir)
		if *k8sFlag != "" {
			return k8sInit(out, *k8sFlag, *force)
		}
		if *composeFlag != "" || (lang == "" && composeFile(dir) != "") {
			return composeInit(out, cmp.Or(*composeFlag, composeFile(dir)), *force)
		}
		if lang == "" && k8sDir(dir) != "" {
			return k8sInit(out, k8sDir(dir), *force)
		}
		if lang == "" {
			return fmt.Errorf("could not detect repository language in this directory (no go.mod, Cargo.toml, pyproject.toml, requirements.txt, setup.py, package.json, pom.xml, build.gradle, CMakeLists.txt, or Makefile); pass -lang go|rust|python|node|jvm|cpp, or -cmd 'YOUR TEST COMMAND' for anything else")
		}
	}

	envDir := filepath.Join(".fplus", "environment")
	dockerfilePath := filepath.Join(envDir, "Dockerfile")
	dockerignorePath := filepath.Join(envDir, "Dockerfile.dockerignore")
	verifyPath := filepath.Join(envDir, "verify.sh")
	// Written through a root at the repository: a link it holds (.fplus/environment -> elsewhere, a dangling
	// verify.sh) is never followed out of it.
	root, err := os.OpenRoot(".")
	if err != nil {
		return err
	}
	defer func() { _ = root.Close() }()
	var existing []string
	for _, p := range []string{dockerfilePath, dockerignorePath, verifyPath} {
		if _, err := root.Lstat(p); err == nil {
			existing = append(existing, p)
		}
	}
	if len(existing) > 0 && !*force {
		verb := "already exists"
		if len(existing) > 1 {
			verb = "already exist"
		}
		return fmt.Errorf("%s %s (pass -force to overwrite)", strings.Join(existing, " and "), verb)
	}

	dockerfile, verify := dstInitRecipe(lang, dir)
	if lang == "cmd" {
		dockerfile, verify = dstInitCmdDockerfile, fmt.Sprintf(dstInitCmdVerify, *cmdFlag)
	}
	if err := root.MkdirAll(envDir, 0o755); err != nil {
		return err
	}
	if err := root.WriteFile(dockerfilePath, []byte(dockerfile), 0o644); err != nil {
		return err
	}
	if err := root.WriteFile(dockerignorePath, []byte(dstInitDockerignore), 0o644); err != nil {
		return err
	}
	if err := root.WriteFile(verifyPath, []byte(verify), 0o755); err != nil {
		return err
	}
	if err := root.Chmod(verifyPath, 0o755); err != nil {
		return err
	}

	if lang == "cmd" {
		_, _ = fmt.Fprintf(out, "Using your command: %s\n", *cmdFlag)
	} else if detectedBy != "" {
		_, _ = fmt.Fprintf(out, "Detected %s (%s).\n", initLangNames[lang], detectedBy)
	} else {
		_, _ = fmt.Fprintf(out, "Using %s (-lang %s).\n", initLangNames[lang], lang)
	}
	_, _ = fmt.Fprintf(out, "Wrote %s\nWrote %s\nWrote %s (0755)\n\n", dockerfilePath, dockerignorePath, verifyPath)
	example := initTestExample(lang, dir)
	review := "  1. Review .fplus/environment/Dockerfile and .fplus/environment/verify.sh\n"
	if lang == "cmd" {
		review = "  1. Add your test command's toolchain to .fplus/environment/Dockerfile (the network is on while it builds, off while tests run)\n"
	}
	_, _ = fmt.Fprintf(out, "Next:\n"+review+
		"  2. fplus dst image push -build -check <TEST_NAME>   # e.g. %s\n"+
		"  3. fplus dst hunt <IMG> <TEST_NAME> -budget 60m -stop-at-first\n", example)
	return nil
}

// checkInitRepoRoot refuses running fplus dst init inside a git repository
// subdirectory, because -build always reads .fplus/environment/ at the repo root.
func checkInitRepoRoot(dir string) error {
	out, err := exec.Command("git", "rev-parse", "--show-toplevel").Output()
	if err != nil {
		return nil // not inside a git repository
	}
	top := strings.TrimSpace(string(out))
	if top == "" {
		return nil
	}
	evalDir, err1 := filepath.EvalSymlinks(dir)
	if err1 != nil {
		evalDir = filepath.Clean(dir)
	}
	evalTop, err2 := filepath.EvalSymlinks(top)
	if err2 != nil {
		evalTop = filepath.Clean(top)
	}
	if evalDir != evalTop {
		return fmt.Errorf("fplus dst init must be run from the repository root (%s), not a subdirectory; cd %s and run fplus dst init again", top, top)
	}
	return nil
}

func initTestExample(lang, dir string) string {
	switch lang {
	case "cmd":
		return "smoke (whatever your command takes as $1)"
	case "go":
		return "TestMyFeature"
	case "rust":
		return "mycrate/mycrate-lib::tests::test_example"
	case "python":
		return "tests/test_store.py::test_crash_recovery"
	case "node":
		return `"handles timeout"`
	case "jvm":
		if !fileExists(dir, "pom.xml") && (fileExists(dir, "build.gradle") || fileExists(dir, "build.gradle.kts")) {
			return "com.example.StoreTest.testRecovery"
		}
		return "com.example.StoreTest#testRecovery"
	default:
		return "StoreTest.Recovery"
	}
}

func fileExists(dir, name string) bool {
	_, err := os.Stat(filepath.Join(dir, name))
	return err == nil
}

func goVersionFromMod(dir string) string {
	b, err := os.ReadFile(filepath.Join(dir, "go.mod"))
	if err != nil {
		return "1.25"
	}
	if m := goModVersionRE.FindSubmatch(b); len(m) == 2 {
		return string(m[1])
	}
	return "1.25"
}

func detectNodeRunner(dir string) string {
	pkg, err := os.ReadFile(filepath.Join(dir, "package.json"))
	if err != nil {
		return "vitest"
	}
	var parsed struct {
		Dependencies    map[string]string `json:"dependencies"`
		DevDependencies map[string]string `json:"devDependencies"`
		Scripts         map[string]string `json:"scripts"`
	}
	if json.Unmarshal(pkg, &parsed) == nil {
		testScript := parsed.Scripts["test"]
		_, hasVitestDep := parsed.Dependencies["vitest"]
		_, hasVitestDev := parsed.DevDependencies["vitest"]
		if hasVitestDep || hasVitestDev || strings.Contains(testScript, "vitest") {
			return "vitest"
		}
		_, hasJestDep := parsed.Dependencies["jest"]
		_, hasJestDev := parsed.DevDependencies["jest"]
		if hasJestDep || hasJestDev || strings.Contains(testScript, "jest") {
			return "jest"
		}
		// ava and mocha (common in small packages): run by their own CLI; given vitest, their verify.sh could not run a
		// test
		for _, r := range []string{"ava", "mocha"} {
			_, dep := parsed.Dependencies[r]
			_, dev := parsed.DevDependencies[r]
			if dep || dev || regexp.MustCompile(`\b`+r+`\b`).MatchString(testScript) {
				return r
			}
		}
		if strings.Contains(testScript, "node") && strings.Contains(testScript, "--test") {
			return "node-test"
		}
	}
	pkgText := string(pkg)
	if strings.Contains(pkgText, `"jest"`) && !strings.Contains(pkgText, `"vitest"`) {
		return "jest"
	}
	if strings.Contains(pkgText, "node --test") {
		return "node-test"
	}
	return "vitest"
}

// detectRepoLang checks manifest files in dir in priority order (higher-level
// toolchains before generic Makefile).
func detectRepoLang(dir string) (lang, manifest string) {
	checks := []struct {
		lang  string
		files []string
	}{
		{"go", []string{"go.mod"}},
		{"rust", []string{"Cargo.toml"}},
		{"python", []string{"pyproject.toml", "requirements.txt", "setup.py"}},
		{"node", []string{"package.json"}},
		{"jvm", []string{"pom.xml", "build.gradle", "build.gradle.kts"}},
		{"cpp", []string{"CMakeLists.txt", "Makefile"}},
	}
	for _, c := range checks {
		for _, f := range c.files {
			if fileExists(dir, f) {
				return c.lang, f
			}
		}
	}
	return "", ""
}

// dstInitDockerignore overrides any repository root .dockerignore (for example
// allowlist '*' rules) so Docker BuildKit always keeps .fplus/ and repo sources
// in the build context while omitting .git and host target/ directories.
const dstInitDockerignore = `# Overrides any root .dockerignore (e.g. allowlist '*' rules) so .fplus/ and repo sources stay in the build context.
.git
**/target
!.fplus
!.fplus/**
`

// dstInitCmdDockerfile and dstInitCmdVerify are the recipe for -cmd: any test command, on plain Debian.
const dstInitCmdDockerfile = `FROM debian:bookworm-slim
RUN apt-get update && apt-get install -y --no-install-recommends bash ca-certificates curl unzip && rm -rf /var/lib/apt/lists/*
# Install your test command's toolchain here: the network is on while this builds, off while tests run.
WORKDIR /src
COPY . .
`

const dstInitCmdVerify = `#!/bin/bash
# Runs one test, offline, as root, from /src: TEST is "$1" (any label, when the command runs a whole suite).
# Exits 0 only when it passed. Never rm -rf /data (the runner keeps /data/t); put scratch files in /data/run.
set -euo pipefail
%s
`

// dstInitRecipe returns the Dockerfile and verify.sh contents for lang,
// matching skills/fplus-dst/SKILL.md (Debian/Ubuntu base with /bin/bash,
// WORKDIR /src, offline test execution, streaming output, retries off).
func dstInitRecipe(lang, dir string) (dockerfile, verify string) {
	switch lang {
	case "go":
		ver := goVersionFromMod(dir)
		return fmt.Sprintf(`FROM golang:%s
WORKDIR /src
COPY . .
# Pre-download modules and warm the test build cache (network is off at runtime).
# For one package (faster startup): RUN go test -c -o /src/pkg.test ./PKG
RUN go mod download && go test -run '^$' ./...
ENV GOTOOLCHAIN=local GOPROXY=off
`, ver), `#!/bin/bash
set -euo pipefail
# Never rm -rf /data (runner keeps /data/t); use /data/run
# For a precompiled single-package binary:
#   cd /src/PKG && exec /src/pkg.test -test.run "^($1)\$" -test.count=1 -test.v
if [ "$#" -ne 1 ] || [ -z "$1" ]; then
  echo "usage: $0 <TEST_NAME>" >&2
  exit 2
fi
go test -v -count=1 -run "^($1)\$" ./... 2>&1 | awk -v test="$1" '
  { print; fflush() }
  /^=== RUN / { ran = 1 }
  END { if (!ran) { print "error: no tests matched " test > "/dev/stderr"; exit 1 } }
'
`
	case "rust":
		locked := ""
		if fileExists(dir, "Cargo.lock") {
			locked = " --locked"
		}
		return fmt.Sprintf(`FROM rust:1-bookworm AS build
SHELL ["/bin/bash", "-o", "pipefail", "-c"]
# Tip: add -p <crate> (or --workspace) to scope the build; add system deps (e.g. libclang-dev cmake protobuf-compiler) to apt-get if needed
RUN apt-get update && apt-get install -y --no-install-recommends jq && rm -rf /var/lib/apt/lists/*
WORKDIR /src
COPY . .
RUN --mount=type=cache,target=/usr/local/cargo/registry \
    --mount=type=cache,target=/usr/local/cargo/git \
    --mount=type=cache,target=/src/target \
    mkdir -p /opt/fplus-tests && \
    cargo test --no-run%s --message-format=json \
      | jq -r 'select(.profile.test == true and .executable != null) | (.package_id | if contains("#") then (split("#")[1] | if contains("@") then split("@")[0] else "" end) else split(" ")[0] end) as $pkg | (if $pkg != "" then $pkg else (.manifest_path | split("/")[-2]) end) as $p | "\($p)/\(.target.name)-\(.target.kind[0] // "test")\t\(.executable)"' \
      | while IFS=$'\t' read -r rel exe; do mkdir -p "/opt/fplus-tests/$(dirname "$rel")" && cp "$exe" "/opt/fplus-tests/$rel"; done

# Keep builder and runtime on the same Debian release (bookworm, glibc 2.36) so dynamically linked binaries run and -faults disk works.
FROM debian:bookworm-slim
WORKDIR /src
COPY --from=build /opt/fplus-tests /opt/fplus-tests
COPY .fplus/environment/verify.sh .fplus/environment/verify.sh
RUN chmod +x .fplus/environment/verify.sh
`, locked), `#!/bin/bash
set -euo pipefail
# Never rm -rf /data (runner keeps /data/t); use /data/run
# TEST is <pkg>/<target>-<kind>::<test>, <crate>::<test>, <target>::<test>, or <test>.
if [[ "$#" -ne 1 || -z "$1" ]]; then
  echo "usage: $0 <TEST_NAME>" >&2
  exit 2
fi

TESTS_DIR="${FPLUS_TESTS_DIR:-/opt/fplus-tests}"

has_test() {
  local exe=$1 name=$2 out
  [[ -f "$exe" && -x "$exe" ]] || return 1
  out=$("$exe" "$name" --exact --list 2>/dev/null) || return 1
  grep -q ': test$' <<< "$out"
}

list_available() {
  local found=() f
  shopt -s nullglob
  for f in "$TESTS_DIR"/*/*; do
    [[ -f "$f" && -x "$f" ]] && found+=("${f#"$TESTS_DIR"/}")
  done
  if [[ ${#found[@]} -gt 0 ]]; then
    echo "available test binaries under $TESTS_DIR: ${found[*]}"
  else
    echo "no executable test binaries found under $TESTS_DIR"
  fi
}

pick_and_exec() {
  local name=$1
  shift
  local hits=() exe
  for exe in "$@"; do
    if has_test "$exe" "$name"; then
      hits+=("$exe")
    fi
  done
  if [[ ${#hits[@]} -eq 1 ]]; then
    exec "${hits[0]}" "$name" --exact --nocapture
  elif [[ ${#hits[@]} -gt 1 ]]; then
    echo "error: ambiguous test '$name'; specify one of: ${hits[*]#"$TESTS_DIR"/}" >&2
    exit 2
  fi
  return 1
}

shopt -s nullglob

if [[ "$1" == *::* ]]; then
  bin=${1%%::*}
  test_name=${1#*::}

  # 1. Exact binary path: <pkg>/<target>-<kind>::<test> (handles '-' <-> '_' names)
  if [[ -f "$TESTS_DIR/$bin" && -x "$TESTS_DIR/$bin" ]]; then
    if has_test "$TESTS_DIR/$bin" "$test_name"; then
      exec "$TESTS_DIR/$bin" "$test_name" --exact --nocapture
    fi
    echo "error: no test matched '$test_name' in $bin" >&2
    list_available >&2
    exit 2
  fi
  if [[ "$bin" == */* ]]; then
    pkg=${bin%%/*}
    tgt=${bin#*/}
    stem=${tgt%-*}
    kind=${tgt##*-}
    for pc in "$pkg" "${pkg//-/_}" "${pkg//_/-}"; do
      for tc in "$tgt" "${stem//-/_}-${kind}" "${stem//_/-}-${kind}"; do
        if [[ -f "$TESTS_DIR/$pc/$tc" && -x "$TESTS_DIR/$pc/$tc" ]]; then
          if has_test "$TESTS_DIR/$pc/$tc" "$test_name"; then
            exec "$TESTS_DIR/$pc/$tc" "$test_name" --exact --nocapture
          fi
          echo "error: no test matched '$test_name' in $pc/$tc" >&2
          list_available >&2
          exit 2
        fi
      done
    done
  fi

  # 2. Crate directory: <crate>::<test> (handles '-' <-> '_' crate names)
  for cand in "$bin" "${bin//-/_}" "${bin//_/-}"; do
    if [[ -d "$TESTS_DIR/$cand" ]]; then
      bins=("$TESTS_DIR/$cand"/*)
      if [[ ${#bins[@]} -gt 0 ]] && pick_and_exec "$test_name" "${bins[@]}"; then
        exit 0
      fi
      break
    fi
  done

  # 3. Target name across packages: <target>::<test> (handles '-' <-> '_' target names)
  target_bins=()
  for cand in "$bin" "${bin//-/_}" "${bin//_/-}"; do
    for f in "$TESTS_DIR"/*/"$cand"-*; do
      [[ -f "$f" && -x "$f" ]] && target_bins+=("$f")
    done
  done
  if [[ ${#target_bins[@]} -gt 0 ]]; then
    uniq_bins=()
    for f in "${target_bins[@]}"; do
      seen=0
      for u in "${uniq_bins[@]+"${uniq_bins[@]}"}"; do
        [[ "$u" == "$f" ]] && seen=1 && break
      done
      [[ $seen -eq 0 ]] && uniq_bins+=("$f")
    done
    if pick_and_exec "$test_name" "${uniq_bins[@]}"; then
      exit 0
    fi
  fi
fi

# 4. Bare <test> (including module-qualified paths like mod::tests::foo): scan all binaries
all_bins=()
for f in "$TESTS_DIR"/*/*; do
  [[ -f "$f" && -x "$f" ]] && all_bins+=("$f")
done
if [[ ${#all_bins[@]} -gt 0 ]] && pick_and_exec "$1" "${all_bins[@]}"; then
  exit 0
fi

echo "error: no test matched '$1' under $TESTS_DIR" >&2
list_available >&2
exit 2
`
	case "python":
		install := `RUN pip install --no-cache-dir pytest && (pip install --no-cache-dir -e ".[test]" || pip install --no-cache-dir -e .)`
		envLines := ""
		runner := "pytest"
		switch {
		case fileExists(dir, "uv.lock"):
			install = `RUN pip install --no-cache-dir uv && uv sync --frozen`
			envLines = "ENV UV_OFFLINE=1 UV_NO_SYNC=1\n"
			runner = "uv run pytest"
		case fileExists(dir, "poetry.lock"):
			install = `RUN pip install --no-cache-dir poetry && poetry install --no-interaction`
			runner = "poetry run pytest"
		case !fileExists(dir, "pyproject.toml") && !fileExists(dir, "setup.py"):
			if fileExists(dir, "requirements.txt") {
				install = `RUN pip install --no-cache-dir -r requirements.txt pytest`
			} else {
				install = `RUN pip install --no-cache-dir pytest`
			}
		}
		return fmt.Sprintf(`FROM python:3.12-slim
WORKDIR /src
COPY . .
%s
%s`, install, envLines), fmt.Sprintf(`#!/bin/bash
set -euo pipefail
# Never rm -rf /data (runner keeps /data/t); use /data/run
# TEST is a pytest node ID (e.g. tests/test_store.py::test_crash_recovery) or a -k test name.
if [[ "$1" == *::* || -e "$1" ]]; then
  exec %s -p no:cacheprovider -p no:rerunfailures -p no:flaky -p no:xdist --color=no -v --tb=short "$1"
fi
exec %s -p no:cacheprovider -p no:rerunfailures -p no:flaky -p no:xdist --color=no -v --tb=short -k "$1"
`, runner, runner)
	case "node":
		install := "RUN npm install"
		switch {
		case fileExists(dir, "pnpm-lock.yaml"):
			install = "RUN corepack enable && pnpm install --frozen-lockfile"
		case fileExists(dir, "yarn.lock"):
			install = "RUN corepack enable && yarn install --immutable"
		case fileExists(dir, "package-lock.json"):
			install = "RUN npm ci"
		}
		runLine := `npx --no-install vitest run --retry=0 -t "$pat"`
		switch detectNodeRunner(dir) {
		case "jest":
			runLine = `npx --no-install jest --ci --testNamePattern "^$pat\$"`
		case "node-test":
			runLine = `node --test --test-name-pattern "^$pat\$"`
		case "ava":
			runLine = `npx --no-install ava --match "$1"`
		case "mocha":
			runLine = `npx --no-install mocha --fgrep "$1"` // (a substring of the full title; ./test or .mocharc's spec: name your files here otherwise)
		}
		// a name that matches no test makes vitest, jest and node --test skip every test and exit 0: the run must show a
		// test that passed or failed, or it is a "no tests matched" error (490 skipped, rc 0)
		// (node --test counts each test file as a passing test even when the name matched none: its own TAP line for the
		// named test, "ok N - <name>" or "not ok N - <name>", is the proof there)
		ran := `/[1-9][0-9]* (tests? )?(passed|failed|passing|failing)/ { ran = 1 }`
		if detectNodeRunner(dir) == "node-test" {
			ran = `/^ *(not )?ok [0-9]+ - / && substr($0, length($0) - length(test) + 1) == test { ran = 1 }`
		}
		runLine += ` 2>&1 | awk -v test="$1" '{ print; fflush() } ` + ran + ` END { if (!ran) { print "error: no tests matched " test " (the runner ran none: is it the name your test runner gives it?)" > "/dev/stderr"; exit 1 } }'`
		return fmt.Sprintf(`FROM node:22-bookworm-slim
WORKDIR /src
COPY . .
%s
# RUN npm run build  # uncomment if tests run from built output
`, install), fmt.Sprintf(`#!/bin/bash
set -euo pipefail
# Never rm -rf /data (runner keeps /data/t); use /data/run
# Append the test FILE if you want to restrict to one file.
pat=$(printf '%%s' "$1" | sed -e 's/\\/\\\\/g' -e 's/[]^$*+?(){}|.[]/\\&/g')
%s
`, runLine)
	case "jvm":
		if !fileExists(dir, "pom.xml") && (fileExists(dir, "build.gradle") || fileExists(dir, "build.gradle.kts")) {
			return `FROM gradle:8-jdk21
WORKDIR /src
COPY . .
RUN gradle --no-daemon testClasses
`, `#!/bin/bash
set -euo pipefail
# Never rm -rf /data (runner keeps /data/t); use /data/run
# TEST is a Gradle --tests filter (e.g. com.example.StoreTest.testRecovery).
exec gradle --offline --no-daemon test --rerun-tasks --tests "$1"
`
		}
		return `FROM maven:3.9-eclipse-temurin-21
WORKDIR /src
COPY . .
RUN mvn -q test-compile dependency:copy-dependencies
RUN curl -fsSL -o /opt/junit-platform-console-standalone.jar \
      https://repo1.maven.org/maven2/org/junit/platform/junit-platform-console-standalone/1.11.4/junit-platform-console-standalone-1.11.4.jar
`, `#!/bin/bash
set -euo pipefail
# Never rm -rf /data (runner keeps /data/t); use /data/run
# TEST is a JUnit method selector (e.g. com.example.StoreTest#testRecovery).
if [[ "$1" != *"#"* ]]; then
  echo "error: TEST is a JUnit method selector, <class>#<method> (e.g. com.example.StoreTest#testRecovery), not '$1'" >&2
  exit 2
fi
exec java -jar /opt/junit-platform-console-standalone.jar execute --fail-if-no-tests \
  --select-method "$1" \
  -cp "target/test-classes:target/classes:$(ls target/dependency/*.jar | tr '\n' :)"
`
	default: // cpp
		if !fileExists(dir, "CMakeLists.txt") && fileExists(dir, "Makefile") {
			return `FROM debian:bookworm-slim
RUN apt-get update && apt-get install -y --no-install-recommends build-essential && rm -rf /var/lib/apt/lists/*
WORKDIR /src
COPY . .
# Build dynamically linked test binaries so -faults disk reaches I/O calls.
RUN make -j
`, `#!/bin/bash
set -euo pipefail
# Never rm -rf /data (runner keeps /data/t); use /data/run
# Replace with your test binary invocation (retries off), e.g. exec /src/build/tests "$1"
exec make test TEST="$1"
`
		}
		return `FROM debian:bookworm-slim
RUN apt-get update && apt-get install -y --no-install-recommends build-essential cmake && rm -rf /var/lib/apt/lists/*
WORKDIR /src
COPY . .
# Build dynamically linked test binaries so -faults disk reaches I/O calls.
RUN cmake -B build && cmake --build build -j
`, `#!/bin/bash
set -euo pipefail
# Never rm -rf /data (runner keeps /data/t); use /data/run
# For a single test binary directly: exec /src/build/tests "$1"
exec ctest --test-dir /src/build -R "^$1\$" --output-on-failure --no-tests=error   # (without it a name that matches nothing exits 0)
`
	}
}

// k8sDir is the repository's Kubernetes manifests (a chart, a Kustomize folder or a folder of them), or "".
func k8sDir(dir string) string {
	for _, d := range []string{".", "chart", "helm", "k8s", "kubernetes", "k8s-specifications", "manifests", "deploy"} {
		p := filepath.Join(dir, d)
		if isFile(filepath.Join(p, "Chart.yaml")) || isFile(filepath.Join(p, "kustomization.yaml")) {
			return p
		}
		if d != "." && !isFile(p) {
			if m, _ := filepath.Glob(filepath.Join(p, "*.y*ml")); len(m) > 0 {
				return p
			}
		}
	}
	return ""
}

// composeFile is the repository's docker-compose file, or "".
func composeFile(dir string) string {
	for _, f := range []string{"compose.yaml", "compose.yml", "docker-compose.yml", "docker-compose.yaml"} {
		if _, err := os.Stat(filepath.Join(dir, f)); err == nil {
			return f
		}
	}
	return ""
}
