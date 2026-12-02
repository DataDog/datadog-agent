---
name: write-agent-health-e2e
description: Write a fakeintake lifecycle test when asked to validate an Agent Health detection, reproduce a reported symptom, or add an E2E for a health issue.
allowed-tools: Read, Write, Edit, Glob, Grep, Bash
metadata:
  owner: "@DataDog/fleet-remediation"
---

# Write an Agent Health E2E

Use the engineer's symptom, issue name, or producer path as input. The owning team is
`@DataDog/fleet-remediation`.

1. Write the expected behavior before inspecting the payload builder. Specify the failing and nearby healthy
   conditions, trigger, enabling configuration, cadence, expected issue fields, scoped ID, resource, required
   context, remediation and recovery. For example, starting the Agent with the wrong type for `check_runners`
   should identify that setting on that host. A valid integer should produce no such issue. See the
   [validation guide](../../../../../../../doc/how-to/healthplatform/validate-detection.md).
2. Compare the contract with the DAT-31 classification. For the example, run
   `dda inv healthplatform.classify --issue=invalid_config --format=json`. Use `--path` to select a producer. Read
   the referenced predicate, registration or reporter call, transport, gates and resolution. Record competing
   paths and clarify any disagreement with the engineer. If the task is unavailable, trace those edges manually
   and label the evidence as manual. `Issue.Source` can identify a component. Only the code-path evidence
   distinguishes a runner check from a direct report.
3. Choose an environment that can produce the real symptom. Reuse an existing provisioner and fixture where
   possible. Embed long YAML and Python fixtures from this package's `fixtures/` directory. Keep the clean
   control, fault and fix in one ordered lifecycle. Use the provisioned resource's identity when checking the
   report. Cross-restart persistence has dedicated coverage in `TestResilienceSuite`. For suite setup and CI
   wiring, follow the [new-e2e authoring skill](../../../../../../../.agents/skills/write-e2e/SKILL.md).
4. Set up an `issueExpectation` with stable fields and the expected resource. Use `checkAbsent` after the clean
   control and propagate intake errors. Record a collection-time boundary immediately before injecting the fault.
   Use `waitFor` to find a fresh ACTIVE issue. It uses `findIssuesByID` for known IDs or `findIssuesByPrefix` for
   discovery and checks the map key against the payload ID. Require exactly one ACTIVE issue for the expected
   identity on the resource, including after discovery. Capture the matched ID and lifecycle timestamps before
   applying the fix. Set a second boundary immediately before remediation and require a fresh RESOLVED transition
   of the captured lifecycle, not merely a newly collected replay. For crash continuity, retain that lifecycle
   and reject disappearance, resolution or recreation in subsequent reports even if a later report matches.
   Preserve intake history because egress discards the tombstone after a successful send. See the
   [shared matchers](../../../helpers_test.go).
5. Run the focused matcher tests, compile the suite, and record which negative controls rejected incorrect
   payloads. When a cloud run is in scope, exercise the suite with the Agent build under test. Return the
   contract, classification evidence and gaps, test files, local and cloud commands, and their observed results.
   Report an unrun suite as unverified end to end.
