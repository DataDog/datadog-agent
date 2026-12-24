---
name: validate
description: Validate a Datadog Agent change by adding or extending automated regression coverage through write-test, then exercising deployed behavior when useful in staging-lite or another suitable QA environment. Use for feature validation, a QA pass, or reproducing a fix against a running Agent. For a named existing E2E suite, use run-e2e directly.
---

Turn the change's observable claims into durable tests and, where requested or useful, evidence from a deployed Agent. Manual validation means the coding agent drives commands, workloads and inspection; the user need not perform each step.

**Usage:** `/validate [change or behavior] [automated only | include manual validation] [existing environment or required platform]`

**Owning team:** `@DataDog/agent-devx`

Run from the repository root. Read the applicable repository instructions. Use the repository's `/write-test` skill for Go coverage; its test-category audit, test authoring, build wiring and failure-probe procedure remain authoritative. Read other skills through the client's skill mechanism, or open their `SKILL.md` when that mechanism is unavailable.

## Establish the behavior and evidence

Use the requested behavior, diff or PR as scope. Include relevant staged, unstaged and untracked changes. For a stacked PR, use its immediate parent to identify its own changes; pass an explicit behavior to `/write-test` so its default comparison against `origin/main` does not expand the task to the whole stack.

For each observable claim, identify the input or trigger, expected output, relevant configuration and the boundary that can break. Find existing tests before proposing new coverage. Distinguish missing regression coverage from an additional deployed check that exercises installation, assembly or environment behavior.

Give a compact plan covering:

- Automated assertions: existing tests to run and gaps `/write-test` should cover.
- Manual scenarios: trigger, expected result, environment requirements and evidence to collect; omit when unnecessary or outside the requested scope.
- Candidate build and configuration: how the actual changes reach the running Agent.

Resolve only uncertainties that change the assertions or environment. Honor existing instructions such as local validation only. A request for a plan stops at a concrete plan; a request to validate proceeds with authorized work. An explicit manual-only request does not authorize editing tests: report the coverage recommendation instead.

## Add durable automated coverage

Invoke `/write-test` with the behavior and pipeline, existing coverage, and any platform requirements. Ask it to add or extend tests for uncovered assertions at the cheapest level preserving the relevant boundary. Adequate existing coverage should be exercised rather than duplicated. For non-Go behavior, use that area's established test tooling and state that `/write-test` is Go-only.

Preserve its per-assertion results: `validated`, `written, not validated`, or `incomplete`. A new test is not validated just because it passes: follow `/write-test`'s isolated failure probe and lint/build checks. Reuse assertion helpers across levels when practical. Let `/write-test` hand genuinely necessary automated E2E assertions to `/write-e2e`; use `/run-e2e` when the task is to run an existing suite. Hand off the already agreed scope and authorization, including any restriction on cloud runs.

Do not substitute an ad hoc successful deployment for automated regression coverage. Conversely, lack of a deployed run does not invalidate a local test that preserves the assertion's complete boundary.

## Choose whether and where to validate manually

Recommend a deployed run when it adds useful evidence for the changed behavior, or perform one when requested. Explain the residual boundary it checks. Use the environment that preserves that boundary:

| Required behavior | Route |
| --- | --- |
| Kubernetes Agent deployment, Helm/Operator configuration, container workloads and payloads | Staging-lite, if kind preserves the relevant behavior |
| Installed packages, upgrades, service manager, Windows/macOS, host-specific configuration | Matching manual QA VM or existing platform E2E suite |
| Real cloud Kubernetes networking, IAM, metadata or node behavior absent from kind | Matching managed-cluster QA environment, such as EKS |
| A kernel-specific behavior | Applicable kernel-matrix/integration workflow, with deployed QA only for residual behavior |
| Fleet scale, production topology or distribution-dependent behavior | An appropriately scoped dogfooding/staging environment; report what staging-lite cannot establish |

Read `doc/dev/test/category.md` for category boundaries and `doc/dev/test/qa/index.md` for manual QA routes. For staging-lite, load [references/staging-lite.md](references/staging-lite.md). Do not treat a kind run as evidence for a different OS, architecture, service manager or cloud control plane.

Before provisioning or mutating a cloud environment, make the proposed run concrete: account and environment owner, resources or existing stack, exact build and commands, workload/time bounds, backend destination and cleanup/retention. Get the authorization required by repository instructions unless the session already authorizes that concrete run. Reusing a warm environment still mutates it: establish that its owner has made it available for this validation. Do not run concurrent deployments or intake resets against the same environment.

## Execute the scenarios and collect evidence

Verify what is actually running before checking behavior: image/binary identity, relevant configuration, installer/chart version, OS/architecture and the environment. Match the candidate to the change under test; when it differs, state the limitation and do not claim that change was validated.

Exercise each planned trigger with fresh, attributable inputs and a bounded observation window. Collect the observable result through the real boundary: fakeintake payloads, CLI results, process lifecycle, Kubernetes state or explicitly requested backend queries. Readiness and exit status are prerequisites, not evidence of the feature's correctness. A check that confirms a metric exists does not also prove its value or tags are correct. For absence assertions, verify the input was produced and a control signal traversed the path.

When a known regression has a usable baseline, compare it with the candidate under the same conditions where helpful. Keep that deployed comparison separate from `/write-test`'s local failure probe. Record reproduction conditions and any changed workload mix or observation window.

A failing observation is `FAIL`; missing credentials, an unsupported environment, a setup failure, or an invalid comparison is `BLOCKED` or inconclusive, not a product pass or failure. Investigate within the agreed scope; pause dependent actions when a remedy would change the target, risk, cost or requested behavior. Keep logs and reports with credentials and kubeconfigs excluded.

If exploration exposes an uncovered regression within scope, use `/write-test` to turn it into durable coverage and rerun the affected checks after a fix. Report out-of-scope findings separately.

Destroy resources created for this run according to the agreed lifecycle, including after failure. Preserve borrowed environments and any environment the user asked to keep. Record retained resources, ownership and the exact teardown command; do not depend on the automatic cleaner as the cleanup plan.

## Report

Give a result per assertion rather than a single undifferentiated "validated":

| Assertion | Automated test and result | Manual scenario and evidence | Remaining gap |
| --- | --- | --- | --- |
| Observable behavior | Test name/path; exact `/write-test` status or existing-test result | PASS / FAIL / BLOCKED / NOT RUN; report path or scoped observation | Boundary or check not exercised |

Include the source revision and local modifications tested, actual deployed build/configuration, environment, exact reproduction commands, and cleanup/retention. State skipped tests and inconclusive observations. Keep automated coverage, manual observations and CI results distinct; a local manual pass does not replace the PR's packaged CI E2E result. Do not post a PR comment, change QA labels or send a message unless requested.
