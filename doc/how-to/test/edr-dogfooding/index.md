# EDR Dogfooding Readiness

Use this checklist to decide whether a candidate endpoint detection and response (EDR) build is ready for an opt-in workstation pilot. Start with macOS and define the supported OS versions, hardware, and network setups before selecting participants.

Keep this checklist as the reusable standard. For each candidate, record the build, pilot scope, owners, and evidence. Keep the verification checklist in the candidate pull request and add a follow-up comment for each run.

## Before inviting participants

- [ ] **Scope and ownership.** Name who owns the rollout, triage, and rollback. Record the supported OS and hardware, required direct and VPN routes, collection mode, pilot size, and support channel. Record any excluded environments with their rationale.
- [ ] **Install and health.** Verify that the pilot build installs with approved permissions, starts after restart, and reports missing permissions or degraded collection clearly. Confirm that existing endpoint controls can run alongside it.
- [ ] **Trustworthy attribution.** Verify live process ancestry and short-lived connection attribution on each required route. Check that the sensor reports uncertain attribution clearly when identity evidence is missing or conflicting.
- [ ] **Detection and triage.** Use benign fixtures for the behaviors the pilot is expected to surface. Confirm that expected detections reach the place where responders will review them, include enough context to investigate, and stay quiet on matched benign controls.
- [ ] **Privacy and access.** Review the data collected, where it is sent, who can access it, and how long it is retained. Confirm that the pilot explains collection to participants and that redaction and opt-out work as documented.
- [ ] **Workstation impact.** Agree on budgets for CPU, memory, battery, network overhead, and event loss. Measure representative normal use and a burst of activity against a baseline.
- [ ] **Rollback.** Rehearse disabling or uninstalling the candidate. Confirm that collection stops, the workstation returns to its expected state, and support can recognize and act on a rollback trigger.

## Pilot decision

Start the pilot when each required check has passing evidence for the proposed scope. Hold the pilot or narrow it to verified environments when a required check fails or remains blocked. Review pilot health, detection quality, and participant feedback before expanding the cohort. Rerun affected checks when the build, collection policy, OS support, or network setup changes.
