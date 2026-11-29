# Storage faults

A storage fault is a cause. What it produces is a lost write, a garbage read, a stale read, or a node that won't
start, so each recipe below names the anomaly to check for. Every storage recipe needs a read-back: read every key
at the end, and record the reads, so that damage shows up in the history.

**In a hunt today:** failed and slow I/O calls (`-faults disk`), plus per-service power loss and whole-machine power
cuts with a `final:` read-back or `check:` when you declare services with `data:` in `.fplus/environment/services.yaml`
(https://exfun.app/dst-services.md). Per-service disk corruption faults (torn, misdirected writes, bad sectors, bit
rot) are not yet offered by `fplus dst`; each is marked "not yet offered" below. Ask us if you need one.

<a id="eio"></a>
## Failed I/O calls (EIO, ENOSPC, EINTR, EAGAIN)

- **Look for:** an error that is swallowed and then acknowledged as success (a lost write), a retry of a
  non-idempotent write (a duplicate), a partial write treated as whole (a garbage read), or a crash loop.
- **Provoke:** `-faults disk`, or aim it in a fault plan: `F=workload@0:fsync:EIO#3` fails the third fsync of the
  test's processes with EIO. Dynamically linked binaries only.
- **Check:** the read-back against the acknowledged writes; an `ok` whose fsync failed must not exist.

<a id="lost"></a>
## Lost write (storage)

- **What it is:** a layer below says a write is done when it isn't: a disk's volatile cache, or a file system
  without fsync.
- **Look for:** lost writes after a crash (single-object recipe "Lost write").
- **Provoke:** declare each node with `data: <dir>` in `.fplus/environment/services.yaml` (https://exfun.app/dst-services.md)
  and add a `final:` read-back (or `check:` with `workload.history`), then hunt with `-faults disk` (or `-faults
  process`, which also cuts a `data:` service's power on about a third of its draws). Unsynced writes in `data:` are
  dropped on power loss, and the service or machine restarts for read-back. A lying disk that drops writes even after
  fsync is not yet offered.
- **A cut after the test ends needs `J=0`.** By default faults stop when the test ends (the quiet period), so a power
  cut you schedule after your workload exits ("a cut after a durable write") is dropped, and the hunt reads clean.
  Add `J=0` to such a schedule (`disk=cut | run D=12000 C=9 J=0`), or keep the test running past the cut. The hunt
  result counts dropped faults (`quiet_dropped`) and warns when more than a fifth of the planned ones were dropped.
  A rename without fsync is durable on ext4 only 5-30 s after it (metadata commits every 5 s, data writes back after
  about 30 s): a cut meant to catch it should land in that window.

<a id="amnesia"></a>
## Amnesia (partial and total)

- **Partial amnesia** is what every crash causes: memory is lost, and whatever the node synced survives. Provoke it
  with per-service power loss or a whole-machine power cut by declaring `data:` services in
  `.fplus/environment/services.yaml` (https://exfun.app/dst-services.md), or, in a one-step test without `services.yaml`,
  by crashing and restarting a node inside the test (that keeps the page cache, so it only finds bugs in state that
  lived in process memory).
- **Total amnesia:** a node comes back with an empty disk, as a replaced machine does. **Gap:** no fault does this
  yet. Workaround in the test: stop a node abruptly, delete its data directory, and restart it, at a moment the timing
  search moves around.
- **Look for:** a node that rejoins and votes or serves as if it remembered (lost writes, two leaders), and a
  cluster that loses data when too many nodes forget.

<a id="torn"></a>
## Torn write

- **What it is:** a write of several sectors stores only some of them, at a power cut.
- **Look for:** a record that reads back half old and half new: a garbage read, or a checksum error that recovery
  must handle without losing acknowledged data.
- **Provoke:** a torn-at-power-cut fault (`torn=<percent>` with a volatile disk cache). **Not yet offered.**

<a id="misdirected"></a>
## Misdirected write and misdirected read

- **Misdirected write:** a write lands at the wrong place, damaging the data there and leaving its own place old.
  Look for a garbage read at one place and a lost write at the other. Provoke: `mis=<k>` (the k-th write goes
  elsewhere). **Not yet offered.**
- **Misdirected read:** a read returns another place's data. **Gap:** no fault does this yet. Checksums that
  include the block's own address catch both; test for that with a misdirected write.

<a id="lse"></a>
## Latent sector errors, bit rot, storage corruption

- **Latent sector error:** reads of some sectors fail. Look for a node that crashes or serves nothing instead of
  repairing from a replica. Provoke: bad sectors (`lse=<sector>+<count>`), or bad sectors under one service's file.
- **Bit rot:** reads return damaged bytes, silently. Look for a garbage read: the system must detect it by
  checksum, not serve it. Provoke: rotted sectors (`lse=...:rot`), or bit flips in one service's files.
- **Storage corruption** in general: bit flips, zeroed ranges or a truncated file, while the node runs or while
  it is down.
- **Not yet offered** for all three. **Check:** the read-back, plus a liveness check that the node or the cluster
  serves again.
