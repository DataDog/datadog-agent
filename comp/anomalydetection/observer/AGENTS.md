# comp/anomalydetection/observer — AI Agent Guide

## What This Component Does

The observer watches data flowing through the agent and runs anomaly detection
on it:

```
Handle → Storage → Detect → Correlate → Report
```

Data enters through lightweight **Handles** (non-blocking scalar snapshot on
send). Metric handles evaluate `anomaly_detection.ingest.*` service/untagged
filtering (cached by `contextKey`) and name/source/host-only rules before
enqueueing, retain immutable resolved-tag views, and defer tag-dependent
processing-rule filtering, muting, and context-key generation when needed to the
dispatch goroutine; log handles reject conclusive source-only rules and below-threshold
severities before snapshotting scalar fields and retaining immutable tags,
then defer tag-based `processing_rules`, per-source priority rate limiting,
and log recording to the dispatch goroutine.
The **engine** stores metrics, runs detectors and correlators, and emits
events to reporters injected via the `anomalydetection_reporters` Fx group.

## Architecture

### Two layers

| Layer | Code | Role |
|-------|------|------|
| **Component** (`observerImpl`) | `impl/observer.go` | Fx lifecycle, channel dispatch, Handle factory, `agent_logs` tap |
| **Engine** (`engine`) | `impl/engine.go` | Storage, detection, correlation, replay — the shared core |

The engine is a plain Go struct, not an Fx component. Both the live observer
and the testbench use the same engine.

### Key files

| File | Purpose |
|------|---------|
| `def/component.go` | Component interface (GetHandle, DumpMetrics, SubscribeSeverityEvents) |
| `def/types.go` | Handle, View types, Detector, Correlator, StorageReader, Anomaly, CorrelatorEvent, etc. |
| `impl/engine.go` | Pipeline orchestration: ingest, advance, detect, correlate, replay |
| `impl/storage.go` | In-memory append-only time-series storage (1s buckets, write-time folding) |
| `impl/scheduler.go` | Scheduling policy: when to advance analysis |
| `impl/observer.go` | Fx component: lifecycle, channel loop, handle creation, log tap |
| `impl/component_catalog.go` | Registry of all detectors, correlators, extractors |
| `impl/effective_config.go` | Resolved post-normalization `EffectiveObserverConfig` snapshot for testbench introspection |
| `impl/agent_logs.go` | Agent internal log tap (source: `agent_logs`) |
| `impl/log_pattern_extractor.go` | Log → virtual metrics via pattern clustering |
| `impl/log_metrics_extractor.go` | Log → virtual metrics: bounded fuzzy pattern counts (`log.pattern.<id>.count`) at 0.6, plus JSON numeric fields |
| `impl/anomaly_correlator_time_cluster.go` | Time-proximity correlator |
| `impl/anomaly_scorer.go` | Unified EWMA anomaly scorer (Correlator + standalone replay); derives severity, delegates push subscriptions to `severityevents/impl.Dispatcher` |
| `impl/correlation_emitter.go` | Shared first-seen/recurrence helper used by all non-scorer correlators |
| `impl/patterns/` | Tokenizer + clusterer used by log pattern extractor |
| `impl/logsignature/` | Bounded group/pattern cache using the shared Logs tokenizer and matcher |

### Component catalog (defaults)

Registered in `impl/component_catalog.go`. Enabled by default unless noted:

| Kind | Name | Default |
|------|------|---------|
| Extractor | `log_metrics_extractor` | on |
| Extractor | `log_pattern_extractor` | on |
| Extractor | `connection_error_extractor` | off |
| Extractor | `log_error_count_extractor` | with `log_failure` |
| Detector | `bocpd` | on |
| Detector | `log_failure` | off |
| Detector | `scanmw`, `scanwelch`, `holt_residual`, `tukey_biweight` | off |
| Correlator | `time_cluster` | off |
| Correlator | `anomaly_scorer` | off |

`log_failure` sees container application logs only when `logs.containers.enabled`
is true. It wraps a dedicated increase-only `ScanMWDetector` (`log_failure:scanmw`)
over always-alive, zero-compressed five-second `log.errors.count` buckets scoped
per `(host, service, env)` (maintained by metric and log heartbeats). Default
`failure_weight: 4` scales detections in the anomaly scorer's evidence sum and
contributor ranking relative to ordinary `ScanMW` series (range `(0, 6]`).

