# Health Platform — Developer Guide

## Issue identity fields

Every health issue has four identity fields. Follow these rules when adding a new issue module.

### `id`

- **Format**: kebab-case — lowercase letters, digits, and hyphens only
- **Scope**: unique per issue *instance* — used as the store map key
- **Variadic**: yes — callers may append a suffix to distinguish instances of the same type (e.g. `"ad-annotation:default/my-pod"`), or a hashed suffix when the distinguishing value isn't human-readable, as `invalidconfig` does with `"invalid-config:" + fnv64a(hostname + configPath)`. Prefer a 64-bit (or wider) digest over 32-bit for this — at 32 bits, fleets of ~10k+ distinct instances have a non-negligible birthday-collision chance, which can silently re-collapse the very instances the suffix exists to distinguish.
- **Examples**: `"invalid-config"`, `"rofs-permissions"`, `"docker-socket-permissions"`

### `issue_name` (`IssueName`)

- **Format**: Title Case — starts with an uppercase letter, followed by letters, digits, spaces, or hyphens
- **Scope**: stable per issue *type* — used as the registry lookup key and for aggregating all instances of the same issue type in the UI
- **Variadic**: no — must be a static constant, identical for every instance of the same issue type
- **Examples**: `"Read-Only Filesystem Error"`, `"Invalid Config"`, `"Autodiscovery Misconfiguration"`

> The registry panics at startup if `IssueName()` does not match `^[A-Z][a-zA-Z0-9 -]*$`.

### `issue_type` (`IssueType`)

- **Format**: `issue_name` lowercased with spaces replaced by underscores (hyphens are preserved) — e.g. `"Check Execution Failure"` → `"check_execution_failure"`
- **Scope**: stable per issue *type*, same scope as `issue_name` — a machine-friendly key for grouping/filtering in the backend
- **Caller-set, not derived**: the agent never computes this at runtime — that would duplicate logic the backend already owns. Each module exports a `const IssueType` next to `IssueName` (same lowercasing/underscore rule, written by hand) and sets it explicitly in `BuildIssue`, exactly like `IssueName`. `store.ReportIssue` passes it through unmodified.
- **Examples**: `"check_execution_failure"`, `"invalid_config"`, `"read-only_filesystem_error"`

### `title`

- **Format**: human-readable sentence, Title Case preferred
- **Scope**: specific to the issue *instance* — should surface the most actionable piece of context (affected entity, path, directory, check name, …)
- **Variadic**: yes — embed the instance-specific value directly in the string
- **Examples**: `"Docker log tailing disabled for '/var/lib/docker'"`, `"Autodiscovery Misconfiguration on 'default/my-pod'"`, `"Agent cannot write to: /var/lib/datadog-agent"`

> Static titles are acceptable only when there is genuinely no instance-specific value to embed (e.g. singleton issues like `"Admission Controller Unreachable"`).

## Issue lifecycle state

Issues have two canonical states defined in the `IssueState` proto enum:

| Value | Name | Meaning |
|---|---|---|
| `4` | `ISSUE_STATE_ACTIVE` | Issue is currently present |
| `3` | `ISSUE_STATE_RESOLVED` | Issue has been resolved |

The enum also retains three deprecated values for wire compatibility with older agents:
`UNSPECIFIED=0`, `NEW=1`, `ONGOING=2` — consumers must treat all three as equivalent to `ACTIVE`.
`RESOLVED=3` is unchanged from the original enum so agents that pre-date this simplification are handled transparently.

The state machine in the store (`store/impl/store.go`):
- Any `ReportIssue` call sets or keeps the issue `ACTIVE` and updates `LastSeen`.
- `ResolveIssue` transitions to `RESOLVED` and sets `ResolvedAt`.
- `ReconcileIssues(owner, issues, resolveOmitted)` reports issues for an owner and, with `resolveOmitted` after restore, resolves its omitted active or pending issues.
- A resolved issue that is reported again resets to `ACTIVE` with a fresh `FirstSeen`.

