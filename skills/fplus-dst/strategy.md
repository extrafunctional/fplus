<!-- Part of the fplus-dst skill (SKILL.md links here). Decide what to hunt next with f+ DST (which tests, budgets, fault kinds, fault plans, memory and parallel hunts) within a team's credit. Use when asked what to run next or how to spend DST credit. -->

# Decide what to hunt next

1. Know the budget: `fplus dst credits` (`GET credits`). A 60-minute hunt holds $1.20 live or $1.00 batch and costs about $0.60 live or $0.50 batch plus start-up and
   shrinking, and a check costs about $0.01.
2. Know the history: `fplus dst jobs -since 30d` and `fplus dst findings`. Don't rerun a search that found nothing at
   the same budget unless something changed: the image, the faults, the memory.
3. Pick tests in this order:
   - CI-flaky tests that haven't been reproduced yet;
   - tests near a recent finding, meaning the same code path;
   - tests whose baseline is short (`baseline_s`), because more schedules fit in a budget.
4. Before a hunt of an image and test, run a check: it confirms the test passes without faults and measures
   `baseline_s` (the test's time) and `guest_touched_mib`: size `-memory` to that plus about 2 GiB.
   `guest_resident_mib` is not a sizing guide.
5. Choose the search:
   - **Budget:** `fplus dst hunt IMAGE TEST -budget 120m` (API `budget_min: 120`), 5 to 240 minutes: 30 for a first
     look, 60–120 for a known-flaky test.
   - **Parallel hunts:** several hunts of one test run in parallel, each its own search.
   - **Faults:** `-faults disk,network` adds kinds to the timing search. The timing search alone already makes
     stalls of up to seconds (a 993 ms one found a real bug). `-faults load` is not live yet.
   - **Fixed flakes:** hunt the fix's parent, or the head with the fix reverted, never the head (0 in 11 after a fix,
     2 in 2 with it reverted); then fixcheck the head.
   - **Fault plans:** `fault_plan` aims faults at a phase or window when the bug is thought to be there.
   - **Groups:** a flake that fails in CI only in full-suite runs, beside other tests (a shared pool, port or static),
     or one that passes alone: hunt its class or fixture with `-group` and the runner's filter as TEST (Go `-run
     'A|B'`, NUnit `FullyQualifiedName~Class`, pytest `-k`, `cargo test module::`). Pick the smallest group that still
     holds the neighbours: a 5 s class gets about ten times the schedules of a 60 s namespace. Each failing test is
     its own finding (`tests_failed`); replay and fixcheck it as found, with its group.
6. If the team keeps hypotheses (`fplus dst hypo list -status active`, `fplus dst modules`), prefer hunts that test
   the open ones with the highest priority, with the faults and plan their `test_plan` names, and leave the claiming
   to the team's workers (the `fplus-dst` skill's hypotheses.md).
7. Stop rules: stop when a test is found and replayed. After about three nothing-found hunts at 60 minutes, move on.

## Settled points

- verify.sh runs the test once. The search makes the runs; a loop inside verify.sh makes the free local check fail on
  a test that's flaky natively, and that failure is thrown away.
- Advice matches the customer's language: Go notes (cgo, `-race`, `CGO_ENABLED`) only for Go; cargo filters and
  test binaries for Rust; node IDs for pytest. Queue test IDs exactly as given, never shortened.
- Go's `-race` needs cgo, so keep the binary dynamically linked (cgo on): that also gets it disk faults. Don't build
  it static with `CGO_ENABLED=0`.
- `-faults load` (CPU contention) is not live: our machines drop it (`NOT RUN: [load]`), so f+ refuses it until they run it.

## Which faults reach which bugs

What a hunt draws, all of it while your test runs (your test is one step):

- **Always:** stolen CPU time (`stx=`) and pauses of the test or its threads (`P=`): races, ordering bugs, timeouts.
  With a third VM free, also pauses of the test's named processes, and slow but successful disk I/O (`slow=`).
- **`-faults network`:** netem on the test's own traffic, loopback included: delay with jitter, loss, reordering,
  duplication, and a held queue. No corruption.
- **`-faults disk`:** failing system calls (`F=…:<ERRNO>`: fsync, fdatasync, pwrite64, rename, ftruncate, fallocate,
  sendto, recvfrom; reads and writes of its data files where they reach). Dynamically linked binaries only.
- **`-faults load`:** not live (our machines drop it); f+ refuses it until they run it.
- **`-faults process`:** pauses of the test's own named processes, 0.5 to 20 s (not crashes). If none can be named,
  the job lists `process` in `faults_not_run`.
- **`-faults thread`, `timer`, `clock`:** the timing search under other names (steals and pauses, which move timers
  and deadlines). `clock` is not clock steps or skew.

A one-step test gets no process crashes, power cuts or clock steps (a fault plan with `K=`, `C=` or `T=` is refused; an image
with services.yaml takes them), no
partitions between processes, no message corruption, and none of the disk's own faults (torn, misdirected or lost
writes, bad sectors, bit rot). A finding's `minimal_schedule` uses the same tokens; the forms a fault plan takes are
in the API docs' fault-plan section.

## Which fault, from the symptom

Pick from what the customer sees, not from the fault list. The evidence is ours (2026-11-25).

| The symptom | Inject | Why (our evidence) |
|---|---|---|
| A stall, a missed heartbeat, a timeout of seconds | the default search: steals and pauses reach seconds | a consensus node's leader handoff; a network library's test failed on a 993 ms stall |
| A Go timeout against a timer budget (`context deadline`, `-timeout`) | `load` once it's live (not yet: f+ refuses it); meanwhile the default search, and a group hunt if the timeout needs the neighbours | load hit 88 of 150 runs where steals alone hit 0, in our own trials |
| A race on shared state between threads (lost update, torn read) | a hunt of 10 min or more: its PCT draws need 2+ vCPUs, which every guest has | a client's shared cache: 4 failing runs of 160 |
| A goroutine leak (goleak) from a dial hung in TLS or a handshake, after the TCP connect completed | `load` timed at the test's end once it's live (not yet: f+ refuses it): CPU starvation keeps the cancelled goroutines from exiting before goleak looks. Not network faults | jaeger: 11,000+ schedules with network faults found nothing; the upstream fix's own analysis shows the TLS hang |
| A timeout or goroutine leak from a dial cancelled before the TCP connect completes | not reachable yet (slow-connect is being built). Reproduce natively under latency (`tc qdisc add dev lo root netem delay 200ms`) | none of our faults delays a connect today |
| Lost acknowledged writes, crash consistency | power loss of a service with `data:` (services.yaml); in a one-step test, crash and restart a node inside the test (reproduce.md) | |
| Wrong handling of a disk error (EIO, ENOSPC, a short read) | `-faults disk`: failing calls, including reads and writes of the test's data files | |
| Stale or divergent reads across nodes | services with partitions and process crashes (services.yaml) | |
| Nondeterminism from `select`, map order or random seeds | the default search: each schedule draws its own entropy | |
| Message loss, delay, duplication or reordering on the test's own traffic | `-faults network` | |
| A timing hunt found nothing, and the race is in-process (threads or tasks sharing memory) | a longer budget, a `window` fault plan on the racy step, or `-group` if neighbours share the state; not `-faults disk,network`, which add nothing to an in-process race | |

**When not to hunt:** run the upstream reproduction natively first, a few minutes in a loop, under a CPU limit
(`docker run --cpus 0.5`) and under latency (`tc netem` on lo). If it never fails natively under any of those, say so:
it may need something the guest lacks (remote network, IPv6 dial latency), and hours of hunting won't find it.
