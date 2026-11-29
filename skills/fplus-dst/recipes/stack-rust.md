# Rust storage and consensus systems on f+ DST

Patterns for running Rust storage engines, wallets, indexers and consensus nodes under f+ DST.

## 1. Builder/runtime glibc parity and `cargo zigbuild`

Always match the Debian release between builder and runtime so the compiled binaries link against the exact glibc
shipped in the final image (`bookworm` = glibc `2.36`):

```dockerfile
FROM rust:1-bookworm AS build
SHELL ["/bin/bash", "-o", "pipefail", "-c"]
RUN apt-get update && apt-get install -y --no-install-recommends jq && rm -rf /var/lib/apt/lists/*
WORKDIR /src
COPY . .
ENV CARGO_PROFILE_TEST_DEBUG=0
RUN --mount=type=cache,target=/usr/local/cargo/registry \
    --mount=type=cache,target=/usr/local/cargo/git \
    --mount=type=cache,target=/src/target \
    mkdir -p /opt/fplus-tests && \
    cargo test --no-run --locked --message-format=json \
      | jq -r 'select(.profile.test == true and .executable != null) | (.package_id | if contains("#") then (split("#")[1] | if contains("@") then split("@")[0] else "" end) else split(" ")[0] end) as $pkg | (if $pkg != "" then $pkg else (.manifest_path | split("/")[-2]) end) as $p | "\($p)/\(.target.name)-\(.target.kind[0] // "test")\t\(.executable)"' \
      | while IFS=$'\t' read -r rel exe; do \
          mkdir -p "/opt/fplus-tests/$(dirname "$rel")"; \
          cp "$exe" "/opt/fplus-tests/$rel"; \
          strip "/opt/fplus-tests/$rel" || true; \
        done

FROM debian:bookworm-slim
RUN apt-get update && apt-get install -y --no-install-recommends ca-certificates && rm -rf /var/lib/apt/lists/*
WORKDIR /src
COPY --from=build /opt/fplus-tests /opt/fplus-tests
COPY .fplus/environment/verify.sh .fplus/environment/verify.sh
RUN chmod +x .fplus/environment/verify.sh
```

- **Why bookworm on both stages:** building on `rust:latest` (Debian trixie / glibc 2.38+) and copying into
  `debian:bookworm-slim` fails immediately in the VM with `GLIBC_2.38 not found`.
- **Fast macOS cross-compilation without Docker (`cargo zigbuild`):** on Apple Silicon, avoid QEMU `amd64` compile
  overhead by cross-compiling a dynamically linked glibc `2.36` binary directly on the host:

  ```bash
  cargo zigbuild --release --target x86_64-unknown-linux-gnu.2.36 --bin my-node
  fplus dst image push -bin target/x86_64-unknown-linux-gnu/release/my-node -label my-node
  ```

- **Always include `ca-certificates`** in `debian:bookworm-slim` if the crate uses `reqwest`, `rustls-native-certs`, or
  OpenSSL — even offline tests can panic during TLS client initialization when `/etc/ssl/certs` is empty.
