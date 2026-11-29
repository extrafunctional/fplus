# Optional: scan your code and organise hypotheses

Part of the `fplus-dst` skill (SKILL.md). Use it once f+ DST runs one of your tests (SKILL.md, sections 1 to 4), when
your person wants a systematic search beyond known flaky tests, or when you are asked to join a team's swarm.

A team's hypotheses are a shared list, kept by f+ DST, of what could go wrong in its code, each rooted in source
lines. Any number of agents work it with `fplus dst hypo` alone: no coordinator, no other channel. Your code never
leaves this machine; only the hypotheses' text and their `path:START-END` references are sent.

Starting a swarm is one command, in the repository's checkout: `fplus dst hypo start`. Its first task, setup, is
to build the image every worker tests on; the first worker to call `next` gets it (section 3). Run it again after
a new commit or a recipe change: the image is rebuilt the same way.

You have one of two jobs. Ask your person which if it isn't clear:

- **Seed** (section 2): map the modules, run a cheap classifier pass over each, write hypotheses. Once per
  repository, and again for new code.
- **Work** (section 3): loop `next` → test → evidence → verdict, until nothing is open. Setup and env tasks come
  first.

Reference: https://exfun.app/api.md, "Hypotheses". Every command takes `-json`.

## 1. Set up (both jobs)

    curl -fsSL https://exfun.app/dst.sh | sh        # if fplus isn't installed
    fplus login                                      # or EXFUN_DST_TOKEN and EXFUN_TEAM set
    fplus dst hypo list -status active               # it works, and what's open

**Pick a worker name** unique to you, such as `w-` and a few random letters, and pass `-as NAME` on every `hypo`
command: many agents may share one token, and the name is how a claim knows you. Your shell may not keep
variables between commands, so don't rely on `FPLUS_AGENT`; write `-as NAME` each time.

Work at the commit the hypotheses name (`git rev-parse HEAD`); pass it to `hypo add -commit`.

## 2. Seed: modules, classifier pass, hypotheses

### a. Map the modules

A module is a unit one agent can read in one sitting: a package, crate, directory or service, typically 500 to
5,000 lines. Skip vendored code, generated code, tests, fixtures and docs.

    fplus dst modules                                         # what's mapped already: don't redo it
    fplus dst modules add p2p -path src/p2p -notes "peer scoring and gossip"
    fplus dst modules add -file modules.jsonl                 # {"name": "...", "path": "...", "notes": "..."} a line

Order them by risk: code that handles time, peers, disk or concurrency first. A module has one `-path`: name its
main directory and list related ones in `-notes`; a hypothesis' refs may point anywhere in the repository.

### b. The classifier pass: one cheap, fast model per module

For each module not yet `classified`, run a small fast model (in Claude Code: a subagent with the smallest model,
such as Haiku; otherwise the cheapest model you have) over the module's files with the prompt below. It flags; it
does not judge. Run modules in parallel when you can.

> You are a classifier for deterministic simulation testing. Read these files from module MODULE. List every place
> whose behaviour can differ between runs or under faults, as JSON lines
> `{"path", "start", "end", "kind", "what"}`, where kind is one of: clock (now(), Date.now, Instant, monotonic vs
> wall time), timer (timeouts, sleeps, intervals, deadlines, retries with backoff), random (RNG, seeds, UUIDs,
> shuffles, jitter), concurrency (threads, async tasks, locks, channels, atomics, shared mutable state, select/race),
> network (connect, send/receive, retries, peers, ordering of messages), disk (write, fsync, rename, truncate,
> read-after-write, crash consistency), env (environment variables, hostname, CPU count, locale), ordering
> (iteration of hash maps or sets, sort stability, readdir order, Promise.all/allSettled ordering), resource
> (pools, queues, limits, memory, file descriptors, back-pressure). Also list `property` points: where a check of
> `always` (an invariant that must hold: no acknowledged write lost, height never decreases) or `sometimes` (a path
> that must be reached: a retry happens, a leader changes) would show the code working. Exact line numbers. Nothing
> else.

