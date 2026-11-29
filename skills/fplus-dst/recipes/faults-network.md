# Network faults

A fault is the cause; the check is still one of the anomaly recipes. For each fault below, the "Look for" line says
which anomalies it usually produces. Record the history and choose the check from those recipes.

**In a hunt without services.yaml:** `-faults network` puts `tc netem` on every network device of the test's machine, loopback included,
for the whole test. Each schedule draws one of: delay of 5 to 200 ms with jitter, loss of 0.1 to 10%, reordering,
duplication of 1 to 20%, delay with loss, or a held queue. Run every node of your system as a process in the image,
talking over localhost. The finding's `minimal_schedule` names the netem it used, such as `N=*@0-1:loss,3%`.

<a id="partition"></a>
## Partition

- **What it is:** every message on some links is lost for a while. A partition can be total, partial (some links
  stay up) or one-way.
- **Look for:** stale reads and lost writes (a minority leader still serving), split brain (two leaders: G0 or lost
  updates across them), and liveness (no progress after the heal).
- **Provoke:** declare your nodes in `.fplus/environment/services.yaml` (https://exfun.app/dst-services.md);
  `-faults network` partitions named services and groups, both ways or one. Without `services.yaml`, loss and held
  queues hit every link at once rather than isolating a node.
- **Liveness:** after the faults end, the test should check that the system makes progress again within a
  deadline, such as a write committing within 10 s. A system stuck after the heal is a bug too.

<a id="delay"></a>
## Delay and loss (omission)

- **Look for:** anything that assumes a timely answer: leader leases, acks given on a timeout, retries that are not
  idempotent, and suspicion of a live node as dead. A dropped message is a message with infinite delay, so the two
  find the same bugs.
- **Provoke:** `-faults network`. To aim it, give a window: `-fault-plan '{"window": {"from_ms": 2000, "to_ms": 6000}}'`.

<a id="dup"></a>
## Duplication

- **Look for:** an operation applied twice, which shows as a list element read twice (a duplicate) or a counter
  too high. The check is the list-append duplicate check, or for counters "final value at most `ok` + `info`".
- **Provoke:** `-faults network`. netem's duplicates reach the application only over UDP or a protocol of your
  own; TCP removes them. Over TCP, duplicates come from the application's own resends, so delay beyond the resend
  timeout provokes them, and the same netem kinds work.

<a id="reorder"></a>
## Reordering

- **Look for:** state applied out of order (list orders that disagree between replicas: incompatible orders), and
  protocols that assume FIFO across connections.
- **Provoke:** `-faults network` draws reordering. Over TCP it reorders only between connections, not inside one.

<a id="corrupt"></a>
## Message corruption

- **Gap:** netem can corrupt packets, but TCP and UDP checksums then drop them, so the system only sees loss.
  f+ DST can't yet change a message's content in a way that passes the checksums.
- **Workaround:** put the corruption in the test. A proxy process in the image that flips bytes in the
  application's frames, between two of your nodes, provoked by the timing search, reaches the same parsing and
  validation code.
