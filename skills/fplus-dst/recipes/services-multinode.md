# Multi-node `services.yaml` cookbook

Declare multi-process systems in `.fplus/environment/services.yaml` so f+ DST can kill and restart individual nodes,
partition links between them, step per-service clocks, and cut power to persistent `data:` directories.

## Minimal `services.yaml` reference

```yaml
services:
  - name: n1
    addr: 10.89.0.11            # optional; auto-assigned 10.89.0.11, .12, ... (.1 and .10 are reserved)
    run: "exec /app/node --id 1 --listen {addr:n1}:7000 --peers {addr:n2}:7000,{addr:n3}:7000 --data /var/lib/app"
    data: /var/lib/app          # optional; own ext4 filesystem for per-service & whole-machine power loss
    ready: "curl -sf -m 2 http://{addr:n1}:8080/health"   # optional; default checks /proc/net/tcp (120 s)
  - name: n2
    run: "exec /app/node --id 2 --listen {addr:n2}:7000 --peers {addr:n1}:7000,{addr:n3}:7000 --data /var/lib/app"
    data: /var/lib/app
  - name: n3
    run: "exec /app/node --id 3 --listen {addr:n3}:7000 --peers {addr:n1}:7000,{addr:n2}:7000 --data /var/lib/app"
    data: /var/lib/app
groups:
  nodes:
    services: [n1, n2, n3]
    primary: "wget -qO- http://{addr:n1}:8080/status | grep -o 'leader\":\"n[0-9]' | grep -o 'n[0-9]'"
workload:
  run: "/app/client --nodes {addr:n1}:7000,{addr:n2}:7000,{addr:n3}:7000"
  seeds: true                   # passes $DST_SEED per schedule for deterministic workload variation
  history: /out/history         # optional; pipe-backed history file for built-in check:
check:                          # optional; requires workload.history
  type: linearizable            # or list-append (consistency: strict-serializable | snapshot-isolation | ...)
final:                          # optional; runs at end of run and after recovery boot of a power cut
  run: "/app/client --read-all"
```

Core rules:
- **Networking:** every service runs in its own network namespace. Bind `{addr:<name>}` or `0.0.0.0` (never `127.0.0.1`
  or `localhost`). `{addr:<name>}` is substituted in `run:`, `ready:`, `groups.<g>.primary`, and `final.run`, but
  **not** in `env:` — use `$SVC_<NAME>_ADDR` in scripts instead.