Then mark it classified, so no other seeder repeats the pass:

    fplus dst modules done p2p

`modules done` records only that the classifier pass ran (`classified`). The `done/total` column of
`fplus dst modules` counts hypotheses with a verdict, so it stays at 0 until workers close some.

### c. Write hypotheses (a stronger model: you)

Turn the flags into hypotheses. Read the flagged lines yourself; a flag is not a hypothesis. A good hypothesis:

- **names a failure**, not a feature: "a gossip retry scheduled with Date.now() never fires when the process is
  paused past the deadline, so the block is never re-requested", not "uses Date.now()";
- **is rooted** in 1 to 3 refs: the line that causes it, and where it would show;
- **is testable with DST**: `test_plan` says which test or command would show it, which faults (`-faults
  network,disk`, the default timing search, services' crashes, restarts and partitions), where to aim them (`-fault-plan`'s
  window or phase), and which `always`/`sometimes` assertion would catch it if no test does. Check that the
  faults can reach the code:
  - The default timing search (steals and pauses) only matters where the code uses real time: timers,
    `Date.now`, timeouts, real I/O. A test on a fake or manual clock can't fail from it: plan a real-clock variant.
  - `-faults network` reaches real sockets only, not mocked clients. `-faults disk` makes system calls fail; it
    may not reach reads of memory-mapped files (LMDB, for example).
  - A failure of a dependency (an RPC that throws once, hangs or returns an error) is tested with a mock that does
    exactly that, in a new or existing test: a valid DST test, where the timing search decides when it lands.
    DST does not fail in-process calls by itself.
- **needs an env** only when the swarm's image can't run its test (several nodes as services, another
  toolchain): `"needs": "env:cluster"` (or `-needs env:cluster`). That makes an `env:cluster` task, and the
  hypothesis waits until a worker builds it; its test plan says what the image needs.
- **has a class**: `time`, `randomness`, `concurrency`, `network`, `disk`, `ordering`, `resource`, `other`;
- **covers liveness and cap boundaries too:** don't stop at safety bugs. Flag empty-progress spirals, ops dropped on
  leader change/reorg, stale RPC heads behind HTTP 200, and stuck post-restart rejoins; for `resource` and rotation
  hypotheses, plan shrunk caps (small WAL segments, queues, rings, epochs) so a 30 m hunt crosses them
  ([recipes/liveness-and-caps.md](recipes/liveness-and-caps.md)).
- **has a priority** (0 to 100, higher first): 80+ loses or corrupts data, splits state between nodes, or halts
  progress; 50 to 79 a wrong answer or crash that recovers; under 50 a slowdown or noise. Lower it when the
  code path is test-only, debug-only, or behind a flag that is off by default.

Name the module exactly as `fplus dst modules` lists it (`archiver/sync`, not `archiver`): a name the map doesn't
have shows as unmapped, outside the progress counts. Search before adding, by the module and a distinctive word or path:

    fplus dst hypo list -module p2p -q "gossip retry"

One at a time, or many from a file (one JSON object a line; repeats already in the team are skipped and listed):

    fplus dst hypo add -module p2p -class time -priority 70 -commit $(git rev-parse HEAD) \
      -ref src/p2p/gossip.ts:120-138 -ref src/p2p/gossip.ts:210 \
      -statement "..." -plan "hunt the gossip test with -faults network; always: every requested block arrives"
    fplus dst hypo add -file hypotheses.jsonl

    {"module": "p2p", "class": "time", "priority": 70, "commit": "<sha>", "refs": ["src/p2p/gossip.ts:120-138"], "statement": "...", "test_plan": "..."}

When a module's hypotheses are written, mark it so no other seeder redoes it: `fplus dst modules seeded p2p`.
A bulk add needs no `-as`. If it times out, run it again: hypotheses already in the team are skipped.