Toggle detectors/correlators/extractors via `anomaly_detection.detectors.<name>.enabled` in datadog.yaml.

Construct detectors with statistical config values; normalize once and reset only
runtime state.

`Detector.Detect` takes a per-call `DetectionFilter`: independent kind/type
restrictions and authoritative aggregation selection. Empty aggregations select
average then count; explicit selections keep order, skipping duplicates and invalid
values. Kind/type values and nil presence must stay constant per instance,
including resets; namespace exclusions are also fixed across calls. Equal-valued
replacement pointers are allowed. Aggregations may vary per call. An optional `MetricAggregations` map selects input
types and their per-series aggregate; the policy stays fixed per instance. Empty means
unrestricted workload detection; telemetry is always excluded. Filtering neither
advances excluded state nor removes it; callers own reset/transition cleanup.
Catalog registrations bind one filter per detector instance; no configuration
populates it yet.

`anomaly_detection.detectors.log_pattern_extractor.max_patterns` limits live
patterns across all tag groups (default 3,000). This includes patterns below
the metric emission threshold. Non-positive values use the default. Capacity
eviction removes the least recently seen existing pattern and sends its metric
name through engine cleanup. The internal per-group and tag-group safeguards
still apply. This setting does not limit `log_metrics_extractor` outputs; the
shared storage series budget remains separate.

`anomaly_detection.detectors.log_metrics_extractor` separately configures the
shared-tokenizer cache. Structural matching uses `min_token_match_ratio`
(default 0.6) within each source/service/env/host group. Internal limits are 3,000
patterns globally, 1,024 per group and 256 groups; patterns must match at least
`min_cluster_size_before_emit` logs (default 5) before emitting metrics. Patterns
expire on the next ingested log after four hours of data-time inactivity.
Evictions of emitted patterns clear the associated storage, detector and
bucketizer state.
The log metrics extractor's pattern-count gauge is separate from the log pattern
extractor's gauge. Both extractors remain enabled by default.


The `anomaly_scorer` correlator has a **dedicated config namespace** under `anomaly_detection.anomaly_scorer.*` (not `detectors.*`) with an `output` sub-section controlling logs and correlation events:

```yaml
anomaly_detection:
  anomaly_scorer:
    enabled: true
    alpha: 0.3
    window: 30s
    anomaly_reordering_window: 0s
    late_anomaly_behavior: clamp # or ignore
    scoring_algorithm: max_weight_saturation # or mean_saturation
    low_threshold: 0.030
    high_threshold: 0.060
    output:
      logs: true
      correlation_events: false
      correlation_event_threshold: high # medium or high
      cooldown: 300s
```

`window` controls how long an anomaly contributes evidence (default `15s`).
`anomaly_reordering_window` controls how far back the scorer can place a
late arrival at its original timestamp. It accepts whole seconds from `0s`
through `1h`; invalid values use `0s`. At advance `T` with replay enabled, the
oldest replayable second is `T - anomaly_reordering_window + 1s`. For late arrivals
older than that, `late_anomaly_behavior: ignore` drops the evidence and `clamp`
scores it at that oldest second. With the default `0s`, replay is disabled and
`clamp` scores late arrivals at the next unscored second. Inputs whose second
has not been scored yet keep their original scoring time.
The scorer uses the same per-second calculation for forward scoring and replay.
When reordering is enabled, the Agent publishes
`datadog.agent.observer.scorer.ewma_finalized` as `EWMA(T - anomaly_reordering_window)`.
This value is outside the replayable range, so later evidence cannot revise it; the
displayed signal is delayed by the reordering window in scorer data time. The metric
is absent with reordering disabled and during warm-up before that checkpoint exists.

The scorer is also available standalone (without the engine) via `NewAnomalyScorer` in `impl/`.
Observer replay enables the scorer's internal transition watcher so configured
correlation episodes are emitted through the normal correlator event path.
The interactive testbench also sets `StorageConfig.TrackScorerHistory` to retain
full buckets, emitted severity transitions, episode contributors, and each
input's effective scoring second. Production leaves it off; `GET /api/scores`
exposes the history and `/api/scores/replay` remains the retrospective view.

