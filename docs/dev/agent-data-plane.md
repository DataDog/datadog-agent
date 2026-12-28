# Agent Data Plane

## Preflight mode (startup pre-flight)

Preflight mode answers a single question before ADP is enabled for real on a given host:
*would it have started cleanly here?* Historically the only way to find out was to set
`data_plane.enabled: true` on a customer, which is the worst possible time to discover an
OS, permissions, proxy or packaging problem.

When it runs, the Core Agent starts ADP itself for a short window, pushes one throwaway
metric through it to exercise the DogStatsD → aggregate → serialize → forward path, stops
it, and reports what went wrong as agent telemetry.

Implemented in `comp/dataplane/preflightmode`. This is the only place in the Agent that
launches ADP directly — every other platform delegates to systemd, launchd, SRC, s6 or
`dd-procmgrd`.

### When it runs

All of the following must hold:

| Condition | Why |
|---|---|
| `data_plane.preflight_mode` is `true` (the default) | The off switch, and the only knob operators need. |
| `data_plane.enabled` has not been set **at all** | An explicit `true` means ADP is already running for real and two instances would contend for the API, secure API and telemetry ports plus the DogStatsD socket. An explicit `false` means the operator does not want ADP running. Either way the operator has an opinion and preflight mode stays out of the way. Note the platform gate in `sanitizeDataPlaneConfig` sets this to `false` on unsupported platforms, which also disables preflight mode. |
| The Agent flavor is the default Agent | Heroku and IoT share the same `run` command with fewer build tags and neither ships ADP. |
| No secrets are in play | The pre-flight writes the resolved configuration to a file, so a secret the resolver only ever held in memory would be materialized in plaintext on disk. Skipped when `secret_backend_command`, `secret_backend_type` or `multi_secret_backends` is set, or when anything at all is sitting in the config's `secret` source layer. See `secretsInUse`. |
| The ADP binary is on disk | Absent on Heroku packages and slim container images. Silently skipped — not reported. |

It runs **once** per Agent start, not on a schedule, for 90 seconds.

`data_plane.preflight_mode_duration` can extend that window but not shrink it: anything below
`minPreflightModeDuration` (90s, in `comp/dataplane/preflightmode/impl`) is raised to it. The
floor is the contract — a shorter window stops ADP while its startup is still in progress and
turns a healthy host into a finding, and the clamp is also what absorbs a value that is not a
duration at all, since `GetDuration` reads a bare `90` as 90 nanoseconds.

Extending it is not something to do on a real host; the switch operators need is
`data_plane.preflight_mode`. It exists for benchmarking harnesses that need ADP resident for the
whole of a fixed-length run, where the pre-flight otherwise stops halfway through and the step
down in RSS reads as an oscillation in the target's footprint. The SMP quality gates in
`test/regression/container/quality_gates/quality_gate_*` set it for exactly that reason.

Extending the window past the agent telemetry `start_after` does not strand the outcome: the
`data-plane-preflight-mode` schedule is recurring, so a flush landing mid-run finds nothing and a
later one ships the result.

### What makes the run inert

