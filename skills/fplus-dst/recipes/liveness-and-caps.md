# Liveness, inclusion, small-cap stress, and oracle calibration

Safety checks alone ("never return a wrong value") miss the costliest production failures: a cluster stuck producing
empty blocks, queued operations silently dropped across a leader change or reorg, an RPC server still returning HTTP 200
while its consensus or background loop is wedged, or a restarted node that never rejoins. Default production buffer and
segment sizes also hide wraparound and eviction bugs during a 30-minute hunt. And a clean hunt proves nothing if the
oracle never actually fires when broken.

Use these patterns when onboarding a system or writing a new DST test. Start with the five generic checks.

<a id="five"></a>
## The five generic checks

After the faults end and the system has had a fault-free recovery window, assert, in this order:

1. **Read-back.** Every write the client saw acknowledged is readable with its value (a write that errored or timed out
   may or may not be there: assert only on acknowledged ones).
2. **Replica equivalence.** Ask every replica on its own (not through the leader or a load balancer) for the same keys
   or the same range; they must agree, once the system says it has caught up.
3. **Serves writes.** A new write succeeds within a bound and the head, term or log index advances (section "Progress
   watermark" below).
4. **Clean error log.** Scan each service's console for panics, failed assertions, "corrupt", "checksum" and
   "invariant". A crash or restart is expected under faults; these lines are not.
5. **Non-resurrection and history.** Deleted, purged or revoked items stay gone after a crash, restart or snapshot
   install, and the recorded operation history is explainable by some order (a transaction never half-applied).

These need no knowledge of the system's internals and fire on real bugs more often than hand-written rules; add
custom properties only after they pass.

<a id="lanes"></a>
## Two-lane lifecycle chaos

Many bugs sit where ordinary traffic meets a maintenance operation. Run two lanes at once in the workload:

- **Lane 0, data plane:** a steady mix of reads, writes, deletes and transactions, recording what was acknowledged.
- **Lane 1, lifecycle:** in a loop, with random gaps, compact, merge, flush, truncate, snapshot, close and reopen,
  stop and restart a replica, demote or transfer leadership.

Faults run underneath both. Check the five generic checks at the end of each fault window. Run lane 1 against the same
keys lane 0 is writing; separate keys hide the race.

<a id="resurrection"></a>
## Non-resurrection and replica equivalence

Keep a set of items you deleted, purged or revoked (keys, rows, queue messages, tokens, permissions). After a crash, a
restart, or a replica installing a snapshot, query **each replica individually**: an item in the set must not be
readable on any of them, and a snapshot install must not bring back what the leader had already dropped. A
leader-only check misses a follower that serves the old data.

<a id="duringrun"></a>
## Create files, databases and queues during the run

State created in setup is flushed to disk before the test's first fault, so a missing fsync or rename sync on it never
shows. Create fresh files, databases, tables, queues and segments **inside the workload**, after faults have started
(and again after restarts), then crash and check they survive.


<a id="liveness"></a>
## Liveness, inclusion, and stale-head oracles

Every liveness check needs a **fault-free recovery window** at the end of the test (or between fault windows): faults
may legitimately stall progress while active, so assert recovery after they end. Emit failures as a single stable
`AssertionError:` line or an `always` property on `$ANTITHESIS_SDK_LOCAL_OUTPUT` (SKILL.md, section 3).

### 1. Progress watermark and non-empty throughput floor

A consensus or pipeline bug can keep bumping heights or ticks while committing zero client work (an empty-block spiral).
Check both the cursor and real applied work after faults heal:

```python
head_before, applied_before = node.head_height(), node.applied_ops()
submit_batch(client, ops)                 # keep real work arriving
wait_fault_free(window_s=10)
head_after, applied_after = node.head_height(), node.applied_ops()

assert head_after >= head_before + MIN_HEAD_DELTA, (
    f"AssertionError: liveness stall: head stuck at {head_after} (was {head_before})"
)
assert applied_after >= applied_before + MIN_APPLIED_OPS, (
    f"AssertionError: empty-progress spiral: head moved {head_before}->{head_after} "
    f"with only {applied_after - applied_before} applied ops"
)
```

### 2. Submitted-op inclusion bound after heal

Committed or mempool/queued operations can vanish silently on leader change, failover, or reorg while all safety
assertions stay green. Tag every submitted operation with a unique ID and check inclusion after a bounded settle window:

```python
accepted = {}                             # op_id -> submit_ts (accepted into mempool / acked)
# ... run workload under faults; remove op_id only on a definite `fail` rejection ...

wait_fault_free(window_s=10)
committed = read_committed_ids(cluster)
missing = sorted(op_id for op_id in accepted if op_id not in committed)
assert not missing, (
    f"AssertionError: inclusion violation: {len(missing)} accepted ops missing after heal "
    f"(first={missing[0]})"
)
```

Treat timeouts as `info` (reproduce.md), and for mempool-drop checks re-submit or verify the system's own promise:
every operation that returned `ok` (or was still accepted without a definite `fail`) must land within the settle bound.

### 3. Dual-signal health check (advancing head, not just HTTP 200)

An HTTP `/health` endpoint often stays `200 OK` when the consensus engine, replication apply loop, or storage flush
task is deadlocked. Pair liveness probes with a state cursor sample across a window `W`:

```python
r1 = http_get(f"{rpc}/health")
h1 = rpc_head_height(rpc)
sleep(W)
r2 = http_get(f"{rpc}/health")
h2 = rpc_head_height(rpc)
quorum_head = max(rpc_head_height(p) for p in live_peers)

assert r1.status == 200 and r2.status == 200, (
    f"AssertionError: rpc unhealthy: statuses {r1.status}, {r2.status}"
)
assert h2 > h1, (
    f"AssertionError: stale head behind 200 OK: rpc healthy but head stuck at {h2}"
)
assert quorum_head - h2 <= MAX_LAG, (
    f"AssertionError: rpc head lag: node at {h2}, quorum at {quorum_head}"
)
```

### 4. Bounded rejoin time after restart or partition

After a crashed service restarts (`-faults process` with `services.yaml`) or a partition heals (`-faults network`),
assert the returning node catches up and participates within a fixed deadline instead of looping forever in sync:

```python
t0 = monotonic()
while monotonic() - t0 < REJOIN_DEADLINE_S:
    if quorum_head() - node.head_height() <= MAX_LAG and node.can_serve_write():
        break
    sleep(0.25)
else:
    raise AssertionError(
        f"AssertionError: rejoin timeout: node at {node.head_height()} vs quorum {quorum_head()} "
        f"after {REJOIN_DEADLINE_S}s"
    )
```

**Provoke:** the default timing search (thread/process stalls), `-faults network` (partitions, delay, loss), and
`-faults process` with `services.yaml` (crash-restart and rejoin).

<a id="caps"></a>
## Small-cap stress configs

Production defaults are sized for gigabytes and hours, so a 10–30 s DST run never crosses a segment rotation, ring
wraparound, cache eviction, or compaction threshold. Shrink caps in your DST test or `services.yaml` config so every
schedule exercises overflow, wraparound, and eviction paths within seconds:

| Resource | Typical production default | DST stress config | Bugs it exposes |
|---|---|---|---|
| WAL / log segment size | 64 MiB | 4–64 KiB | rotation races, torn/partial replay, truncation |
| Mempool / queue / ring capacity | 10,000+ entries | 8–64 entries | wraparound, full-queue drop, eviction cascades |
| Epoch / snapshot / compaction interval | 10,000 ops or minutes | 5–20 ops or 200–1000 ms | snapshot transfer races, stale-epoch votes, GC bugs |
| Cache / table / peer pool size | thousands | 4–16 entries | thrashing, premature eviction of live state, table-full deadlocks |
| Heartbeat / election / lease timeout | 5–30 s | 100–500 ms | split-brain elections, expired-lease stale reads, slow failover |

Pair small caps with `sometimes` properties (e.g. `wal_rotated`, `mempool_evicted`, `snapshot_installed`,
`leader_changed`) via `$ANTITHESIS_SDK_LOCAL_OUTPUT`. After `fplus dst check` or a short hunt, read
`fplus dst status JOB -md`: if a `sometimes` property was never hit, shrink the cap further or increase load until it
is.

<a id="canary"></a>
## "Test the oracle" (planted-bug canary calibration)

Before spending a 60-minute hunt budget on a new harness or property, prove the oracle can actually catch a bug. A
passing hunt on a vacuous check (a checker that is never invoked, ignores errors, reads stale state, or runs faults
after the test exits) wastes credit and gives false confidence.

1. **Plant one 1-line deliberate bug** matching the failure class you intend to hunt:
   - Durability / storage: skip `fsync` before acknowledging a write, or drop one flush.
   - Liveness / inclusion: drop every Nth mempool op on leader change, or freeze the apply loop after height K.
   - Safety / consistency: serve a cached read without checking the leader lease, or skip a conflict check.
2. **Run the canary** on a temporary image:
   - For logic or deterministic canaries: `fplus dst check IMG TEST`.
   - For fault-triggered canaries (e.g. skipped `fsync` under power cut, or dropped op on failover):
     `fplus dst hunt IMG TEST -budget 10m -stop-at-first [-faults ...]`.
3. **Confirm the exact violation fires.** Read `fplus dst status JOB -md` (or `fplus dst logs JOB`): it must fail with
   the expected `AssertionError:` line or `always` property ID — not an unrelated timeout or setup crash. If the canary
   passes, the oracle or workload cannot see that bug class yet; fix the harness before hunting real code.
4. **Revert the canary**, rebuild the clean image, confirm `fplus dst check IMG TEST` passes with zero faults, and
   then launch the real hunt.
