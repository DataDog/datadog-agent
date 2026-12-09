# Opportunistic Go Dynamic Instrumentation in system-probe

Full Linux system-probe attempts to enable Go Dynamic Instrumentation (DI) when
another module is enabled. This does not enable DI in application tracers, start
system-probe on its own, or change the discovery-only system-probe-lite path
(including its full-binary fallback).

## Eligibility and opt-out

Automatic DI requires a Linux build with BPF support, amd64 or arm64, and kernel
5.18 or newer (the conservative floor used by the DI kernel test suite). Actual
BPF feature and permission checks can still fail on newer kernels. It is not
attempted when:

- No other module is enabled.
- `dynamic_instrumentation.enabled` is explicitly configured. An explicit `true`
  remains an explicit request, rather than an opportunistic attempt.
- `network_config.enable_ebpfless` is enabled.
- `system_probe_config.core_agent_ipc.enabled` is disabled (standalone mode), or
  core-Agent `remote_configuration.enabled` is disabled.
- The local configuration refers to an external system-probe.
- Discovery is the only module and `discovery.use_system_probe_lite` is enabled.

Windows, macOS, and builds without BPF support do not gain automatic DI. Disable
it in `system-probe.yaml` with:

```yaml
dynamic_instrumentation:
  enabled: false
```

`DD_DYNAMIC_INSTRUMENTATION_ENABLED=false` is also an opt-out. Configuration and
fleet-policy precedence are unchanged. Automatic selection publishes
`dynamic_instrumentation.enabled: true` with the `agent-runtime` source for
inventory and diagnostics. That derived value is cleared before each config
reload, so selection is recomputed and explicit opt-outs still take precedence.

Agent inventory's `feature_dynamic_instrumentation_enabled` reports enablement
intent, like the other inventory feature flags: explicit enablement or automatic
selection in system-probe's effective configuration. It does not prove that
DI initialized successfully. If the system-probe configuration cannot be fetched,
inventory falls back to local configuration, not to runtime load status. Use the
live `loaded_modules` registry in system-probe's `/debug/stats` response to check
whether the module actually loaded.

If shared eBPF setup fails and only automatic DI needed it, DI is skipped and the
original modules still start. If an originally enabled module requires eBPF
(including explicitly enabled DI), the existing fatal shared-setup behavior is
preserved. DI constructor failures remain local to DI, with partial resources
cleaned up. DI does not enable EventMonitor; it has its own process scanner.

## Restricted deployments

Automatic enablement does **not** add capabilities, loosen seccomp/LSM policy,
change host mounts, or enable privileged containers. Existing broad system-probe
deployments may already have the necessary access. Restricted profiles must
independently allow:

- BPF map/program creation and tracing/perf operations: typically `CAP_BPF` plus
  `CAP_PERFMON`, or an existing broad `CAP_SYS_ADMIN` setup. Requirements depend
  on kernel version and policy; capability names alone do not guarantee access.
- Cross-process procfs, executable, and tracer-metadata access: typically
  `CAP_SYS_PTRACE` and suitable file-read/DAC permissions (which can require
  existing `CAP_DAC_READ_SEARCH` or `CAP_DAC_OVERRIDE` access).
- The necessary `bpf`, `perf_event_open`, and related operations through seccomp
  and LSM policy, as well as usable memlock limits where required.

A denied target-process read or probe attachment must not stop unrelated
system-probe modules. Probe failures are reported through existing DI diagnostics;
automatic startup failures include an opt-out/remediation message. Core-Agent RC
subscription failures retry asynchronously with capped backoff and at most one
warning every five minutes. Process churn does not accumulate subscription
requests while disconnected or waiting for the Agent's initial response headers:
reconnecting tracks only the current live set, while retaining the last
received RC definitions. They never create an independent per-process backend
RC client. Standalone/no-credential IPC is rejected before client creation.

## Writable state and cache

Both automatically and explicitly enabled DI check storage **before** allocating
BPF maps or starting workers. They use the same storage-security policy:

- State (including the crash tombstone) defaults to
  `/var/lib/datadog-system-probe/dynamic-instrumentation`, outside the
  `dd-agent`-owned installation and run directories. Missing directories are
  created by system-probe as root with mode `0700`.
- Symbol-upload tracking uses the `symdb-uploads` child directory.
- The debug cache defaults to the `decompressed-debug-info` child directory,
  configurable with `dynamic_instrumentation.debug_info_disk_cache.dir`.

DI requires root-owned directories not writable by group or others, trusted
ancestors, and a successful private temporary-file write check. Explicit
enablement does not bypass these checks. A root-owned child under a
`dd-agent`-owned parent is not sufficient: the parent owner could replace it.
There is no fallback to `/tmp` or another insecure shared directory. Disabling
the debug cache does not bypass the writable-state requirement.

