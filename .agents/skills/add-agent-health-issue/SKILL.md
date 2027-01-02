---
name: add-agent-health-issue
description: Add a new Agent Health issue in datadog-agent — pick the in-repo reporting path, scaffold the module or inline reporter, build the issue id with the right scoping, register it, and wire tests. Use when adding or modifying a health-platform issue in this repo, e.g. "report an Agent Health issue from an existing Go check", "add a startup or periodic check that reports an Agent Health issue", or "report a new Agent Health issue in Fleet when the Agent cannot read its config". It orchestrates the shared onboarding contract and the in-repo mechanics guide (comp/healthplatform/AGENTS.md); it does not restate either.
allowed-tools: Read, Write, Edit, Glob, Grep, Bash, Skill, AskUserQuestion
argument-hint: "<what the issue detects and which component sees it>"
---

Add a new Agent Health issue end to end in this repo. This skill is the **entry point and orchestrator** — it routes you to the two authorities instead of restating them:

- **The contract** (which fields to fill, the issue id model, severity, the report-then-resolve lifecycle) lives in the shared onboarding guide. Run `/fr:implement-agent-health-issue` (and `/fr:choose-registration-path` first if the path is unsettled) when the `fr` plugin is installed. Without it, the field, id, and severity rules are the `Issue` message in the [agent-payload healthplatform proto](https://github.com/DataDog/agent-payload/blob/v5.0.217/proto/healthplatform/healthplatform.proto) plus the "Required proto fields" and "Naming conventions" sections of `comp/healthplatform/AGENTS.md`. Do not invent these rules here.
- **The mechanics** (file layout, registration, naming, `BuildIssue`, detection-type choice, tests, the review checklist) live in `comp/healthplatform/AGENTS.md`, an existing file in this repo. It is the source of truth; this skill walks the same path and tells you which example to copy.

## Prerequisites

Check these before scaffolding, so cross-repo blockers surface early: the repo dev toolchain must be bootstrapped for the `dda` commands, and `bazel` must be on your PATH for BUILD regeneration (Step 6). Every new `issue_type` also needs a catalog template in the separate `dd-source` repo — if you cannot access it, plan the follow-up now (see Report back) rather than discovering it at the end.

## Ownership

This skill is owned by `@DataDog/fleet-remediation` (see `.github/CODEOWNERS`). The code it targets, `comp/healthplatform`, is also owned by `@DataDog/fleet-remediation`; some issue subdirs are co-owned by the detecting team.

## References

| Read | Load when |
| --- | --- |
| `comp/healthplatform/AGENTS.md` | always — the mechanics authority |
| `comp/healthplatform/issues/docker/` | copying a **periodic** module (hashes hostname into the id) |
| `comp/healthplatform/issues/invalidconfig/` | copying a **startup** module + the shared `IssueDiscriminator` id pattern |
| `comp/healthplatform/issues/admissionprobe/` | a **template-only** module (still registered in the bundle) |
| `comp/healthplatform/issues/ad-misconfiguration/` | a **direct reporter** reusing a shared `BuildIssue`, no module |

## Step 1 — Nail the spec first (contract)

First check whether an existing issue already covers this failure — scan `comp/healthplatform/issues/` and the registered `IssueType`s, and extend the existing one rather than adding a duplicate. Then get a complete issue spec: the filled fields, the issue id (a fixed per-type prefix plus a per-occurrence scope **chosen to match the failure's blast radius**), the severity, and the report/resolve lifecycle. Use `/fr:implement-agent-health-issue` if the `fr` plugin is installed; otherwise use the proto and AGENTS.md sections linked above. The id scoping decided here drives Step 3, so settle it now.

## Step 2 — Choose the in-repo reporting path

Decide where the detecting code runs (AGENTS.md "Detection: choosing the right check type" is the authority; the `/fr:choose-registration-path` recommendation maps directly onto these):

- **Built-in issue module** — a new dedicated check the health-platform runner schedules. **Periodic** (runs each tick, resolves by absence) or **startup** (runs once at boot). Use for a new standalone check.
- **Inline reporter** — an existing Go check that already runs adds issue reporting by implementing `check.IssueAwareCheck`; the collector injects the store automatically.
- **Template-only (externally reported)** — the detection already happens elsewhere; you add a package that only provides the `BuildIssue` template, with no runner check (see `admissionprobe`), and the detecting code reports it.
- **Python** — an integration in `integrations-core` calls `datadog_agent.report_issue` / `resolve_issue`. In this repo you only touch the rtloader binding if that plumbing changes.

## Step 3 — Scaffold

Copy the closest example and adapt it: periodic → `comp/healthplatform/issues/docker/`; startup → `comp/healthplatform/issues/invalidconfig/`; template-only → `comp/healthplatform/issues/admissionprobe/`; direct reporter reusing a shared template → `comp/healthplatform/issues/ad-misconfiguration/`.

**Built-in module.** The package has `module.go` (identity consts `IssueName`/`IssueType`/`IssueID`, the Fx wiring, the instance-id helper), `issue.go` (`BuildIssue`), and optionally `check.go` + `check_noop.go` when detection is build-tag-gated. Expose the module through an **Fx provider**, not an `init()`:

```go
type Requires struct { compdef.In; Hostname hostnameinterface.Component }
type Provides struct { compdef.Out; MyIssue issues.Module `group:"healthplatform_issue"` }
func Module() fxutil.Module { return fxutil.Component(fxutil.ProvideComponentConstructor(newModule)) }
func newModule(reqs Requires) Provides { return Provides{MyIssue: &myModule{hostname: reqs.Hostname}} }
```

Import `compdef "github.com/DataDog/datadog-agent/comp/def"` and `"github.com/DataDog/datadog-agent/pkg/util/fxutil"`; request only the deps you use; a package may contribute several `issues.Module` fields (as `docker` does).

Build the instance id to match the failure's **blast radius** (settled in Step 1) — there is no single default, because the backend dedups on `org + issue.Id` alone:

- **Host-local failure** (local Docker socket, disk/permissions, the worked example's logs directory): hash the **bare hostname** + a stable entity key — mirror `docker/module.go`. Do **not** use `IssueDiscriminator` here: it collapses all DaemonSet pods into one backend issue, so the first recovering node resolves it for still-broken nodes.
- **DaemonSet / shared node-config failure**: use `issues.IssueDiscriminator(selfIdent, hostname)` + a stable entity key — mirror `invalidconfig/check.go` `instanceIssueID` — so pods owned by the same DaemonSet collapse into one issue.
- **Cluster-wide failure** (Cluster Agent): put a **stable cluster identifier** in the id so clusters in the same org don't overwrite/resolve each other; clear stored active ids on recovery if the id can fall back to hostname at startup.
- **Cardinality guardrail**: avoid both unscoped bare constants (collisions across hosts/clusters) and ephemeral/high-churn values — pod/container ids, error text, rejected config values (unbounded cardinality).

See `comp/healthplatform/README.md` § "Cluster-wide issue collapse". For a runner module the template must **not** set `issue.Id` — the runner sets it.

**Template-only.** The package provides only the identity consts, the `BuildIssue` template, and the Fx registration — no check `Fn` (see `admissionprobe`). Registering it reports nothing on its own: the component that detects the condition reports it through the runner, which turns each `IssueReport` into a proto `Issue` via the registry. `runner.Run` takes a source and a callback returning the reports:

```go
ids, err := runner.Run("mycomponent", func() ([]runnerdef.IssueReport, error) {
    return []runnerdef.IssueReport{{
        IssueID:   pkgname.IssueID + ":" + suffix, // unique per instance
        IssueName: pkgname.IssueName,              // must match the registered template exactly
        Context:   map[string]string{ /* keys BuildIssue reads */ },
    }}, nil
})
```

Handle the returned error (on a non-nil error the `ids` may be incomplete — do not use them for state diffs). See AGENTS.md "Reporting from an external component (`IssueReport`)".

**Inline reporter.** Report from code that already runs. A **collector-managed check** implements `check.IssueAwareCheck` — add a `healthplatformstore.Component` field and `func (c *Check) SetIssueReporter(r healthplatformstore.Component) { c.issueReporter = r }`, assert `var _ check.IssueAwareCheck = (*Check)(nil)`, and call `ReportIssue` / `ResolveIssue` from `Run()` (see `pkg/collector/corechecks/gpu/gpu.go`); the collector injects the store. A **direct reporter in another component** instead takes the health-platform store as its own dependency and calls the same methods, optionally reusing a shared `BuildIssue` with no module (the `ad-misconfiguration` pattern). Either way you set the full `issue.Id` yourself — unlike a runner module.

**Python.** The integration in `integrations-core` calls `datadog_agent.report_issue` / `resolve_issue`; touch the rtloader binding in `pkg/collector/python` only if that plumbing changes.

## Step 4 — Register the module

**Any package that provides an `issues.Module` must be wired in — a built-in check module _or_ a template-only module like `admissionprobe`.** Add its `Module()` to `fxutil.Bundle(...)` in `comp/healthplatform/bundle.go` with a **normal import** (alphabetical), not a blank import. The registry collects every `issues.Module` tagged `group:"healthplatform_issue"`. Return an empty `Provides` to opt out at construction time. Because config is available in the constructor, config and environment gates are legitimate; keep a gate inside the check `Fn` when a disabled check must still resolve stale issues. For a build-tagged module, add an opposite-tag `module_noop.go` whose `Module()` returns `fxutil.Component()` (see `rofspermissions`).

Only the two reporting paths that contribute **no** `issues.Module` skip bundle wiring: a **collector-managed inline check** (the collector injects the store into any `check.IssueAwareCheck`) and a **direct reporter reusing a shared template** (the `ad-misconfiguration` pattern, no module of its own).

## Step 5 — Tests

Mirror the example's tests: `issue_test.go` (`TestInstanceIssueID_*` for id distinctness and stability, `TestBuildIssue_*`) and `check_test.go` when `check.go` exists. AGENTS.md "Testing requirements" lists the mandatory assertions (notably: the template leaves `Id` empty for a runner module).

Tie the tests to the chosen path: a **built-in or template-only module** needs `issue_test.go` plus the bundle lifecycle test; **template-only** also needs a test that the external caller emits the `IssueReport` with the matching `IssueName`; an **inline/direct reporter** must exercise both report *and* resolve in the detecting Go package's own tests; **Python** integration validation lives in `integrations-core`, and you run `pkg/collector/python` binding tests here only if you changed the binding. For an issue that needs a specific OS or runtime condition, read and invoke the nested e2e skill at `test/new-e2e/tests/agent-health/.claude/skills/write-agent-health-e2e/SKILL.md` (it is nested, so it may not be discoverable from the repo root — open it directly); if it is unavailable, follow AGENTS.md "E2E tests".

## Step 6 — Build, verify, review

- If you added a package, or added imports/build tags to an existing one (e.g. an inline or direct reporter), regenerate Bazel **and** `go.mod`: with `bazel` on your PATH, `dda inv tidy` runs the full pipeline — `go.mod`/`go.sum` tidy, `deps/go.MODULE.bazel`, gazelle, and the `bazel/go_tags/closure_tags.bzl` tag manifest (see `tasks/go.py`). `bazel run //:gazelle` alone only updates `BUILD.bazel` files; it does **not** touch `go.mod` or the tag manifest (the manual equivalent is `bazel run //:gazelle -- <dir>` + `dda inv tidy` + `dda inv go.write-tag-manifest`). Without `bazel` on PATH, `dda inv tidy` quietly does a Go-only pass and leaves BUILD files stale. Confirm the new package got a `go_library` (and `dd_agent_go_test`) in its `BUILD.bazel`.
- Run tests in the package you changed: a new module → `dda inv test --targets=./comp/healthplatform/issues/<pkg>/...`; an inline/direct reporter → the detecting package's own tests; Python → validation in `integrations-core` (binding tests in `pkg/collector/python` only if you touched the binding). When registration changed, also run the bundle lifecycle: `dda inv test --targets=./comp/healthplatform/...`.
- Walk the "Code review checklist for AI agents" in AGENTS.md before opening the PR.
- Cross-repo: add the dd-source catalog template for the new `issue_type`, or it reports as `other` and misses enrichment.

The runner only runs when `health_platform.enabled` is true.

## Step 7 — QA

When the PR build exists, run `/fr:verify-agent-health-issue` from the `fr` plugin. It runs the staging QA from [QA: Verify Each Hop](https://datadoghq.atlassian.net/wiki/spaces/FRM/pages/7445480972/QA+Verify+Each+Hop): it reads the issue back on the served surfaces, then tests the lifecycle, false positives and false negatives, and the AI prompt. Pass it this PR's CI pipeline id, so the test environment installs your build. It writes Artifact A for this PR. Step 6 proves the code builds and its tests pass; QA proves the issue is served, calibrated and fixable. When the `fr` plugin is not installed, follow that "QA: Verify Each Hop" runbook by hand against a staging environment running your build.

## Worked example

Request: *"Report a periodic Agent Health issue when the Agent cannot write to its logs directory on this node."*

- Step 1 (spec, via `/fr:implement-agent-health-issue`): first confirm no existing issue covers it (the `docker_socket_*` and `invalidconfig` types do not). Host-local failure → the id scopes by host (prefix + hash of hostname + logs path); severity `ISSUE_SEVERITY_HIGH`; report while unwritable, resolve by absence.
- Step 2: a **built-in periodic module** (new standalone check).
- Step 3: copy `issues/docker/` (periodic); set the identity consts, the Fx `Requires`/`Provides`/`Module()`/`newModule`, and `instanceIssueID` (hostname + logs path); leave `issue.Id` unset in `BuildIssue`.
- Step 4: add `logdirwritable.Module()` to `fxutil.Bundle(...)` in `bundle.go` with a normal import.
- Step 5: `TestInstanceIssueID_*` + `TestBuildIssue_*`; e2e via the nested `write-agent-health-e2e` skill.
- Step 6: `dda inv tidy` (with `bazel` on PATH — regenerates BUILD, `go.mod`, and the tag manifest), then `dda inv test --targets=./comp/healthplatform/issues/logdirwritable/...`; add the dd-source catalog template for `log_directory_not_writable`.

## Completion checklist

- [ ] Reporting path chosen (module / inline / template-only / Python).
- [ ] Issue id scoped to the failure's blast radius; `Id` left unset in a runner module's `BuildIssue`.
- [ ] Every `issues.Module` registered in `bundle.go` — built-in **and** template-only; only collector-managed inline checks and direct reporters skip it.
- [ ] Tests run in the package that changed, mirror the example, and pass; e2e added if the issue needs an environment.
- [ ] If you added a package or new imports/build tags, `dda inv tidy` (with `bazel` on PATH) regenerated `BUILD.bazel`, `go.mod`, and the tag manifest; bundle lifecycle re-run if registration changed.
- [ ] dd-source catalog template added for the `issue_type` — or, if you lack dd-source access, a follow-up filed/linked (see Report back).
- [ ] AGENTS.md "Code review checklist for AI agents" walked.
- [ ] QA run with `/fr:verify-agent-health-issue`; Artifact A attached to this PR.

## Report back

End with a short summary: the chosen reporting path, the `issue_type` and how its id is scoped, the validation results (which tests/commands passed), and the dd-source catalog status. For example:

> Path: built-in periodic module. `issue_type: container_runtime_socket_unreadable`, id scoped by host (hostname + socket set). Validation: `dda inv test --targets=./comp/healthplatform/issues/dockersock/...` green; `dda inv tidy` clean. Catalog: template added in `dd-source#NNNN` (or: pending — no dd-source access, follow-up filed).

If you lack `dd-source` access, don't block on the catalog template: record it as a cross-repo follow-up here and in the PR description (file or link a `dd-source` task). See `## Prerequisites` for the full setup.