### Severity event subscriptions

The scorer does not own subscription state itself. Each `anomalyScorer` owns a
plain slice of `severityeventsimpl.Dispatcher` instances (see
`../AGENTS.md#severity-events-scorer-push-contract` and `../severityevents/`);
on every `Advance` tick the scorer derives the raw severity level from its
EWMA and sends the result to each dispatcher. A distinct Medium or High
discovered during replay triggers at the current tick even if it has already
ended. A catch-up preserves an ordinary forward entry only if it still belongs
to a corrected period of the same severity that starts during that catch-up.
A distinct period, whether on time or late, renews an existing hold of the
same severity without producing another transition. Revisions that overlap an
already recognized period do not renew the hold. High takes priority over
Medium.
Each dispatcher binds exactly one listener plus one fixed cooldown/filter state
machine. `anomalyScorer.SubscribeSeverityEvents` and
`observerImpl.SubscribeSeverityEvents` are thin wrappers: each call creates one
new dispatcher, seeds it with the current level when known, and returns the
dispatcher handle together with an unsubscribe function. The scorer's own
internal watcher (gauges, logs, episode tracking for
`EpisodeStarted`/`EpisodeEnded`) is itself just one such listener, registered
in `newAnomalyScorerWithTelemetry`. Before the scorer knows its current level,
new dispatchers start at `Low`, so the first observed `Medium`/`High` level
emits a real escalation instead of being treated as a pure seed. When the
current level is already known, bootstrap emits `Low -> current level` for
`Medium`/`High` and emits nothing for `Low`.

## Key Design Decisions

### Data-driven scheduling ("complete seconds" rule)

Detection is NOT on a timer. When data at time T arrives, the engine advances
analysis to T-1. Replay must expose the same completed buckets at each step.
Scan scheduling must use newly visible observations, not storage-write generations
(which already include future points in preloaded replay) or retained point counts
(which stop growing under eviction). Retained replay must feed raw metrics and
logs chronologically through the same scheduler as streaming. Pre-extracting all
logs can evict earlier patterns before detection; analyzing metrics separately
can make baseline qualification remove data before the actual replay.

### Single-value append-only storage

Storage keeps one folded value per 1-second bucket (`sum` for counter types,
`avg` via latest-bucket sum/count for gauge, rate, and unknown types).
Storage is append-only: writes older than a series' latest bucket are dropped
so historical buckets never mutate (only eviction and retention trimming remove
old points) and detectors can keep incremental computed state safely.

With log time buckets enabled, completed log-count intervals are logical points:
storage keeps nonzero counts and compact interval spans, generating zeros during
reads. Point counts, bounded tail reads, range reads, and write generations must
all describe those same logical points. Each completed zero advances the revision
even after retention stops the point count growing. Keep discovery, bucket
alignment, idle-TTL gaps, and reactivation boundaries; never fill arbitrary gaps.
Trim spans and numeric values together under the logical point and time limits.
This representation uses existing data-time advances; it does not add idle ticks.
`ComponentSettings.LogCountBuckets` optionally overrides buckets on replay reset;
nil preserves the current bucket setting. The testbench JSON exposes this as
the top-level `log_time_buckets` object, outside component hyperparameters.

### Bounded series admission

Storage never admits a new non-telemetry series above `MaxSeries`. At capacity,
the incoming identity wins admission: storage evicts the least-recently-active
existing series to the configured floor before allocating it, then synchronously
clears evicted detector and auxiliary state before the next detection pass.
During materialized log-count flushing, remove evicted bucketizer entries before
visiting another series so scheduled zero buckets cannot resurrect them.

### Metric types

Input metric types flow through both live handles and synchronous replay into
`SeriesMeta.MetricType`; storage retains one type per series, never per point.
The first known type wins. An unknown type can become known later without
changing the series identity. This promotion invalidates filtered selections
through `SeriesGeneration`. Type changes do not create new series.
Log pattern frequencies and connection-error totals use `metrics.CountType`;
numeric JSON fields use `metrics.GaugeType`. `metrics.CounterType` is the
DogStatsD counter normalized to a rate, not the type for log event totals.
Only `metrics.CountType` outputs enter fixed-width log count buckets.

