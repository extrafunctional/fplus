# Process and clock faults

As with the other fault families, the check comes from an anomaly recipe: these faults are causes.

<a id="crash"></a>
## Crash-stop and crash-recover

- **What they are:** a node stops running code, for good (crash-stop) or until it restarts (crash-recover).
- **Look for:** after crash-stop, availability (the rest must go on if a majority remains) and no lost
  acknowledged writes; after crash-recover, lost writes (what lived only in memory), duplicates (requests replayed
  from a log), and a node that rejoins with stale state.
- **Outcomes:** every operation in flight to the crashed node is `info`.
- **Provoke:** declare nodes in `.fplus/environment/services.yaml` (https://exfun.app/dst-services.md); `-faults process`
  kills and restarts named services during the test. Without `services.yaml`, arrange node crashes and restarts in the
  test itself. A fault plan can also pause the whole test's process tree (`P=workload@0~<ms>:<ms>`), which looks like a
  frozen machine.

<a id="pause"></a>
## Pause

- **What it is:** a process stops for a while, then goes on as if nothing happened: GC, a busy host, a VM
  migration.
- **Look for:** a node acting on a belief that expired while it was paused: an old leader serving reads under a
  lease (stale reads), a lock holder writing after its lock timed out (lost updates, G0).
- **Provoke:** the timing search always pauses threads and processes. Aim it with a fault plan:
  `P=workload/<thread name>@0~<offset ms>:<length ms>` pauses the test's threads of that name; `stx=<at>:<µs>` steals
  CPU time from the whole machine.

<a id="skew"></a>
## Clock skew

- **What it is:** two nodes' clocks disagree at one moment.
- **Look for:** lost writes under last-writer-wins on timestamps, stale reads under wall-clock leases, expired
  tokens and certificates, and timeouts computed from the wall clock.
- **Provoke:** declare nodes in `.fplus/environment/services.yaml` (https://exfun.app/dst-services.md); `-faults clock`
  steps the wall clock of one service during the test. Clock steps do not reach Go or statically linked binaries. For
  those, or a test without `services.yaml`, give each node in the test an offset that it adds to its wall clock, read
  from a file, and change the file during the test; the timing search moves the change around.

<a id="drift"></a>
## Clock drift

- **What it is:** one clock runs at a different rate, so skew grows over time.
- **Gap:** f+ DST steps clocks; it doesn't change a clock's rate, and never moves the monotonic clock. Several
  small steps forward in a row approximate drift for code that reads the wall clock. Lease bugs that need a
  monotonic clock running fast or slow are out of reach.

<a id="memory"></a>
## Memory corruption

- **Gap:** no fault changes a process's memory. The nearest are storage corruption (for data that comes back from
  disk) and garbage-read checks, which catch the effect when it reaches a client.

<a id="byzantine"></a>
## Byzantine node

- **What it is:** a node that does anything: lies, votes twice, sends conflicting messages to different peers.
- **Gap as a fault:** f+ DST has no generic "turn this node Byzantine" fault. A Byzantine-fault-tolerant
  system is tested by writing the faulty node into the test: one that follows the protocol's message format but
  sends conflicting, repeated or made-up messages. The timing and network search then explore when its messages
  arrive. Check safety (no two honest nodes decide differently, no forged value accepted) with assertions in the
  honest nodes or a read-back from them.
