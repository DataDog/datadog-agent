# Agent Telemetry (COAT) — component guide

`comp/core/agenttelemetry` is the component behind **COAT** (Continuous Observability
of Agent Telemetry). It does **not** create metrics. It *selects* a subset of metrics
already registered through the telemetry component (`comp/core/telemetry`), aggregates them,
and flushes them on a schedule to the internal agent-telemetry intake (the COAT org, not the
customer org).

> **Enabled by default, with exceptions.** `agent_telemetry.enabled` defaults to `true`, but
> COAT is force-disabled on FIPS builds and GovCloud/fed sites (`IsAgentTelemetryEnabled`,
> `pkg/config/utils/telemetry.go`). A new metric won't flow there regardless of the profile.

> **One COAT instance per process.** The core agent, cluster-agent, and system-probe each run
> their own agenttelemetry over their own telemetry registry, and each stamps its own
> `emitter` (`agent`, `cluster-agent`, …). The same embedded profiles are shared across all of
> them, so a profile entry only collects in a process whose registry actually holds that
> metric. (The core-agent registry does import *selected* remote-agent metrics via a
> collector; a forwarded metric may also need its producer's telemetry allowlist updated.)

- Metric/event selection + schedules: `impl/defaultProfiles.yaml` (hand-edited, `//go:embed`)
- Config schema + authoritative field docs: `impl/config.go`
- Payload build + diagnose endpoint: `impl/agenttelemetry.go`
- Component interface: `def/component.go`

## What a profile is
A **profile** is a named group of metrics (and optionally events) in `defaultProfiles.yaml`
that are selected, tag-filtered, and shipped together on one `schedule`. Every metric in a
profile is collected in the same scheduled run and lands in one payload stamped with a single
`EventTime` (sender.go) — so metrics in the same profile share a timestamp, which is what lets
them be correlated downstream. Profiles that happen to declare an identical schedule are
collected together in the same run. Grouping related metrics into one profile is therefore a
deliberate choice, not just organizational tidiness.

## Adding a new COAT metric

### Prerequisite (only if the metric doesn't exist yet)
COAT can only select metrics already present in a process's telemetry registry. If yours
already exists and is compliant, skip this and go straight to step 1.

> **Eligibility is about the registry, not a directory.** The metric's code can live anywhere
> in the repo; what matters is that it lands in the telemetry component's registry. COAT's only
> source is `telComp.Gather()`, which reads that single shared Prometheus registry — populated
> by the component constructors (`NewGauge`/`NewCounter`/`NewHistogram`, plus anything added
> via `RegisterCollector`). A metric built on its own `prometheus.Registry`, an ad-hoc
> variable/expvar, or emitted only via logs never lands there, so COAT cannot select it no
> matter what `defaultProfiles.yaml` says. (And per the per-process note above, it must be in
> the registry of the process that runs COAT for that profile.)

Otherwise, create it first and make it compliant before it can go into the default profiles:

1. Register it through the telemetry component (`comp/core/telemetry`) with `NewGauge`,
   `NewCounter`, `NewHistogram`, … (only gauge/counter/histogram types are collected).
2. Name it `<subsystem>.<name>` (subsystem = first arg, name = second arg).
3. `Options.NoDoubleUnderscoreSep` is **not needed** — the matcher collapses the first `__`
   and tolerates names registered with or without it. Prefer the default separator, especially
   for nested subsystems (see the gotcha below), where only the standard `__` matches reliably.
4. Choose a tag set that is safe to collect (no customer data / PII — see "Allowlist tags"
   below). A metric is only eligible for the default profiles once it is compliant.

> **Name-matching rules.** The YAML `name` must split into **exactly two** parts on `.`
> (`a.b`) — zero or ≥2 dots is a compile error that disables the whole component. At match
> time the runtime does `strings.Replace(promName, "__", "_", 1)` — it collapses only the
> **first** `__` to a single `_` (not to a `.`), and the YAML `a.b` is compiled to the lookup
> key `a_b`.
>
> **Nested-subsystem gotcha.** Because only the first `__` is collapsed, a metric with
> subsystem `gpu__collectors`, name `created` (Prometheus `gpu__collectors__created`) must be
> written `gpu.collectors__created` in the YAML — keep the second `__`. See the `gpu` profile
> for a live example.

### 1. Add the metric to a profile in `defaultProfiles.yaml`

```yaml
- name: checks
  metric:
    exclude:
      zero_metric: true      # drop zero-valued series
    metrics:
      - name: your_group.your_metric
        preserve_tags:
          - some_tag
```

**First, check for a matching profile.** Profiles are scoped by functional area (`checks`,
`logs-and-metrics`, `intake-routing`, `gpu`, `par-phone-home`, …). Scan the existing profiles
in `defaultProfiles.yaml` and see whether one already covers this metric's domain.

- **A profile matches the scope →** don't assume it's the right home. Show the requester that
  profile's `schedule` (its `start_after` / `period`) and ask whether that cadence fits their
  metric. If yes, add the metric there. If no, that's a signal to create a new profile (or,
  rarely and only with buy-in, to revisit the shared profile's cadence — which affects every
  metric already in it).
