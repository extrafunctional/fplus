<!-- Part of the fplus-dst skill (SKILL.md links here). Reproduce a named consistency anomaly (G0, G1, G-single, G2, write skew, lost update, stale read, lost write, ...) or a named fault (crash, partition, duplication, torn write, clock skew, ...) with f+ DST. For each one it says what history to record, which check catches it, which faults provoke it, and what a confirmed reproduction looks like. Use when someone asks "can f+ DST find X in my system" or wants a test that hunts for X. -->

# Reproduce an anomaly or a fault

For what each term means, see expert.md. For which fault kinds a hunt adds, see strategy.md. This page is the
recipe for each concept: pick it in the index, then follow its family file.

## The method (the same for every recipe)

1. **Record a history in the test.** Each client logs every operation twice: once before it sends the request
   (`invoke`) and once when it learns the outcome. A client has at most one operation in flight. Write unique
   values (`v17`, `e42`) so every read names the write it saw.
2. **Classify every outcome:**
   - `ok`: it happened.
   - `fail`: a *definite* error. The system promises no effect, as with an abort, a conflict, or "not the leader"
     before anything was applied.
   - `info`: an *indefinite* error. It may have happened, or may happen later, as with a timeout, a reset
     connection or a crashed server. After an `info`, the client takes a new process id, because the old request
     may still land.
   Calling a timeout `fail` makes false alarms: a later read sees the "failed" write. Calling an abort `info` hides
   aborted reads. When unsure, use `info`.
3. **Check the history at the end of the test,** then exit non-zero with one stable line that starts with
   `AssertionError:`, such as `AssertionError: lost update: c=15 written by two acknowledged increments`. That line
   becomes the finding's signature. Use that prefix (or your test runner's own failure line): a failure whose
   console has no line f+ DST recognizes as the test's own is set aside as a harness problem, not filed.
   Use a checker library for your language (Porcupine or Knossos for linearizability, Elle for transactions), or
   the direct checks in the recipes, which are a few lines each. A checker must allow every outcome of an `info`
   operation: it may take effect at any point after it began, or never.
4. **Read back at the end.** After the workload, read every key and record the reads. A write lost in a crash only
   shows up as a read that contradicts an acknowledged write.
5. **Hunt:** `fplus dst check IMG TEST`, then `fplus dst hunt IMG TEST [-faults ...] [-fault-plan ...]`.
6. **Confirm** (below).

The image must pass the test once without faults (`check`). A bug that fires without faults is a plain failing
test, not a DST finding.

## A confirmed reproduction

- `fplus dst finding FND` shows its `signature` (your VIOLATION line), its `fingerprint` and its
  `minimal_schedule`.
- `fplus dst replay FND`, run twice, gives `replayed` with `fp_match: true` both times. The run is bit-for-bit
  the same, so the history and the verdict are too.