These calls never block their caller, since the store cannot know which callers are on a critical
path (Autodiscovery reports while holding its config lock). They validate their input, record the
change and return; a single worker applies the pending changes later, so a query made right after a
call may not reflect it yet. Each issue has at most one pending change, and later calls on it fold
into it (`store/impl/pending.go`): a report replaces a pending report, a resolution replaces a pending
report (a new issue reported then resolved is never stored), and a report replaces a pending
resolution, which is never notified: an active issue resolved then reported again is just updated.
Issues' pending changes apply in the order of their first one.

Changes to issues the store holds or has pending, resolutions included, are never dropped while the
store runs, so a busy reporter can't leave an issue active. Only reports of new issues add to the
store, so only they are bounded: 100 pending per `IssueType` by default, and 3000 in total (about
8 MiB with typical payloads), so that a reporter flooding the store with new issues can't crowd out
the others. Every issue of a type counts against its bound, whatever its ID: an integration reporting
one issue per instance, each with its own ID, shares one bound. Issues reported without an
`IssueType` share one bound too. Most reporters have a handful of distinct issues per host. One whose
issues grow with the workload, such as one per pod, declares a higher bound for its `IssueType` in a
`NewIssueLimits` map, keyed by issue type, which the bundle provides to the store's
`health_platform_new_issue_limits` fx group (the highest limit wins when several maps set one type):
Autodiscovery's two issue types have 1000. A report under another `IssueName` than the issue's
counts as new, as it starts a new lifecycle, unless a later report before it applies is back to the
issue's `IssueName`. As each issue has one pending change, pending updates are bounded by the active
issues; once the worker took a change, though, a later report of the same issue no longer folds into
it, so a stalled worker can apply and log both. Once the store restored its saved issues, it knows
every issue it holds: a resolution of an unknown issue, which it neither holds, nor has pending, nor
resolved within the last day, changes nothing, so it is accepted and dropped. Before restore, it
can't tell a saved issue from an unknown one, so such resolutions wait for restore, which drops
those of issues it didn't restore, with the report of a new issue they replaced, before the worker
starts. While waiting, they have a bound of their own, 1000, so that new issues can't crowd them out;
one that replaces a pending report counts against the report's issue type limit instead. A repeated pending resolution adds nothing.
Retrying the resolution of an issue resolved within the last day, to recover a lost notification,
isn't bounded, and sends the resolution again. Egress, which sends resolutions to
the intake, only learns of them through that notification: one lost while egress is busy leaves the
intake to expire the issue on its own TTL, but the store has dropped it and stops reporting it. A
change counts against its
bound until the worker applied it. A change over those bounds, or any change made while the
store is stopping, is dropped and counted in the `health_platform.operations_dropped` telemetry
counter, the store logs a warning, and `ReportIssue` or `ResolveIssue` returns `ErrQueueFull`:
`ResolveIssue` only while stopping, or, before restore, for a resolution of an unknown issue once its
bound is full. Nothing retries a dropped change: remote reporters get `RESOURCE_EXHAUSTED` from the
`ReportHealthIssue` and `ResolveHealthIssue` RPCs, and the Python `report_issue` and `resolve_issue`
bindings return normally. Lifecycle state is saved at
most every 10 seconds, only when it changed, and once more on shutdown.

On-disk state uses human-readable strings (`"active"`, `"resolved"`). The store accepts `"new"` and `"ongoing"` as legacy aliases for `"active"` when reading persistence files written by older agent versions (schema v2).

Persistence depends on the process and environment:

- Non-Kubernetes Agents use the local `issues.json` file. Kubernetes Agents can opt in with `health_platform.persist_on_kubernetes: true` and a durable `run_path` volume.
- With `health_platform.persist_remotely_on_kubernetes: true`, Kubernetes node Agents and Cluster Agents restore active issues from `https://api.<site>` using `api_key`. Requests use the DaemonSet UID (`agent_type=node`) or cluster UUID (`agent_type=cluster`); returned issue IDs match Agent issue IDs directly. Standard proxy settings apply; `dd_url` does not. Existing Health Platform egress continues to send updates.
- Remote restoration takes precedence over local persistence. It is disabled for Cluster Check Runners, one-shot commands, missing API keys, the local FIPS proxy, and disabled TLS certificate verification.
- Kubernetes persistence is disabled by default.

## Issue metadata during migration

