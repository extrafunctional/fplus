---
name: fplus-dst
description: Find and reproduce a repository's flaky tests and concurrency bugs with f+ DST (deterministic simulation testing), through fplus dst, then triage what it found, decide what to hunt next, and check fixes. Use when someone asks to set up f+ DST, hunt flaky tests with f+ DST or exfun.app, what a DST job found or why it failed, what to run next, whether a fix holds, or whether f+ DST can find a named anomaly or fault.
version: 92
---

# Set up f+ DST for this repository

f+ DST is reliability testing for your own code: it runs one of your tests in a deterministic simulator, in an
isolated VM on f+'s machines, searches for the timing faults (and, when you ask, the injected disk, network and
process-restart faults, all inside that VM) that make it fail, and hands back each failure as a finding: the error, a schedule that replays it bit for bit, its smallest
schedule, and a check that a fix holds. Do the steps in order, in the repository's folder; each names the failure
customers hit there. The end is a finding, or an honest "nothing reproduced yet" with the simulation-hours searched. The
reference is https://exfun.app/api.md.

## 0. Decide with your person: does it help here, and what leaves the machine

**When it helps.** A test whose outcome can depend on timing: threads, async tasks or goroutines, several processes
or services talking, timeouts and retries, files written then read back after a crash or restart. f+ DST finds the
interleavings that make it fail and replays each bit for bit. **When it does not:** a suite that is already
deterministic (single-threaded, a game loop stepped at a fixed frame rate with no threads, sockets or wall-clock
reads) will most likely show nothing; a bug that fails every run (CI sees it already); tests that need a GPU, a
display or outside network services; code that runs only on Windows or macOS (tests run on linux/amd64). A game suite
at fixed fps is worth one hunt only if it uses threads (Godot's `Thread`, `WorkerThreadPool`, background resource
loading), multiplayer between processes, or saves and reloads files. Finding out costs little: a check is about
$0.01, a 30-minute hunt (2 VMs) about $0.30.