If storage is unsafe or unwritable, automatic DI skips with a warning. Explicit
DI reports a module initialization error; unrelated modules still start. Existing
state and debug-cache files under the old run-directory location are not migrated
or followed. Custom cache paths must satisfy the same security policy.

The checked-in `Dockerfiles/manifests/agent-only/daemonset.yaml` gives system-probe
a read-only root filesystem without a mount for its default DI state directory.
**Automatic DI skips gracefully in that configuration.** The manifest is not
changed to broaden access. Operators who want DI can provide a suitably sized,
root-owned writable volume at `/var/lib/datadog-system-probe` while retaining the
existing read-only root filesystem. Its ancestors must also be trusted. Prefer
disk-backed storage for a large cache.

The debug-cache ceiling defaults to **2 GiB**, not a reservation. Its default
free-space policy retains **512 MiB** on the underlying filesystem. These limits
do not bound all DI state or total process memory. A tmpfs-backed cache consumes
memory and can count against the container's memory limit; size both the volume
and memory limit accordingly. Disabling the disk cache keeps debug information
in memory instead and is not a zero-memory alternative.

## Instrumentation and rollout validation

Process discovery does not install application uprobes. Installation remains
PID-scoped and requires matching valid probe definitions delivered over the
existing authenticated core-Agent RC subscription, piggybacking on tracer RC
polling. Symbol-upload requests remain separate from probe definitions and must
not cause probe installation.

Before broad rollout, validate on actual Linux/KMT VMs for **both amd64 and
arm64**. Compilation or container execution is not evidence of kernel behavior.
The affected DI path uses its CO-RE object and generated uprobes; test unrelated
modules in their selected prebuilt/runtime-compiled/CO-RE and tracer modes too.
Include:

| Scenario | Expected result |
| --- | --- |
| Supported kernel, normal privileges, no definitions | Original modules run; no application uprobes, retained BPF ring buffers, parsed collection spec, or metric-probe client |
| Unsupported kernel or BPF feature | Failed preflight skips DI; unsupported program/attachment features produce isolated diagnostics on the first probe |
| Non-BPF module, shared eBPF setup denied | Non-BPF module starts; DI constructor is skipped |
| Originally requested BPF module, shared setup denied | Existing startup failure remains visible |
| Reduced BPF/perf or cross-process permissions | No unrelated-module outage; targeted DI diagnostics |
| Read-only or unsafe state/cache path | Automatic DI warns and skips; explicit DI reports an initialization error; neither allocates BPF resources |
| IPC disabled, missing credentials, Agent absent, RC disabled | No unrelated startup blockage or repeated warning flood |
| Process churn and permission-denied processes | Discovery remains bounded; other modules continue working |
| Symbol-upload-only workload | Symbol uploads do not initialize the probe loader or install application uprobes |
| Valid active probes, then removal and shutdown | Targeted probes work and resources are released |

The deterministic shared-setup regression test is
`TestAutomaticDIStartupIsolation` in `pkg/system-probe/api/module`, which is
included in the system-probe/KMT test package list. Force the failure even on
capable test hosts; prove the test fails with the isolation fix removed and passes
with it restored.

Measure a DI-disabled baseline against automatic DI in interleaved, warmed-up,
repeated windows. Record kernel, architecture, build/tracer mode, process count,
privileges, storage type, and IPC/RC availability. Measure idle/no-probe CPU,
userspace RSS, **kernel BPF memory**, FDs, and process-scan duration/cadence; then
repeat for process churn, symbol-upload-only, and active-probe workloads. Include
application overhead for active probes. The current ring-buffer capacities
(1 MiB plus 16 KiB) are source-derived capacities, **not measured total overhead**.
DI defers the full BPF loader (the shared ring buffers, readers, parsed ELF
collection spec, and dispatcher goroutines) until the first probe load. Startup
still creates and closes a one-page ring buffer and reader, and securely opens
and checks the selected object's ELF headers. These preflight checks catch basic
permission, capability, and missing-object failures; they do **not** guarantee
that full-sized allocation, collection validation, or program loading will
succeed. Those failures are reported through the normal probe-error diagnostics
when a probe is requested. A loaded module in `/debug/stats` means startup preflight
succeeded, not that a probe has successfully loaded.

The metric-probe reporter starts its ticker only when metric probes are
registered. Its dedicated DogStatsD client is created on their first report,
with a small packet pool and one worker, without client-side aggregation or
telemetry. Failed construction is retried without consuming accumulated probe
state. `STATSD_URL` continues to override the configured DogStatsD destination,
and system-probe's origin and environment identity are not inherited. Once
initialized, these resources remain available until module shutdown.

Agree on an idle budget before broad rollout. Runtime measurements and an agreed
budget remain release validation gates, not claims established by unit tests.