- **No profile matches →** create a new one with its own `schedule`, and confirm the cadence
  (default vs. special — see step 4) with the requester before writing it.

> **Never pick the profile or the cadence silently.** Which profile a metric lands in and on
> what schedule are deliberate choices. Drive both from the requester's answer to the
> scope/cadence questions above.

### 2. Allowlist tags with `preserve_tags` — this is a privacy control
Every series always carries the system tag `emitter`. Every *other* tag is dropped unless
listed:

- Omitted/empty → aggregates by `emitter` alone (all other labels collapsed and summed).
- Listed → a series is kept if it carries **at least one** of the listed labels (any-match,
  not all); a series carrying **none** of them is dropped. Among kept series, only `emitter`
  and the listed labels are emitted.

Only preserve tags that are safe to send. Never preserve tags carrying customer data,
hostnames, container names, or user input. When unsure, leave it off.

- Listing `emitter` itself is a no-op — it's stripped from the list and always emitted anyway.
- `aggregate_tags` — **deprecated** alias. `preserve_tags` only wins when it's **non-empty**:
  an empty or explicit `preserve_tags: []` falls back to `aggregate_tags`, so clearing the
  allowlist while a legacy `aggregate_tags` is still present silently keeps those tags. Delete
  `aggregate_tags` when migrating.
- `aggregate_total: true` — emits an **additional** per-emitter series with a reserved `total`
  tag holding that emitter's count of source series (only those surviving the tag and
  zero-value filters, not every registered series). Preserving a `total` tag while
  `aggregate_total` is on is rejected at compile time.

### 3. Exclude filters (optional)
- `exclude.zero_metric: true` drops zero-valued series (most profiles set this). "Zero" is
  evaluated on the **per-collection delta** after conversion, not the raw cumulative value: a
  counter stuck at 100 contributes a 0 delta and silently disappears; a histogram with no new
  observations likewise drops. Set `false` when a steady value is meaningful.
- `exclude.tags: [status:disabled]` drops series by tag or tag:value (applies to every
  metric in the profile). The `gpu` profile uses this to drop `status:unsupported` /
  `status:disabled`.
- If you include an `exclude:` block it **must** set `zero_metric` or `tags` — an empty
  `exclude:` is a compile error. Omit the block entirely if you need neither.

### 4. Schedule (optional) — default if omitted:

```yaml
schedule:
  start_after: 30     # seconds after agent start
  iterations: 0       # 0 = forever
  period: 900         # 15m between collections
```

> **Don't default silently — confirm with the requester** (see step 1). Cadence depends on
> where the metric lands:
> - **New profile, `schedule` omitted** → the built-in defaults above (`start_after: 30`,
>   `iterations: 0`, `period: 900`). A partial block is filled per field (`start_after: 0` →
>   30, `period: 0` → 900).
> - **Added to an existing profile** → it rides *that profile's* configured schedule, which is
>   not necessarily the default — check the profile before assuming the cadence.
>
> Only set an explicit block once the requester has confirmed a special cadence is actually
> wanted; a custom cadence usually means a new profile rather than changing an existing one
> everyone else rides on.