Storage also supports committed `MetricKind` metadata and optional kind/type
filters. Kinds start as `UNSET`.
`SeriesGeneration` changes on admission/removal and actual filterable metadata
changes, not ordinary point writes. Kind set/reset preserves observations and
per-series write generations.

### Metric kind matcher

`NewMetricKindMatcher` returns transitions; the caller owns and commits storage
kinds. It tracks pending predictions and freshness, never borrowed point buffers.
Call `RemoveSeries` on eviction and `Reset` on analysis restart.

Defaults: exactly the latest 30 visible points; immediate initial assignment;
three consecutive fresh-data predictions for replacements, including `UNKNOWN`
recovery. Matching the committed kind cancels pending evidence. Each batch counts at most once;
future points and unchanged-data advances provide no evidence. Classification
uses constant/OLS linear fits with robust residual checks; plateau drift uses
half-window medians so isolated spikes do not dominate it.

### Metric pipeline

Legacy detectors remain the default.
Set `anomaly_detection.metric_pipeline.enabled: true` to run only `MetricPipeline`,
with its own detector instances and defaults; legacy detector settings do not
configure the pipeline.
Baseline and scorer settings apply in both workflows.
`anomaly_detection.metric_pipeline.anomaly_cutoff` (default true) gates
post-reactivation anomaly suppression; testbench params use `anomaly_cutoff`.

`MetricPipeline` runs registered committed-kind detectors before matching.
`UNSET` and kinds without a detector use ordinary matching. Assigned kinds
match once per accepted, post-gate anomaly, using the first `MinPoints` visible
points from the change point, inclusive, without confirmations. A newer anomaly
replaces the pending boundary; retention eviction cancels it. Same-kind results
clear the request without resetting the detector. Transitions clean the previous
detector state, commit the successor kind, and reuse retained history.

After reactivation to a supported kind, only anomalies after the cutoff are
emitted; suppressed candidates are not retained. Direct `UNSET` assignments are
not gated. Engine resets clear kinds, and series eviction clears pipeline state.

The default pipeline routes `STABLE` series to the configured stable pipeline.
`LINEAR` routing is configured under `anomaly_detection.metric_pipeline.linear`
(`enabled: true` by default; testbench params use `linear`). When enabled,
`LINEAR` series route by default to a `LinearPipeline` wrapping slope
`ScanMWDetector` (`linear_pipeline:scanmw`, running ScanMW on per-second slopes
with a 25% `min_relative_change` slope gate and optional `linear.scanmw` window
overrides `min_points`, `max_points`, `min_segment`). `linear.holt_residual`
(`warmup_points`, `residual_window`) selects `HoltResidualDetector`
(`linear_pipeline:holt_residual`) as an explicit alternative.
Each kind has one registration sharing
the same type-to-aggregation policy for `GaugeType` and `RateType` (average) and
`CountType`, `CounterType`, and `MonotonicCountType` (sum). Other types remain unrouted.
Each route starts baseline qualification when its own detector becomes ready;
one route's readiness does not qualify another or wait for an absent kind.
When `MetricPipeline` is active without legacy or custom metric detectors,
ingestion automatically drops unrouted metric types before `metricsCh` and
storage, intersecting with `anomaly_detection.metrics.allowed_types` if set.

With the pipeline enabled, storage converts `MonotonicCount` to increments and
`Rate` to per-second rates (`(value - prev) / dt` in whole seconds) before
bucketing. First readings, resets, and same-second `Rate` readings (`dt == 0`)
seed or update the reference without a point; unchanged totals emit zero.
Conversion state belongs to the series, survives analysis resets, and is removed
on eviction. Older readings cannot rewind it. Unequal reporting intervals for
non-`Rate` counters and DogStatsD sampling probabilities are not corrected.

