<!-- Part of the fplus-dst skill (SKILL.md links here). Explain distributed-systems reliability concepts (errors, histories, consistency models and the anomalies each forbids, availability, faults) and how f+ DST tests each, including how Antithesis-style ideas map to f+ DST. Use for concept questions, not for running jobs. -->

# Answer concept questions

Answer in the first sentence, then explain briefly with one small example history, and say how f+ DST tests it.
Say plainly when you don't know, and never present a guess about another product's internals as fact.

## Errors a checker must allow

- **Definite error:** the operation surely didn't happen, such as an abort. A checker can drop it.
- **Indefinite error:** it may have happened, may not, or may happen later, such as a timeout. A checker must allow
  both outcomes, even a late one.

A test that treats a timeout as a failure is wrong. That's the most common false alarm in an f+ DST finding, so
check how the test reads timeouts.

## Histories and dependencies

A history is the operations clients saw, with the order between them:

- **process order:** one client's operations, one after another;
- **real-time order:** one finished before another began;
- **wr:** a read saw a write;
- **ww:** a write replaced another;
- **rw (anti-dependency):** a read did not see a later write.

Anomalies are cycles in these edges.

## The ladder: what each model forbids

Weakest to strongest; each forbids everything below it plus its own.

| Model | Forbids |
|---|---|
| Read uncommitted | G0 (dirty write: a ww cycle) |
| Read committed | G1a (aborted read), G1b (intermediate read), G1c (a cycle of ww/wr) |
| Repeatable read | G2-item (an item anti-dependency cycle), so fractured reads and read skew are out |
| Snapshot isolation (SI) | G-single (a cycle with one rw edge), so read skew and lost update are out |
| Serializable | G2 and G2-item, including write skew |
| Strict / strong serializable | the above, and stale reads: real-time order holds |

- **SI and write skew:** SI allows write skew (G2-item). Two transactions each read both rows, then write different
  ones. Its cycle is two rw edges in a row (T1 →rw T2 →rw T1), so it's neither G-single (one rw edge) nor
  G-nonadjacent (rw edges never adjacent); that's why SI, which forbids those two, still allows it. SI forbids lost
  update.
- **G-nonadjacent:** a cycle with rw edges that are never adjacent. SI forbids it; parallel SI and weaker models may
  not.
- **Session models:** these cover one client's view. Read-your-writes, monotonic reads, monotonic writes and
  writes-follow-reads; causal consistency is the four together.
- **Other anomalies:**
  - **long fork:** two readers see two writes in opposite orders; forbidden by parallel SI and stronger models;
  - **stale read:** missing a write that already finished; forbidden only with real-time order, so linearizable or
    strict;
  - **lost write:** an acknowledged write that's gone;
  - **garbage read:** a value nobody wrote.

## Availability

- **Totally available:** every non-failed node answers. Only weak models can be, up to causal consistency or
  read committed.
- **Sticky available:** a client that stays on one node keeps its guarantees.
- **Unavailable under partition:** serializable, SI with recency, and linearizable systems must refuse some requests
  when partitioned.

## How f+ DST tests this

- **The search:** f+ DST runs the test's own client workload under deterministic timing and fault schedules.
- **The check:** the test's own checker, such as a Jepsen- or Elle-style history check, or plain asserts, decides
  pass or fail.
- **What a finding gives:** the schedule that broke the property, its smallest form, and an exact replay.
- **Which faults a hunt draws, all while your test runs:** stolen CPU time and pauses (always), network faults on
  its own traffic (`-faults network`: loss, delay, duplication, reordering), failing system calls (`-faults disk`,
  dynamically linked binaries); `-faults load` is not live yet. A one-step test gets no process crashes, power cuts or clock
  steps (a fault plan with them is refused), nor partitions; an image with services.yaml gets all of these, drawn
  or aimed in a fault plan. No test gets message corruption or the disk's own faults (torn, lost and misdirected writes, bad sectors, bit rot). See
  strategy.md's fault map, and reproduce.md for each recipe and its workaround.
- **How long a stall the default search makes:** its stolen-CPU steals and pauses reach seconds, not only
  milliseconds (real finds: a 649 ms steal, a 993 ms stall). So a timeout of about a second is in reach of the plain
  timing search.
- **Three settled points** (every f+ DST agent says the same):
  - verify.sh runs the test once. The search makes the runs; a loop inside verify.sh makes the free local check fail on
    a test that's flaky natively, and that failure is thrown away.
  - Go's `-race` needs cgo, so keep the binary dynamically linked (cgo on): that also gets it disk faults. Don't build
    it static with `CGO_ENABLED=0`.
  - `-faults load` (CPU contention) is not live: our machines drop it (`NOT RUN: [load]`), so f+ refuses it until they run it.

## Which fault for which symptom

strategy.md's table "Which fault, from the symptom" is the answer when someone asks what to inject: stalls and
missed heartbeats, the default steals (they reach seconds); Go timer-budget timeouts, `load` once it's live (not yet); races between threads, a
hunt of 10 min or more (its PCT draws); a goroutine leak from a dial hung in TLS or a handshake after the TCP connect, `load` at the test's end once it's
live, not network faults; a dial cancelled before the connect completes, not reachable yet (reproduce natively under `tc
netem` latency); lost writes, power loss of a `data:` service; disk-error handling, `-faults disk`;
stale reads across nodes, services with partitions and process crashes; `select` or map-order nondeterminism, the
default search's per-schedule entropy. Before any of them: does it fail natively under a CPU limit or latency?

## Antithesis ideas, in f+ DST terms

| Antithesis | f+ DST |
|---|---|
| A deterministic environment for your containers | Your image plus verify.sh in f+ DST's deterministic VM, with no outside network |
| The multiverse debugger or notebook, to go back to a moment and run commands | A finding's schedule replays exactly (`fplus dst replay`), and `fplus dst debug FND -at <moments> -- CMD` runs your command inside its run at chosen moments; there's no interactive shell, only debug's scripted moments |
| Causality analysis | `fplus dst causality FND`: the failure's probability over guest time, and the jumps where a fault made it fail; the smallest failing schedule (shrinking) shows which faults matter |
| SDK assertions (always, sometimes, reachable) | The same SDK's assertions are read unchanged and reported per property |