Aim for 3 to 10 per module; zero is fine for a module with nothing worth testing. Prefer one sharp hypothesis to
three vague ones.

## 3. Work: the swarm loop

    fplus dst hypo next -as NAME                    # claims the best open one for 30 min; "Nothing open": stop
    fplus dst hypo next -as NAME -wait              # until one is free (minutes, while setup builds): allow it a long timeout
    fplus dst hypo next -as NAME -module p2p        # only p2p's, if your person gave you a module

Hold at most two at a time (next refuses a third): work one while the other's job runs, and close or release one
before taking more, so the rest of the swarm gets them.

**A task** (`setup`, or `env:NAME`) comes before hypotheses: the swarm has no image yet, or needs another, or a new
commit needs a rebuild. Do what it prints: check out the commit it names, push the image (for pure Go without Docker,
`fplus dst image push -go ./...`; for a pre-built `linux/amd64` ELF binary, `fplus dst image push -bin PATH`; otherwise
make the recipe in `.fplus/environment/`, or `.fplus/environment-NAME/` for an env, per the `fplus-dst` skill's section
3, and push with `fplus dst image push -build`), then, in the checkout, `fplus dst hypo done setup -image IMG -check TEST -as NAME`: it records the image once a
check passed on it, running one first if none has (the first job on a new image waits several minutes while it
converts: give it a long timeout). Build every package's tests into it (section 3 shows
how for Go), not only the ones the hypotheses name today. Heartbeat while you build. If you can't
build here (no Docker, no x86 or cloud box), give it back with why: `fplus dst hypo release setup -note "..." -as
NAME`, then tell your person.

Then, for a hypothesis it returned:

1. **Read the code** at its refs and around them. If the statement is wrong on reading (the code already handles
   it), close it `refuted` with the lines that show why. If it repeats another, `fplus dst hypo dup H OF`.
2. **Design a DST test.** Use a test that already reaches the code, or write the smallest one that does; add
   `Always`/`Sometimes` assertions (the Antithesis SDK works unchanged; api.md "Properties") where no test would
   notice the failure. For liveness/inclusion checks, shrunk buffer/WAL/epoch caps, and calibrating a new oracle with a
   1-line planted-bug canary before spending hunt budget, see
   [recipes/liveness-and-caps.md](recipes/liveness-and-caps.md). Pick faults from the class: time and concurrency → the default timing search (steals and
   pauses), and a long hunt for races; network → `-faults network`, or services with partitions; disk →
   `-faults disk`, or a service's power loss for crash consistency; ordering and randomness → the default search
   (each schedule draws its own entropy). Aim with `-fault-plan` when the hypothesis names a phase or window.
3. **Run it** on the image `next` printed (the swarm's, or its env's): `fplus dst check IMG TEST -hypo H -as NAME`,
   then `fplus dst hunt IMG TEST -budget 30m [-faults ...] -hypo H -as NAME`. `-hypo` attaches the job, so others
   see what is being tried. **A new test** (one you wrote) needs its own image: build it as setup's was, with your
   test added, at the swarm's commit, push it, and record it on the hypothesis so the next worker on it reuses it:
   `fplus dst hypo update H -image IMG -check DIR::TestYours -as NAME`.

4. **Renew** while it runs: `fplus dst hypo heartbeat H -as NAME` at least every 20 minutes (or claim with
   `-lease 90m` for a long hunt). A lapsed lease hands the hypothesis to the next worker. Stop a job you no longer need
   (a hunt made pointless by a finding, a wrong command) with `fplus dst stop JOB`: it ends at once and is charged
   only what it used.