The stable registration runs a `StablePipeline` plus a relative-change
gate (`anomaly_detection.metric_pipeline.stable.min_relative_change`, default
5%, `0` disables it). Select the detector with `stable.scanmw` (default),
`stable.scanwelch`, or `stable.bocpd`; at most one block is allowed, and empty
blocks use that detector's defaults. Stable BOCPD derives pre/post medians from
retained history at alert onset. The gate mutes candidates whose medians differ
by less than the threshold without touching detector state. `detections.gated` counts
these mutes; kind emission counters stay downstream of dedup.
Accepted anomalies are scored from relative change (≤6%, ≤10%, ≤20%, ≤50%
bands) and gain one level when detector confidence is High or XHigh.
The dispatch ticker publishes kind transitions, per-kind routable-series counts and
mean detector call durations every second. Timings cover registered detectors or
composed pipelines, excluding outer `MetricPipeline` overhead; legacy calls use `unset`.
`detections.kind_emissions` adds kind attribution after baseline/muting/dedup;
existing `detections.detector_emissions` tags stay unchanged. Pending transition
and timing counts clear on analysis reset.

### Non-blocking ingestion

Handles do non-blocking sends to separate metric and log queues, each buffered
with 1,000 observations (2,000 slots total). If a queue is full, only that
telemetry kind is dropped and counted in Observer telemetry. One dispatch goroutine consumes both queues
and owns engine processing; FIFO order is preserved within each queue, but there
is no shared ordering across metrics and logs. Flush waits for both queues.
Analysis never back-pressures data ingestion.
The agent-internal log tap likewise uses a bounded non-blocking handoff before
performing processing rules, rate limiting, allocation, and `ObserveLog` work,
so it does not run those operations under the global Agent logger lock.

### Metric ingestion gate

When `anomaly_detection.metrics.enabled=false`, handles wrap with
`metricDropHandle` so external metrics are dropped at the edge. `ObserveLog`
still passes through; log-derived virtual metrics produced inside the engine
are unaffected.

### Hot-path telemetry

Never call Prometheus `CounterVec`/`GaugeVec` methods (`Add`, `Inc`, `Set`) on
per-observation hot paths. Batch through `telemetryBatcher` in `impl/telemetry.go`
with lazy `WithValues(...)` resolution, keep `engineBatch` (under `replayMu`)
separate from `run()`'s `batch`, and use `*Direct` helpers in sync replay methods.

### Tag ownership and host identity

Metrics-pipeline tags enter the observer as immutable `tagset.CompositeTags`.
Core observer paths (ingestion, filtering, storage, detectors, and
correlators) retain and iterate that view; they must not flatten, sort, or
copy it. Materialize a `[]string` only at an external serialization boundary
such as a JSON, event, Parquet, or testbench DTO.

Storage uses a bounded, reference-counted composite-tag interner on new-series
insertion only. It fingerprints tags as unordered, duplicate-insensitive sets
and collision-checks views without flattening them. Existing-series writes must
not hash or inspect tags; eviction releases the interner reference.

Raw `LogView.Tags()` remains a `[]string`. Its backing storage must stay
immutable, so raw-log ingestion retains it directly and derived metric paths
wrap it in a composite view.

### Correlator-owned deduplication (`correlationEmitter`)

All correlation event deduplication lives **inside each correlator**, not in reporters.
`correlationEmitter` (`impl/correlation_emitter.go`) is a shared helper embedded in
every non-scorer correlator (`TimeCluster`). It tracks
first-seen / recurrence state and produces `CorrelatorEventCorrelationDetected` events
via `PendingEvents()`. The engine collects pending events after each `Advance` call and
forwards them to reporters via `ReportOutput.CorrelatorEvents`.

**Recurrence rule:** a pattern that leaves the active set (evicted, timeout) is
removed from the seen-set, so it re-fires on the next occurrence. This means
`CorrelationDetected` fires at most once per active episode, and once more each time
the pattern vanishes and comes back.

**Usage in a correlator:**

```go
// 1. In Advance — observe BEFORE evicting so batch-evicted clusters still emit.
e.emitter.observe(e.ActiveCorrelations(), dataTime)
// 2. In PendingEvents — drain and return.
return e.emitter.drain()
// 3. In Reset — clear emitter state alongside correlator state.
e.emitter.reset()
```

The scorer uses a different path (`EpisodeStarted` / `EpisodeEnded` events) and does
not embed a `correlationEmitter`.

### Detector-output deduplication vs replay history

Every detector output must set `Anomaly.SourceRef` to its storage series and
aggregate, including anomalies from log-derived metrics. The engine discards
outputs without a reference. Display names are not deduplication identities.
The standalone scorer can also accept inputs without storage references.

