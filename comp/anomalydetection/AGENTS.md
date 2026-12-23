# comp/anomalydetection — AI Agent Guide

## What This Subsystem Does

Edge anomaly detection inside the Datadog Agent. Data enters through lightweight
**observer handles**, is stored and analyzed by the **observer engine**, then
reported via **reporters** (stdout trace and optional Datadog change events).

```
Handle → Storage → Detect → Correlate → Report
```

## Component Tree

```
comp/anomalydetection/
  internal/logsfilter/     ← shared severity bucketing + rate limiting
  internal/servicefilter/  ← zero-allocation service and untagged ingest policy filter
  severityevents/
    def/                 ← Subscriber contract + severity event types (own go.mod)
    impl/                ← Dispatcher: one listener, cooldown, filtering
  observer/
    def/                 ← public interfaces (own go.mod)
    fx/                  ← production Fx wiring (python build tag)
    fx/fx_noop.go        ← IoT / !python stub
    impl/                ← engine, detectors, correlators, extractors
      logsignature/      ← bounded shared-tokenizer cache for the log metrics extractor
      patterns/          ← log tokenizer/clusterer subpackage
    scenarios/           ← replay scenario directories (testbench)
  logssource/
    def/ fx/ impl/       ← container + kubelet journald log ingestion
    fx/fx_noop.go        ← IoT / !python stub
  reporter/
    def/
    fx/                  ← production: stdout + optional event reporter
    fx-noop/             ← linter stub package only
    fx-testbench/        ← SSE reporter for testbench
    impl/                ← live reporter (stdout + event)
    impl-noop/           ← linter stub package only
    impl-testbench/      ← SSE hub + testbench reporter
    mock/
    reporter.allium      ← behavioral spec for reporter payloads
  recorder/
    def/                 ← component, data, and writer contracts
    fx/                  ← tagged Agent wiring with Parquet writer provider
    fx-noop/             ← explicit testbench no-op module
    impl/                ← requires anomalydetection_recorder: middleware, configuration, lifecycle
    impl-noop/           ← explicit testbench no-op component
    impl/parquet/        ← requires anomalydetection_recorder: Parquet v1 metric and log writers
```

## Agent Wiring

Wired in `cmd/agent/subcommands/run/command.go`:

| Module | Package | Role |
|--------|---------|------|
| Observer | `observer/fx` | Analysis pipeline (`python` build tag) |
| Log source | `logssource/fx` | Container + kubelet logs (`python` tag) |
| Reporter | `reporter/fx` | Stdout reporter + optional event reporter |
| Recorder | `recorder/fx` | Tagged middleware and Parquet writer provider, active when recording is enabled |

**IoT / `!python` builds** use no-op `observer/fx` and `logssource/fx` modules.
The Agent's `recorder/fx` module is also no-op without both `python` and
`anomalydetection_recorder`. With both tags it provides Parquet writers, but
creates them only when `anomaly_detection.recording.enabled` is true.
The writers buffer observations until each flush and hold their locks during
disk writes. Periodic flush errors are logged; failed batches are not retried.

**Testbench** (`internal/anomalydetection/testbench/`) wires
`observer/fx`, `recorder/fx-noop`, and `reporter/fx-testbench`. It replays
scenarios from `observer/scenarios/` and has its own parquet tooling under
`internal/anomalydetection/testbench/bench/`.

```bash
# Build the testbench binary
dda inv anomalydetection.build-testbench

# Launch backend + web UI (add --build to rebuild first)
dda inv anomalydetection.launch-testbench
```

See `internal/anomalydetection/testbench/README.md` for flags and
headless/eval workflows.

Local evaluation and testbench replay accept LLMObs recording datasets through
`--dataset NAME_OR_UUID`, using the latest version. Dataset rows provide scenario
names and recording ZIP references. `--local` replays existing files without
LLMObs. See the testbench README for commands and the default dataset.

## Production Safety and Review Invariants

The live Agent is the primary constraint; testbench convenience must not affect
its behavior or cost.

- Keep replay/UI code and heavyweight dependencies in the testbench module.
  Live packages must not import `internal/anomalydetection/testbench`,
  `reporter/impl-testbench`, or `reporter/fx-testbench`.
