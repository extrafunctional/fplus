# Multi-service rollup nodes with a prover on f+ DST

A rollup stack (an L1 chain, several sequencer or validator nodes, a prover and its broker, and a workload) all runs
inside one f+ DST VM. It needs a pruned image, explicit memory and thread budgets, an L1 that mines on the rollup's
slot boundaries, and a way to iterate without rebuilding.

## 1. Prune the image under the disk cap

`services.yaml` images share one read-only root and must fit the `4096 MiB` disk cap (see
[services-multinode.md](services-multinode.md#disk-sizing)); a full monorepo checkout often doesn't. Build in a builder
stage, then copy one flat runtime tree into `debian:bookworm-slim`, leaving out: `.git`, compilers and profilers, any
oversized prover binary the run doesn't use, package-manager caches, deployment and infrastructure folders,
`*.tsbuildinfo`, sources and source maps of compiled packages. End the stage by checking that every runtime path the
services start from still exists. Rough budget: `<= 2.0 GiB` unpacked fits with no `data:` services; give one service
`data:` at `<= 1.7 GiB`; four or five at `<= 1.3 GiB` (production-only dependencies).

## 2. Memory and thread budget

All services share one VM's RAM and 2 vCPUs. A 4-node network with a prover peaks around `3.5 GiB`, past the default
`4096 MiB` VM with page cache: pass `-memory 6144` on `check` and `hunt`, and cap every pool:

| Knob | Value | Why |
|---|---|---|
| CLI `-memory` | `6144` | peak RSS plus page cache under the 95 % ceiling |
| Node.js `--max-old-space-size` | `1024` per node | no heap creep across several Node processes |
| `UV_THREADPOOL_SIZE` | `4` | bounds libuv threads per Node process |
| `RAYON_NUM_THREADS`, `TOKIO_WORKER_THREADS` | `1` | caps native thread pools |
| the prover's worker count, real proofs | `1`, off | fake proofs exercise the pipeline without starving the CPU |
| the store's map size (LMDB and the like) | a fixed bound | virtual size, not disk use |

## 3. Iterate without rebuilding

Rebuilding and converting a multi-gigabyte image takes 10–30 minutes. Two paths avoid it:

- **A trigger through `-command`:** let `verify.sh` take an optional trigger module that the workload imports and calls at
  its lifecycle points (before traffic, each round, before the quiet period, final checks), and pass a new one with
  `-command '{"script": "cat > /tmp/trigger.mjs <<EOF ... EOF\nexec .fplus/environment/verify.sh /tmp/trigger.mjs"}'` on the
  already converted image. Set `workload: {seeds: true}` and draw trigger choices from `$DST_SEED` so replays are exact.
  Never put a fix in `-command`: `fixcheck` runs the finding's own command.
- **A small layer with `crane append` (no Docker):** put the changed harness files in a tar laid out from `/` (no `./`
  prefix), serve a local registry (`crane registry serve`), `crane append -b BASE -f layer.tar`, `crane mutate --workdir`
  to keep the image's `WORKDIR`, write it with `-o image.tar`, then `fplus dst image push image.tar -commit SHA`.

## 4. An L1 that mines on the rollup's slots

A fixed `--block-time` drifts off the rollup's slot boundaries `G + k * D`, so proposals land a slot late and revert.

1. Deploy the L1 at a genesis before the guest's clock (guests start at a fixed UTC time that may be earlier than your
   build machine's): the first mined block moves L1 time forward to it.
2. Mine on boundaries: start the dev chain with mining off (`anvil --no-mining`) and run a loop that sleeps to
   `G + ((now - G) / D + 1) * D` and mines that timestamp (`cast rpc evm_mine $next`).
3. Don't make finality so short that blocks finalize before the node's watchers read them: that prunes their
   transactions and raises false offences in a fault-free run (`--slots-in-an-epoch 8`, not 1).
4. For shallow L1 reorgs on a kill, have the L1 load and dump its state every second on its own root, not a `data:`
   folder: a `-faults process` restart resumes from the last dump.

## 5. An RPC fault proxy per service

To fail specific L1 calls from a specific node (HTTP 500 or 503, JSON-RPC errors, dropped or hanging sockets, delays), put
a small HTTP proxy in front of the L1 with control endpoints: `POST /rules` (from, method, 4-byte selector, skip, count,
action), `DELETE /rules`, `GET /stats` (calls and each rule's hits). In final checks, read `/stats` and record whether
each rule hit (a run whose rule never hit tested nothing). Keep `check` fault-free: let DST's own faults decide whether a
call meets a bounded outage, or gate the proxy's rules so the unperturbed run passes.

## 6. Peers, shared data and properties

- **Peers:** generate each node's peer record at build time with the chain's real parameters (a generic generator's
  empty chain config finds peers but connects to none), with a sequence number that the runtime record outranks, and let
  nodes dial their bootstrap peers directly.
- **No shared file system:** services have their own roots. A node that writes blobs or other sidecar files serves its
  folder read-only over HTTP, and each node reads its own store plus every peer's URL.
- **Healthchecks and heal:** `ready:` probes call the application (`curl -sf -m 2 http://{addr:n1}:8080/status`); nodes
  wait for the L1 before starting; before final checks, `"$FPLUS_DST_STOP_FAULTS" "$QUIET_S"`, then a bounded loop until
  every node answers and passes the tip seen when faults stopped.

Emit each property as an `always` record to `$ANTITHESIS_SDK_LOCAL_OUTPUT`:

| Property | When | Invariant |
|---|---|---|
| agree | during traffic and final | no two nodes report different hashes for one checkpointed height |
| live | after the quiet period starts | every node answers and passes the tip seen when faults stopped |
| proven | final | the proven tip advanced |
| noloss | final | every transaction acknowledged as checkpointed is in that block on every node that has it |
| noslash | final | no honest node records an offence other than inactivity |
| l1 | final | no node's checkpointed or proven tip is ahead of the L1's |

## 7. Tests from a release image

A release image ships compiled code without what its tests need. The usual gaps, and their fixes:

- **No test runner.** Install the runner and its plugins in a side stage and copy them in, with a config pointing
  at the compiled tests (jest: `rootDir` the build output, `testRegex` the compiled test files, `transform: {}`).
- **Native ESM ignores the runner's module paths.** A test environment loaded by `import` resolves packages only by
  walking up from the file: put (or symlink) the runner's packages in a `node_modules` on that path.
- **Stripped devDependencies.** List the bare imports of the compiled tests and install those missing.
- **Stripped sources.** Compiled code that imports a source file (`../src/...`) needs a shim re-exporting the build.
- **A compiler fetched at build or test time** (solc for forge, say): download the static binary into the image and
  point the tool's config at it.
- **Assets fetched at test start** (a proving system's reference strings, say): offline, the test fails at once.
  Run the test once with the network on, diff what it wrote under `$HOME`, and bake that in; copy it to a writable
  path at run time when the tool locks its cache directory.