> ⚠️ **Collecting a new metric from customers requires an agent release.** `defaultProfiles.yaml`
> is compiled into the agent binary (`//go:embed`). Editing it does **not** change what
> already-deployed agents collect — customer telemetry only flows once a release with the change
> ships and customers upgrade. This applies to any change that adds new instrumentation or edits
> the built-in defaults. For local/ad-hoc testing you can set `agent_telemetry.profiles` in
> config, but note it **replaces** the embedded defaults wholesale (it doesn't extend them), so
> an override can select an already-existing metric without an upgrade — and conversely an
> upgrade won't apply new defaults while the override is in place.

### 5. Add the metric name to the backend allowlist (required)

The intake pipeline removes every key in an `agent-metrics` payload's `metrics` map that is not
on a backend allowlist, so a new metric never reaches the COAT org until its name is added
there. The allowlist exists because embedded profiles can't be recalled from deployed agents,
and `agent_telemetry.profiles` lets anyone send arbitrary metric names.

- **Where:** Balto, domain `apm-coat-telemetry-key-filter`, key `coat.metric-allowlist`. The
  value is a JSON array of strings, edited in the Balto UI; no code change or deploy needed.
- **What:** the metric's YAML `name`, exactly as written in `defaultProfiles.yaml` (e.g.
  `checks.runs`, `gpu.collectors__created`). That is also its key in the payload, which you can
  check with `agent diagnose show-metadata agent-telemetry`. A trailing `.*` (e.g. `checks.*`)
  allows a whole group; prefer exact names so a group can't silently grow.
- **When:** before the agent release containing the profile change ships, or the metric is
  silently stripped. Adding it early is harmless.
- **Removing a metric:** deleting it from `defaultProfiles.yaml` only stops agents that upgrade
  to a release without it. Removing it from the allowlist does not stop deployed agents from
  collecting or sending it; the intake discards it after it arrives. If a wildcard entry (e.g.
  `checks.*`) also matches it, narrow or remove that wildcard, or the metric is still kept.
- A payload whose only surviving key is `agent_metadata` is dropped entirely. The list must stay
  non-empty: an empty or invalid value is rejected and the last good list is kept.
- Only `agent-metrics` payloads are filtered; events (below) are not affected.

## Adding an event (not a metric)
Events go through `Component.SendEvent(eventType string, eventPayload []byte) error` (see
`def/component.go`). The call marshals the already-encoded `[]byte` payload into a JSON object
and flushes **synchronously** — events do not honor the profile `schedule`. The
event type is defined by an `events[]` entry under a profile in `defaultProfiles.yaml` (each
entry sets `name` / `request_type` / `payload_key` / `message`); `impl/config.go` only defines
and compiles that schema, it is not a separate registration table.

## Pitfalls
- **Don't edit generated config.** `defaultProfiles.yaml` is hand-edited and embedded; no
  codegen.
- **Error-log flush recursion.** The flush path (`sendLogsBatch → sendPayload`) MUST NOT log
  at Error or above — it re-enters the slog handler and feeds records back into the same
  channel. Enforced by convention only. See the `SubmitErrorLog` doc in `def/component.go`
  and `impl/errortracking_sender.go`.
