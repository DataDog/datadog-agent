---
name: detect-agent-health-issue
description: Classify how a Datadog Agent health issue is detected and reported. Use for "is this a health check or a code execution issue", "where is this health issue reported", or tracing a health issue's trigger and transport. Produces source evidence; does not diagnose live deployments or add runtime instrumentation.
---

# Detect an Agent health issue's reporting path

Owner: @DataDog/fleet-remediation

Use the engineer's description to identify candidate issue types, then distinguish
the reporting mechanism, execution trigger, and transport. `Issue.Source` is a
component label; it cannot answer which code path produced the issue.

Work from the datadog-agent repository root with `dda` and Go available. Read
[the classification guide](../../../doc/how-to/healthplatform/classify-reporting-path.md)
for the command's output contract, supported paths, and static-analysis limits.
This workflow only reads source and runs developer tooling.

## Find and trace candidates

1. Extract distinctive symptoms, payload fields, check names, or source paths
   from the description. Search `comp/healthplatform/issues/` and the relevant
   producer for identity constants (`IssueName`, `IssueType`, and `IssueID`).
   A title may vary per instance; one package may define several issue types.
2. Run discovery with an identity or concrete producer path:

   ```bash
   dda inv healthplatform.classify --issue=docker_socket_permission --format=json
   dda inv healthplatform.classify --path=pkg/collector/corechecks/gpu/gpu.go --format=json
   ```

   Use `--issue` and `--path` together to intersect the candidates when both are
   known. Preserve the versioned JSON artifact with the investigation if useful.
3. Read the referenced functions, their callers, build constraints, and config
   gates. Explain the predicate that fits the engineer's symptom, how the
   payload and instance ID are built, what calls the reporter, and what resolves
   the issue. Follow aliases and helpers; keep unresolved interfaces or dynamic
   callbacks explicit. A shared builder or a `module.go` alone proves neither
   detection nor scheduling.
4. Verify each dimension independently:
   - `health_check`: a `HealthCheckFunc` is executed through the health-platform
     runner, either through built-in registration or a direct `runner.Run` caller.
   - `component_invoke`: component execution calls the issue reporter directly.
   - `mixed`: both mechanisms have evidence for the same identity.
   - `unknown`: the source does not establish the mechanism.

   Explain whether execution starts at startup, the health-platform scheduler,
   collector execution, a component event/timer, or an external caller. A timer
   does not establish `health_check`. Distinguish in-process calls, Python/CGO,
   and remote gRPC transport. For adapters, trace the producer separately;
   receiving a payload does not reveal the remote detection predicate.

## Return the classification

Return one structured record per supported candidate, with:

- Revision and relevant build constraints; state whether deployment details are known.
- `IssueName`, `IssueType`, ID prefix and instance scope.
- Mechanism, trigger(s), and transport(s), each justified with `file:symbol:line` evidence.
- Detection predicate, payload builder, report call, resolution, and config gates.
- Why the candidate matches the description, competing candidates, and unresolved links.

For example, "the admission webhook is unreachable" can match
`Admission Controller Unreachable` / `admission_controller_unreachable`.
Verify `Probe.Run` → `runProbe` → `handleError` → `reportHealthIssue` and
`clearHealthIssue` in `pkg/clusteragent/admission/probe/probe.go`. The expected
record is `component_invoke`, `component_event_timer`, `in_process`; cite current
line numbers from discovery and explain the error condition. The periodic probe
and registered remediation template do not make this a built-in health check.

When the description fits multiple records, return the competing candidates and
the fact needed to distinguish them. When an edge or the producer is unresolved,
return `unknown` for that part. Do not fill missing evidence with a confident guess
or change Agent code to obtain a classification.