- **Always `strip` test/release binaries** (and set `CARGO_PROFILE_TEST_DEBUG=0` or `strip = "symbols"` in release
  profiles). Unstripped Rust debug test binaries routinely exceed `300–800 MiB` each and trip the `4096 MiB`
  `services.yaml` disk cap (see [services-multinode.md](services-multinode.md#disk-sizing)).

## 2. Dynamic glibc vs `musl`, and `io_uring` vs `syscall`

How your Rust binary links and submits disk I/O decides which f+ DST faults reach it:

| Build / I/O mode | Timing stalls | `-faults network` | `-faults process` (kills) | `data:` power cuts (`L=`/`C=`) | `-faults disk` (EIO/ENOSPC) | `-faults clock` (skew) |
|---|---|---|---|---|---|---|
| Dynamic `gnu` (glibc) + POSIX syscalls | yes | yes | yes | yes | **yes** | **yes** |
| Dynamic `gnu` (glibc) + `io_uring` | yes | yes | yes | yes | **no** (bypasses libc wrappers) | yes |
| Static `musl` (`x86_64-unknown-linux-musl`) | yes | yes | yes | yes | **no** (no preload shim) | **no** (`clock_unavailable`) |

- **Prefer dynamic glibc over `musl`** whenever you want `-faults disk` syscall errors or `-faults clock` skew. Use
  `musl` + `fplus dst image push -bin` only for quick zero-Docker timing, network, or process-kill hunts.
- **Force the POSIX `syscall` I/O backend during `-faults disk` hunts:** engines that default to `io_uring` on Linux
  (e.g. `tokio-uring`, `monoio`, `glommio`) submit I/O through ring buffers rather than libc `read`/`write`/
  `fsync`, so `-faults disk` EIO/ENOSPC injection never fires on them. Disable `io_uring` (e.g. `--io syscall` or building
  without the `io_uring` feature) for `-faults disk` hunts, and use `services.yaml` `data:` power cuts to test `io_uring`
  crash durability at the ext4 layer.

## 3. `.fplus/environment/Dockerfile.dockerignore` for `*` allowlists

Many Rust repositories ship a root `.dockerignore` starting with `*` and allowlisting specific
directories, which silently strips `.fplus/environment/` from the build context.

Place a Dockerfile-scoped ignore file at `.fplus/environment/Dockerfile.dockerignore` (BuildKit prefers it over the
root `.dockerignore`):

```gitignore
.git
**/target
!.fplus
!.fplus/**
```

Keep compiled test binaries in `/opt/fplus-tests/<pkg>/<target>-<kind>` — never `/src/tests/`, which collides with
Rust's own `tests/` integration test directory. In `verify.sh`, check `[[ -f "$exe" && -x "$exe" ]]` (bare `-x` matches
directories) and assert `"$exe" "$test" --exact --list` matches `: test$` before running so a misspelled test name exits
non-zero instead of passing with 0 tests run.

## 4. Thread caps, RocksDB/MDBX shutdown, and memory hygiene

- **Cap Rayon and Tokio threads:** a DST VM shares 2 vCPUs across all services and the workload. Set
  `RAYON_NUM_THREADS=1` and `TOKIO_WORKER_THREADS=1` (or `2` when hunting multi-worker executor races) in
  `services.yaml` / `verify.sh` to avoid thread-pool oversubscription and RSS spikes.
- **Clean RocksDB / MDBX shutdown:** C/C++ FFI storage engines (`rocksdb`, `libmdbx`) hold background compaction threads
  and mutexes that can abort at process teardown (`pthread lock: Invalid argument`) if handles outlive `main()` or static
  destructors race thread exit. Explicitly close/drop DB handles before returning from tests so teardown aborts don't
  masquerade as test failures (`rc=1` with no panic message).
- **Bound mmap sizes:** cap MDBX/LMDB map sizes (e.g. `1–2 GiB`) and RocksDB block cache / write-buffer sizes when
  running multiple nodes inside one VM (see [liveness-and-caps.md](liveness-and-caps.md#caps) for small-cap stress
  settings).

## 5. The 2-round crash-reopen sound oracle

A single crash-reopen test (`write -> crash -> reopen -> read`) misses recovery bugs that leave behind corrupt metadata,
broken freelist/page allocators, or stale WAL sequence numbers — those only surface when the reopened engine accepts
*new* writes and crashes or compacts again.

Structure Rust storage durability tests as a **2-round crash-reopen**:

1. **Round 1 (under faults):** create fresh tables/files during the run (not in pre-fault setup), write batch `A`,
   delete a subset `D1`, and trigger a flush/compaction before acknowledging the final step.
2. **Crash 1 + Reopen 1:** cut power (`data:` with `-faults disk`/`process`) or kill and reopen. Assert:
   - every acknowledged key in `A \ D1` reads back with its exact value;
   - no key in `D1` resurrected;
   - no checksum, corruption, or panic lines in logs.
3. **Round 2 (under faults):** on the *reopened* database, overwrite a subset of `A`, write batch `B`, delete `D2`, and
   trigger another flush/compaction/snapshot.
4. **Crash 2 + Reopen 2 (or `final:` read-back):** reopen again and assert the full combined model (`(A \ D1 \ D2) ∪ B`),
   non-resurrection of `D1 ∪ D2`, and liveness (one fresh write + read succeeds after recovery).
