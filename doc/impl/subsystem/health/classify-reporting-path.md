# Classify a health issue's reporting path

Run this discovery command from the datadog-agent repository root to determine
how source code detects and reports an Agent health issue:

```bash
dda inv healthplatform.classify --issue=docker_socket_permission --format=json
dda inv healthplatform.classify --issue=admission_controller_unreachable --format=json
dda inv healthplatform.classify --path=pkg/collector/corechecks/gpu/gpu.go --format=json
```

The command requires `dda` and Go. It uses a temporary, standard-library Go AST
parser to inspect source; it does not build or run Agent code. All implementation
lives in developer tooling, so there is no Agent binary footprint.

`--issue` accepts an issue's display name, type, or ID prefix, matching exact
identities before case-insensitive partial matches. `--path` selects candidates
with evidence in a repository file or directory. Combining them intersects the
filters. Multiple matching identities remain separate candidates. JSON mode
writes one JSON document to stdout; redirect it to preserve the investigation:

```bash
dda inv healthplatform.classify --issue=docker_socket_permission --format=json > /tmp/docker-reporting-path.json
```

## Three independent dimensions

| Dimension | Values | Evidence required |
| --- | --- | --- |
| Mechanism | `health_check`, `component_invoke`, `mixed`, `unknown` | Runner invocation of a `HealthCheckFunc`, a direct report call, both, or an unresolved path |
| Trigger | `startup`, `scheduler`, `collector_exec`, `component_event_timer`, `external`, `unknown` | The caller that actually initiates detection |
| Transport | `in_process`, `python_cgo`, `remote_grpc`, `unknown` | The route from the producer to the local store, if established |

`Issue.Source` identifies a component. It does not identify a reporting mechanism,
an execution trigger, or a transport. In particular, a recurring collector check
or component timer can report directly without using the health-platform runner.

## Read the artifact

The version 1 document includes:

| Field | Meaning |
| --- | --- |
| `schema_version` | Artifact contract version; currently `1` |
| `revision` | Checkout commit and whether the working tree is dirty |
| `build` | Analysis mode and whether build constraints were evaluated |
| `query` | Requested identity and/or path |
| `status` | `matched`, `ambiguous`, or `unknown` |
| `candidates` | Separate identity records with their reporting paths |
| `unresolved` | Gaps that prevent a stronger conclusion |

Each candidate includes `identity` (name, type, ID prefix, package, and scope
expressions), `mechanism`, `triggers`, `transports`, and `paths`. Path records link
the detection predicate, payload builder, report call, resolution, registration,
wiring, and config gates to evidence. Evidence includes `file`, `symbol`, `line`,
and a `file:symbol:line` reference. `build_constraints` and `unresolved` preserve
conditions and missing links rather than silently selecting a convenient path.

Read evidence annotations as part of the claim: `basis` distinguishes related
source from an established dependency, and `polarity` distinguishes a condition
from its inverse. Configuration gate roles distinguish a `branch_predicate`
from `store_activation`. A gate's `expression` and evidence describe the full
guard; `getter` and `getter_evidence` identify the individual configuration read.
Its polarity applies to the full guard, including negation or compound conditions.
A reference in `wiring` is an inspection
starting point; it does not make every condition or configuration read in that
function a gate. When discovery cannot associate a predicate, ID, or resolution
with the selected identity, it records the missing link in `unresolved`.

The tool scans source variants, including ones inactive on the host, and records
build constraints without evaluating a deployed binary's build configuration.
The revision describes the inspected checkout, not the version of a remote
Agent. Compare its commit, platform, build tags, and configuration with the
deployment before concluding that a path is active there.

## Trace the mechanism

For built-in checks, follow the non-nil callback returned by
`Module.BuiltInStartupHealthCheck` or `Module.BuiltInPeriodicHealthCheck` through
module registration and `bundle.go:bootstrapBuiltInHealthChecks`. Startup checks
call `runner.Run`; periodic checks go through `scheduler.Schedule` and `tick`.
The runner calls the check, translates each `IssueReport` with `toProto`, then
calls `store.ReportIssue`. Its template builder is optional: the runner can
create a minimal issue when a template is unavailable. A direct `runner.Run`
caller also uses the `health_check` mechanism, but its trigger comes from that
caller.

An issue package's `Module()` passes its constructor to
`fxutil.ProvideComponentConstructor`. The constructor returns a `Provides` struct
whose fields carry the `group:"healthplatform_issue"` tag, and `bundle.go` lists
the package's `Module()`. The issue registry component receives the group in
`issueregistry/impl/registry.go:NewComponent`, skips nil members, and calls
`Registry.RegisterModule`. A constructor that returns an empty `Provides` opts the
module out, so treat that guard as a configuration gate. Inspect the actual
registration chain when analyzing another revision; do not infer an edge from an
older architecture description.

Check resolution as well as reporting: the built-in startup and scheduler paths
compare previously active IDs with the IDs returned by successful runs. A failed
check is not proof of recovery. Direct reporters own their resolution calls.

The following concrete paths distinguish the cases:

| Producer or adapter | How to interpret it |
| --- | --- |
| `comp/healthplatform/issues/docker/` | One periodic check reports permission and unavailable socket issues; identify each separately, including its build constraints and scoped ID |
| `comp/core/autodiscovery/impl/configmgr.go` | Direct reporting of annotation/template issues; shared issue packages need no `module.go` |
| `comp/aggregator/dogstatsdclientdropdetector/impl/` | Trace the component's detection and reporter calls rather than equating its periodic execution with the health-platform scheduler |
| `pkg/clusteragent/admission/probe/probe.go` | `Probe.Run` drives a timer and calls helpers that build and report directly; `admission_controller_unreachable` is `component_invoke` + `component_event_timer` |
| `pkg/collector/corechecks/gpu/gpu.go` | `SetIssueReporter` receives the store; collector execution detects and reports several issue types |
| `comp/collector/collector/impl/internal/middleware/check_wrapper.go` | `NewCheckWrapper` injects the reporter into `IssueAwareCheck`; injection is wiring, not detection |
| `pkg/collector/python/init.go`, `datadog_agent.go`, and `rtloader/` | Python/CGO callback registration, payload parsing, and forwarding; inspect the Python producer separately for its predicate |
| `comp/api/grpcserver/impl-agent/server.go:ReportHealthIssue` | Remote gRPC reception and store forwarding; this establishes transport, not the remote producer's detection mechanism |

## Limits and ambiguous results

Discovery resolves import aliases and simple local helper chains from AST data.
It is not a full Go type checker or runtime call graph. Interface dispatch,
function values, external producers, and incomplete wiring may remain unresolved.
Read those gaps alongside each path; an evidence reference is an inspection
starting point, not proof that every branch executes.

A valid search with no supported match returns `unknown`; it is not evidence that
the issue cannot occur. Invalid inputs or parser failures fail the command.
Keep competing candidates when a symptom or prefix is ambiguous. The
<<<repo(".agents/skills/detect-agent-health-issue/SKILL.md", "`detect-agent-health-issue` skill")>>>
turns an engineer's description into candidate identities and a record explaining
which trigger matches the symptom and which links still need investigation.

Version 1 supports only the datadog-agent repository root. The versioned JSON
artifact is sufficient for this workflow; no service integration is required.