- **Gazelle.** After adding/renaming `.go` files run
  `bazel run //:gazelle -- comp/core/agenttelemetry` (gazelle recurses into the directory;
  the `/...` Bazel pattern isn't a valid gazelle arg) and commit the `BUILD.bazel` diff.
- **New profile → test counts.** Adding a profile is a YAML-only change (profiles load
  automatically via `parseConfig`/`compileConfig`; no per-profile Go wiring). But `TestRun`
  asserts the exact number of scheduled profiles/schedules, so update those expectations.

## Testing

### Unit tests (`impl/agenttelemetry_test.go`)
Run: `dda inv test --targets=./comp/core/agenttelemetry/...`

The established pattern (see `TestNoTagSpecifiedAggregationCounter`): register a metric on a
mock telemetry registry, build the atel harness with an inline YAML config + a `senderMock` +
a `runnerMock`, drive one run, and assert on the captured `sentMetrics`. Full shape:

```go
c := `
    agent_telemetry:
      enabled: true
      profiles:
        - name: foo
          metric:
            metrics:
              - name: bar.zoo
                preserve_tags: []
`
tel := makeTelMock(t)
counter := tel.NewCounter("bar", "zoo", []string{"tag1", "tag2"}, "")
counter.AddWithTags(10, map[string]string{"tag1": "a1", "tag2": "b1"})
counter.AddWithTags(20, map[string]string{"tag1": "a2", "tag2": "b2"})

s := &senderMock{}
r := newRunnerMock()
a := getTestAtel(t, tel, c, s, nil, r)
require.True(t, a.enabled)

a.start()
r.(*runnerMock).run()

// preserve_tags: [] → one aggregated series, emitter-only
require.Len(t, s.sentMetrics, 1)
require.Len(t, s.sentMetrics[0].metrics, 1)
m := s.sentMetrics[0].metrics[0]
assert.Equal(t, float64(30), m.Counter.GetValue())
assert.Equal(t, map[string]string{"emitter": "agent"}, metricLabels(m))
```

Useful existing coverage to extend / mirror:
- `TestNoTagSpecified*` — aggregation with empty `preserve_tags` (counter/gauge/histogram)
- `TestTagSpecifiedAggregation*` — aggregation that keeps listed tags
- `TestMandatoryEmitter*` — emitter is always injected; totals are per-emitter;
  `preserve_tags` act as user filters
- `TestAggregateTagsAliasBackwardCompat` — deprecated `aggregate_tags` still works
- `compileTestMetric(t, preserveTags, aggregateTotal)` — helper to build a `MetricConfig`

### Verifying a built agent locally

```bash
agent diagnose show-metadata agent-telemetry
```

This command talks to the **running** agent over IPC — it does not run your freshly built
binary by itself. After changing a profile you must rebuild *and restart* the daemon (with
COAT enabled) for the change to show up. The payload is built on demand (and advances counter
deltas), so assert on presence + tags rather than exact values.

### E2E
`test/new-e2e/tests/gpu/gpu_test.go` → `TestCOATMetricsReported` is the reference pattern:
it calls `diagnose show-metadata agent-telemetry`, parses the payload, and asserts the
metric is selected with exactly the expected tag set (e.g. `gpu.collectors__created`). Note:
the payload is built by the **core agent**, so system-probe-only metrics aren't covered by
that path.

## Before marking the PR ready: file an ASUP card (required)

Every new COAT metric must be tracked on the fleet-automation **ASUP** board:
<https://datadoghq.atlassian.net/jira/software/projects/ASUP/boards/8889>. Create and fill in
the card **before you take the PR out of draft** (i.e. before marking it ready for review),
not after merge — it is the governance/review record, not optional paperwork. Open the draft
PR first so you can link it on the card, then complete the card as the gate to marking the PR
ready.

- **Issue type:** Story (Task is also accepted).
- **Summary:** `COAT: <metric.name>` (list all names if the PR adds several, e.g.
  `COAT: forwarder.http_errors and forwarder.errors`).
- **Workflow columns:** `To Do` → `Metric Implemented` (PR merged) → `Metric Submitted`
  (metric confirmed flowing in the COAT org). Move the card as you progress.

Fill the card **description** with both of these:

**1. Submission checklist**
1. Added the metric(s) to documentation — a PR against `DataDog/documentation` (the
   *Telemetry collection* table under `data_security/agent`).
2. Validated the metric's `utility`, `value`, and `semantics` against the use cases.
3. Completed the specification table (below).
4. Linked the `datadog-agent` PR(s) that add the metric.
5. Added the metric name(s) to the Balto allowlist (step 5 above).
6. *(post-deploy follow-up)* Verified the metric shows up in the COAT org
   (<https://ddcoat.datadoghq.com/>). This can't be done before merge — a built agent has to
   ship and report first, so it's the gate for the final `Metric Submitted` column, not the
   pre-draft check. Items 1–5 are what must be done before taking the PR out of draft.

**2. Specification table** — grouped as:
- **Payload:** reconfirmed date, registered name, description, type (gauge/counter/…), tag
  list (and which tags COAT keeps), emission frequency (profile + period).
- **Owner(s):** team, contact.
- **Deployment:** Agent version + date added/released, approximate agent count.
- **Usage:** use cases, and any dashboards / monitors / ddcoat queries.
- **Removed or Changed:** version/date and reason (only if applicable).

See [`ASUP-98`](https://datadoghq.atlassian.net/browse/ASUP-98) (`config.schema_violations`)
for a complete, well-formed example.
