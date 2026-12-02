# Validate a reported health issue end to end

`dda inv healthplatform.validate-e2e` prepares a focused Agent Health test and runs
it through `new-e2e-tests.run` against a pinned Agent artifact. It combines
[reporting-path classification](classify-reporting-path.md) with an explicit
behavior contract and reports detection, resolution, artifact provenance, and
cleanup evidence. The task does not add provisioning infrastructure or change
Agent runtime behavior.

## Prepare without provisioning

```bash
dda inv healthplatform.validate-e2e --issue=docker_socket_permission --prepare-only
```

Preparation prints JSON containing the selected test package and anchored selector,
classification revision, artifact, environment, trigger, expected issue, remediation,
cleanup policy, and output paths. Missing inputs appear as unresolved prerequisites.
Preparation does not provision infrastructure or run the suite. A prepared plan is
not a passing validation.

For a runnable plan, supply the following:

| Input | Purpose |
| --- | --- |
| `--issue` | Exact issue type, reconciled with the classification and contract. |
| `--classification` | DAT-31 JSON file; when omitted, the task classifies the current checkout. |
| `--contract` | JSON behavior contract described below. |
| `--revision` | Full candidate commit SHA, matching the classification. |
| `--pipeline-id`, `--local-package`, or `--agent-image` | Exactly one pinned artifact. A local package is a directory; an image must use a digest. |
| `--target` | Existing suite environment: `aws-host`, `aws-docker`, or `aws-kind`. |
| `--account` | Explicit AWS E2E account, `aws/agent-sandbox` or `aws/agent-qa`. |
| `--cleanup` | `destroy` or `retain`; retained infrastructure needs an owner and teardown action in the evidence. |
| `--output-dir` | Fresh directory for the plan, runner log, test results, and report. |

Resolve account access, E2E configuration, package availability, and artifact
provenance before provisioning. Follow the [E2E setup guide](../test/e2e/index.md)
for the existing framework. The task forwards the selected account and artifact to
that framework; it does not choose credentials or manufacture artifacts. For a
contract whose expected source is `cluster-agent`, an image pin is forwarded as
`--cluster-agent-image`; other sources use `--agent-image`. Verify the selected
suite deploys that component. Local packages include their filename and SHA-256
in the prepared artifact, and evidence must retain that complete provenance. The
task passes the verified file path to the installer, rather than its containing
directory.

Digest-pinned images with `aws-docker` are not runnable: its Docker provisioner's
private ECR lookup queries image tags, not digests. Preparation lists this as an
unresolved prerequisite. Use a pinned pipeline for `aws-docker`, or select a
compatible `aws-kind` suite for an image digest.

Run preparation again with all inputs, then use the same command without
`--prepare-only` when the requested live validation is authorized:

```bash
dda inv healthplatform.validate-e2e \
  --issue=docker_socket_permission \
  --classification=/tmp/docker-classification.json \
  --contract=/tmp/docker-contract.json \
  --revision=<full-candidate-sha> --pipeline-id=<pipeline-id> \
  --target=aws-host --account=aws/agent-sandbox --cleanup=destroy \
  --output-dir=/tmp/docker-validation --prepare-only
```

The task implementation is in <<<repo("tasks/healthplatform.py")>>> and
<<<repo("tasks/libs/healthplatform/validation.py")>>>.

## Define the behavior contract

DAT-40's contract describes the expected observable behavior independently of the
implementation: symptom, fault injection, nearby negative control, issue identity
and fields, required context and remediation, cadence, config prerequisites, and
recovery. Reconcile it with DAT-31's classification before running. An unexpected
classification is a reason to investigate, not to silently change expectations.

The task consumes this versioned JSON representation. This Docker example needs
review against the intended environment before use:

```json
{
  "schema_version": 1,
  "issue": {
    "name": "Docker Socket Permission",
    "type": "docker_socket_permission",
    "id_prefix": "docker-socket-permissions"
  },
  "expected": {
    "severity": "HIGH",
    "category": "permissions",
    "source": "agent",
    "location": "logs-agent",
    "resource_type": "host",
    "extra": {"integration": "docker", "os": "linux"},
    "remediation": true
  },
  "trigger": "Restrict the Docker socket so dd-agent receives permission denied",
  "negative_control": "An accessible Docker socket produces no permission issue while the detector runs",
  "remediation": "Restore socket access and restart the Agent as required",
  "cadence": "Allow the configured detector interval and health forwarder interval",
  "config_prerequisites": ["health_platform.enabled=true", "Docker collection enabled"]
}
```

Use the reporting path to choose the operation that drives the test:

| Path | Drive |
| --- | --- |
| Startup | Set the fault before Agent start; recover through the documented restart or re-evaluation. |
| Scheduled | Create the environmental condition and wait through detector and egress cadences. |
| Component invoke | Exercise the owning component's real operation. |
| Python | Run the actual Python check and its reporting bridge. |
| IssueAwareCheck | Schedule the wrapped collector check with its real configuration and scope. |
| Remote | Trigger the remote producer, then verify forwarding and the receiving resource. |

Reuse <<<repo("test/new-e2e/tests/agent-health", "the existing Agent Health suites")>>>
first. When a suite is missing, author a focused test using the existing framework
and <<<repo(".agents/skills/write-e2e/SKILL.md", "the E2E authoring skill")>>>.
Explicit `--package`, `--suite`, and `--test` select the package and exact test;
the task constructs an anchored selector for each path component. The contract can
also carry a `test` object with `package`, `suite`, `test`, and `target`.