`extra` is frozen. Keep sending it exactly as before, including `impact`, `deployment_id` and
`cluster_id` when present. Existing readers continue to use it. On `GetIssue` and `GetAllIssues`,
the store copies the impact string to `impact` if unset. For issues without a `metadata` case,
it copies the remaining fields (excluding impact and both IDs) to `attributes` on read
only. An empty remainder produces no case. Python and gRPC reporters need no changes.

Use a typed case when consumers need a stable schema for issue-specific fields. Set it alongside
`Extra` in the builder and preserve all issue-specific information. The JSON key is the case name
directly on the issue: `autodiscovery_error` for annotations and templates, `socket_access` for
Docker and GPU PodResources, or `invalid_config` for Agent and system-probe configuration.
Log rotation and DogStatsD client drops still use `attributes`.

## Cluster-wide issue collapse (`deployment_id`)

The backend dedups issues by `id` alone, ignoring hostname. By default this means every issue module
scopes its `id` per host (e.g. `fnv64a(hostname + templateIdentity)`), so a problem affecting `N`
node agents in a Kubernetes cluster produces `N` separate issues.

When a problem is actually caused by a template the cluster *distributed* to every node agent (a bad
cluster check, a cluster-distributed config file, a broken operator-rendered `datadog.yaml`), scoping
by hostname is wrong: it hides that the issue is shared and points remediation at one node instead of
the shared source. `comp/healthplatform/issueregistry/utils/selfident.SelfIdent` exists for this case:

- `SelfIdent.DeploymentID()` resolves the UID of the Kubernetes DaemonSet that owns the agent's own
  pod (via workloadmeta), cached for the process lifetime. Empty when not running under a DaemonSet
  (non-Kubernetes, or no DaemonSet owner).
- `SelfIdent.IssueDiscriminator()` returns `DeploymentID()`, or `""` when no DaemonSet owns this
  agent. It deliberately does *not* invent a per-host id, so that it behaves identically to the no-op
  build (see below).
- `issues.IssueDiscriminator(selfIdent, hostID)` is the function callers actually use: it takes
  `SelfIdent.IssueDiscriminator()` when non-empty, else `hostID`, else `os.Hostname()`. All agents
  owned by the same DaemonSet therefore compute the same discriminator, so `id`s built from it
  collapse into one backend issue instead of one per host; every other agent keeps per-host
  behavior. It tolerates a nil `selfIdent` from direct callers, including tests.
- `healthplatformstore.Component.IssueDiscriminator(hostID)` (implemented in `store/impl`) delegates
  to that function with a process-shared `SelfIdent`, for Path-B reporters that hold the store
  component. Path-A modules that don't (`invalidconfig`, `invalidsysprobeconfig`) call it directly
  with the shared `*selfident.SelfIdent` injected into their constructors. `bundle.go` provides
  this instance once with `fx.Provide(newSelfIdent)` and optional workloadmeta. The store retains
  its separate cached instance; both resolve the same deterministic value.
- **`selfident` is behind the `kubeapiserver` build tag.** `selfident_noop.go` provides the same API
  returning `""` everywhere for flavors built without it — the iot and heroku agents,
  `cluster-agent-cloudfoundry`, and `serverless-init`. None of them can run as a Kubernetes
  DaemonSet, and every binary that both wires this bundle and can (`cmd/agent` base flavor,
  `cmd/cluster-agent`) has the tag. This keeps the resolver, and its retry loop, out of binaries
  where it could never succeed — `env.IsFeaturePresent(env.Kubernetes)` is not tag-gated, so a
  package-installed agent on a Kubernetes node would otherwise retry a lookup that cannot resolve
  without the kubelet workloadmeta collector. It also matters for the iot static quality gate, which
  has almost no headroom. If you add anything to `selfident`, keep both variants in sync.
- `cluster_id` (`SelfIdent.ClusterID()`) rides along in issue `Extra`/`Tags` for UI identification
  only — it is never part of the `id` itself. Unlike `DeploymentID()`, it resolves in a background
  goroutine and returns `""` until resolved: `clustername.GetClusterID()` usually requires a
  synchronous HTTP call to the Cluster Agent (`DD_ORCHESTRATOR_CLUSTER_ID` is not set by current
  Helm chart/Operator deployments), and `cluster_id` is best-effort metadata that must never block
  issue reporting on Cluster Agent availability.
