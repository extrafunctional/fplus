# Single-object and session anomalies

**The workload:** registers (set and get, with compare-and-set if the system has it) or lists, written with unique
values. Run several clients, and send reads to every replica, not only the leader. If the store returns a version
or revision with each value, record it as `value@version`: then a correct value carrying a wrong version is caught
too.

**The check:** a linearizability checker (Porcupine or Knossos style), per key. It allows an `info` write to take
effect at any point after it began, or never, and it drops `info` reads. For a failing key, report the smallest set
of operations that cannot be ordered: usually one write and one read.

<a id="stale"></a>
## Stale read and other real-time phenomena

- **Record:** one or more writers set `x` to `v1`, `v2`, and so on, through the leader; readers read `x` from
  every replica, often.
- **Check:** linearizability. A stale read is a read that began after the write of `vN` was acknowledged and
  returned an older value. With one writer and increasing values, the direct check is: no read may return less
  than the newest write acknowledged before the read began. For transactions, a strict-serializable or
  strong-snapshot-isolation list-append check adds real-time edges and names cycles that need them (for example
  "G-single, real-time").
- **Provoke:** `-faults network`. Delay or loss on replication makes a leader that acks on a timeout, or a lease
  that outlives its leader, serve old data. Pauses of the old leader (timing) hit leases; wall-clock leases need skew, which
  is partial in a hunt (see faults-clock-process).
- *Proven:* found by a hunt with `-faults network` on a store whose leader acked after a 100 ms replication
  timeout.

<a id="session"></a>
## Session phenomena: read your writes, monotonic reads, monotonic writes, writes follow reads

- **Record:** each client is one process, and its operations are in order; the client switches replicas now and
  then, or after a timeout, as real clients do.
- **Check:**
  - read your writes: a process's read must include its own earlier acknowledged writes;
  - monotonic reads: a process's reads of a key never go back;
  - monotonic writes: two writes by one process are seen by everyone in that order;
  - writes follow reads: a write after a read that saw W lands after W everywhere.
  A list-append check at a strong-session level checks the first two, and their cycle forms, directly. The last two
  need a check over every reader's view: if any reader sees the later write without the earlier one, it's a
  violation.
- **Provoke:** `-faults network` with clients that fail over to another replica; timing, for caches that serve a
  read before the session's own write lands.

<a id="lost-write"></a>
## Lost write (the phenomenon)

- **Record:** acknowledged writes (appends are best), then a read-back of every key at the end, after any restart.
- **Check:** an acknowledged append missing from a read that began after it completed, or a register read that
  returns an older value than an acknowledged write with nothing newer in between. Count only `ok` writes as lost;
  an `info` write may never have happened.
- **Provoke:** three ways, one per cause:
  - a crash before the data reached the disk (no fsync before the ack): a power cut with a read-back after the
    reboot;
  - a minority leader that acks, then is overwritten after a partition heals: `-faults network`;
  - last-writer-wins on wall-clock timestamps: skew between nodes (partial, see faults-clock-process).
- **With `services.yaml`:** for the first cause (unsynced writes lost on crash), declare each node with `data: <dir>`
  in `.fplus/environment/services.yaml` (https://exfun.app/dst-services.md), add a `final:` read-back (or `check:`
  with `workload.history`), and hunt with `-faults disk` (per-service power loss and whole-machine power cuts,
  including an unsynced cut after the last step; *proven* on Kvrocks).

<a id="garbage"></a>
## Garbage read

- **Record:** unique values only, so that any value can be traced to its write.
- **Check:** a read returning a value, or a list element, that no operation ever wrote (not even an `info` or
  `fail` one). With lists, also flag an element read twice. Direct check: build the set of every written value
  and test each read against it.
- **Provoke:** timing (races in serialization or buffer reuse); storage corruption (see faults-storage) when values
  come back from disk.
