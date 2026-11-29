# Transactional anomalies

**The workload for all of them: list-append transactions.** Each key holds a list. A transaction is a few
micro-operations: `a:x:e` appends a unique element `e` to key `x`, and `r:x` reads the whole list. Unique appends
make the order of versions visible: the longest read of a key is its version order, and every read names exactly
which appends it saw. A plain register (set and get) hides that order, so its anomalies are much harder to prove.
Use 2 to 6 keys, 2 to 4 clients, and 2 to 4 micro-operations per transaction.

**The check:** an Elle-style list-append checker at the isolation level the system claims. It builds the edges
(ww, wr, rw, plus process and real-time order at the levels that include them) and reports the shortest cycle of
each kind. The direct checks below catch the commonest cases without a library.

**Outcomes:** an aborted transaction is `fail`, and its appends must never be seen. A timeout is `info`: its appends
may show up later, and a checker counts an `info` append that some read saw as committed.

**Provoke:** the timing search, always on, is the main tool: it stalls a client or a server thread between a
transaction's reads and its commit, which is where most of these windows are. Add `-faults network` for replicated
stores, so replicas fall behind and serve old snapshots. Add `-faults disk` where a failed write makes the system
roll back, which is where aborted reads come from.

<a id="g0"></a>
## G0, write cycle (P0, dirty write)

- **Record:** transactions that append to two or more keys each (`a:x:e a:y:e`), concurrently.
- **Check:** a cycle of ww edges only, such as x's order putting T1 before T2 while y's puts T2 before T1. Forbidden
  at every level, so report it at any.
- **Provoke:** timing; replicated stores add `network`, where per-key replication can apply in different orders.

<a id="g1a"></a>
## G1a, aborted read

- **Record:** some transactions that the system will abort, through conflicts (many clients on few keys), or
  through failed I/O. Record each abort as `fail` only if the system says it definitely rolled back.
- **Check:** collect the elements of every `fail` transaction, then scan every committed read. Any hit is G1a.
- **Provoke:** timing; `-faults disk` (a failed fsync during commit).

<a id="g1b"></a>
## G1b, intermediate read

- **Record:** transactions that append twice to the same key (`a:x:1 a:x:2`), with readers running alongside.
- **Check:** a committed read of `x` whose last element is a transaction's non-final append to `x` (here `1`
  without `2`).
- **Provoke:** timing (a stall between the two appends).

<a id="g1c"></a>
## G1c, cyclic information flow

- **Record:** transactions that both read and append across several keys.
- **Check:** a cycle of ww and wr edges, with no rw edge. Forbidden from read committed up.
- **Provoke:** timing; `network` for replicated stores.

<a id="g-single"></a>
## G-single and read skew (A5A)

- **Record:** transactions that read two or more keys, and others that append to those keys together.
- **Check:** a cycle with exactly one rw edge. Read skew is the two-transaction case: T2 sees T1's append to `x`
  but not its append to `y`. Forbidden by snapshot isolation and stronger. Direct check: for every transaction
  that appended to both `x` and `y`, no committed read may contain one of the two elements and miss the other.
- **Provoke:** timing (a stall between the reads of `x` and `y`); `network` when reads go to replicas.

<a id="g-nonadjacent"></a>
## G-nonadjacent

- **Record:** as for G-single, with four or more transactions over three or more keys.
- **Check:** a cycle with two or more rw edges where no two are adjacent. Snapshot isolation forbids it.
- **Partial:** checkers that report it only as a general G2 cycle, under a serializable level, can't tell a
  snapshot-isolation system's real violation from an allowed write skew. Check under serializable, then read each
  reported cycle's edges: if no two rw edges are adjacent, it's G-nonadjacent and an SI violation.

<a id="g2"></a>
## G2-item, G2 and write skew (A5B), and phantoms (P3)

- **Record (write skew):** two groups of clients. Each transaction reads both `x` and `y`, then appends to its own
  key: `r:x r:y a:x:e`, or `r:x r:y a:y:e`. This is the "two doctors on call" shape.
- **Check:** at a serializable level, a cycle with at least one rw edge. Write skew's cycle is two rw edges in a
  row, T1 →rw T2 →rw T1, which snapshot isolation allows; a system that claims serializable must not show it.
  Direct check: two committed transactions, one appending `ex` to `x` and one appending `ey` to `y`, where the first
  read `y` without `ey` and the second read `x` without `ex`.
- **Provoke:** timing. Space the two groups so their transactions don't normally overlap, and let a stall make
  them overlap.
- **Phantoms (P3) and predicate G2:** need transactions that read by predicate (a range or a filter) and a checker
  that understands predicates. List-append checkers don't; this is a gap. Test it with a domain invariant instead,
  such as "at most N rows match" checked after each round.
- *Proven:* found by a hunt on a store whose commit checked only write-write conflicts.

<a id="p4"></a>
## Lost update (P4)

- **Record:** clients that each read a value and write back a value computed from it, as an increment or a
  read-modify-write transaction. Record each as `cas k <value read> <value written>`, taking both from the reply,
  or as a list-append transaction `r:x a:x:e`.
- **Check:** two committed transactions that read the same version of a key and both wrote it. For counters: no
  two acknowledged increments may return the same new value, and the final read must lie between the number of `ok`
  increments and that number plus the `info` ones. As a register history, a linearizable CAS check flags it too.
  Forbidden by snapshot isolation and repeatable read.
- **Provoke:** timing. CPU steals bunch clients' requests together, and a pause inside the server's
  read-then-write window lets a second request read the same value.
- *Proven:* found by a hunt on a counter whose increment read outside its lock.

<a id="fractured"></a>
## Fractured read

- **Record:** writers append the same element to two keys in one transaction (`a:x:e a:y:e`); readers read both
  keys in one transaction.
- **Check:** a reader that sees `e` in `x` but not in `y`, or the reverse. It shows as a G-single cycle; the direct
  check is the pair test of read skew above. Read atomic and stronger forbid it.
- **Provoke:** timing; `network` when the two keys live on different replicas or shards.

<a id="long-fork"></a>
## Long fork

- **Record:** two writers append to different keys (`a:x:e1`, `a:y:e2`) at the same time; two readers each read
  both keys, against different replicas.
- **Check:** reader 1 sees `e1` without `e2` while reader 2 sees `e2` without `e1`. The cycle has two non-adjacent rw
  edges, so it is G-nonadjacent: see that recipe for how to read it. Direct check: for each pair of reads of both
  keys, flag opposite partial views.
- **Provoke:** needs the replicas to diverge via a partition between them. Declare the replicas in
  `.fplus/environment/services.yaml` (https://exfun.app/dst-services.md) and hunt with `-faults network` for
  named-node partitions. In a one-step test without `services.yaml`, `-faults network` hits all traffic at once, so
  use heavy loss or a held queue and keep each reader on its own replica.

<a id="internal"></a>
## Internal consistency

- **Record:** transactions that append and then read the same key (`a:x:5 r:x`), or read a key twice.
- **Check:** within one transaction, a read must end with the transaction's own last append to that key, or equal
  its earlier read when it has not written the key since. Check each transaction alone; no other transaction is
  involved.
- **Provoke:** timing; it usually comes from buffering or caching bugs, not from faults.