- With a fix: `fplus dst fixcheck FND FIXED_IMG` says `fixed`.
- Write down how long the hunt took to find it (the job's times) and the minimal schedule's faults in words.

## Index

Product: **yes** means a hunt reaches it, **partial** means only with a workaround, **gap** means f+ DST can't
provoke it yet. Recipes marked *proven* were reproduced on a test system with that bug planted.

| Concept | Recipe | Check | Provoke | Product |
|---|---|---|---|---|
| G0 write cycle | [transactional](recipes/transactional.md#g0) | ww cycle | timing | yes |
| G1a aborted read | [transactional](recipes/transactional.md#g1a) | read of a failed write | timing, `disk` | yes |
| G1b intermediate read | [transactional](recipes/transactional.md#g1b) | read of a non-final write | timing | yes |
| G1c cyclic information flow | [transactional](recipes/transactional.md#g1c) | ww/wr cycle | timing | yes |
| G-single, read skew (A5A) | [transactional](recipes/transactional.md#g-single) | one-rw cycle | timing, `network` | yes |
| G-nonadjacent | [transactional](recipes/transactional.md#g-nonadjacent) | non-adjacent rw cycle | timing, `network` | partial |
| G2-item, G2, write skew (A5B) | [transactional](recipes/transactional.md#g2) | rw cycle | timing | yes, *proven* |
| Lost update (P4) | [transactional](recipes/transactional.md#p4) | two RMWs of one version | timing | yes, *proven* |
| Fractured read | [transactional](recipes/transactional.md#fractured) | half of a txn seen | timing, `network` | yes |
| Long fork | [transactional](recipes/transactional.md#long-fork) | two readers, opposite orders | `network` | yes, with services.yaml |
| Internal consistency | [transactional](recipes/transactional.md#internal) | txn misses its own write | timing | yes |
| Phantom (P3, predicate G2) | [transactional](recipes/transactional.md#g2) | needs a predicate checker | timing | gap (checker) |
| Stale read, real-time phenomena | [single-object](recipes/single-object-session.md#stale) | linearizability | `network`, timing | yes, *proven* |
| Session phenomena (RYW, monotonic reads/writes, WFR) | [single-object](recipes/single-object-session.md#session) | per-process order | `network`, timing | yes |
| Lost write (phenomenon) | [single-object](recipes/single-object-session.md#lost-write) | acked write missing on read-back | power cut | yes, with services.yaml (`final:` or `check:`, `-faults disk`), *proven* on Kvrocks |
| Garbage read | [single-object](recipes/single-object-session.md#garbage) | value nobody wrote | corruption, timing | yes |
| Crash-stop, crash-recover | [clock and process](recipes/faults-clock-process.md#crash) | | `process` with services.yaml | yes |
| Pause | [clock and process](recipes/faults-clock-process.md#pause) | | pauses | yes |
| Clock skew | [clock and process](recipes/faults-clock-process.md#skew) | | `clock` with services.yaml | yes, supported dynamically linked services (not Go or static binaries) |
| Clock drift | [clock and process](recipes/faults-clock-process.md#drift) | | stepped approximation | gap |
| Memory corruption | [clock and process](recipes/faults-clock-process.md#memory) | | | gap |
| Byzantine node | [clock and process](recipes/faults-clock-process.md#byzantine) | | a misbehaving node written into the test | gap (fault) |
| Partition | [network](recipes/faults-network.md#partition) | | `network` with services.yaml | yes |
| Delay, loss (omission) | [network](recipes/faults-network.md#delay) | | `network` | yes |
| Duplication | [network](recipes/faults-network.md#dup) | | `network` | yes |
| Reordering | [network](recipes/faults-network.md#reorder) | | `network` | yes |
| Message corruption | [network](recipes/faults-network.md#corrupt) | | | gap |
| Amnesia (partial, total) | [storage](recipes/faults-storage.md#amnesia) | | power cut / wipe | power cut: yes, with services.yaml; wipe: gap (product) |
| Lost write (storage) | [storage](recipes/faults-storage.md#lost) | | lying disk, power cut | gap (product) |
| Torn write | [storage](recipes/faults-storage.md#torn) | | torn at power cut | gap (product) |
| Misdirected write | [storage](recipes/faults-storage.md#misdirected) | | misdirected write | gap (product) |
| Misdirected read | [storage](recipes/faults-storage.md#misdirected) | | | gap |
| Latent sector error, bit rot, storage corruption | [storage](recipes/faults-storage.md#lse) | | bad sectors, rot | gap (product) |
| Failed I/O calls (EIO, ENOSPC) | [storage](recipes/faults-storage.md#eio) | | `disk` | yes |
| Liveness stall, empty progress, dropped op, stale RPC head, stuck rejoin | [liveness and caps](recipes/liveness-and-caps.md#liveness) | progress floor, inclusion, dual-signal health, rejoin bound | timing, `network`, `process` | yes |
| Wraparound, eviction cascade, rotation/compaction boundary | [liveness and caps](recipes/liveness-and-caps.md#caps) | `sometimes` boundary hit + safety/liveness checks | small-cap stress config + faults | yes |
| Vacuous oracle check (canary calibration) | [liveness and caps](recipes/liveness-and-caps.md#canary) | 1-line planted bug fails with expected violation | `check` or short hunt | yes |

## What a hunt can do today

- **Always:** the timing search (stolen CPU time, timer jitter, thread and process pauses). It finds races between
  clients and between a server's threads, and widens any window between a read and a write.
- **`-faults network`:** delay with jitter, loss, reordering, duplication and a held queue, on *all* of the test's
  traffic, loopback included, for the whole test when it runs as one process tree. For partitions between named
  nodes, use services.yaml.
- **`-faults disk`:** the test's read, write, fsync, open and rename calls fail with EIO, ENOSPC, EINTR or EAGAIN,
  and disk calls slow down. Dynamically linked binaries only.
- **`-fault-plan`:** exact schedules (timed pauses `P=…~<ms>:<ms>`, failing calls `F=`, stolen time `stx=`), a time window, or a phase that
  starts when the test prints `fplus-dst: phase <name>`.
- **With services.yaml** (exfun.app/api.md, Services): crashes and restarts of your named services, network partitions between them, a service's own
  power loss, and with a `final:` read-back or a history `check:`, whole-machine power cuts, including one after the
  workload's last step without its sync (`C=10 S=0`); `workload.seeds` varies the workload per schedule (`V=`).
- **Not in a hunt yet:** storage faults under one service's files (torn, lost or misdirected writes, bit rot). The
  remaining gap rows above are these.