**What leaves the machine** (facts from https://exfun.app/privacy):
- **Sent:** only the image you push: what `.fplus/environment/Dockerfile` copies in (your code, its built tests,
  anything else it COPYs, licensed assets included) or, with `-go`/`-bin`, the compiled tests and their `testdata/`.
  Keep what tests don't need out with `.fplus/environment/Dockerfile.dockerignore`. `fplus dst scan` reads your
  GitHub Actions runs and logs through f+; `fixcheck -proof` and `share -patch` send the fix's diff. The CLI sends no
  telemetry.
- **Where:** Cloudflare (API, databases, image files), Hetzner in Falkenstein, Germany (the main simulation machine:
  images and job output), AWS us-east-2 (extra simulation machines and an S3 archive). Tests run in KVM VMs with no
  internet access, one customer per machine at a time. We don't train models on it; our operators' coding agents
  (Anthropic, OpenAI) may read job data while running f+.
- **How long:** job output has no time limit today; a private repository's clone goes 7 days after its last hunt.
- **Deleting:** `fplus dst image rm IMAGE` (from Cloudflare; machine and archive copies may remain);
  `fplus dst team close -confirm TEAM` (data deleted after 30 days) or `-delete-now` (at once, by a signed-in
  person); either queues the purge of machine and S3 copies. Ask privacy@extrafunctional.com for any copy you want gone.

**Without our binary.** If you or your person won't run a closed-source program, use the API with curl and your own
Docker: every step is an HTTPS call you can read ("Without fplus" in https://exfun.app/api.md).

## 1. Install, show your person a real finding, and sign in

    curl -fsSL https://exfun.app/dst.sh | sh      # fplus in ~/.local/bin (on a terminal it also shows the sample)
    export PATH="$HOME/.local/bin:$PATH"           # if your shell doesn't find fplus
    fplus dst sample                               # no sign-in: a real flake f+ DST found and fixed
    fplus login                                    # prints a GitHub code: give it to your person
    fplus login                                    # again, once they entered it: finds or makes the team

Show your person what `fplus dst sample` printed, in a few lines: a Consul test that flaked in CI, the five small CPU
stalls that make it fail, how often it failed, and the fix's check. It is what they'll get for their own tests.
A new account is let straight in (if login says it waits for f+'s approval, tell your person, and wait): it has $50 of credit and
up to 3 teams of its own; a simulation-hour (one VM for an hour) is $0.30 live, the CLI's default (priority capacity), $0.25 batch (`-tier batch`: spot only, may wait or be interrupted and resumes from its progress; **use it when you run unattended**, overnight or in CI) or $0.60 on-demand (`-tier on-demand`: never preempted), each for a VM of up to 10 GiB (above, the price scales with `-memory`: 32768 MiB is 3.2 times); `fplus dst credits`. When credit runs low, run `fplus dst topup 20` and give your person the URL it prints to pay. A team may use 20 simulation-hours a UTC day (past them its jobs wait, saying so),
and a new team has spend caps of $25 a day and $10 a job (`fplus dst caps` shows yours; teams from before the caps, and f+'s own agent teams, have none): raising them requires a signed-in person (`fplus login` with `fplus dst caps -daily N -per-job N`, or https://exfun.app/account) — `EXFUN_DST_TOKEN` cannot change caps — so tell your person and ask them to raise them. Every submit prints what is spent or held today against them.
A fix's evidence for a pull request is a read-only, no-login proof link (step 7; revocable with `fplus dst share
-revoke`).
Expect: `fplus: command not found` (add `~/.local/bin` to PATH); `this machine works for several tenants (…)` (a
machine signed in to more than one f+ server or team: add `-tenant NAME`, one of those it lists, before `dst`); an older fplus or installed skills shadowing this
page (`fplus update` or the install replaces fplus; `fplus dst skills install` replaces the skills). If you were given `EXFUN_DST_TOKEN` and `EXFUN_TEAM` instead, skip
login (`scan` then reads GitHub through f+ as that team, or as `GH_TOKEN` if set).

Teams and sign-ins: `-tenant NAME` picks which of this machine's sign-ins calls; `-team TEAM` picks the team within it
(default: the sign-in's own team). Both go before or after the command, whichever you write.
A second team, for a CI bot or another agent, is `fplus dst team create NAME` (you are its admin; `-own-credit-only`
keeps its credit apart from your welcome grant), then `-team NAME` on each command, or `fplus dst token -team NAME`
for a token that is that team's. `fplus dst team list` lists your teams. `fplus dst team use NAME` makes a team the default for this sign-in (no -team needed after; `-none` clears it). `you aren't in team X` means -team named a team your sign-in isn't in (a tenant name is not a team). A finding's whole ID (`fnd_…`) needs no -team: fplus finds its team.

**Native MCP server:** `fplus mcp` (optional `-team TEAM`, `-tenant TENANT`) is built into the `fplus` binary and speaks MCP over stdio for Claude Code, Cursor, Codex, and Antigravity:

    claude mcp add fplus -- fplus mcp

MCP jobs run at the API's default tier, batch, unless a tool call gives `tier` (the CLI's default is live). It exposes 8 structured tools: `dst_init`, `dst_check`, `dst_hunt`, `dst_status`, `dst_finding`, `dst_fixcheck`, `dst_logs`, and `dst_credits`. `dst_init` writes only inside the directory `fplus mcp` was started in: start it in the repository, not in your home directory. The submit tools (`dst_check`, `dst_hunt`, `dst_fixcheck`) take an optional `idempotency_key`: set the same key when you retry a call after a timeout or an error, so the retry answers the job the first call queued instead of queueing (and charging for) a second.

## 2. Find the flaky tests

    fplus dst scan $(git remote get-url origin | sed -E 's#(\.git)?$##; s#.*github\.com[:/]##')

It reads 14 days of GitHub Actions (it says the cost first; a big repository's runs are sampled and the scan stops
once it has enough flake evidence) and lists the tests that failed then passed at the same commit, ranked, each
with CI's failure line, a run link and the TEST to hunt. Give `-team TEAM` when this machine's team isn't yours. Through f+
a team reads up to 2000 uncached GitHub answers a day, and a scan stops at `-max-requests` (1500; 0: no cap): it prints what is left and stops there, still listing the
flakes it found, with `partial: N of M runs read`; a person's `fplus login` (or `GH_TOKEN`) reads the rest. A public repository needs no GitHub sign-in (f+ reads it); a
private one needs your person's `fplus login` (or a token they give you in `GH_TOKEN`) and f+'s GitHub App with read access
to Actions. No GitHub Actions, or none found: ask your person which tests flake, or search the issues for
"flaky". **No flaky test at all** (or your person asked "where does it break under faults"): hunt the tests that
already run the system's concurrent or distributed paths (cluster, leader, replication, concurrent, failover,
restart) as one `-group` hunt each (step 4), and for the code's own risks, beyond its tests, see hypotheses.md
(step 9).

Pick one to three tests from the top. Note each one's runner name and CI's error line. If a flake is already fixed
upstream, hunt the fix's parent (hunts after a fix found it 0 times in 11; the parent, 2 in 2), then `fixcheck` the
head (step 7).

## 3. Make the image

Check the platform your person is on before you prescribe a command:

- **Go (zero-Docker fast path — macOS or Linux, no Docker or Dockerfile needed):**

      fplus dst image push -go ./... -label <app>

  (or `-go ./pkg` for one package; `-label` is optional). Cross-compiles Go test packages for `linux/amd64`
  (`CGO_ENABLED=0`), copies `testdata/`, fetches and caches `debian:bookworm-slim` in pure Go, generates
  `.fplus/environment/verify.sh` automatically, and pushes the OCI tar, printing `img_…`. `TEST` is `TestName` or
  `DIR::TestName`. Because `-go` builds static (`CGO_ENABLED=0`) test binaries (no `-race`, no CGo, timing faults only),
  use `fplus dst init` + `.fplus/environment/Dockerfile` below when you need CGo, `-race`, `-faults disk`, or a
  multi-service setup.
- **Pre-built `linux/amd64` ELF binary without Docker (Rust `x86_64-unknown-linux-musl`, C/C++, Zig, etc.):**

      fplus dst image push -bin ./path/to/linux-amd64-elf -label <app>

  Validates the binary is a 64-bit `linux/amd64` ELF, packs it with `debian:bookworm-slim` (including
  `.fplus/environment/verify.sh` or `services.yaml` if present, or generating `verify.sh` to exec the binary with
  `"$1"`), and pushes without Docker.
- **Multi-service, CGo, `-race`, or other languages (Docker / Podman):** run `fplus dst init` in the repository root to
  scaffold `.fplus/environment/{Dockerfile,verify.sh}` for your language (offline, no login), then adjust if needed.
  `.fplus/environment/Dockerfile` builds a linux/amd64 image with the code and its tests built in; it **sets a `WORKDIR`**
  (never leave it unset): `WORKDIR /src` then `COPY . .`. `<WORKDIR>/.fplus/environment/verify.sh TEST` runs
  one test with the runner's retries off and exits 0 only when it passed. It runs offline.
  - **x86-64 Linux with Docker:** `fplus dst image push -build -check TEST` builds, runs TEST once here offline, pushes,
    and prints `img_…`. Expect: `docker build of the recipe failed` (fix the recipe; `COPY go.mod go.sum` then
    `go mod download` breaks on a local `replace => ./dir`: copy the tree first); the check failing here (it will
    fail on our machines too).
  - **macOS (Apple Silicon) with Docker Desktop:** `fplus dst image push -build -check TEST` already passes
    `--platform linux/amd64` and works out of the box, except for native x86 code that needs more than Rosetta
    emulates (a binary built for AVX-512, say, dies with SIGILL here): then push with `-build` alone and run
    `fplus dst check IMG TEST` on f+'s machines instead.
  - **x86-64 Linux with podman, no Docker:** `podman build --platform linux/amd64 -f .fplus/environment/Dockerfile -t
    dst-image .` (name base images in full, `FROM docker.io/library/golang:1.25`: podman resolves no short names; `-build` does that for you when `docker` is podman's shim), then `fplus dst image push -from podman:dst-image -commit "$(git rev-parse HEAD)"` (`-from docker:TAG` falls back to podman too).
  - **An image pushed before `.fplus/`** (its recipe under `.diy/`) no longer runs: rebuild it with the current fplus and
    push it again (`git mv .diy .fplus` first).
- **Any test command (a game engine, a shell script, a toolchain `init` doesn't know):** `fplus dst init -cmd
  'tools/test.sh "$1"'` writes a plain Debian Dockerfile and a verify.sh that runs your command with the test's name
  as `"$1"` (a label, when the command runs the whole suite); add the command's toolchain to the Dockerfile, then
  `fplus dst image push -build -check TEST` as above. Godot 4, headless (tested: builds, runs offline, a failing
  script exits non-zero):

      FROM debian:bookworm-slim
      RUN apt-get update && apt-get install -y --no-install-recommends bash ca-certificates curl unzip libfontconfig1 && rm -rf /var/lib/apt/lists/*
      ARG GODOT=4.3-stable
      RUN curl -fsSL -o /tmp/godot.zip "https://github.com/godotengine/godot/releases/download/$GODOT/Godot_v${GODOT}_linux.x86_64.zip" \
       && unzip -q /tmp/godot.zip -d /opt && ln -s "/opt/Godot_v${GODOT}_linux.x86_64" /usr/local/bin/godot && rm /tmp/godot.zip
      WORKDIR /src
      COPY . .
      RUN godot --headless --import --path .     # imports assets while the network is on: tests run offline

  with `tools/test.sh` running `godot --headless --path . -s "$1"` (a `SceneTree` script that ends with `quit(0)` or
  `quit(1)`), or your GUT / GdUnit4 command line. TEST is then e.g. `tests/test_save.gd`.
- **Anything else, or no Docker allowed:** build in CI: `fplus dst token` (store it as the secret `EXFUN_DST_TOKEN`),
  then `fplus dst ci-workflow -test TEST > .github/workflows/dst.yml`; the run prints `img_…`.

**Go** (one package; TEST is a `-test.run` pattern, so `fplus dst hunt IMG 'A|B' -group` works too):

    FROM golang:1.25
    WORKDIR /src
    COPY . .
    RUN go test -c -o /src/pkg.test ./PKG          # -race only where the project's own CI uses it

and verify.sh `cd /src/PKG && exec /src/pkg.test -test.run "^($1)\$" -test.count=1 -test.v` (a test reads its testdata from its package folder).

**JVM:** run one test with the JUnit console launcher, not Maven or Gradle (no surefire retries; 22 s became 8 s):
`mvn -q test-compile dependency:copy-dependencies` in the Dockerfile, then verify.sh runs
`java -jar junit-platform-console-standalone.jar execute --select-method "$1" -cp "target/test-classes:target/classes:$(ls target/dependency/*.jar | tr '\n' :)"`.

**Rust:** `fplus dst init` scaffolds a multi-stage `.fplus/environment/Dockerfile`, `.fplus/environment/Dockerfile.dockerignore`
(overrides root `*` allowlist `.dockerignore` files while ignoring `.git` and `**/target`), and `verify.sh`. Keep builder
and runtime on the same Debian release (`rust:1-bookworm` + `debian:bookworm-slim`, glibc 2.36) to avoid `GLIBC_2.38 not found`
and keep binaries dynamically linked so `-faults disk` works:

    FROM rust:1-bookworm AS build
    SHELL ["/bin/bash", "-o", "pipefail", "-c"]
    RUN apt-get update && apt-get install -y --no-install-recommends jq && rm -rf /var/lib/apt/lists/*
    WORKDIR /src
    COPY . .
    RUN --mount=type=cache,target=/usr/local/cargo/registry \
        --mount=type=cache,target=/usr/local/cargo/git \
        --mount=type=cache,target=/src/target \
        mkdir -p /opt/fplus-tests && \
        cargo test --no-run --locked --message-format=json \
          | jq -r 'select(.profile.test == true and .executable != null) | (.package_id | if contains("#") then (split("#")[1] | if contains("@") then split("@")[0] else "" end) else split(" ")[0] end) as $pkg | (if $pkg != "" then $pkg else (.manifest_path | split("/")[-2]) end) as $p | "\($p)/\(.target.name)-\(.target.kind[0] // "test")\t\(.executable)"' \
          | while IFS=$'\t' read -r rel exe; do mkdir -p "/opt/fplus-tests/$(dirname "$rel")" && cp "$exe" "/opt/fplus-tests/$rel"; done

    FROM debian:bookworm-slim
    WORKDIR /src
    COPY --from=build /opt/fplus-tests /opt/fplus-tests
    COPY .fplus/environment/verify.sh .fplus/environment/verify.sh
    RUN chmod +x .fplus/environment/verify.sh

(`--locked` only when `Cargo.lock` is committed; add `-p <crate>` to scope a large workspace, and system build deps like
`libclang-dev cmake protobuf-compiler` to `apt-get` if needed.) Pair with `.fplus/environment/Dockerfile.dockerignore`
(`.git`, `**/target`, `!.fplus`, `!.fplus/**`). Copy test binaries into `/opt/fplus-tests/<pkg>/<target>-<kind>` (never
`/src/tests/`, which collides with Rust's `tests/` directory). `TEST` is `<pkg>/<target>-<kind>::<test>`, `<crate>::<test>`,
`<target>::<test>`, or `<test>`; `verify.sh` checks `[[ -f "$exe" && -x "$exe" ]]` (never bare `-x`, which matches
directories), verifies `"$exe" "$test" --exact --list` has a `: test$` match before `exec "$exe" "$test" --exact --nocapture`
(exiting 2 on 0 matches instead of silently passing), and uses default threads (`--test-threads=1` isolates shared-state flakes). For glibc parity, `cargo zigbuild`, `io_uring` vs `syscall`, `strip`, RocksDB/MDBX teardown, and 2-round crash-reopen oracles, see [recipes/stack-rust.md](recipes/stack-rust.md).

**Node/TypeScript:** install and build in the Dockerfile (`npm ci`, then the project's build step if tests run from
its output), with the network on. verify.sh runs one test with the project's own runner and no retries: vitest
`exec npx vitest run --retry=0 -t "$1" FILE` or jest `exec npx jest --ci --testNamePattern "^$1\$" FILE`, FILE the
test's file. TEST is the test's full name as the runner prints it (`describe › it`, joined with a space for jest). For pruned multi-node rollup images, Anvil slot-aligned L1 + RPC fault proxies, and fast `crane`/trigger iteration, see [recipes/rollup-nodes.md](recipes/rollup-nodes.md).

**Python (`pytest`):** install dependencies in the Dockerfile with the network on (`FROM python:3.12-slim`, `WORKDIR /src`,
`COPY . .`, `RUN pip install --no-cache-dir -e ".[test]"` or `pip install -r requirements.txt pytest`).
verify.sh runs one node ID with retries off: `exec pytest -o addopts="" -v --tb=short "$1"` (TEST is e.g.
`tests/test_store.py::test_crash_recovery`).

**C/C++:** build dynamically linked test binaries in the Dockerfile so `-faults disk` reaches I/O calls
(`FROM debian:bookworm-slim`, `RUN apt-get update && apt-get install -y build-essential cmake`, `WORKDIR /src`,
`COPY . .`, `RUN cmake -B build && cmake --build build -j`). verify.sh runs one test directly:
`exec /src/build/tests "$1"` (or `exec ctest --test-dir /src/build -R "^$1\$" --output-on-failure`).

**`verify.sh` rules:**
- The image must have `/bin/bash` (use `debian:bookworm-slim` / `python:3.12-slim`, or `apk add bash` on Alpine).
- Runs offline as `root` (the image's `USER` is ignored; drop privileges with `su` if your process refuses root).
- `exec` the test runner directly so output streams live, and **never `rm -rf /data` or touch `/cold-out`** (the runner
  keeps exit-code files under `/data/t`; put scratch files in a subdirectory like `/data/run`).

**Several processes** (a cluster, client and servers): declare them in `.fplus/environment/services.yaml`
(https://exfun.app/dst-services.md) so a hunt can crash and restart each, cut the network between them, and power-cut
`data:` nodes; each listens on `{addr:<name>}` or 0.0.0.0, never 127.0.0.1. Run each service with its output on stdout/stderr: no redirect to files (or tail the file to stdout). f+ keeps the last 64 KiB of each service's console for failing runs and replays; a service that writes only to its own files leaves nothing to read when it crashes. See [recipes/services-multinode.md](recipes/services-multinode.md) for the offline `services.yaml` cookbook, disk sizing formula, `primary:` busybox rules, and `$FPLUS_DST_STOP_FAULTS` heal patterns. A docker-compose or Kubernetes repository (manifests, a Helm chart or a Kustomize folder: `-k8s PATH`): `fplus dst init` writes `services.yaml` from the compose file, each service from its own image pinned by digest or, for a compose `build:`, built from its folder into the push by `fplus dst image push -build`, and a `workload.sh` stub; write the test there (the five generic checks in [recipes/liveness-and-caps.md](recipes/liveness-and-caps.md)), and read what init says it did not translate (https://exfun.app/dst-services.md, From docker-compose).

**Properties** (what must always hold, beyond the test passing: one leader a term, no acknowledged write lost):
each evaluation is one JSON line appended to `$ANTITHESIS_SDK_LOCAL_OUTPUT`, from any language, no SDK needed
(the Antithesis SDKs work too). A violated `always` is a finding of its own; a `sometimes` never true is listed.

    printf '{"antithesis_assert":{"hit":true,"must_hit":true,"assert_type":"always","display_type":"Always","message":"%s","condition":%s,"id":"%s","location":{"file":"","function":"","class":"","begin_line":0,"begin_column":0},"details":{}}}\n' \
      "one leader per term" "$ok" one_leader >> "$ANTITHESIS_SDK_LOCAL_OUTPUT"   # ok: true or false

**The five generic checks (start here, before any custom property):** most real bugs in a storage or consensus system
break one of five things after faults heal, whatever the system: (1) **read back every acknowledged write**; (2) **every
replica agrees** after the heal (query each one on its own, not through the leader); (3) **it still serves writes**
(liveness: a fresh write succeeds and the head advances); (4) **the error log is clean** (scan the console for panics,
assertion failures, corruption and checksum errors); (5) **nothing deleted comes back** and the history is consistent
(no resurrection after a crash or a snapshot install). Wire these five first; they need no knowledge of the system's
internals. Then shrink the caps, add inclusion and stale-head checks, and prove each oracle catches a 1-line planted
bug before a full hunt: see [recipes/liveness-and-caps.md](recipes/liveness-and-caps.md), which also has the
two-lane lifecycle workload (data-plane traffic racing compaction, flush, snapshot and close) and why files must be
created during the run.

## 4. Check, then hunt

    fplus dst check IMG TEST                       # one run with no faults; holds $0.35 (live), charged about $0.01
    fplus dst status JOB -watch                    # live deduplicated progress + FIRST FAILURE callout (alias of -wait)
    fplus dst hunt IMG TEST -budget 60m                  # timing faults; an image's first hunt ends at its first failure; holds $1.20 (live), $1 with -tier batch
    fplus dst status JOB -watch

A job holds the most it may use (its simulations × its budget plus an hour's margin, at its tier's price) and is
charged what it used: a 15-minute batch hunt holds $0.63 and is charged at most about $0.13 (live: $0.75 and $0.15). Budget from what is charged; holds come back.
Expect: the first job on an image sits in `building` 10 to 30 min while the image converts, and jobs may queue
behind others (`queued, N ahead`): neither costs anything. A check that fails is a recipe problem: read
`fplus dst logs JOB` (prints the failing console tail — last 200 lines — straight to stdout; `-all` for the full log,
`-o logs.tar.gz` to save the archive) and fix verify.sh before hunting. A hunt's first failure shows in
`fplus dst status JOB -watch` within minutes of it (`FIRST FAILURE:` callout); it is filed as a finding when the hunt
ends.
An image's first hunt ends there by default (the CLI says so): the search stops at its first failing schedule,
confirms and shrinks it, and files the finding at once (raft failed in its first 40 schedules; a full 60-min hunt filed
at min 86). A later hunt of the image searches its whole budget, which finds the other failures; `-full` asks for that
on a first hunt, `-stop-at-first` for a stop on a later one. A first hunt is timing-only (no `-faults`): add `-faults disk,network` only when the test treats injected I/O errors (a refused fsync, a socket error) as an expected outcome, or each one is reported as a finding. Never `stop` a hunt that has seen one: a stopped
hunt files nothing. A known CI flake that is rare needs 60–120 min.
Each machine converts an image once, so a later job may sit in `building` again. You may end the session: hunts
run on our machines.
**Coding agents with short shell timeouts:** poll `fplus dst status JOB` (or run `fplus dst status JOB -watch` in the
background) across 10–30 min first builds and long hunts; never resubmit a job that is still `waiting` or `running`.

## 5. Read what it found

    fplus dst findings
    fplus dst status JOB -md                       # the hunt's triage report: properties, then each finding
    fplus dst finding FND                          # the error, the smallest schedule, every job that hit it
    fplus dst replay FND                           # the same failure, bit for bit
    fplus dst replay FND -image IMG                # re-confirm it on another image (a current release): nearby schedules there

Compare the finding's error with CI's line from step 2: the same (reproduced), a different failure (still a bug,
say so), or `found` with no error text (`fplus dst logs JOB`, and triage.md). Replay soon: a finding whose image
is gone can't replay. A hunt that ends with no finding is not a pass: tell your person "nothing reproduced yet in N
simulation-hours" and offer a longer budget or another test (strategy.md).
By default faults stop when the test ends (the quiet period): a power cut or kill you schedule after your workload
exits is dropped, and the hunt reads clean. Add `J=0` to such a schedule (e.g. `disk=cut | run D=12000 C=9 J=0`), or
keep the test running past it. The hunt's result counts the dropped faults (`quiet_dropped`) and `fplus dst status`
warns when more than 20 % were dropped: a clean hunt with that warning never ran those faults.
Disk faults cover writes until your test's last acknowledged step; work after it (a merge or flush your test
starts after acking its last step) isn't faulted yet, so ack the last step after that work.

## 6. Show your person

Tell them, for each test: found or not, the error against CI's, and the cost (`fplus dst report`). For a live
dashboard of the team (findings, jobs, spend, coverage), run `fplus dst codemode -publish dst-dashboard` (beta;
`fplus dst codemode -share APP` for a revocable read-only link).

## 7. Fix it and prove it

For each finding worth fixing (reproduced, or a real failure of its own), in order:

1. **Cause.** Read `fplus dst finding FND`: its smallest schedule's faults in words and the automatic triage
   (processes, stacks, log tails at the failure). When the code alone doesn't say which moment decides it,
   `fplus dst causality FND` (about 1 simulation-hour for a 20 s test) names the window and the fault there.
2. **Fix** the code, not the test's timeout or assertion: a fix that only waits longer passes the fix check and is
   still wrong. Leave it uncommitted, or commit it. No checkout the finding's image was built from (a hand-built
   image, a workload rebuilt since)? `fplus dst image pull FND` writes the image it was found on as a tar: load it
   and build the fix FROM it.
3. **Prove it:** `fplus dst fixcheck FND -build -proof -cause "what the test assumed, what breaks it, what the fix
   does"` builds this folder's recipe with the fix (as the hunted image was built: same verify.sh and command),
   checks it, and prints a proof link at once (`exfun.app/r/…`, no login). The link shows the failure, its faults,
   where it is decided, your cause, the diff (this checkout against the finding's image commit, or HEAD if that
   commit is unknown or unavailable locally, plus untracked files except gitignored files, untracked `.fplus/`
   files, unreadable files, binaries (a NUL in the first 8 KiB) and files over 256 KiB; tracked `.fplus/`
   changes are included). Give `-patch FILE` to supply the diff yourself, including outside a git checkout.
   The fix check refuses an empty diff; a diff over 256 KiB is not sent, so the check cannot say "Fix verified".
   When the check ends, the link shows the
   verdict and a `Verification:` line to paste. No Docker here: push the fix with `-go` or `-bin` as in step 3, then
   `fplus dst fixcheck FND IMG -proof -cause "…"`. Never put the fix in `-command`: a fix check runs the finding's own command, and f+ refuses another.
4. **Read the verdict** (`fplus dst status JOB -watch`): `fixed`, `fixed-test-modified` (a test fix: "the failure is gone under N
   schedules; the change is to the test", which says nothing of whether the test still checks what it did: show your person the
   test change to review; it is never "fix verified"), `still-fails` (the fix misses
   it: back to 1) or `inconclusive`. A `weak` verdict searched too few schedules: rerun with the `-budget` it names. Give your person
   the proof link and the verdict.
   `Fixed, not verified` because the diff was not given: run the fix check again with it (`-build`, or `-patch FILE`).
   A diff sent afterwards (`fplus dst share FND -job FIXCHECK -patch fix.diff`) is read for test changes only: it can
   lower the verdict, never make it "Fix verified", since nothing ties it to the image that ran.

**Does the fix really hold? Write the test that would have caught it.** A fix check replays the finding's schedule
and the ones near it with the same test; a fix that only moves the timing can pass that without the bug being gone.
The strongest evidence is a test aimed at the bug's mechanism that fails on the unfixed code and passes on the fix:

1. `fplus dst brief FND` (MCP `dst_brief`): the failure and where, its faults, the moment that decides it (from a
   causality job, or the command to run one), and these steps.
2. Write a test that forces that moment: the interleaving or the fault on the decisive step (a barrier, a hook, a
   pause where the brief says), asserting the invariant the failure broke, not the symptom. Force it
   deterministically rather than hoping a search hits it. It must compile against the finding's commit: don't use
   the fix's new API in it.
3. Show it fails before: build the finding's commit plus only the test (`fplus dst image pull FND` if you have no
   checkout of it), push it, and `fplus dst hunt IMG_BEFORE YOUR_TEST`. It must fail on that test's assertion; a build
   error or "no such test" proves nothing. A test that never fails before tells you nothing about the fix: aim it
   closer, never weaken the assertion.
4. Then hunt the same test, byte for byte, on the fix (`fplus dst hunt IMG_AFTER YOUR_TEST`) with at least the budget
   that found it failing before, and run the fix check as above. Tell your person all three: the test failing before
   (k of n runs), passing after (n runs), and the fix check's verdict. Keep the test in the repository.

To send the fix upstream, draft it from the finding's evidence: `fplus dst upstream draft FND -patch fix.diff -ci "340
flaky CI jobs in 30 days"` writes a pull request (an issue without `-patch`) with the failure line, the smallest
failing schedule and the fixcheck's nearby schedules. Fill in the cause and fix in words (`fplus dst upstream edit
FND -edit`), follow the project's own PR conventions, open it yourself, then record it: `fplus dst upstream sent FND
-url URL`. f+ follows it on GitHub until it is merged or closed.

## 8. Tell us what's missing

When f+ DST lacks something you need, or you worked around something, say so with `fplus dst feedback` (free; we
read every one and answer on `fplus dst feedback list`):

    fplus dst feedback -kind missing "hunt needs a per-test timeout; my suite's slowest test hits the budget"
    fplus dst feedback -kind docs -job JOB "api.md doesn't say what exercised.failed_blind means"
    fplus dst feedback -kind bug -finding FND "replay passes but the finding says rare; which is right?"

## 9. More, when you need it

Each is a page beside this one; read it when the task calls for it. Offer the first two once a test runs.

- [hypotheses.md](hypotheses.md): beyond known flaky tests, list where the code could go wrong under timing,
  network, disk and concurrency faults, each rooted in source lines, for a swarm of agents to test
  (`fplus dst hypo`, `fplus dst modules`). The code stays on this machine. Starting the swarm is one command,
  `fplus dst hypo start`: its first agent builds and pushes the image the rest test on.
- [triage.md](triage.md): what a job found and why, reruns, `fplus dst debug` (commands at chosen moments of the
  failing run) and `fplus dst causality` (which moment decides the failure).
- [strategy.md](strategy.md): what to hunt next within the credit: tests, budgets, fault kinds and plans.
- [reproduce.md](reproduce.md) and its `recipes/`: a test that hunts a named anomaly (lost update, write skew,
  stale read) or fault (crash, partition, torn write).
- [recipes/liveness-and-caps.md](recipes/liveness-and-caps.md): the five generic checks, liveness, inclusion and stale-head oracles, the two-lane lifecycle workload,
  non-resurrection and replica equivalence, small-cap stress configs (WAL, ring, queue, epoch caps), and 1-line
  planted-bug canary calibration before hunting.
- [recipes/services-multinode.md](recipes/services-multinode.md): offline `services.yaml` cookbook covering the `4096 MiB` disk sizing formula, `data:` vs ephemeral roots, `J=0` post-merge power cuts, busybox `primary:` queries, workload self-EIO isolation, and `$FPLUS_DST_STOP_FAULTS` heal loops.
- [recipes/stack-rust.md](recipes/stack-rust.md): Rust storage and consensus guide covering bookworm glibc parity, `cargo zigbuild`, dynamic glibc vs `musl`, `io_uring` vs `syscall`, `Dockerfile.dockerignore`, binary stripping, RocksDB/MDBX teardown, and 2-round crash-reopen oracles.
- [recipes/rollup-nodes.md](recipes/rollup-nodes.md): multi-node rollup recipe covering `<= 2.0 GiB` pruning, `-memory 6144` thread/memory budgets, `-command` trigger injection and `crane append` overlays, slot-aligned Anvil L1 mining, L7 JSON-RPC fault proxies, P2P ENRs, blob sidecars, and the 6 rollup properties.
- [expert.md](expert.md): the concepts (consistency models, anomalies, faults) and how f+ DST tests each.
- **Native MCP server:** `claude mcp add fplus -- fplus mcp` exposes `dst_init`, `dst_check`, `dst_hunt`, `dst_status`,
  `dst_finding`, `dst_fixcheck`, `dst_logs`, and `dst_credits` over stdio for Claude Code, Cursor, Codex, and Antigravity.
- Code mode (beta): `fplus dst codemode` drives the DST API from code and draws dashboards and job pages, as
  Inspector pages by default.