- Shared code must use bounded production defaults. Unbounded history or
  retention is allowed only through explicit testbench configuration such as
  `bench.unboundedStorageCfg()` passed to `DebugView.Reset`.
- Full raw anomaly history is testbench-only via `TrackAnomalyHistory`; live
  reporting uses advance-local events and retains only bounded detector-output
  deduplication state.
- Hard-bound every live collection driven by time or input cardinality. On
  eviction, also clear detector state, indexes, interned data, deduplication
  state, and caches. Production config must not disable these bounds.
- Keep enforcement cost bounded too: avoid full-state scans on hot paths and
  emit telemetry for drops, capacity hits, and evictions.
- Preserve non-blocking ingestion and the disabled fast path. With no consumer,
  do not allocate the engine/channel, install taps, or start goroutines.
- Preserve data-time determinism and single-writer engine ownership. Reporters
  and callbacks must not block or re-enter the engine; lifecycle resources must
  stop cleanly.
- Test live defaults, disabled mode, high-cardinality eviction and cleanup,
  non-blocking drops, replay parity, and both `python`/`!python` builds. Benchmark
  changes on ingestion or per-second advance paths.
- Declare config keys in the config schema (`pkg/config/schema/yaml/`) and update
  `BUILD.bazel` files when sources or dependencies change.

## Data Ingress (Handle Sources)

Production callers of `observer.GetHandle()` use statically-defined source names:

| Source | Wired from |
|--------|------------|
| `dogstatsd` | `pkg/aggregator/demultiplexer_agent.go` (DogStatsD workers) |
| `check` | `pkg/aggregator/demultiplexer_agent.go` (core check aggregator) |
| `logs` | `logssource/impl/logssource.go` |
| `agent_logs` | `observer/impl/observer.go` (pkg/util/log tap) |

**Log ingestion split:**
- **Container + kubelet logs** → `logssource` component
- **Agent internal logs** → `observer` taps `pkg/util/log` directly via `agent_logs`

Both paths use shared filtering primitives from `internal/logsfilter/` inside
the observer. Producer handles perform only cheap `MayAllowSource` and
`min_severity` gates before snapshotting scalar log fields, retaining immutable
tags, and enqueueing to the observer channel; full `processing_rules`
evaluation, priority rate limiting, and optional Parquet log recording happen
asynchronously on the observer dispatch goroutine. The agent-internal logger
callback performs only
self/severity gates and a bounded non-blocking enqueue; tag construction and
JSON formatting run on the `agent_logs` worker outside `pkg/util/log`'s global
logger lock.

### Logging convention

Use `internal/logging` for every production log. Its
`[anomalydetection] ` marker prevents self-ingestion; label only non-main
subsystems such as `logssource`, `reporter`, or `logsfilter` in messages.

Metrics with the `datadog.*` prefix are normalized as internal agent telemetry.
Only observer telemetry under `datadog.agent.observer.*` is dropped before it
reaches observer storage, preventing an ingestion loop.

## Severity Events (Scorer Push Contract)

`severityevents/def` defines the `Subscriber` interface
(`SubscribeSeverityEvents(cfg) SeverityEventsSubscription`) and the
`SeverityEvent`/`SeverityLevel`/`SeverityEventsConfiguration` types shared by any
consumer of anomaly scorer severity transitions. `severityevents/impl.Dispatcher`
is the concrete implementation: it owns one push listener plus one fixed
cooldown/filter state machine. The anomaly scorer
(`observer/impl/anomaly_scorer.go`) only derives the raw EWMA-based severity
level per second and feeds it into the dispatchers it owns — it does not
implement subscription logic itself.

Each `SubscribeSeverityEvents` call creates one new dispatcher bound to one
listener. If the scorer already knows the current level, it first seeds that
dispatcher before publishing it: `Medium`/`High` bootstrap as `Low -> current
level`, while `Low` emits no initial event. Before the scorer knows its
current level, new dispatchers also start at `Low`, so the first observed
`Medium`/`High` level emits a real escalation instead of being treated as a
pure seed.

