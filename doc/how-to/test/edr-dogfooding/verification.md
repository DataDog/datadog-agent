# EDR dogfooding verification guide

Use this guide to produce evidence for the [readiness checklist](index.md). Test the candidate build and collection policy planned for the pilot. Use an authorized test workstation, test-owned processes and destinations, and an approved telemetry destination. Use fabricated data for fixtures, including redaction tests.

## Prepare the run

1. Record the build identifier, collection policy revision, OS version, architecture, approved permissions, and interfaces. Name the expected observation point for events and detections.
1. For each required network setup, confirm the actual route to the fixture destination immediately before testing. Record whether the VPN is connected and whether the destination uses the tunnel. A direct route while a split-tunnel VPN is connected and a VPN-disconnected run are distinct setups.
1. Define the expected outputs and performance and event-loss budgets before running the fixtures. Record baseline conditions and fixture sample sizes so repeat runs can be compared.
1. Capture ground truth independently of the sensor. For each short-lived connection, record the child PID, parent PID, executable, lifetime, source port, destination, and time. Use multiple same-named children and include overlapping connections so the comparison can detect swapped ownership.

## Required checks

| Check | Procedure | Passing evidence |
| --- | --- | --- |
| Process ancestry | Launch a known child from a known parent. Observe execution and exit, then query the recorded tree after the child exits. | The executable, child, and parent match ground truth. A replay with a reused PID confirms that delayed events still attach to the correct process lifetime. |
| Bidirectional network attribution | Run short-lived client-initiated TCP connections on each required direct and VPN route. Compare both directions of each handshake with ground truth. | Every completed fixture connection has both directions accounted for and exactly one attribution to the correct process lifetime. Record which direction supplied the identity. |
| Missing or conflicting identity | Replay fixtures where only one direction has usable process metadata, both directions lack it, or the directions disagree. Inject a lifecycle stream gap after a completed process lifetime and in a separate run during an open lifetime. Deliver the packet evidence late in each run. | Valid evidence from either direction resolves to the correct process. Missing or conflicting evidence yields an explicit uncertain result. A gap leaves completed, verified lifetimes usable and prevents attribution to an open lifetime that cannot be verified. |
| Detection and controls | Reproduce the observable behavior of each selected detection with a benign fixture. For example, use a test shell to launch a helper that writes a temporary marker and opens a connection to a test-owned listener. Run matched controls that omit the triggering behavior. | Expected detections reach the review surface with the relevant process tree, action, and timing. Matched controls produce no detection for those rules. |
| Permissions and recovery | Verify normal startup and exercise an approved missing-permission case. Restart the collector and repeat a known-good fixture. | Health output identifies the missing capability. After approved access is restored and collection resumes, the known-good fixture passes. |
| Privacy | Send fabricated values through fields subject to collection or redaction, then inspect the event and diagnostic output at the planned destination. | Output matches the approved collection policy. Restricted fields and canary values are omitted or redacted as specified. |
| Load and rollback | Run representative workstation activity and a controlled burst. Compare CPU, memory, battery, network use, and loss counters with the baseline and budgets. Disable or uninstall the candidate using the pilot rollback procedure. | Metrics stay within the agreed budgets, loss is visible, and rollback stops collection and restores the expected workstation state. |

If an active response is in scope, test it against a disposable fixture that the test owns. Record the expected action, observed effect, and recovery steps.

## Report the evidence

Record one result for each check and environment. Include the run type (`live` or `replay`), expected and observed outcomes, counts for successful, missing, and incorrect attributions, event-loss counters, and a link to sanitized evidence. Keep packet payloads, credentials, and personal data out of shared evidence.

- **Pass** when the observed results meet the stated criteria. Live checks require the actual sensor, process source, network route, and observation point.
- **Fail** when the check runs and the observed output misses a criterion. Record the mismatch and any user-visible impact.
- **Blocked** when a required prerequisite or environment is unavailable. Record what is missing and leave the corresponding live result open. Replay evidence can still pass its own check.
- **Not applicable** when the approved pilot scope excludes the check. Record the reason and the resulting limit on coverage.

Summarize results by environment and route. Preserve separate live and replay results so a reviewer can tell which parts of the deployed path were exercised.