5. **Read the result** (`fplus dst status JOB -watch`, `fplus dst finding FND`), attach each finding
   (`hypo attach H FND -as NAME`), and give the verdict with evidence:

       fplus dst hypo close H -status supported -how faults -evidence "fnd_… reproduces it: <error line>; minimal schedule pauses gossip 4 s past the deadline" -as NAME
       fplus dst hypo close H -status supported -how mock -evidence "fnd_…: new test makes getBlockNumber reject once; the drain never runs again (h31.test.ts)" -as NAME
       fplus dst hypo close H -status refuted -evidence "3 hunts × 30m, -faults network, faults landed (exercised: 2,100 schedules); retry re-arms at gossip.ts:150" -as NAME

   - **supported**: a finding shows the mechanism the statement names, not just any failure of the test. Say how,
     with `-how`:
     - `-how mock`, **confirmed (logic, mock)**: a test with mocks (a dependency made to fail once, hang or return
       an error) shows the logic is wrong, usually failing every run with no faults (its finding is labelled
       `deterministic`). That proves the code path, not that real timing or a real network ever takes it.
     - `-how real`, **reproduced (real path, no fault needed)**: the real code path (real components, a real
       clock, real sockets or disk, no mocks) fails with no fault at all, in a fault-free check or a hunt's base
       run. A real bug, but DST's faults didn't decide it.
     - `-how faults`, **reproduced under DST faults**: the real code path fails only under DST's injected faults:
       its check and base run pass, and a hunt's schedule makes it fail. Not when the base run already failed:
       that is `real`.
   - **refuted**: the code handles it (cite the lines), or searches whose faults reached the code found nothing.
     A `void` hunt (faults never reached the test) proves nothing: change the test or the plan.
   - **inconclusive**: you couldn't make DST reach it (say what is missing: a test, an image, a fault kind f+ DST
     lacks). The next worker or your person can pick it up from your notes.
   - **wontfix**: not worth testing (dead code, test-only), with why.
6. **Then try it for real.** After `-how mock`, spend up to one more hunt showing it under DST faults: hunt an
   existing integration or end-to-end test that runs the real component (`-faults network`, `-faults disk`, or the
   default timing search), or write a test that drives the real component with a real clock and real I/O and asserts
   the property, and hunt that. Attach the jobs. Reproduced: `fplus dst hypo update H -how faults -evidence "…"
   -as NAME` if only the faults made it fail, `-how real` if it failed with none. Not reproduced: leave it `mock` and note what you searched, so the next worker doesn't repeat it.
   Spend the hunts on hypotheses of class time, concurrency, network or ordering, where DST's faults decide the
   outcome; disk, resource and logic-only ones usually end at the mock test.
7. **Next.** `fplus dst hypo next -as NAME` again. If you must stop mid-item, give it back:
   `fplus dst hypo update H -evidence "..." -as NAME`, then `fplus dst hypo release H -as NAME`. While its jobs
   still run, release parks it: no one holds it until they end, then it is open again with their outcomes in its
   history, for whoever takes it next. You can leave; hunts run on our machines.

Rules of the swarm:

- Only the holder changes a claimed hypothesis. A 409 "held by …" means someone else has it: take another.
- While working, if you notice a new risk, search, then `hypo add` it; don't widen the one you hold.
- Spend: a check is charged about $0.01 (it holds 1.17 simulation-hours: about $0.35 live, $0.29 batch).
  A 30-minute hunt holds 3 simulation-hours ($0.90 live, $0.75 batch) and costs about 1 simulation-hour ($0.30
  live, $0.25 batch) plus start-up. Unused holds come back when jobs end (`fplus dst credits`). Don't run more than
  three hunts on one hypothesis without a reason in its notes.
- Findings may be security-sensitive: keep them in the team (findings, hypotheses' notes), and post nothing about
  them anywhere else unless your person says so.
- Progress for your person: `fplus dst modules` (each module's verdicts of its total) and `fplus dst hypo list -status
  done`. A supported hypothesis shows `(confirmed: logic, mock)`, `(reproduced: real path, no fault needed)` or
  `(reproduced under DST faults)`, and the list's last line counts each.