For a Medium or High escalation, `Timestamp` is when the hold starts and
`HistoricalTimestamp` is the score's crossing when known. If replay discovers
a distinct historical period, it acts at the current advance. Each dispatcher
uses its own cooldown and renews the hold for a matching discovery without
notifying its listener again. High takes priority over Medium.

`observer.Component.SubscribeSeverityEvents` structurally satisfies
`severityevents/def`'s `Subscriber` interface (same method signature), so any
caller holding an `observer.Component` can be passed directly wherever a
`Subscriber` is expected, without importing `observer` from the consuming side.

## Reporter Model

Reporters register through the `anomalydetection_reporters` Fx group
(`reporter/def`). The observer calls each injected `Reporter.Report()` after
every advance cycle.

**Reporters hold no deduplication state.** All first-seen and recurrence logic
lives inside each correlator via the shared `correlationEmitter` helper
(`observer/impl/correlation_emitter.go`). Reporters iterate
`ReportOutput.CorrelatorEvents` and dispatch directly — no per-reporter seen-map.

- **StdoutReporter** — always active in `reporter/fx`; logs
  `CorrelationDetected` events at info and ongoing active correlations at debug
- **EventReporter** — created when `anomaly_detection.reporting.events.enabled=true`
  AND the event-platform forwarder is available; dispatches change events for
  `CorrelationDetected` and scorer episode events via `reporter/impl/notify.go`.
  Not fully stateless: it carries a `retryPending` queue of `CorrelationDetected`
  sends that failed transiently; entries are retried each advance cycle and evicted
  after `defaultMaxRetryAttempts` consecutive failures.

`ReportOutput.CorrelatorEvents` carries three event kinds:
- `CorrelatorEventCorrelationDetected` — emitted by `TimeCluster` at first-seen
  (and again after a pattern goes inactive and recurs)
- `CorrelatorEventEpisodeStarted` — emitted by `anomaly_scorer` when severity enters
  the configured correlation threshold (`medium` or `high`)
- `CorrelatorEventEpisodeEnded` — emitted by `anomaly_scorer` when severity exits
  the configured correlation threshold

See `reporter/reporter.allium` for the payload contract.

## Configuration

### Design rules

- `anomaly_detection.*` configures **how** detection works; the consuming
  feature's namespace configures **whether** that feature is enabled.
- Enabling a consumer (event reporting, adaptive sampling, etc.) must implicitly
  activate the detection capabilities it needs. Input/tuning keys such as
  `metrics.enabled` or `logs.enabled` must not activate detection by themselves.
- Derive the effective engine requirements from all enabled consumers and share
  one engine. With no consumers, preserve the zero-overhead disabled path.
- Avoid contradictory master/feature switches or silently ignored settings.
  When migrating legacy switches, define compatibility and precedence, then test
  no consumer, each consumer alone, multiple consumers, and explicit overrides.

Keys below are declared in the main config schema (`pkg/config/schema/yaml/`).