The engine deduplicates detector outputs across advances before feeding them to
correlators. Live mode keeps only a fixed-size dedup cache;
it does not retain full raw anomalies because reporters receive advance-local
anomalies and correlator events directly. `StorageConfig.TrackAnomalyHistory` is
false by default and is enabled only by testbench/replay configuration so
`StateView.Anomalies` can display the complete finite replay. Do not couple a new
production consumer to raw anomaly history; add an explicitly bounded diagnostic
surface if that use case emerges. Route every storage-series removal through the
engine cleanup path so ref-backed dedup entries are removed too; dedup eviction is
reported by `observer.anomaly_dedup.evicted{reason}`.

Metric anomalies retain their `SeriesDescriptor` for source identity and output
metadata, but carry no title or description. Detectors capture scalar evidence
in `AnomalyDebugInfo`; output consumers call `observer/def.FormatAnomaly` only
after deciding to render text. The dedup key uses the source ref, aggregate,
detector name, and timestamp. Do not format text in detection,
scoring, or deduplication.

### Effective configuration

`DebugView.GetEffectiveConfig()` (`impl/effective_config.go`) snapshots the
resolved, post-normalization observer configuration for testbench
reproducibility.

- Catalog components with tunable parameters must implement `effectiveConfig() any`.
- New top-level engine/pipeline/subsystem configs (outside the catalog) must be
  wired into `EffectiveObserverConfig` and `buildEffectiveObserverConfig`.
- Changes to `StablePipelineConfig` or `LinearPipelineConfig` must update their
  `effectiveConfig()` methods and round-trip tests in `impl/effective_config_test.go`.
- Keep `EffectiveConfig`, `TestbenchParamsFile`, and `ReplayParams` in
  `internal/anomalydetection/testbench/bench/params.go` in sync with
  `EffectiveObserverConfig` (enforced by `TestEffectiveConfig_ObserverSchemaParity`)
  so headless `effective_config` output round-trips through `--config`.

## Common Pitfalls

1. **Don't call engine methods from multiple goroutines.** The engine assumes
   single-threaded advance.

2. **Event sinks must not block.** `emit()` is synchronous; a blocking sink
   stalls the entire ingestion loop.

3. **Detectors must not mutate storage.** They receive `StorageReader`
   (read-only). Violating this breaks deterministic replay.

4. **Extractor names must be unique.** The name is the storage namespace for
   derived metrics. Duplicates cause silent data collision.

5. **Agent internal logs are not logssource.** The internal tap is wired in
   `impl/observer.go`, gated by `anomaly_detection.logs.internal.*`.

6. **`Dispatcher.Advance`/`Reset` are scorer-owned, single-writer.** Only the
   `anomalyScorer` that owns a given `Dispatcher` instance should call
   `Advance`/`Reset` on it. The dispatcher is intentionally lock-free: its
   single listener is fixed before the scorer publishes the dispatcher, and the
   scorer never calls `Advance`/`Reset` concurrently with itself. Listener
   callbacks run synchronously on whichever goroutine calls `Advance`, with no
   panic recovery or timeout — a slow or panicking subscriber affects the
   scorer's own tick.

## Testing

```bash
dda inv test --targets=./comp/anomalydetection/observer/...
dda inv test --targets=./comp/anomalydetection/observer/impl/ --test-args="-test.run=^$ -test.bench=."
```

**Testbench** (algorithm iteration + scenario replay):

```bash
dda inv anomalydetection.build-testbench
dda inv anomalydetection.launch-testbench

# The testbench has no Bazel targets yet; use the legacy task and include
# the testbench reporter build tag through extra args.
dda inv test-legacy --module=internal/anomalydetection/testbench --targets=./bench --extra-args='-tags=python,anomalydetectiontestbench,test'

# Headless logs-only smoke test for one detector. The testbench-only
# passthrough adapter serializes raw anomalies as anomaly_periods.
bin/anomalydetection-testbench \
  --headless <scenario> \
  --scenarios-dir ./comp/anomalydetection/observer/scenarios \
  --output /tmp/observer-smoke.json \
  --only <detector>,passthrough \
  --logs-only --verbose
```

Reads scenarios from `observer/scenarios/`. See
`internal/anomalydetection/testbench/README.md`.
