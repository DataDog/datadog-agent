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
| `native-1dir` | 1 native dir (`build-0`) + 1 shared 32 GiB LRU cache | 1 (`concurrency: SLOTS`) | Unisolated APFS hardlink baseline (`SANDBOX=0`) |
| `native-4dir` | 4 native dirs (`build-0..3`) + 4 × 8 GiB LRU caches | 4 (`concurrency: 1`) | Unisolated per-slot native baseline (`SANDBOX=0`) |
| `nfsv4.0-4dir` | 4 NFSv4.0 virtual mounts (`/tmp/bb/n/nfs-0..3.sock`) | 4 (`concurrency: 1`) | Seatbelt-confined by default (`SANDBOX=1`); `hiddenFilesPattern` for `.nfs.*` |
| `nfsv4.1-4dir` | 4 NFSv4.1 virtual mounts (`/tmp/bb/n/nfs-0..3.sock`) | 4 (`concurrency: 1`) | Seatbelt-confined by default (`SANDBOX=1`); `OPEN4_RESULT_PRESERVE_UNLINKED` |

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
- Isolation: `bench.sh` uses `--output_base="$WORK_DIR/bazel-output-base"` and resets only that isolated output base's `action_cache/` and `execroot/*/bazel-out/` after `bazel shutdown` (never calls `bazel clean`). Because the isolated Bazel server is shut down between measured runs, reported wall-clock times include Bazel server startup and cold analysis overhead in addition to remote action execution (compare the per-stage execution-log timings in the report for execution-only breakdowns). Each `run-*.json` records the effective `sandbox` state from `state.env` (surfaced in `analyze_bench.py`'s `Sandbox` column); pass `bench.sh --no-sandbox` for an apples-to-apples filesystem-only comparison between `nfsv4.*` and unisolated `native-*`.
- Reported metrics (`analyze_bench.py`):
  - Stage timings from Bazel 9.3.3 compact execution logs: worker-side `Queue` (`queue_time`), `Worker Setup+Fetch` (`setup_time` — Bazel 9.3.3 folds REv2 worker input fetch and build-dir setup into `setup_time` without emitting separate `input_fetch_*` timestamps), `Worker Exec` (`execution_wall_time`), and `Worker OutUp` (`process_outputs_time` — worker output upload); plus client-side `Client InUp` (`upload_time`) and `Client DL` (`fetch_time` — client output download).
  - Sampled process CPU% (mean) and RSS MiB (peak) for `kernel_task` (CPU only via `top -pid 0`), `bb_worker`, `bb_runner`, and `bb_storage`.
  - Fail-closed checks: rejects 0-spawn runs, 0-output parity checks, local fallback spawns, unsupported output record types, digest/symlink parity mismatches, and missing/unparseable Prometheus scrapes or non-zero upstream writes under `--check-zero-upstream-writes`.

## Quick Start

```bash
# 1. Build pinned darwin/arm64 binaries into ~/.cache/buildbarn-macos-poc.noindex/bin
bazel/tools/buildbarn-macos-poc/fetch-binaries.sh

# 2. Start stack (nfsv4.* defaults to Seatbelt SANDBOX=1; native-* is unisolated baseline SANDBOX=0)
bazel/tools/buildbarn-macos-poc/stack.sh start --mode nfsv4.1-4dir
bazel/tools/buildbarn-macos-poc/stack.sh verify-isolation

# 3. Verify pre-flight for read-only Datadog Buildbarn fallback, then enable it
bazel/tools/buildbarn-macos-poc/stack.sh preflight-fallback
ENABLE_FALLBACK=1 bazel/tools/buildbarn-macos-poc/stack.sh start --mode nfsv4.1-4dir

# 4. Run 4-mode benchmark (compatible with stock macOS /bin/bash 3.2)
/bin/bash bazel/tools/buildbarn-macos-poc/bench.sh --runs 5

# 5. Stop stack and verify zero leftover NFS mounts or sockets
bazel/tools/buildbarn-macos-poc/stack.sh stop
```

## Security & Isolation Notes