- Egress and flares build the report's host section with `store.HostInfo(hostname)`. `resource_type`
  and `resource_id` wait for the ID they need, as issue ids do, so the first reports after a restart
  are not filed under the host. The `deployment_id` and `cluster_id` fields never wait: they are
  empty until resolved.
- The store stamps `deployment_id`/`cluster_id` into issue `Extra`/`Tags` only once `SelfIdent` has
  resolved them (`DeploymentIDNonBlocking()`/`ClusterIDNonBlocking()`), and never waits for them.
  `GetAllIssues` and `GetIssue` stamp them again on returned copies, so an issue stored before they resolved
  carries them on the next egress send without being reported again; the stored issue itself is
  unchanged until its next report.

**When adding or scoping a new module's `id`:** use `issues.IssueDiscriminator` instead of a bare
hostname/host ID whenever the module's failure mode can plausibly originate from a cluster-distributed
template (config validation, cluster check load/exec failures). Keep using a bare per-host id for
failures that are inherently host-local (e.g. filesystem permissions, local Docker socket access).

**Shared-resolution caveat:** because a collapsed `id` omits hostname, the first agent to recover
calls `ResolveIssue` with that same `id` and clears the issue for every other node still affected —
correct when the fix is genuinely shared, but it can flap if only some agents recover. Per-agent
affected-count is a backend follow-up, not handled by the agent today. Document this caveat at every
`ResolveIssue` call site for a collapsed issue.

## Telemetry

The `checks` COAT profile sends this `health_platform` metric every 900 seconds:

| Metric | Tags | Meaning |
|---|---|---|
| `active_issues` | `issue_type`, `severity` | Gauge of active issue instances, including restored issues |

The exported metric uses the caller-defined proto `IssueType` identifier, not the legacy display-name key in `issuesByName` / `PersistedIssue.IssueType`. Issues reported without an `IssueType` are tagged `issue_type:unknown`.

The gauge counts active persisted instances by proto type and severity, including an empty type for older restored records or unregistered issues. `severity` uses the `IssueSeverity` enum names (for example `ISSUE_SEVERITY_HIGH`); issues reported without a severity are tagged `ISSUE_SEVERITY_UNSPECIFIED`, and so are records restored from state written before severity was persisted and issues restored from the Agent Health API (`persist_remotely_on_kubernetes`), whose response has no severity, until their check reports them again. Re-reporting an instance moves its count to its current proto type and severity.

COAT excludes zero-valued metrics, so resolved types with an active count of zero are omitted.

## Current issues

| Package | `id` | `issue_name` | `issue_type` | `title` | `id` scoping |
|---|---|---|---|---|---|
| `admisconfig` (annotation) | set by caller | `Autodiscovery Annotation Misconfiguration` | `autodiscovery_annotation_misconfiguration` | `"<subtype> Misconfiguration on '<entityName>'"` | hostname-free (already collapses) |
| `admisconfig` (template) | set by caller | `Autodiscovery Template Resolution Error` | `autodiscovery_template_resolution_error` | `"Autodiscovery Template Resolution Error on '<entityName>'"` | hostname-free (already collapses) |
| `invalidconfig` | `invalid-config:<digest>` | `Invalid Config` | `invalid_config` | `"Datadog Agent Configuration Has <N> Schema Violation(s) in <filename>"` | `IssueDiscriminator` (cluster-collapsible) |
| `invalidsysprobeconfig` | `invalid-system-probe-config:<digest>` | `Invalid System-Probe Config` | `invalid_system-probe_config` | `"Found <N> configuration error(s) in <filename>"` (or `"Found <N> error(s) in the system-probe configuration"` when no filename is known) | `IssueDiscriminator` (cluster-collapsible) |
| `rofspermissions` | `rofs-permissions` | `Read-Only Filesystem Error` | `read-only_filesystem_error` | `"Agent cannot write to: <directories>"` | per-host (host-local failure) |
| `admissionprobe` | `admission-controller-connectivity-failure` | `Admission Controller Unreachable` | `admission_controller_unreachable` | `"Admission Controller Unreachable"` | singleton |
| `docker` | `docker-socket-permissions:<digest>` | `Docker Socket Permission` | `docker_socket_permission` | `"Docker socket permission denied at '<socketPaths>'"` | per host + affected-socket set |
| `docker` | `docker-socket-unavailable:<digest>` | `Docker Socket Unavailable` | `docker_socket_unavailable` | `"Docker socket unavailable at '<socketPaths>'"` | per host + affected-socket set |
| `missedbytes` | `log-data-lost-after-rotation:<digest>` | `Log Data Lost After Rotation` | `log_data_lost_after_rotation` | `"Lost <bytes> of logs from <N> sources in the last 24 hours"`, or `"from source <name>"` when one source and service account for all of it | per-host (host-local failure) |
| `missingclcrunners` | `missing-cluster-check-runners:<cluster_id>` | `Missing Cluster Check Runners` | `missing_cluster_check_runners` | `"Missing Cluster Check Runners"` | per cluster (`ResourceID`), identical across Cluster Agent replicas |

