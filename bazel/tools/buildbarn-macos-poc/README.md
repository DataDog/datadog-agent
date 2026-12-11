# macOS Buildbarn 4-Runner RBE PoC & VFS Benchmark

Self-contained local macOS Buildbarn RBE deployment and NFSv4-vs-native benchmark harness.
Nothing in this directory alters `.bazelrc`, `bazel/platforms/BUILD.bazel`, `MODULE.bazel`,
Linux RBE configs, or upstream Datadog Buildbarn storage (reads only via `readFallback`).

## Topology

- `1× bb_storage` (`127.0.0.1:8981`, diagnostics `:9981`): local block-device CAS/AC/ISCC/FSAC with
  `dataIntegrityValidationCache`, `hierarchicalInstanceNames`, `existenceCaching` (CAS),
  `completenessChecking` (AC, 64 MiB max tree size), and optional read-only `readFallback` to
  `buildbarn-frontend-datadog-agent.us1.ddbuild.io:443`.
- `1× bb_scheduler` (client `:8982`, worker `:8983`, BuildQueueState `:8984`, admin HTTP `:7982`, diagnostics `:9982`).
- `1× bb_frontend` (`127.0.0.1:8980`, diagnostics `:9980`): `bb_storage` in frontend role routing
  `ci/datadog-agent` executions to `127.0.0.1:8982`.
- `1× bb_worker` (diagnostics `:9986`) + `1..4× bb_runner` processes (`concurrency: 1` each in 4-dir modes; `concurrency: SLOTS` in `native-1dir`). `--slots` is bounded to `1..4` so the 16 GiB shared `filePool` (4 GiB/slot) is never overcommitted.

## Modes

| Mode | Build directories | Runners | Notes |
|---|---|---|---|
| `native-1dir` | 1 native dir (`build-0`) + 1 shared 32 GiB LRU cache | 1 (`concurrency: SLOTS`) | Fair native baseline |
| `native-4dir` | 4 native dirs (`build-0..3`) + 4 × 8 GiB LRU caches | 4 (`concurrency: 1`) | Isolated native |
| `nfsv4.0-4dir` | 4 NFSv4.0 virtual mounts (`/tmp/bb/nfs-0..3.sock`) | 4 (`concurrency: 1`) | `hiddenFilesPattern` set for macOS `.nfs.*` silly-rename files |
| `nfsv4.1-4dir` | 4 NFSv4.1 virtual mounts (`/tmp/bb/nfs-0..3.sock`) | 4 (`concurrency: 1`) | `hiddenFilesPattern` unset (`OPEN4_RESULT_PRESERVE_UNLINKED`) |

## Pinned Binaries

`fetch-binaries.sh` builds `darwin/arm64` binaries into `$WORK_DIR/bin` (default
`~/.cache/buildbarn-macos-poc.noindex/bin`, outside git and excluded from Spotlight):

- `bb-storage`: `025ab8081c7f70bc1ca6d2d6ba746ce6c7246b5c`
- `bb-remote-execution`: `1fbffdc417797f6afdb7f67b1f0d5cc27352db43`

Both revisions match `dd-source`'s classic REv2 schema (`contentAddressableStorage` /
`actionCache` / `initialSizeClassCache`) and include macOS Sequoia+ NFSv4.0/4.1,
`readFallback.disableFindMissingReplication`, `existenceCaching`, `completenessChecking`,
and `dataIntegrityValidationCache`.

## Benchmark Scenarios & Metrics

- `light` (default `//bazel/tests:does_python_work`): runfiles-heavy Python test target.
- `compile` / `warm` (default `//pkg/util/log:log_test` with `--@rules_go//go/config:pure`): pure-Go macOS compile-and-link binary target. `warm` always runs an identical per-mode preconditioning pass before the measured run, independent of scenario order.
- Isolation: `bench.sh` uses `--output_base="$WORK_DIR/bazel-output-base"` and resets only that isolated output base's `action_cache/` and `execroot/*/bazel-out/` after `bazel shutdown` (never calls `bazel clean`).
- Reported metrics (`analyze_bench.py`):
  - Stage timings from Bazel 9.3.3 compact execution logs: worker-side `Queue` (`queue_time`), `Worker Setup+Fetch` (`setup_time` — Bazel 9.3.3 folds REv2 worker input fetch and build-dir setup into `setup_time` without emitting separate `input_fetch_*` timestamps), `Worker Exec` (`execution_wall_time`), and `Worker OutUp` (`process_outputs_time` — worker output upload); plus client-side `Client InUp` (`upload_time`) and `Client DL` (`fetch_time` — client output download).
  - Sampled process CPU% (mean) and RSS MiB (peak) for `kernel_task` (CPU only via `top -pid 0`), `bb_worker`, `bb_runner`, and `bb_storage`.
  - Fail-closed checks: rejects 0-spawn runs, 0-output parity checks, local fallback spawns, unsupported output record types, digest/symlink parity mismatches, and missing/unparseable Prometheus scrapes or non-zero upstream writes under `--check-zero-upstream-writes`.

## Quick Start

```bash
# 1. Build pinned darwin/arm64 binaries into ~/.cache/buildbarn-macos-poc.noindex/bin
bazel/tools/buildbarn-macos-poc/fetch-binaries.sh

# 2. Start stack (modes: native-1dir | native-4dir | nfsv4.0-4dir | nfsv4.1-4dir)
bazel/tools/buildbarn-macos-poc/stack.sh start --mode native-4dir

# 3. Verify pre-flight for read-only Datadog Buildbarn fallback, then enable it
bazel/tools/buildbarn-macos-poc/stack.sh preflight-fallback
ENABLE_FALLBACK=1 bazel/tools/buildbarn-macos-poc/stack.sh start --mode nfsv4.1-4dir

# 4. Run 4-mode benchmark (compatible with stock macOS /bin/bash 3.2)
/bin/bash bazel/tools/buildbarn-macos-poc/bench.sh --runs 5

# 5. Stop stack and verify zero leftover NFS mounts or sockets
bazel/tools/buildbarn-macos-poc/stack.sh stop
```

## Security & Isolation Notes

- **Unauthenticated loopback boundary:** `bb_frontend` (`127.0.0.1:8980`) and internal gRPC listeners (`127.0.0.1:8981..8984`) use allow-all authentication and execution policies. Any local process on this host can submit commands to `bb_runner`. Run this PoC only on a trusted single-user macOS workstation and never bind these listeners to non-loopback addresses.
- **Credential boundary:** When `--enable-fallback` or `preflight-fallback` is used, `stack.sh` and `storage.jsonnet` both enforce that `--upstream` matches `*.ddbuild.io` so Datadog Vault tokens are never sent to untrusted endpoints. Tokens are piped via stdin (never passed on CLI argv), stored mode `0600` under `$WORK_DIR/auth/`, and removed on `stack.sh stop`.
- **Socket & state isolation:** UNIX sockets live in `/tmp/bb/` (`chmod 700`, owned via `/tmp/bb/.owner` per active `WORK_DIR`) to stay under macOS's 104-byte `sockaddr_un.sun_path` limit. State lives in `$WORK_DIR` (must end in `.noindex`, plus `.metadata_never_index`) so Spotlight never indexes build roots or CAS files.
- By default, runners execute under the current dev UID with `cleanProcessTable: false`. For OS-level isolation with dedicated local macOS UIDs (`_bbrunner0..3`), set `RUNNER_UID_BASE` (requires running `bb_runner` as root so `runCommandsAs` + `cleanProcessTable: true` can take effect).
