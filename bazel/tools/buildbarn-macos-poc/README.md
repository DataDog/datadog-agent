# macOS Buildbarn 4-Runner RBE PoC & VFS Benchmark

Self-contained local macOS Buildbarn RBE deployment and NFSv4-vs-native benchmark harness.
Nothing in this directory alters `.bazelrc`, `bazel/platforms/BUILD.bazel`, `MODULE.bazel`,
Linux RBE configs, or upstream Datadog Buildbarn storage (reads only via `readFallback`).

## Topology

- `1× bb_storage` (`:8981`, diagnostics `:9981`): local block-device CAS/AC/ISCC/FSAC with
  `dataIntegrityValidationCache`, `hierarchicalInstanceNames`, `existenceCaching` (CAS),
  `completenessChecking` (AC, 64 MiB max tree size), and optional read-only `readFallback` to
  `buildbarn-frontend-datadog-agent.us1.ddbuild.io:443`.
- `1× bb_scheduler` (client `:8982`, worker `:8983`, BuildQueueState `:8984`, admin HTTP `:7982`, diagnostics `:9982`).
- `1× bb_frontend` (`:8980`, diagnostics `:9980`): `bb_storage` in frontend role routing
  `ci/datadog-agent` executions to `localhost:8982`.
- `1× bb_worker` (diagnostics `:9986`) + `1..4× bb_runner` processes (`concurrency: 1` each in 4-dir modes; `concurrency: 4` in `native-1dir`).

## Modes

| Mode | Build directories | Runners | Notes |
|---|---|---|---|
| `native-1dir` | 1 native dir (`build-0`) + 1 shared 32 GiB LRU cache | 1 (`concurrency: 4`) | Fair native baseline |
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

## Quick Start

```bash
# 1. Build pinned darwin/arm64 binaries into ~/.cache/buildbarn-macos-poc.noindex/bin
bazel/tools/buildbarn-macos-poc/fetch-binaries.sh

# 2. Start stack (modes: native-1dir | native-4dir | nfsv4.0-4dir | nfsv4.1-4dir)
bazel/tools/buildbarn-macos-poc/stack.sh start --mode native-4dir

# 3. Verify pre-flight for read-only Datadog Buildbarn fallback, then enable it
bazel/tools/buildbarn-macos-poc/stack.sh preflight-fallback
ENABLE_FALLBACK=1 bazel/tools/buildbarn-macos-poc/stack.sh start --mode nfsv4.1-4dir

# 4. Run 4-mode benchmark (uses isolated --output_base inside WORK_DIR.noindex)
bazel/tools/buildbarn-macos-poc/bench.sh --runs 5

# 5. Stop stack and verify zero leftover NFS mounts or sockets
bazel/tools/buildbarn-macos-poc/stack.sh stop
```

## Isolation Notes

- UNIX sockets live in `/tmp/bb/` (`chmod 700`) to stay well under macOS's 104-byte `sockaddr_un.sun_path` limit.
- State lives in `$WORK_DIR` (must end in `.noindex`, plus `.metadata_never_index`) so Spotlight never indexes build roots or CAS files.
- By default, runners execute under the current dev UID with `cleanProcessTable: false`. For OS-level isolation with dedicated local macOS UIDs (`_bbrunner0..3`), set `RUNNER_UID_BASE` (requires running `bb_runner` as root so `runCommandsAs` + `cleanProcessTable: true` can take effect).