## Adding a new issue module

1. Pick an `id`: kebab-case, unique across all modules.
2. Pick an `issue_name`: Title Case, describes the *class* of issue (not a specific instance).
3. Derive `issue_type` by hand from `issue_name`: lowercase it and replace spaces with underscores (keep hyphens as-is).
4. Export all three as constants in `module.go`:
   ```go
   const (
       IssueName = "My New Issue"          // Title Case, stable
       IssueType = "my_new_issue"          // IssueName lowercased, spaces -> underscores
       IssueID   = "my-new-issue"          // kebab-case, unique
   )
   ```
5. In `BuildIssue`, set both `IssueName` and `IssueType` to the fixed constants, and set `Title` to a string that embeds the instance-specific value from `context`.
6. Add `Requires` embedding `compdef.In` with only the dependencies your constructor needs (omit it for a zero-argument constructor), and `Provides` embedding `compdef.Out` with a direct `issues.Module` field tagged `group:"healthplatform_issue"`.
7. Expose `Module() fxutil.Module` using `fxutil.Component(fxutil.ProvideComponentConstructor(newModule))`, then add the package's `Module()` to `bundle.go`.
8. Return an empty `Provides` to opt out at construction time; the registry filters nil group members. Config is available in the constructor, so environment and config gates are supported. Keep gates inside check functions when stale issues still need resolution.
9. For a build-tagged module, expose an empty `Module()` with the opposite tag so the bundle can include it unconditionally.

## Remote health reports

The Remote Agent Registry (RaR) contributes a `remotehealth.Provider` through the `healthplatform_remote_provider` fx group for on-demand health queries; it does not cache reports or schedule health polls. The health platform's `remotehealth` component polls providers in that group every `health_platform.remote_poll_interval` (30s by default; non-positive values use 30s), when at least one provider has a non-nil `Collect` and the health store, issue registry and hostname are available and both `remote_agent.registry.enabled` and `health_platform.enabled` are enabled.

It builds each report from the Core's registered template for its issue name, adds report tags, and assigns `issues.RemoteIssueID(template.IDPrefix(), flavor, host)`, formatted as `<prefix>:remote-<flavor>:<16-hex host hash>` and distinct from the GPU check's local ID. Templates without `IDPrefix()` can't be reported remotely. RaR drops results from sessions no longer registered under the same flavor and folds the remaining results into one snapshot per flavor. Remotehealth aggregates snapshots with the same owner across providers; the store holds ownership per `remotehealth:<flavor>` through `ReconcileIssues(owner, issues, true)`, resolving only that owner’s omitted active or pending issues; the reconcile owner is persisted with the issue in local state. If any session or issue build fails, the poll passes `resolveOmitted=false` to retain ownership without resolving omitted issues. Short registration gaps preserve issues, and refused reports retain existing ownership. Owners absent from snapshots for more than ten poll intervals (5 minutes by default) have their owned issues resolved.

Polling starts with the component lifecycle; shutdown cancels and waits for an in-flight poll. Binaries without a callable provider do not poll.

The GPU check preserves remote issues when resolving its local issues. With the registry disabled, system-probe's internal GPU sub-states are not reported; Core still reports failures it can observe directly.