- **Unauthenticated loopback boundary:** `bb_frontend` (`127.0.0.1:8980`), internal gRPC listeners (`127.0.0.1:8981..8984`), and the `bb_scheduler` admin HTTP UI (`http://127.0.0.1:7982`) are unauthenticated. Any local process can submit commands to `bb_runner`, and the unauthenticated localhost admin HTTP endpoint is exposed to local CSRF / DNS rebinding from browsers on the same machine. Run this PoC only on a trusted single-user macOS workstation and never bind these listeners to non-loopback addresses.
- **Credential boundary & sanitized daemon environments:** When `--enable-fallback` or `preflight-fallback` is used, `stack.sh` and `storage.jsonnet` both enforce that `--upstream` matches `*.ddbuild.io` so Datadog Vault tokens are never sent to untrusted endpoints. Tokens are piped via stdin (never passed on CLI argv), stored mode `0600` under `$WORK_DIR/auth/`, reloaded every 60s by `bb_storage` (`addMetadataJmespathExpression.files`), refreshed periodically by `token-refresher` (which logs warnings on failure), and removed on `stack.sh stop`. `preflight-fallback` writes to an isolated temp file so it never clobbers a live stack's token. All Buildbarn daemons launch via `/usr/bin/env -i` with minimal explicit variables so parent shell secrets (`VAULT_TOKEN`, `AWS_*`, `GITHUB_TOKEN`, `SSH_AUTH_SOCK`, etc.) are not inherited into `bb_runner` or visible via `ps -E`. Note that unsandboxed `native-*` modes run under the invoking UID and can read `$WORK_DIR/auth/authorization` if `--enable-fallback` is active.
- **Split socket & state isolation:** Runner gRPC sockets live under `/tmp/bb/r/runner-0..3.sock` while kernel-facing NFSv4 server sockets live separately under `/tmp/bb/n/nfs-0..3.sock` (`0700` directory owned solely by `bb_worker`, `0600` sockets), owned via `/tmp/bb/.owner` per active `WORK_DIR` and well below macOS's 104-byte `sockaddr_un.sun_path` limit. State lives in `$WORK_DIR` (must end in `.noindex`, plus `.metadata_never_index`) so Spotlight never indexes build roots or CAS files.
- **Mode-dependent isolation boundary (`nfsv4.*` best-effort confinement vs. `native-*` unisolated baseline):**
  - `nfsv4.0-4dir` and `nfsv4.1-4dir` default to `SANDBOX=1`. Buildbarn's in-process NFSv4 server exposes CAS inputs as server-enforced read-only virtual files (immune to `chmod`/writes even under one UID), while each `bb_runner-<i>` runs under `/usr/bin/sandbox-exec -f "$WORK_DIR/run/sandbox-slot-<i>.sb"` (inherited across `fork`/`exec`): default-deny writes (allowlisting only `build-<i>`, `tmp-<i>`, `runner-<i>.sock`, `/dev/fd`, and safe `/dev/*` nodes including `/dev/stdout` and `/dev/stderr`), explicit read/write and UNIX-socket denials for `/tmp/bb/n`, sibling slots/sockets, `/private/tmp/com.apple.launchd.*` (e.g., `SSH_AUTH_SOCK`), `~/.docker/run/docker.sock`, `$WORK_DIR/{auth,storage,logs,run,worker/cas,worker/filepool}`, and common `$HOME` credential paths (`.ssh`, `.aws`, `.config/gh`, `.config/gcloud`, `.docker`, `.netrc`, `.vault-token`, `.git-credentials`, `.npmrc`, `.pypirc`, `.kube`, `.gnupg`, `Library/Keychains`), full IP block except `bb_runner-<i>`'s own loopback diagnostics port, and `same-sandbox` signal/`process-info*` isolation. Pass `--no-sandbox` only for A/B debugging, and run `stack.sh verify-isolation` to verify live kernel confinement (`sandbox_check(2)`) on every running `bb_runner-<i>` PID plus functional deny/allow probes.
  - `native-1dir` and `native-4dir` default to `SANDBOX=0` and are **unisolated APFS hardlink baselines**. Buildbarn's native build directory hardlinks shared CAS cache inodes under the worker UID and creates `0755` worker-owned directories, so neither single-UID Seatbelt nor dedicated `RUNNER_UID_BASE` UIDs can safely isolate them; `stack.sh` fails closed if `--sandbox` or `RUNNER_UID_BASE` is combined with `native-*`.
- **Dedicated per-slot UIDs (`RUNNER_UID_BASE`, `nfsv4.*` only):** By default, runners execute under the current dev UID with `cleanProcessTable: false` and Seatbelt `same-sandbox` signal/process-info confinement. Setting `RUNNER_UID_BASE` (with `nfsv4.*` only) passes `BB_RUNNER_UID=RUNNER_UID_BASE+i` and `BB_RUNNER_GID` (defaulting to the invoking user's primary GID `id -g` if unset) into `runner.jsonnet` (`runCommandsAs` + `cleanProcessTable: true`), `fchown`s `tmp-<i>` to that UID/GID, and omits Seatbelt `signal`/`process-info*` denies so `cleanProcessTable` can reap that slot's UID. `stack.sh` does not create local macOS accounts or perform privilege-separation choreography itself — you must pre-create those UIDs/GIDs and run `stack.sh` as root for `fchown` and `runCommandsAs` to take effect.
- **Honest security scope (best-effort defense-in-depth, not a VM boundary):** Treat the `(allow default)` Seatbelt profile as **best-effort local defense-in-depth, not a multi-tenant or adversarial security boundary**:
  - In default shared-UID mode, actions share their slot's Seatbelt sandbox with `bb_runner-<i>`, so an action can signal or inspect its own slot's runner process, and detached child processes are not reaped between actions (`cleanProcessTable: false`).
  - macOS lacks Linux mount/PID/network namespaces and cgroups; macOS Mach services (`launchd`, `securityd`/Keychain, `mDNSResponder`) and unlisted `$HOME` paths remain outside a VM/container boundary, and Apple marks `sandbox-exec` as a deprecated user-facing CLI (though XNU Seatbelt enforcement remains active).
  - For untrusted or multi-tenant production RBE, run actions inside ephemeral macOS VMs (e.g., Apple Virtualization.framework / Tart).
