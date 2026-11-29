<!-- Part of the fplus-dst skill (SKILL.md links here). Triage f+ DST results, meaning what failed, why, and what to rerun, through fplus dst or the DST API, and look inside a finding's run at any moment with a debug job. Use when asked what a hunt, check, replay, fixcheck or causality found, why a job failed, why a finding fails, or where a failure is decided. -->

# Triage DST results

1. Find the job: `fplus dst jobs` (API `GET jobs`), newest first. "My last hunt" is the newest `kind: hunt`.
2. Read its outcome with `fplus dst status JOB`, then `fplus dst status JOB -json`: once done it carries the `result` (`GET jobs/{id}/result`).
   Done, `status JOB` lists the properties that need a look: violated (with the first failure), never reached
   (always assertions), never true (sometimes assertions); the passing ones only when few. `status JOB -md` is the
   job's triage report in markdown, for a person or a PR: every property, then each finding's rate, smallest schedule
   with its faults in words, failure, console and triage excerpts, and the commands that go on from it.
   - A job still `waiting` or `running` is not stuck: it is queued behind capacity or searching. Read its `live` line
     (the queue, an ETA, schedules run so far) and explain the wait. Never recommend stopping or cancelling a waiting
     or running job; only a job that shows an error (a reason, an error outcome) is worth stopping.
   - `found`: each finding has an `error` line, a `minimal_schedule`, its `replays`, and `rate` (runs failed of runs).
   - `fails-without-faults` is a real bug that fails every run with no faults, so no search was needed.
   - `nothing-found`: the search ran its budget and nothing failed. Say what it exercised, from `exercised`: schedules,
     faults landed of drawn, distinct outcomes. Few landed faults, or one outcome, is a weak search, not a pass; say so.
   - `harness`, `image-failed` or `error` is an environment problem, not a finding. Read `reason`. An out-of-memory
     reason means raising `-memory` to the job's `guest_touched_mib` plus about 2 GiB (or by half if it has none).
   - `missing` or "the test does not exist at that commit" (and a hunt `check-failed` on it) is a test-name problem
     first, not an image problem: compare the job's `test` with the exact ID the customer gave (a pytest node ID
     `path::Class::test`, a Go package path, a cargo binary and filter). Queue it again with the exact ID.
   - A fixcheck: `control` ran the finding's schedule on the finding's own image (it must still fail there: VIOLATION
     or failed = good, it proves the schedule reproduces); `replays` and `near` ran on the fix image (they must pass).
     `fixed` needs both, with enough nearby schedules for the finding's rate (`weak` and `needs_budget_min` when
     short). `fixed` with `exhausted: true` means only `near.distinct` timings exist near the finding and all passed:
     say "all N distinct nearby timings pass", fewer than 95 % needs, so the fix is not yet verified. Replays passing on the fix image mean the fix held there, never "it didn't fail on its own image".
   - After a timing hunt found nothing, don't reach for `-faults disk,network` for an in-process race (threads or
     tasks sharing memory): they add nothing there. Use a longer budget or a `window` fault plan on the racy step, or
     a group hunt if the neighbours share the state. Disk and network faults are for code that does I/O.
   - A fixcheck or replay that ended `error` at its wall cap has `partial`: what its phases showed before it stopped
     (`control`, `baseline`, `replays`, `near {ran, failures}`). Report those; a fixcheck short of schedules runs again
     with a larger `-budget`.
3. For a finding: `fplus dst finding FND` (`GET findings/{id}`). It lists every job that hit it, and repeats are grouped
   by signature.
   Its `explanation.triage` (on unless the team turned it off: `fplus dst triage`) is what the guest showed 10 s
   before the failure and at it: every process and thread with its state, kernel stack and wait channel, sockets, log
   tails, and the image's own `.fplus/triage/*.sh`. Read it first: a stuck thread or a missing process is often there.
   - Labels: `timeout-under-load` means the test runner's own timeout fired while the search stole CPU or paused it
     (read its note: a test deadline too tight for a loaded machine, or a real hang); `fails-without-faults` means it
     failed in every fault-free run with no fault injected (its replays and fixcheck run that same no-fault schedule);
     `deterministic` is the same for a job that ran its own `command` (confirms the logic as written, not a timing
     failure).
   - **Evidence only.** Never assert why something failed (state across iterations, a memory cap, a duplicate job)
     unless the job's result, explanation or logs show it. If they don't, say the cause is unknown and how to find
     out: `fplus dst debug` at the failure, `fplus dst causality`, or `fplus dst logs JOB` once the job has ended
     (prints the failing console tail — last 200 lines — straight to stdout; `-all` for full log, `-o logs.tar.gz` to
     save the archive). Never tell a customer to rewrite their test on a guess.
4. Compare it with CI's error line. The same file:line and message means "same bug as CI".
5. To look further, run your own commands inside the finding's run:
   `fplus dst debug FND -at 33s,46s,failure -- sh -c 'ps -T; cat /proc/130/task/*/stack'`
   (API `POST jobs {kind: "debug", finding, at, in?, script, files?}`).
   - Moments: a guest time (`45.9s`), `failure`, `failure-10s`, `fault:3+100ms` (the third fault applied), `stop:N`,
     `end`; up to 4 a job. The explanation's fault times are guest times.
   - Each command runs on a fresh branch of the moment, so stop a process, take a node down or write files freely:
     the reproduction is untouched. `-in SVC` runs in that service's network namespace. `-file /path` brings files
     back (`JOB-files.tar.gz`); read logs a program writes to disk this way.
   - The same request gives the same bytes (it is answered from the first result, free), so compare moments, not
     reruns. Each moment costs one replay up to it (seconds on a small test; 1.5-2 min to reach 46 s on a 12 GiB one).
   - `diverged` means the run did not come back exactly; `image-gone` means the finding's image is no longer kept.
6. What to rerun:
   - `fplus dst replay FND` to confirm it replays exactly. Name a later find with `-job` if the first find's image
     changed.
   - `fplus dst fixcheck FND IMG` once a fix image is pushed.
   - `fplus dst causality FND` when the cause is unclear: which fault or moment decides the failure. Then
     `fplus dst status JOB -watch` (or `-wait`) prints live deduplicated progress and, once done, P(failure) over guest time and each jump. A jump at a fault names the cause.
     A jump with no fault in its window means the run decides the failure there, and the window's log lines say what
     happened. Leave `-simulation-hours` unset: the budget is sized from the finding's test length (`baseline_s`): about 1
     for a 20 s test, 6.3 for a 3-minute one, 8.4 for 4 minutes. The job shows `estimate_simulation_hours` as it starts;
     don't estimate it by hand. Less than that and the curve comes back partial.
   - Another hunt only if nothing was found and the budget was short.
7. If the team keeps hypotheses (`fplus dst hypo list`, `GET hypotheses`), say which one a finding bears on: the same
   file in its `refs`, or its job attached. Its notes say what was already tried.

Three settled points, the same in every f+ DST agent:
- verify.sh runs the test once. The search makes the runs; a loop inside verify.sh makes the free local check fail on
  a test that's flaky natively, and that failure is thrown away.
- Go's `-race` needs cgo, so keep the binary dynamically linked (cgo on): that also gets it disk faults. Don't build
  it static with `CGO_ENABLED=0`.
- `-faults load` (CPU contention) is not live: our machines drop it (`NOT RUN: [load]`), so f+ refuses it until they run it.

Good output: the job by its name (its ID in parentheses), the outcome in one line, each finding by its name (ID, error, how often it failed, smallest schedule), and
one recommended next run, with its cost.