The existing suites are selection starting points. Suites that do not emit the
evidence protocol below produce INCONCLUSIVE even when their assertions pass.
DAT-40's assertion improvements and this task's evidence protocol must both be
present in the selected test before claiming a validated lifecycle.

## Capture evidence from the current run

The task gives the child process a unique `HEALTHPLATFORM_VALIDATION_RUN_ID`.
The suite emits single-line JSON using the prefix `HEALTHPLATFORM_E2E ` in its Go
test output. The task reads those lines from the runner's fresh test2json file,
bound to the selected package, test, and run ID. Output fragments from `test2json`
are reassembled per test before parsing each JSON line. A pre-existing report is not an
input to validation.

Emit a `lifecycle` record from the selected test, with these fields:

| Field | Evidence |
| --- | --- |
| `schema_version`, `run_id`, `event` | `1`, the supplied run ID, and `"lifecycle"`. |
| `installed` | Observed `version`, `revision`, `resource_id`, `resource_type`, and `artifact: {kind, value}` matching the selected artifact. |
| `trigger_at`, `remediation_at` | UTC RFC3339 boundaries captured before fault injection and before remediation. |
| `active`, `resolved` | The matching payload snapshots described below. |
| `negative_control` | `passed: true`, `started_at`, `finished_at`, nonnegative `payload_count`, positive `intake_request_count`, and independent `readiness` and `detector` evidence as described below. |
| `intake_errors` | Empty only when every intake request succeeded. |
| `flushed_after_remediation` | `false`; retain the resolution payloads. |

Both payload snapshots contain `collected_at`, `map_key`, `id`, `first_seen`,
`name`, `type`, `category`, `resource_id`, `resource_type`, and `state` (`ACTIVE`
or `RESOLVED`). The ACTIVE snapshot also contains `severity`, `source`, `location`,
`extra`, and `remediation`, which must match the full behavior contract. RESOLVED
tombstones retain only the issue ID, name, type, category, and persisted lifecycle
state; do not copy ACTIVE-only fields into resolution evidence. Obtain
`resource_id` and `resource_type` from each enclosing health report for both states.
Use the fakeintake payload's `GetCollectedTime()` for `collected_at`, the report-map
key for `map_key`, and the persisted issue's `FirstSeen` for `first_seen`.
Normalize severity to the contract's value. Preserve the remediation summary and
steps. Do not substitute local observation time for payload collection time.

The negative control must observe a healthy environment through the contract's
detector and egress cadences. `intake_request_count` counts successful fakeintake
queries during that window, and all request failures belong in `intake_errors`.
`payload_count` counts fresh health reports in the window and may be zero: egress
skips sending when there are no active issues or pending resolutions. An empty
response alone does not establish that the detector ran.

Record `readiness` and `detector` as separate objects, each with `passed: true`,
an RFC3339 `observed_at` within `started_at` and `finished_at`, and nonempty
`details` describing the observation. Readiness evidence must establish that the
installed Agent and required health components are enabled and ready; detector
evidence must establish execution of the relevant detector in the healthy window,
for example from an execution counter delta or a fresh detector-specific log.
Require these observations regardless of payload count. Unrelated issues or stale
reports cannot substitute for them.

Read the installed binary's version and revision before injection, compare them
with the requested artifact, and abort the test on mismatch. Record the actual
installed version even when it differs. A branch name, a source SHA, or a pipeline
selection alone is insufficient proof of the installed software.

Capture a fresh ACTIVE after the injection boundary, then retain its exact ID,
resource, and instance before remediation. The first-seen instance must not predate
the injection second; the store records this timestamp with second precision.
Require a fresh RESOLVED after the
remediation boundary for that same instance. Prefix matching is for initial
discovery only. The report-map key must equal `Issue.Id`, and required context
must match the contract. `Issue.Source` cannot establish which code path ran.

Never flush fakeintake after remediation: egress removes resolved tombstones after
a successful send, so flushing can erase the only resolution payload. A successful
remediation command or the disappearance of ACTIVE is insufficient.

After actual framework teardown, emit a separate `cleanup` record from the suite
or selected test with the same schema version and run ID, a `status` of
`destroyed`, `retained`, or `failed`, and `details`. For retention, include the stack
identity, owner, and teardown action. Do not claim cleanup before it finishes.
A `setup_failure` record with `details` can identify a provisioning failure.

## Interpret the report

The structured JSON report retains the classification and candidate revisions,
installed software evidence, actual test counts, lifecycle evidence, cleanup, and
output locations. Keep the runner log and raw test events with it.

| Result | Meaning |
| --- | --- |
| `PASS` | The selected test ran and passed, software provenance matched, fresh detection and same-instance resolution matched the contract, and cleanup matched the requested policy. |
| `FAIL` | Test assertions, lifecycle evidence, or installed-artifact verification contradicted the contract. |
| `SETUP_FAILURE` | Prerequisites, runner startup, build, provisioning, or infrastructure cleanup prevented a completed validation. |
| `INCONCLUSIVE` | Test execution or required evidence was absent, skipped, incomplete, or unreadable; no lifecycle claim can be made. |

Only PASS returns a successful validation exit code. Zero tests, skipped tests,
missing payloads, failed provisioning, and cleanup failure are never PASS.
Preparation has its own success exit code and does not assign a validation verdict.