- **Foreground + stdout/stderr:** service `run:` commands should `exec` in the foreground (never daemonize) and log to
  stdout/stderr (f+ keeps the last 64 KiB of each service's console for triage). The `workload.run` command must not
  start with `exec`.
- **Create directories in the image:** create every `data:` dir (e.g. `/var/lib/app`) and `workload.history`'s parent
  dir (e.g. `/out`) inside your Dockerfile.

---

## The 6 recurring traps (and their fixes)

<a id="disk-sizing"></a>
### 1. Image + `data:` disk sizing (`<= 4096 MiB`)

When `services.yaml` declares `n > 0` services with `data:`, each `data:` service gets an equal share of `1024 MiB`,
clamped to `16–512 MiB` (`share = clamp(1024 / n, 16, 512)`), and the whole VM disk must satisfy:

```text
1 + max(64, ceil64(1.3 * image_mib)) + 1024 + min(256, ceil64(0.3 * image_mib)) + n * (1 + share) <= 4096 MiB
```

(`ceil64` rounds up to a multiple of `64 MiB`.) `fplus dst image push` checks this before uploading and rejects images
that won't fit:

| `data:` services (`n`) | Per-service `data:` share | Max unpacked image (`image_mib`) |
|---|---|---|
| `0` | none (formula not applied) | fits standard VM root (kills/partitions still work) |
| `1` | `512 MiB` | `~1723 MiB` (~1.7 GiB) |
| `3–5` | `341–204 MiB` (`n * share ≈ 1024`) | `~1329 MiB` (~1.3 GiB) |

**Fix:** use a multi-stage Dockerfile that ships only compiled binaries and runtime libraries (`strip` Rust/C++ binaries;
prune build caches and sourcemaps in Node/JVM). If an image is large (e.g. a full blockchain node + prover) and you
only need power-loss faults on one node, declare `data:` on that node only (or on `0` nodes for process/network hunts).

### 2. `data:` persistent dirs vs ephemeral roots — NEVER `rm -rf /data`

- **Writable root (no `data:`):** survives process kills (`-faults process`) and restarts, but does **not** lose
  unsynced writes on power loss.
- **`data: <dir>`:** mounted as its own journaled ext4 partition. Under `-faults disk` (and ~1/3 of `-faults process`
  draws), f+ cuts power to that partition, drops unsynced writes, and restarts the service. Reserved paths (`/`, `/tmp`,
  `/proc`, `/sys`, `/dev`, `/data` and anything under them) are forbidden for `data:`; use `/var/lib/<name>`.
- **Never `rm -rf /data` or touch `/cold-out`** in `verify.sh`, a workload, or `final.run`. The runner stores its
  exit-code files under `/data/t`; deleting `/data` turns a clean run into a runner failure. Put scratch files in
  `/data/run` or `/tmp`.

### 3. `J=0` and acking the last step *after* merge/compaction (`disk=cut`)

By default, faults stop as soon as the workload exits (the quiet period). Two silent failure modes follow:

1. **Dropped post-exit power cuts:** a whole-machine power cut (`disk=cut`) scheduled after your workload exits is
   dropped, and the hunt reads falsely clean. `fplus dst status` warns (`quiet_dropped`) whenever more than 20% of
   planned faults are dropped. **Fix:** add `J=0` to explicit power-cut schedules (`disk=cut | run D=12000 C=9 J=0`), or
   keep the workload alive past the cut window.
2. **Unfaulted post-ack merge/compaction:** disk faults cover writes only up to your test's last acknowledged step. If a
   storage engine runs WAL merge, compaction, or checkpoint flush *after* your client acknowledges the last write (seen
   in embedded-database workloads), that flush is never cut. **Fix:** trigger the merge/compaction *before* acknowledging
   the final step, and verify durability in `final:` after the recovery boot.

### 4. `primary:` runs in the guest's busybox root only

`groups.<g>.primary` lets faults target the live leader ("isolate primary", "kill primary"). It is a single shell line
(at most 1024 characters, no `#` and no `\`), must answer within `1 s`, and prints one service name from the group.

**The trap:** `primary:` executes in the **guest's minimal busybox root**, *not* inside your container image. Calling
`curl`, `jq`, `python3`, or binaries installed in your Dockerfile fails silently, and f+ falls back to the group's first
service (hiding leader-failover bugs).

**Fix:** use only busybox applets (`wget`, `grep`, `awk`, `sed`, `tr`, `head`):

```yaml
groups:
  nodes:
    services: [n1, n2, n3]
    primary: "wget -qO- -T 1 http://{addr:n1}:8222/jsz?streams=true | grep -o 'leader.: *.n[0-9]' | grep -o 'n[0-9]' | head -n1"
```

### 5. Isolating workload files from `-faults disk` (no workload self-EIO)

`-faults disk` injects `EIO`, `ENOSPC`, `EINTR`, and `EAGAIN` into dynamically linked processes. If your workload
harness itself is a dynamically linked binary or script that writes temporary files, checkpoints, or state to disk,
an injected `EIO` on the workload's own scratch file crashes the harness and produces a false positive.

**Fixes:**
- Keep workload tracking state in memory, and log histories through `workload.history` (which f+ backs with a pipe to
  the console, not a regular disk file).
- Build a standalone Go workload with `CGO_ENABLED=0`: static binaries skip preload syscall injection, so `-faults disk`
  hits your dynamically linked target services without faulting the workload itself.
- When writing an explicit `-fault-plan`, target named services (`F=n1@3:fsync:EIO#1`), not `workload`.

### 6. Regtest resubmission, phase deadlines, and `$FPLUS_DST_STOP_FAULTS`

Three workload-level bugs account for most flaky multi-node harnesses (seen across consensus, blockchain and messaging
harnesses):

- **Lone-node / regtest block and tx resubmission:** on regtest/devnet chains, a partitioned or restarted node may drop
  unconfirmed mempool transactions or stall waiting for a block from a peer that already moved on. In your heal phase,
  re-broadcast unconfirmed txs (or trigger an explicit catch-up block on regtest) before judging liveness, while still
  asserting that no *acknowledged/committed* block or tx was lost.
- **Per-phase deadline clamping:** under CPU stalls and packet loss, an unbounded bootstrap or traffic loop burns the
  entire VM timeout and exits before running final checks (`timeout`, no verdict). Give every phase (startup wait,
  traffic, heal, final read-back) a hard monotonic deadline so the workload always reaches its assertions.
- **`$FPLUS_DST_STOP_FAULTS` stops *new* faults only:** call `"$FPLUS_DST_STOP_FAULTS" SECONDS` (`$ANTITHESIS_STOP_FAULTS`
  is the same command) before final checks, then run a **bounded readiness + catch-up loop** waiting for all services to
  answer and converge. A kill or partition that already started finishes its scheduled window even after faults stop;
  asserting immediately without waiting for services to come back produces false alarms.
