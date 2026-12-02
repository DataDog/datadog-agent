---
name: validate-agent-health-e2e
description: Validate a reported Agent Health issue end to end against a pinned Agent artifact, using reporting-path classification and a behavior contract to collect detection and resolution evidence. Use for validating a reported issue or checking its recovery; not for static classification alone.
---

# Validate an Agent Health issue end to end

Use `dda inv healthplatform.validate-e2e` to prepare and run a focused existing
`new-e2e` suite. Read the [validation guide](../../../doc/how-to/healthplatform/e2e-validation.md)
for task inputs and the [report reference](references/validation-report.md) for
the behavior contract, evidence protocol, and result meanings.

## Establish the contract before provisioning

1. Identify the exact issue type, name, and scoped ID. Use the
   [classification skill](../detect-agent-health-issue/SKILL.md) and retain
   DAT-31's JSON classification, source revision, build constraints, config
   gates, unresolved links, and trigger. `Issue.Source` is a payload label;
   it does not prove the reporting path.
2. Translate the engineer's expected behavior into DAT-40's contract: symptom,
   fault injection, nearby negative control, expected name/type/severity/category/
   source/location, ID structure and resource, required Extra and remediation,
   cadence, config prerequisites, and recovery. Resolve disagreement with the
   classification instead of copying the producer's output into expectations.
3. Identify the candidate revision and exactly one pinned artifact: pipeline ID,
   local package directory with provenance, or image digest. Record the target
   environment, account, architecture, and cleanup policy. Resolve missing
   credentials and artifact provenance before any provisioning. A source checkout
   or successful build is not evidence of the software installed remotely.

Start with a preparation that creates no infrastructure:

```bash
dda inv healthplatform.validate-e2e --issue=docker_socket_permission --prepare-only
```

Review the selected package and anchored suite/test selector, artifact provenance,
environment, trigger, expectations, remediation, cleanup, and output locations.
An incomplete preparation lists the missing inputs; it is not a validation result.

## Choose a test drive from the classified path

Reuse a focused test in `test/new-e2e/tests/agent-health` first. Inspect the suite
to verify its provisioner, platform, artifact support, and lifecycle assertions.
If it does not cover the contract, use [write-e2e](../write-e2e/SKILL.md) to extend
or author that test under the existing framework; do not add a provisioning system.

| Reporting path | Test drive |
| --- | --- |
| Startup | Inject configuration before Agent start; restore it and use the documented restart/re-evaluation behavior. |
| Scheduled runner | Create a real environmental fault; wait for the configured detector and egress cadences. |
| Component invoke | Exercise the owning component's operation; its payload source label does not establish execution. |
| Python | Run the actual Python check and bridge with the required interpreter/integration. |
| IssueAwareCheck | Schedule the actual wrapped collector check with the correct scope and config. |
| Remote | Trigger the remote producer and validate forwarding and receiving-resource identity. |

## Run and retain evidence

The suite must verify installed version and revision before injection, and stop on
a mismatch without falling back to another artifact. Capture that evidence in the
same run as the lifecycle. Follow the report reference's machine-readable protocol;
an older suite's green exit alone cannot satisfy this task.

Set the fakeintake collection boundary before fault injection. Match a fresh ACTIVE
payload on type, full contract fields, report-map key, scope, and resource, then
capture the full issue ID and instance identity before remediation. Intake errors
are failures, never evidence of absence. Exercise a nearby negative control.

Apply the remediation and require a fresh RESOLVED payload for that captured
instance after the remediation boundary. Do not flush fakeintake after remediation:
egress clears resolved tombstones after a successful send, so flushing can erase
the only resolution evidence. A successful remediate command or absent ACTIVE
payload is not proof of resolution.

Use the existing runner's cleanup. Record whether cleanup succeeded and any retained
stack with its owner and teardown action. Stop after a conclusive result; investigate
setup failures before retrying, and do not create another stack merely to obtain a
green result.

Return the structured report with PASS, FAIL, SETUP_FAILURE, or INCONCLUSIVE,
including classification and installed revisions, actual test counts, detection
and resolution evidence, cleanup, and diagnostic paths. Zero/skipped tests,
missing payloads, or failed provisioning are never PASS. State evidence limitations
and the next concrete action; do not describe a preparation as a live validation.