ADP gets a generated config file, `datadog.yaml`, in the working directory (see
[The working directory](#the-working-directory)), normally `<run_path>/adp-preflight`. The base
is the Agent's full resolved configuration (`AllSettings`), so ADP sees what it would really run
with, plus these overrides:

- **Standalone mode**: `data_plane.standalone_mode: true`, with
  `remote_agent_enabled: false` and `use_new_config_stream_endpoint: false`. ADP neither
  registers as a remote agent nor pulls configuration over the config stream, so the preflight
  process cannot show up in `agent status`, flares or telemetry fan-out as if it were real.
- **DogStatsD**: a throwaway unix socket, `dsd.socket` in the working directory, or a named
  pipe `dd-adp-preflight-<pid>` on Windows. UDP, the stream socket and non-local traffic are
  all off, so the preflight process cannot receive customer traffic.
- **`statsd_metric_namespace` is cleared** (note: `statsd_`, not `dogstatsd_`) — otherwise
  the operator's namespace is prepended to the probe metric name, breaking its leading
  `n_o_i_n_d_e_x.` prefix and turning the probe into an indexed, billed custom metric.
- **Ports**: the API and secure API listen on `127.0.0.1:0`; ADP telemetry and its OTLP
  surfaces are off.
- **Logging**: `disable_file_logging`, `log_to_console` and `log_format_json` are all
  forced, at `info`. See "Reading the output" below for why JSON is non-negotiable here.
- **On-disk retry queue**: `forwarder_storage_max_size_in_bytes: 0`. ADP resolves
  `forwarder_storage_path` and, when that size is non-zero, creates
  `<forwarder_storage_path>/<queue id>` at startup and persists transactions there on
  overflow. Inherited unchanged that is the Core Agent's own retry tree, which would put ADP
  directories — and potentially customer payloads — outside the working directory this run
  deletes. Zeroing the size is the only thing that stops it: clearing the path instead makes
  ADP fall back to `run_path` + `transactions_to_retry` and land on the same tree, and a path
  that really is empty makes ADP log at `ERROR`, which the log scan would report as a finding.
- **Footprint**: the buffers and caches ADP allocates up front are sized for the one metric the
  pre-flight sends rather than for production traffic, so the second process the Agent starts on
  every boot is not paying for capacity it will never use. `dogstatsd_buffer_size: 512` and
  `dogstatsd_buffer_count`/`_max: 2` shrink the packet buffer pool ADP builds at startup (a
  megabyte by default); `dogstatsd_string_interner_size: 1` shrinks the context string interner
  from 2 MiB to 512 bytes; `data_plane.serializer_zstd_compressor_level: 1` shrinks the
  compression window, and with it the context allocated per metrics request builder.
  `dogstatsd_allow_context_heap_allocs` is deliberately left at its default of `true` — a
  512-byte interner will not hold the probe metric's context, and heap fallback is what keeps
  that from dropping the metric outright.
- **Environment**: every `DD_*` variable is stripped from the child's environment. ADP
  layers environment over its config file, so an inherited `DD_DOGSTATSD_PORT` would make
  the preflight process bind the real endpoint and steal traffic from the Core Agent. The match
  is case-insensitive: Windows environment lookups are, so a `dd_dogstatsd_port` left in
  place would still reach ADP as the real override. `TOKIO_WORKER_THREADS=2` is then set (see
  `childEnv`): Tokio reads it directly rather than through ADP's configuration, and without it
  ADP sizes its runtime from the host's core count, so its idle footprint grows with the
  machine. Any inherited value is replaced, not shadowed.

Both of the last two bullets are a deliberate trade of coverage for footprint: the preflight
process is not running the buffer sizes or the runtime shape that ADP runs with for real, so a
problem that only appears under production sizing — a pool that is too small under load, or a
deadlock that needs a worker per core — will not show up in a pre-flight. What the pre-flight is
for is the environment-specific failures that happen before any of that matters: a binary that
will not start, a socket it cannot bind, an API key the backend rejects.

Core Agent-only settings are passed through rather than stripped. ADP ignores keys it does
not recognise, and it drives its OTLP surfaces from `data_plane.otlp.*` rather than the
Core Agent's `otlp_config`, so a full config is harmless. This was checked against
agent-data-plane 1.4.0 rather than assumed — see
`TestBuildPreflightConfigPassesThroughCoreAgentOnlySettings`.

The forwarder is **not** neutered: it uses the real `api_key`, `site` and proxy settings,
because proxy, DNS and TLS problems are exactly the day-one failures being hunted.

**The generated file therefore contains the Agent's entire resolved configuration**, so every
credential the Agent was handed in plain text — `api_key`, `app_key`, proxy credentials,
`additional_endpoints` keys — is in it. Secret-backend output is not, and that is the reason
for the secrets condition in [When it runs](#when-it-runs): `AllSettings` would merge the
secrets layer, so rather than try to redact a config we do not fully understand (ADP reads
settings the Core Agent's schema does not describe) the pre-flight simply does not run when
secrets are in use. The directory is removed when the run finishes, and `stop` removes it
again if the run does not unwind in time.

How the file is restricted differs by platform, because the Go file mode is not portable:

- **Unix** — the config is written `0600` inside a `0700` directory.
- **Windows** — the mode is not an access control mechanism. `syscall.Mkdir` discards it
  outright and `syscall.Open` uses it only to decide the read-only attribute, so both objects
  inherit whatever the parent grants. `secureWorkDir` therefore replaces the working
  directory's DACL with SYSTEM, Administrators and the Agent user, protected from inheritance
  (`filesystem.Permission.RemoveAccessToOtherUsers`). Those ACEs are inheritable, so the
  config is covered from the moment it is created rather than being tightened after the fact.

The directory, not the file, is the thing secured — on a default MSI install
`C:\ProgramData\Datadog` already propagates a restrictive ACL, but `run_path` is
operator-configurable and most locations outside ProgramData grant `Users`.

### The working directory

The working directory holds the generated config and, on Linux and macOS, the DogStatsD socket.
`prepareWorkDir` tries these candidates in order:

1. `<run_path>/adp-preflight`. A stale copy from a killed run is removed first.
2. A new, uniquely named `datadog-adp-preflight-*` directory in `os.TempDir()`: `$TMPDIR` or
   `/tmp` on Linux and macOS, and the Agent account's `%TMP%` on Windows.

Each candidate must pass the same checks: it is created, `secureWorkDir` restricts it, and the
socket path under it must be within the unix socket length limit. A candidate that fails a check
is removed, and the next one is tried. So a fallback has the same protection as the `run_path`
directory, and a `run_path` too long for the socket also moves to the fallback.

The fallback exists for read-only root filesystems. An ECS Fargate task with
`readonlyRootFilesystem: true` makes `run_path` read-only, which made every pre-flight on such a
task fail with `spawn_failed` at the `workdir` stage. Such tasks often mount a writable volume at
`/tmp`.

The fallback name is unique rather than fixed, because the temporary directory is usually shared
and world-writable. `os.MkdirTemp` creates the directory atomically with mode `0700` and never
reuses an existing one, so another account cannot create it in advance, and two Agents that share
`/tmp` cannot collide. The cost is that a run killed before its cleanup leaves its fallback
directory behind, because the next run cannot know its name.

If every candidate fails because it is read-only or denies access, the run is reported as
`skipped` with `skip_reason:no_writable_dir`, not as `spawn_failed`: the host gives the
pre-flight nowhere to write, which says nothing about ADP. Any other failure, such as a
directory that cannot be restricted, is still `spawn_failed`, with the stage and error class of
the first such failure.

The generated config still carries the operator's `run_path`, so ADP itself runs against the
real, read-only `run_path`. ADP doesn't write to `run_path` at startup with the default
configuration: it only uses it for the forwarder's on-disk retry queue, which the pre-flight
turns off and which is off by default, and for on-demand DogStatsD captures and context dumps.

### Stopping ADP

On Linux and macOS the stop signal is **SIGINT**, because every ADP version handles it. ADP
1.6.0 and later handle SIGTERM too, and both signals start the same graceful shutdown
(`wait_for_shutdown_signal` in saluki's `lib/saluki-app/src/util.rs`). ADP 1.5.x and earlier
handle only SIGINT (`/proc/<pid>/status` shows `SigCgt` without bit 15), so there SIGTERM falls
through to the default disposition and kills the process outright. That loses the graceful
shutdown the pre-flight is trying to exercise. SIGINT produces the full
`Topology received shutdown signal` → `Agent Data Plane shut down successfully` →
`Agent Data Plane stopped.` sequence and exit status 0.

If ADP does not exit within the kill deadline, it is killed and `stop_timeout` is reported.
The deadline is `max(data_plane.stop_timeout, 15s) + 5s`, which is 20s with the defaults.
`data_plane.stop_timeout` alone is too short, because it does not bound how long ADP takes to
stop:

- ADP gives every topology component that timeout, counted from when ADP sees the signal, and
  halts a component only after it overruns. The Agent's timer starts first, so a kill at
  exactly `data_plane.stop_timeout` killed every ADP that overran by any margin.
- Workers outside the topology get about 5s, and an HTTP connection that is still draining can
  take up to about 31s.
- A future ADP (DataDog/saluki#3770) uses a 15s topology timeout when `data_plane.stop_timeout`
  is not set explicitly. The Agent derives its value from `aggregator_stop_timeout +
  forwarder_stop_timeout` at the default source, so ADP treats it as not set.

The 5s of slack lets ADP's own timeouts expire first. An ADP that overruns but exits before the
deadline logs which component it halted, and those records report as `warnings_in_log` with the
`worker_name` tag (see [What gets reported](#what-gets-reported)). The longer deadline costs
nothing when ADP stops promptly, because the Agent stops waiting as soon as ADP exits.

When the Agent itself shuts down during a run, `stop` waits up to the kill deadline plus the
probe's connect and write timeouts, 25s with the defaults, capped at 30s. The cap keeps the
pre-flight well inside systemd's default `TimeoutStopSec` of 90s. Only a
`data_plane.stop_timeout` above 20s reaches it.

The exit status itself is deliberately not interpreted at all: we asked the process
to stop, so whether it exited 0 or died from the signal says nothing about its health. That
distinction is the difference between "ADP failed" and "we stopped ADP", and getting it wrong
would flag every single run as a failure.

**On Windows the process is terminated outright**, because there is no signal a console-less
child reliably observes. The graceful-shutdown path is therefore not exercised there, and the
`stop_timeout` finding is unreachable — a real coverage gap on Windows, not just a missing test.

On Linux the child is spawned with `Pdeathsig: SIGKILL`, so the kernel reaps it even if the
Agent is SIGKILLed, OOM-killed, or hits its systemd `TimeoutStopSec` mid-window. macOS and
Windows have no equivalent, so there the Go-side stop paths are the only protection.

### Interrupted runs

If the Agent shuts down inside the window, the run reports `interrupted` and **suppresses**
the findings that are artefacts of stopping ADP early — `probe_failed` and
`exited_early`. Errors ADP actually logged are still reported, because those are real
regardless of why the run ended. Without this, a restart a few seconds into a 60s window
shipped `probe_failed` from a perfectly healthy host, and at fleet scale that is a permanent
floor of false positives under the primary signal.

### The probe metric

One gauge, `n_o_i_n_d_e_x.datadog.agent.data_plane.preflight_mode.probe`, tagged
`preflight_mode:true`, `agent_version:<version>` and `os:<goos>`.

The DogStatsD *text* protocol has no no-index flag — `MetricSample.NoIndex` is only
reachable in-process — so the name prefix is the only mechanism available. The DogStatsD
parser does not validate or rewrite metric names, but the server does rewrite them
downstream (namespace prepend, mapper profiles), which is why clearing
`statsd_metric_namespace` is required rather than merely tidy.

> Whether the intake honours an `n_o_i_n_d_e_x.` name prefix cannot be verified from this
> repo — every other no-index producer in the Agent uses the in-process `NoIndex` field,
> which DogStatsD cannot reach. Worth confirming with the intake owners.

### What gets reported

Three agent telemetry metrics, allowlisted in
`comp/core/agenttelemetry/impl/defaultProfiles.yaml` under the `data-plane-preflight-mode`
profile:

| Metric | Meaning |
|---|---|
| `data_plane.preflight_mode_result{result,skip_reason}` | One value per run: `clean`, `skipped`, or the first finding that is not `config_advisory`. `skip_reason` is only set when the result is `skipped`. |
| `data_plane.preflight_mode_finding{finding,source_file,source_line,config_key,worker_name,spawn_stage,spawn_error}` | One increment per distinct finding, and for the findings that come from ADP's log, one per distinct log site and config key or worker name it was reported from. |
| `data_plane.preflight_mode_duration_seconds` | Wall-clock length of the run. |

The profile's schedule is **recurring**, not one-shot, so that changing the run window cannot
strand the outcome: a flush landing mid-run finds nothing, and with `iterations: 1` there would
be no later collection. Safe because counters are delta-converted — the increment ships on
whichever flush first observes it, and later flushes send zero, which `zero_metric` drops.

Findings: `spawn_failed`, `probe_failed`, `exited_early`, `stop_timeout`, `errors_in_log`,
`warnings_in_log`, `output_dropped`, `interrupted`, `config_advisory`.

`skipped` is a result, not a finding. It means that the pre-flight could not run on the host for
a known, expected reason, so it says nothing about whether ADP would start. A skipped run reports
no finding points. Skip reasons: `no_writable_dir` (see
[The working directory](#the-working-directory)). Like the findings, they come from a closed set
of constants, in `comp/dataplane/preflightmode/impl/report.go`. The conditions in
[When it runs](#when-it-runs) are different: when one of them doesn't hold, nothing is reported
at all.

Every finding carries all six tags after `finding`, and a tag that does not apply is empty.
`spawn_failed` is the only finding with `spawn_stage` and `spawn_error`: the step that failed,
such as `workdir` or `start`, and the class of its error, such as `read_only` or
`permission_denied`. Both come from closed sets of constants in
`comp/dataplane/preflightmode/impl/spawnfailure.go`, never from error text. `spawn_failed` has no
log site, so it is always one point and the location cap below never applies to it.

`errors_in_log`, `warnings_in_log`, and `config_advisory` are additionally tagged with the ADP source location
that logged the record — `source_file:lib/saluki-components/src/common/datadog/validation.rs`,
`source_line:286` — so the same failure can be counted across the fleet by the log site that
produced it. Those values come from ADP's own `file!()`/`line!()`, making them compile-time
constants of its build rather than anything derived from a log message. Separators are folded to
`/` before anything else, because `file!()` reports the path form of the machine ADP was built
on: a Windows build logs `bin\agent-data-plane\src\main.rs`, and without the fold it would tag a
second log site rather than the one a Linux build reports. The folded value is then validated
against a path-shaped character set, and a value that fails validation (or a record that has
none, such as a panic that bypassed the logger) reports `<unknown>`. Every other finding carries
every location tag empty, since a finding the pre-flight observed about the *process* has no
source location.

A few log sites report many different failures, so the log site alone cannot tell them apart.
For those, the finding also carries what the record names. `config_key` comes only from ADP's
configuration compatibility check (target `agent_data_plane_config_system::compatibility`, or
`agent_data_plane::cli::run` before ADP 1.7), which logs the key of each setting it warns about
or rejects. `worker_name` comes only from two targets. `saluki_core::runtime::supervisor` logs
the name of a child that fails to initialize or restarts. `saluki_core::runtime::worker_state`
logs the full process name of a worker that ADP halts because it overran its shutdown timeout,
such as `topology.primary.forwarders.dd_out`. Both tags are empty for every other record, so a
new log site cannot add values without a change to `subjectTargets` in
`comp/dataplane/preflightmode/impl/capture.go`. The values stay bounded: config keys match ADP's
generated classifier table, worker names are built from string constants in ADP's source, and
no configuration value is ever shipped. The one exception is the forwarder's per-endpoint
worker, which ADP names `endpoint_io_loop_<host>` after the host of `dd_url` or an
`additional_endpoints` entry. That host is unbounded and can be an internal hostname, so the
capture collapses any `endpoint_io_loop_*` segment to `endpoint_io_loop`. A value that fails the
character-set or length check reports `<unknown>`.

A finding logged from more than `maxReportedLocations` distinct locations reports the surplus
under `<other>`, which bounds the cardinality one run can contribute. The cap keeps distinct log
sites first: each site keeps its first location, and only the budget left after that goes to
additional config keys or workers at those sites. One check that rejects many keys therefore
cannot push a different log site out of the report.

**A source location is only meaningful alongside an ADP version, because ADP's line numbers move
between releases**: the standalone-mode warning is `env/mod.rs:59` in 1.4.0 and `env/mod.rs:63` in
1.6.1, and the invalid-key warning moved from `validation.rs:286` to `:299`. No version tag is
emitted for this, and deliberately so: the ADP version is pinned per Agent version (see `VERSION`
in `deps/agent_data_plane/agent_data_plane.MODULE.bazel`), and agent telemetry already stamps every
payload with the Agent version as the `DD-Telemetry-Product-Version` header — so the correlation is
already available without paying for another label on every timeseries. A monitor grouped on
`source_line` will still churn across Agent releases, which is worth knowing when writing one.
`expectedWarnings` deliberately matches on target plus a message substring rather than a location,
so that this churn cannot silently un-suppress it.

Note that this makes the finding counter count *locations*, not runs: a run that logged errors
from three places, or about three config keys from one place, ships three points. The count of
runs that hit a finding at all comes from `preflight_mode_result`, or from grouping the finding
metric by location.

Apart from the log site, config key, and worker name, only the bounded enums above, spawn stage,
error class and skip reason included, are shipped.
ADP's actual error text is **not** yet sent anywhere — see the `TODO` on `report` in
`comp/dataplane/preflightmode/impl/report.go`. The agent telemetry error-tracking pipeline
deliberately ships PC-only telemetry with no message field, so shipping log text needs a new
event type plus a backend schema, agreed with the team that owns that pipeline.

### Reading the output

Preflight mode forces `log_format_json`, and the capture in
`comp/dataplane/preflightmode/impl/capture.go` parses **only** JSON. That is a deliberate
simplification with a specific justification: ADP renders a whole `anyhow` error chain into
the `message` field, so a plain-text log spreads one event over many physical lines and
needs heuristics to reassemble. In JSON the newlines are escaped inside the string, so a
record is always exactly one line and no heuristics are needed.

```json
{"timestamp":"2026-07-27T17:57:16.406247Z","level":"ERROR",
 "message":"Failed to build source 'dsd_in'.\n\nCaused by:\n    0: ...",
 "target":"agent_data_plane","filename":"bin/agent-data-plane/src/main.rs","line_number":195}
```

ADP's startup record identifies the build it is running, and is emitted before ADP even loads its
configuration — so it is available even on a run that dies on a bad config, should the version
ever be worth reading:

```json
{"level":"INFO","message":"Agent Data Plane starting...","version":"1.6.1",
 "git_hash":"b5cfc9794d49ff5636ff503180a56b276ad09f7e","target_arch":"aarch64-unknown-linux-gnu",
 "target":"agent_data_plane::cli::run","filename":"bin/agent-data-plane/src/cli/run.rs","line_number":95}
```

`ERROR`/`FATAL`/`CRITICAL` records drive `errors_in_log`. Records are grouped by
`(level, target, normalized message, filename, line_number)` — all of which are
code-determined (`target` is the Rust module path, and the other two come from ADP's logger),
so they are safe to keep and useful for grouping. The filename and line are also what the
finding telemetry is tagged with.

**`WARN` records get their own finding, `warnings_in_log`, and that is not a nicety.** ADP
reports some hard blockers at WARN rather than ERROR — a rejected API key among them:

```json
{"level":"WARN","message":"Datadog API key is invalid.",
 "endpoint":"https://1-4-0-adp.agent.datadoghq.com/",
 "target":"saluki_components::common::datadog::validation", ...}
```

A scan that only looked at ERROR would report a completely clean run on a host whose API
key does not work, which is close to the worst possible failure for a pre-flight.

Warnings that preflight mode provokes itself are excluded, or the finding would fire on every
run and drown the ones that matter. Today that is just the `standalone mode` warning caused
by `data_plane.standalone_mode`; the list is `expectedWarnings` in `capture.go`, matched on
target plus a message substring so that an unrelated component cannot suppress a real
warning by wording.

Some warnings and errors report an operator configuration choice or problem that the Core Agent
handles the same way, or that ADP handles safely, so they say nothing about whether ADP can
replace the Core Agent. These are reported as `config_advisory`, with their log site, instead of
`warnings_in_log` or `errors_in_log`, and an advisory never becomes the run's result: a run whose
only finding is an advisory reports `clean`. The list is `expectedAdvisories` in `capture.go`.
Each entry matches on level, target, and a message substring, like `expectedWarnings`. An entry
for the configuration compatibility check also matches on the config key, because the check logs
every key from one site with one message. Today the list holds:

- Multi-Region Failover enabled without `multi_region_failover.api_key`, or without a failover
  site or `dd_url`. The Core Agent does not start without a failover site or `dd_url`, and with an
  empty failover API key it sends failover traffic with an empty key, so failover is broken on
  both.
- `skip_ssl_validation` enabled. ADP honors it, as the Core Agent does.
- Invalid `dogstatsd_mapper_profiles`. Like the Core Agent, ADP keeps running without mapping.
- Unknown `histogram_aggregates` or `histogram_percentiles` entries, which ADP logs at ERROR. Like
  the Core Agent, ADP skips them.
- `min_tls_version`. ADP applies it, and uses TLS 1.2 when it asks for an older version, which
  logs a second warning.
- `forwarder_low_prio_buffer_size`. ADP does not implement it, but bounds low-priority retries by
  payload size instead.

> When choosing a fake API key for testing, avoid one character repeated 32 times
> (`00000000...`). ADP treats those as placeholders and skips validation entirely, so no
> warning is emitted. A malformed key (`abc123`) or a well-formed fake
> (`deadbeefdeadbeefdeadbeefdeadbeef`) both produce the record above.

Anything that is **not** a JSON record bypassed ADP's logger entirely: a Rust panic (the
default panic hook writes straight to stderr), a dynamic linker failure, an allocator abort.
Those are reported as errors. The one exception is a line that starts like a JSON object but
does not parse — that is a record the capture buffer dropped, and blaming it would be a false
positive, so it is skipped and the loss is reported through `output_dropped` instead.

Lines are kept whole or dropped whole, never truncated: a truncated JSON record is
indistinguishable from output that bypassed the logger, so truncating would manufacture
failures out of ordinary long records.

### Debugging a preflight mode run

ADP's captured output is mirrored to the Agent log at **debug** level only, prefixed
`ADP-PREFLIGHT-MODE:`. To see it:

```yaml
log_level: debug
```

The Agent log also carries a summary line per run listing the findings. To turn the
pre-flight off entirely:

```yaml
data_plane:
  preflight_mode: false
```

### Reproducing a run locally with Docker

The public ADP image can be driven the same way the component drives the installed binary,
which is the quickest way to check a config change or capture new log fixtures:

```bash
W=/tmp/adppreflight; mkdir -p $W
# ADP needs the IPC cert even in standalone mode; the Core Agent generates it at startup.
openssl ecparam -name prime256v1 -genkey -noout -out $W/key.pem
openssl req -new -x509 -key $W/key.pem -out $W/cert.pem -days 1 -subj "/CN=localhost"
cat $W/cert.pem $W/key.pem > $W/ipc_cert.pem
openssl rand -hex 32 > $W/auth_token

# Write $W/datadog.yaml with the overrides from preflightModeGlobalOverrides, pointing
# dogstatsd_socket at /adprun/dsd.socket and the cert/token at /adpconf/.

# Keep the socket on a container-local tmpfs: a bind mount cannot be chmod'ed on macOS,
# and ADP fails the bind with a bare "Invalid argument".
docker run -d --name adppreflight -v $W:/adpconf:ro --tmpfs /adprun:rw,mode=0700 \
  -e TOKIO_WORKER_THREADS=2 \
  registry.datadoghq.com/agent-data-plane:1.4.0 --config /adpconf/datadog.yaml run

docker logs -f adppreflight                      # JSON records, one per line
docker kill --signal=INT adppreflight            # graceful stop; SIGTERM kills 1.5.x and earlier outright
```

To send the probe by hand (the image has perl but no nc):

```bash
docker exec adppreflight perl -e 'use Socket;
socket(my $s,PF_UNIX,SOCK_DGRAM,0) or die $!;
send($s,"n_o_i_n_d_e_x.datadog.agent.data_plane.preflight_mode.probe:1|g|#preflight_mode:true\n",
     0,sockaddr_un("/adprun/dsd.socket")) or die $!;'
```

---

## Flare artifacts

When `data_plane.enabled: true` is set in `datadog.yaml`, running `agent flare`
collects diagnostics from the Agent Data Plane (ADP) process and bundles them
under a `<adp-display-name>/` subdirectory inside the flare archive
(e.g. `agent-data-plane/`).

Artifacts are collected over the Remote Agent Registry gRPC interface
(`FlareProvider`) and scrubbed for secrets (API keys, proxy credentials, etc.)
before being written to the archive.

### Collection behaviour

| Condition | Outcome |
|---|---|
| ADP healthy | All artifacts below are collected and written under the ADP display-name subdirectory. |
| ADP unreachable (crash, gRPC failure, timeout) | A single `UNREACHABLE.txt` file is written; the rest of the flare completes normally. |
| ADP not running / `data_plane.enabled: false` | ADP is not registered with the agent; no ADP subdirectory appears in the flare. |

### Artifact reference

#### `UNREACHABLE.txt`

**Present only when** ADP is enabled but the gRPC `GetFlareFiles` call failed
(process crashed, timeout, connection refused).

Contains the raw gRPC error string returned by the registry client. Use it to
determine whether ADP was alive at the time the flare was triggered.

---

#### `runtime_config_dump.yaml`

Resolved ADP configuration at the time of flare collection — the full merged
view after defaults, environment variables, and runtime overrides are applied.

**Useful for:** confirming which config values ADP is actually running with and
diagnosing misconfiguration (e.g. DogStatsD listen address, pipeline settings).

---

#### `health.yaml`

Results of ADP's `/health`, `/ready`, and `/live` HTTP probes captured at the
moment the flare was requested. Each endpoint returns a pass/fail status and a
per-component breakdown.

**Useful for:** identifying which ADP subsystem is unhealthy or not yet ready;
correlating with DogStatsD or pipeline startup failures; differentiating between
a hard crash (see `UNREACHABLE.txt`) and a degraded-but-running process.

---

#### `memory_status.yaml`

Snapshot of ADP's memory usage from the `/memory/status` endpoint: RSS,
virtual size, allocator stats, and per-component heap summaries.

**Useful for:** OOM investigation; tracking allocator fragmentation; comparing
before/after a config change that affects pipeline cardinality.

---

#### `workload-tags-dump.json`

Full dump of the ADP tagger's in-memory state: every entity (container, pod,
task) and its associated tag set at the time of collection.

**Useful for:** debugging origin-detection failures and tag-cardinality issues.

**Exposure:** container IDs and pod names are present and scrubbed before
the file is written to the archive.

---

#### `workload-external-data-dump.json`

Dump of ADP's external-data resolver state: the set of external (non-local)
workload identifiers and their cached metadata as seen by ADP.

**Useful for:** diagnosing tag enrichment gaps and external workload resolution
failures.

---

#### `runtime_debug_info.log`

Process-level snapshot collected at flare time:

- PID and process uptime
- Resident Set Size (RSS) and virtual memory size
- Command-line arguments
- Open file-descriptor count
- Thread count

**Useful for:** confirming the correct ADP binary is running; spotting fd
leaks; cross-referencing with `memory_status.yaml` for memory accounting.

---

### Already-collected ADP data (not under `data-plane/`)

The following ADP diagnostics are collected through other mechanisms and appear
at the top level of the flare archive:

| Flare path | Source |
|---|---|
| `logs/agent-data-plane.log` | Generic log-directory sweep |
| `logs/agent-data-plane.log.1` | Rotated log, same sweep |
| `telemetry.log` | Remote Agent Registry `TelemetryProvider` fan-out |
| `status.log` (ADP section) | Remote Agent Registry `StatusProvider` fan-out |

### Triage checklist

When a customer submits a flare and ADP is involved:

1. **Is `data_plane.enabled` set?**
   Check the top-level `runtime_config_dump.yaml`. If absent, ADP was not active.

2. **Is there an `UNREACHABLE.txt`?**
   ADP was configured but could not be contacted at flare time. Check
   `logs/agent-data-plane.log` for crash or startup errors.

3. **Health degraded but process alive?**
   Check `health.yaml` for the failing component.

4. **Tag or enrichment issues?**
   Check `workload-tags-dump.json` and `workload-external-data-dump.json`.

5. **Memory or OOM?**
   Start with `memory_status.yaml`, then cross-check RSS in
   `runtime_debug_info.log`.

6. **Stuck pipeline or deadlock?**
   Check `logs/agent-data-plane.log` for stalled tasks or error patterns.