| Key | Default | Purpose |
|-----|---------|---------|
| `anomaly_detection.reporting.events.enabled` | `false` | Active gate for Datadog event reporting |
| `anomaly_detection.anomaly_scorer.anomaly_reordering_window` | `0s` | How far late evidence can revise the scorer's history; zero disables replay |
| `anomaly_detection.anomaly_scorer.late_anomaly_behavior` | `clamp` | Score older late evidence at the oldest replayable second (the next unscored second if replay is disabled), or drop it with `ignore` |
| `anomaly_detection.anomaly_scorer.scoring_algorithm` | `max_weight_saturation` | Input formula before EWMA smoothing (`max_weight_saturation` or `mean_saturation`) |
| `anomaly_detection.anomaly_scorer.dry_run.enabled` | `false` | Active gate for scorer telemetry without scorer outputs |
| `anomaly_detection.anomaly_scorer.output.correlation_event_threshold` | `high` | Lowest scorer severity that opens a correlation episode (`medium` or `high`) |
| `anomaly_detection.metrics.enabled` | `true` | External metric ingestion at handles |
| `anomaly_detection.metrics.allowed_types` | `[]` | Allowed metric types for external and log-derived metrics (`[]` = all) |
| `anomaly_detection.metrics.processing_rules` | `[]` | Ordered metric filter rules (source/name/tags) |
| `anomaly_detection.ingest.default_service_policy` | `allow` | Default ingest policy for tagged services (`allow` or `block`) |
| `anomaly_detection.ingest.allowed_services` | `[]` | Allowed `service:<name>` values when `default_service_policy` is `block` |
| `anomaly_detection.ingest.blocked_services` | `[]` | Blocked `service:<name>` values when `default_service_policy` is `allow` |
| `anomaly_detection.ingest.untagged_policy` | `inherit` | Policy for metrics without a `service:<name>` tag (`inherit`, `allow`, or `block`) |
| `anomaly_detection.recording.enabled` | `false` | Enables Parquet recording in tagged Agent builds |
| `anomaly_detection.recording.only` | `true` | With an active recorder, record metrics and logs without analysis |
| `anomaly_detection.recording.flush_interval` | `60s` | Duration passed to the writer backend; `0s` uses `60s` |
| `anomaly_detection.recording.retention` | `24h` | Duration passed to the writer backend |
| `anomaly_detection.logs.enabled` | `true` | Parent gate for all log sources |
| `anomaly_detection.logs.processing_rules` | `[]` | Ordered log filter rules evaluated per message for all log sources (container, kubelet, agent-internal) |
| `anomaly_detection.logs.time_buckets.enabled` | `false` | Expose fixed-width log-count buckets with implicit empty intervals |
| `anomaly_detection.logs.time_buckets.bucket_width` | `5s` | Width of each logical log-count bucket |
| `anomaly_detection.logs.time_buckets.idle_ttl` | `5m` | Continue emitting empty buckets after the last matching log |
| `anomaly_detection.logs.time_buckets.retention` | `10m` | Per-series retention for logical log-count buckets; native metric retention is unchanged |
| `anomaly_detection.logs.containers.enabled` | `true` | Workloadmeta container logs |
| `anomaly_detection.logs.kubelet.enabled` | `true` | Kubelet journald source |
| `anomaly_detection.logs.internal.enabled` | `true` | Agent-internal log tap |
| `anomaly_detection.detectors.<name>.enabled` | varies | Per detector/correlator/extractor |
| `anomaly_detection.storage.max_series` | `50000` | Storage series cap |
| `anomaly_detection.storage.eviction_floor_ratio` | `0.5` | Fraction below the cap to drain during series eviction |
| `anomaly_detection.storage.point_retention` | derived | Per-series retention; `0s` derives it from enabled detector windows |
| `anomaly_detection.storage.inactive_series_ttl` | `5m` | Evict non-telemetry series inactive for this long; `0` disables inactivity eviction |
| `anomaly_detection.storage.inactive_series_check_interval` | `5m` | Advance-time interval between inactivity scans; `0` disables inactivity eviction |

Kubernetes pods can also dynamically add or block services via `ad.datadoghq.com/anomaly_detection`
(`{"ingest": {"policy": "allow"|"block", "services": ["..."]}}`), watched by `observer` via
`workloadmeta` and `tagger`.

Per-source log rate limits and min severity live under
`anomaly_detection.logs.{internal,kubelet,containers}.*`.

Log `processing_rules` fields: `type` (`exclude_at_match` / `include_at_match`), `name` (required),
`source` (e.g. `containerd`, `docker`, `kubelet`, `datadog-agent`), `tags` (list of `key:value`).
Rules are evaluated per-message for all sources (container, kubelet, agent-internal).
Both `source` and `tags` constraints are supported; first-match wins.

## Allium Specifications

| Spec | Scope |
|------|-------|
| `reporter/reporter.allium` | Change-event payloads, deduplication, routing identity |

## Testing

```bash
dda inv test --targets=./comp/anomalydetection/observer/...
dda inv test --targets=./comp/anomalydetection/severityevents/...
dda inv test --targets=./comp/anomalydetection/reporter/impl/
dda inv test --targets=./comp/anomalydetection/logssource/impl/
```

Benchmarks: `dda inv test --targets=./comp/anomalydetection/observer/impl/ --test-args=-test.bench=.`

## Sub-Guides

| Path | Focus |
|------|-------|
| `observer/AGENTS.md` | Engine architecture, key files, design decisions, pitfalls |
