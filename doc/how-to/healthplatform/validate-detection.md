# Validate an Agent Health detection through fakeintake

Start with the symptom an engineer wants the Agent to report. A lifecycle test should show what an operator
receives when the fault is present and when the affected resource recovers.

## Define the expected behavior

Write the contract before inspecting `BuildIssue`. The first acceptance case is a Linux host Agent started with a
string in the integer setting `check_runners`.

| Contract | Example for `invalid_config` |
| --- | --- |
| Fault and nearby healthy case | Restart with the malformed value in the fixture. With the same configuration otherwise healthy, starting with the valid integer `4` should produce no active `invalid_config` issue on this host. |
| Trigger and prerequisites | Enable `health_platform.enabled` and `health_platform.invalidconfig_check.enabled`. The check runs on startup. Allow time for forwarding to fakeintake after each restart. |
| Identity and scope | Expect `Invalid Config` / `invalid_config`. The full ID is `invalid-config:` plus 16 lowercase hexadecimal digits scoped to the host, config file and setting. The report identifies the expected host with resource type `host` and its configured Agent hostname as the resource ID. |
| Operator-visible fields | Expect medium severity, category `configuration`, source `config`, location `agent`, and the `config` and `schema` tags. Require `Extra.config_path` to identify the Agent config file and a violation for `/check_runners` that identifies the received string and expected integer. Require a remediation summary and actionable steps. Allow wording to evolve. |
| Recovery | Restore the valid value and restart on the same host. Require a fresh RESOLVED transition with the full ID and `first_seen` captured during detection. |

The suite reuses the existing <<< repo("test/new-e2e/tests/agent-health/fixtures/invalid_agent_config.yaml", "invalid configuration fixture") >>>.

## Compare the contract with the reporting path

Where the DAT-31 discovery task is available, run it from the Agent repository root with `dda` and Go installed.
Select by identity or by producer path.

```bash
dda inv healthplatform.classify --issue=invalid_config --format=json
dda inv healthplatform.classify --path=pkg/collector/corechecks/gpu/gpu.go --format=json
```

Read the candidate's identity, mechanism, trigger, transport, gates, resolution and unresolved evidence. For
`invalid_config`, the expected classification is `health_check`, `startup`, `in_process`. The configuration module
returns a startup callback that reads schema violations. The bootstrap runs the callback and resolves previously
active IDs omitted by a successful run. Verify both ends in the <<< repo("comp/healthplatform/issues/invalidconfig/module.go", "module") >>> and <<< repo("comp/healthplatform/bundle.go", "startup wiring") >>>.

For a component timer, collector execution, Python callback or remote gRPC call, follow the producer as well as
the receiving store. `Issue.Source` describes the reporting component. Several execution paths can produce the
same value. Check the classification's revision and build constraints against the Agent under test. If the tool is
unavailable, trace the predicate, report and resolution calls in that checkout and label the evidence as manual.
Keep ambiguous results or a disagreement with the engineer visible until the expected behavior is clarified.

## Observe the lifecycle

1. Start with the nearby healthy case. After two configured five-second forwarding intervals, a fresh
   `system.uptime` metric shows that the clean Agent is sending metrics. Require a successful `GetAgentHealth()`
   read. An empty result is valid because health egress skips empty reports. If reports arrive for the test
   resource, reject ACTIVE or malformed detections of the target issue. Ignore valid RESOLVED tombstones that
   the store can replay after a restart.
2. Record the time immediately **before** injecting the fault, including any restart that triggers detection. Poll
   `GetAgentHealth()` and select reports by `AgentHealthPayload.GetCollectedTime()` after the boundary. Check
   resource type and ID independently against the test environment. Require a non-nil lifecycle with state ACTIVE,
   matching issue type and context, and equality between the report-map key and `Issue.Id`. This fresh ACTIVE
   report confirms that the Agent delivered the health issue to fakeintake.
3. Use an exact ID when known. When an ID has a generated suffix, find candidates by its prefix including the
   separator and check the expected ID structure. Require exactly one ACTIVE issue for the expected identity on
   the resource, even after capturing an exact ID. Capture its full ID, `first_seen` and `last_seen`.
4. Record a second boundary immediately **before** applying the fix. Poll retained reports for a fresh RESOLVED
   tombstone with the captured full ID, `first_seen`, issue type and same resource. Require `resolved_at` to follow
   the captured ACTIVE timestamp and the remediation boundary. The store records whole seconds, so a resolution
   timestamp before the precise boundary is rejected even when it falls in the same second; receiving an old
   resolution in a new report is not recovery. Restored tombstones may contain only lifecycle
   and identity fields. Keep fakeintake history across remediation and restart. Egress clears resolved
   tombstones after a successful send, so a post-fix flush can delete the only evidence of recovery. See
   <<< repo("comp/healthplatform/egress/impl/egress.go", "egress.tick") >>>.
5. For crash continuity, record the boundary before the crash and require the captured lifecycle to remain
   ACTIVE in subsequent reports from the resource. Reject disappearance, resolution, duplicate ACTIVE issues or
   changed `first_seen`, even if a later report contains the expected ID again. Silence alone is not evidence of
   continuity; require a fresh ACTIVE report after restart.

The <<< repo("test/new-e2e/tests/agent-health/helpers_test.go", "issue matchers") >>> and <<< repo("test/new-e2e/tests/agent-health/invalid_config_test.go", "invalid configuration suite") >>> implement this sequence.

## Verify and record the result

Run the fast matcher test and compile the cloud suite locally.

```bash
bazel test //test/new-e2e/tests/agent-health:issue_matcher_test
bazel build //test/new-e2e/tests/agent-health:agent-health_test
dda inv linter.go --module=test/new-e2e --targets=./tests/agent-health
```

Check that the matcher rejects stale payloads, wrong resources, neighboring IDs, wrong type or required context,
and missing lifecycle, replayed resolutions, duplicate ACTIVE issues, and disappearance followed by recreation.
To verify defect sensitivity, temporarily remove each corresponding guard and confirm its regression cases fail.
Restore the guards and rerun. These tests exercise synthetic reports.

Live acceptance requires provisioning the host and observing both transitions on the build under test. If testing
the detector itself for defect sensitivity, disable the detector while keeping the same fault and expectations.
The ACTIVE assertion should fail. Restore the detector and rerun the lifecycle.

```bash
dda inv new-e2e-tests.run --targets=./tests/agent-health --run='^TestInvalidConfigSuite$'
```

Record the Agent build, expected and observed identity and states, and which local or cloud checks actually ran.
If the cloud suite only compiled, mark detection and recovery unverified end to end. For provisioning
prerequisites and authoring another case, see the [E2E setup guide](../test/e2e/index.md) and <<< repo("test/new-e2e/tests/agent-health/.claude/skills/write-agent-health-e2e/SKILL.md", "Agent Health E2E skill") >>>.
