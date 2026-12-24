# Health Platform — AI Agent Guide

## Architecture

The Health Platform detects, stores, and ships agent health issues to the Datadog backend.

Two paths lead issues into the store:

```
Path A — built-in checks (runner-mediated)

  Runner  ──►  HealthCheckFunc (detect)  ──►  IssueReport  ──►  Registry.BuildIssue (optional)  ──►  Store
                                                                         │ fallback if no template       │
                                                                    minimal proto ──────────────────────►┘
                                                                                                         │
Path B — external reporters (direct)                                                                     │
                                                                                                         │
  component calls store.ReportIssue(issue) ──────────────────────────────────────────────────────────────┘
                                                                                                         │
                                                                                      Egress  ──►  Forwarder
                                                                                                        │
                                                                    POST /api/v2/agenthealth  ▼
                                                                                   agenthealth-intake.<site>
```

> **Store mutations are asynchronous.** `store.ReportIssue` and `ResolveIssue` validate, record the change and return without waiting; a single worker applies them later. Each issue has at most one pending change, and later calls on it fold into it, so intermediate steps (a report resolved before it applied, a resolution reported again) never apply (see `store/impl/pending.go`). Changes to issues the store holds, or resolved within the last day, are only dropped while the store stops. Reports of new issues are bounded per `IssueType`, whatever their ID (overridable with a `NewIssueLimits` map keyed by issue type), and in total, and, before restore, resolutions of unknown issues have a bound of their own (once restored, they change nothing and are dropped without error): over a bound, `ReportIssue` or `ResolveIssue` returns `ErrQueueFull`. Nothing retries a dropped change, and in-process callers of `ResolveIssue` ignore the error: the store already logs the drop and counts it. A query right after a call may not reflect it yet, so tests against the real store must wait for the change: `require.Eventually` in general, `flush` inside `store/impl`, or, for tests of the whole bundle in this package, a `testing/synctest` bubble with the in-memory fakeintake and `waitForReports` (see `store_integration_test.go`).

Use **Path A** when you want to delegate detection logic and evaluation scheduling to the health platform component. Use **Path B** when an existing component (the collector, autodiscovery) already detects the condition and should call `store.ReportIssue` directly with a fully-built proto `Issue`. Remote agents such as system-probe publish `HealthIssueReport` snapshots containing the issue name, context and tags; their templates must be registered in the Core Agent, which owns issue construction and IDs.

The Remote Agent Registry (RaR) contributes a `remotehealth.Provider` through the `healthplatform_remote_provider` fx group for on-demand health queries; it does not cache reports or schedule health polls. The health platform's `remotehealth` component polls providers in that group every `health_platform.remote_poll_interval` (30s by default; non-positive values use 30s), when at least one provider has a non-nil `Collect` and the health store, issue registry and hostname are available and both `remote_agent.registry.enabled` and `health_platform.enabled` are enabled.

It builds each report from the Core's registered template for its issue name, adds report tags, and assigns `issues.RemoteIssueID(template.IDPrefix(), flavor, host)`, formatted as `<prefix>:remote-<flavor>:<16-hex host hash>` and distinct from the GPU check's local ID. Templates without `IDPrefix()` can't be reported remotely. RaR drops results from sessions no longer registered under the same flavor and folds the remaining results into one snapshot per flavor. Remotehealth aggregates snapshots with the same owner across providers; the store holds ownership per `remotehealth:<flavor>` through `ReconcileIssues(owner, issues, true)`, resolving only that owner’s omitted active or pending issues; the reconcile owner is persisted with the issue in local state. If any session or issue build fails, the poll passes `resolveOmitted=false` to retain ownership without resolving omitted issues. Short registration gaps preserve issues, and refused reports retain existing ownership. Owners absent from snapshots for more than ten poll intervals (5 minutes by default) have their owned issues resolved.

Polling starts with the component lifecycle; shutdown cancels and waits for an in-flight poll. Binaries without a callable provider do not poll.

The GPU check preserves remote issues when resolving its local issues. With the registry disabled, system-probe's internal GPU sub-states are not reported; Core still reports failures it can observe directly.

### Classifying an existing reporting path

Run `dda inv healthplatform.classify --issue=<IssueType> --format=json`, or select
a producer with `--path=<repo-relative-path>`. The command returns versioned,
AST-backed evidence for identity/scope, detection, payload construction, reporting,
resolution, config gates, and build constraints. See the
[classification guide](../../doc/impl/subsystem/health/classify-reporting-path.md)
and the [investigation skill](../../.agents/skills/detect-agent-health-issue/SKILL.md)
when starting from an engineer's description.

Classify mechanism, trigger, and transport separately. `Issue.Source` is a
component label. A timer does not imply Path A: the admission probe reports
directly on its own timer, and its registered module supplies only a template.
Likewise, collector execution can call an injected reporter directly. Trace
`SetIssueReporter`/`NewCheckWrapper`, Python/CGO callbacks, or remote gRPC forwarding
as wiring; adapters alone do not establish the producer's detection predicate.

For Path A, verify a non-nil built-in callback or a direct `runner.Run` caller.
A built-in check is registered when its package's `Module()` provides it to the
`healthplatform_issue` Fx value group and `bundle.go` lists that `Module()`; a
constructor may also return an empty `Provides` to opt out. One check may report several identities, and
direct reporters may share a package without `module.go`. Preserve competing
candidates and unresolved dispatch; source discovery does not establish which
build variants or config gates are active in a deployed Agent. Keep this tooling
under `tasks/` and documentation; it must add no Agent runtime footprint.

Sub-package roles:

| Sub-package | Role |
|---|---|
| `issues/<module>/` | Detection + remediation bundled per issue type |
| `issueregistry/` | Consumes the `healthplatform_issue` Fx value group into a `Registry` at startup |
| `runner/` | Executes `HealthCheckFunc`, translates `IssueReport` → proto `Issue` via the registry (falls back to a minimal proto when no template is registered) |
| `scheduler/` | Drives periodic checks on a timer |
| `remotehealth/` | Polls grouped remote health providers, builds issues, and reconciles them through the store |
| `store/` | Persists the current issue set across agent restarts |
| `egress/` | Periodically fetches issues from the store and sends them |
| `forwarder/` | Stateless HTTP client; POSTs a `HealthReport` to the Datadog intake |
| `status/` | Renders health platform state (active issues, egress send pipeline health) into `agent status` |

> **`HealthCheckFunc` returns `IssueReport`, not `*Issue`.** The function signature is `func() ([]IssueReport, error)` — a check cannot return a fully-formed proto issue. If you need full control over all proto fields, use Path B and call `store.ReportIssue` directly.
> `BuildIssue` is optional on Path A: when no template is registered for an `IssueName`, the runner builds a minimal proto from the `IssueReport` fields directly. When a template *is* registered but `BuildIssue` errors, the minimal proto still gets `IssueType` from `Template.IssueType()` — only the fully-unregistered case ships an empty `IssueType`.

### Consuming healthplatform components from other code

**From an Fx component** — add the interface to your `Requires` struct; Fx injects it automatically:

```go
import (
    runnerdef "github.com/DataDog/datadog-agent/comp/healthplatform/runner/def"
    storedef  "github.com/DataDog/datadog-agent/comp/healthplatform/store/def"
)

type Requires struct {
    fx.In
    // ... your other deps
    HPRunner runnerdef.Component  // call runner.Run(source, fn) to report via a HealthCheckFunc
    HPStore  storedef.Component   // call store.ReportIssue(issue) for direct reporting (Path B)
}
```

**From non-component code** (a legacy package, a utility, etc.) — receive the interface as a parameter; never import the `impl` package directly:

```go
func NewMyChecker(store storedef.Component) *MyChecker {
    return &MyChecker{store: store}
}
```

The `def` packages (`runner/def`, `store/def`, etc.) contain only interfaces and types — safe to import from anywhere with no circular-dependency risk.

---

## Telemetry

The `checks` COAT profile exports one metric every 900 seconds:

- `health_platform.active_issues{issue_type,severity}`: active instance count, including restored issues; update under `issuesMux` after store and lifecycle mutations. `severity` is the `IssueSeverity` enum name (for example `ISSUE_SEVERITY_HIGH`), and is persisted with each issue so restored issues keep it.

Use proto `IssueType` (`PersistedIssue.ProtoIssueType`) for the `issue_type` tag; `issuesByName` and the legacy `PersistedIssue.IssueType` hold display names. COAT drops zero-valued metrics.

Count active instances from persisted state by proto type, excluding records without a display name as restoration does. Empty proto types from older state or unregistered issues share one series, and records restored without a severity (from state written before severity was persisted, or from the Agent Health API, which returns none) count as `ISSUE_SEVERITY_UNSPECIFIED`, in the same series as issues reported without one; refresh the previous labels when re-reporting changes the proto type or severity so their gauge cannot remain stale.

## Module file layout

Issue packages live under `comp/healthplatform/issues/<pkgname>/`. The required files depend on which path the issue uses.

### Path A (runner-mediated) or reusable `BuildIssue` template

| File | Purpose | Required? |
|---|---|---|
| `module.go` | Constants (`IssueName`, `IssueID`), Fx `Module()` registration, struct, interface impl | Yes |
| `issue.go` | `BuildIssue` implementation and template struct | Yes |
| `check.go` | Built-in detection logic (`HealthCheckFunc`) | Only if the module self-detects |
| `check_noop.go` | No-op stub gated behind the opposite build tag | Required when `check.go` has a build constraint |
| `BUILD.bazel` | Bazel build definition | Yes |

When `check.go` carries a build tag (e.g. `//go:build docker`), `check_noop.go` must exist with the negated tag and a stub `Check` function that returns `nil, nil`. Without it the package fails to compile on other platforms.

### Path B (direct reporters with shared `BuildIssue`)

When the issue is detected externally and the external component calls both `BuildIssue` and `store.ReportIssue` directly, a module registration is not required. Use this layout:

| File | Purpose | Required? |
|---|---|---|
| `<type>_issue.go` | Exported constants (`IssueName`, `IssueID`), `BuildIssue` struct and implementation | Yes |
| `BUILD.bazel` | Bazel build definition | Yes |
| `module.go` / `Module()` | Module registration | **No** — skip entirely |

An issue used only by direct reporters does **not** need an Fx issue module in `bundle.go`. External reporters import the package directly to access `IssueName`, `IssueID`, and `BuildIssue`. When the same issue is also sent as an `IssueReport` through the runner, register its template with both built-in checks returning `nil`, even if other issues in its package use only direct reporting. For example, `gpuenvironment/sysprobedata` registers the system-probe data issue so direct and remote reporters share the same remediation. Keep Fx registration in a separate subpackage when remote agents import the shared issue package, so those agents do not inherit the registry and runner dependencies. Multiple issue types sharing a package (e.g. annotation + template errors in `ad-misconfiguration`) are supported; each gets its own `<type>_issue.go` file with its own constants and `BuildIssue` struct; shared helpers live in `<type>_issue.go` of the primary type or a dedicated shared file.

---

## Naming conventions

Each issue module exposes four identity fields. Get them wrong and either the registry panics at startup or the UI groups issues incorrectly.

### `IssueID` — kebab-case base, entity-specific suffix

- **Base constant** (the exported `IssueID` or `AnnotationIssueID` / `TemplateIssueID` etc.): lowercase letters, digits, and hyphens only — e.g. `"rofs-permissions"`, `"ad-annotation"`.
- **Full instance ID** (base + colon-separated suffix): the suffix is appended by the caller and may contain entity-specific characters such as `/`, `://`, spaces, or parentheses that naturally appear in Kubernetes entity names, container IDs, or UUIDs — e.g. `"ad-annotation:kube_service://default/my-svc"`, `"ad-template:nginx:containerd://abc123:deadbeef"`. Do not sanitize these away; the full ID is only used as a store map key, not displayed directly.
- Scope: unique per issue *instance* — used as the store's map key
- Export the base as a `const` in the issue file (or `module.go` when a module exists)
- Never embed spaces or uppercase letters **in the base**

### `IssueName` — Title Case, stable per type

- Format: must match `^[A-Z][a-zA-Z0-9 -]*$`
- Scope: unique per issue *type* — used as the template registry key
- Must be *identical* for every instance of the same type; never vary it per-instance
- Export as `const IssueName` in the issue file (or `module.go` when a module exists) and alias it as a package-private `const issueName = IssueName` in the `BuildIssue` file

**Shared `IssueName` for external reporters:** when an external component (outside `issues/`) needs to reference `IssueName` to file reports, define the constant in the issue package itself (e.g. `admisconfig.AnnotationIssueName`) — the external reporter already imports that package to call `BuildIssue`. There is no need to mirror the constant in `store/def`.

### `IssueType` — snake_case, stable per type, caller-set

- Format: `IssueName` lowercased with spaces replaced by underscores (hyphens are preserved) — e.g. `"Check Execution Failure"` → `"check_execution_failure"`, `"Read-Only Filesystem Error"` → `"read-only_filesystem_error"`
- Scope: same scope as `IssueName` — unique per issue *type*
- **The agent never derives this value at runtime.** Each module defines its own `const IssueType` next to `IssueName` (following the same format rule above) and sets it explicitly in `BuildIssue`, exactly like `IssueName`. `store.ReportIssue` passes it through unmodified — it is not validated, backfilled, or overwritten. Any default derivation from `IssueName` for issues that omit it is the backend's responsibility, not the agent's — do not add that logic here to avoid duplicating it.
- Export as `const IssueType` in the issue file (or `module.go` when a module exists) and alias it as a package-private `const issueType = IssueType` in the `BuildIssue` file
- Path A modules also implement `Template.IssueType() string` (mirroring `IssueName() string`) returning the same const — the runner's minimal-fallback proto uses it when `BuildIssue` errors
- Preserved across the full lifecycle: `store.ReportIssue`, `ResolveIssue`, and `restorePersistedState`'s resolved-tombstone reconstruction all carry it through unchanged, same as `IssueName`

### `Title` — human sentence, instance-specific

- Set inside `BuildIssue`, not a constant
- Embed the most actionable instance-specific value from `context` (entity name, path, check name)
- A static title is acceptable only for true singleton issues where there is genuinely one possible instance

---

## Implementing `BuildIssue`

`BuildIssue(context map[string]string) (*healthplatform.Issue, error)` is the remediation contract. Follow these rules exactly.

### Context access

Always provide a default for every key; never panic on a missing key:

```go
checkName := context["checkName"]
if checkName == "" {
    checkName = "unknown"
}
```

Declare every context key your module reads as a package-private `const` at the top of `issue.go` (e.g. `contextKeyConfigPath = "config_path"`). This makes the contract between the check and the template explicit.

### Required proto fields

| Field | Rule |
|---|---|
| `IssueName` | Must equal the `IssueName` const — never vary |
| `IssueType` | Must equal the `IssueType` const — never vary. Must be `IssueName` lowercased with spaces replaced by underscores |
| `Title` | Embed the most actionable instance-specific value; avoid static titles |
| `Description` | One-sentence diagnosis with relevant, secret-safe error details |
| `Category` | Subsystem slug. Controls UI tab routing: `"configuration"` → Configuration tab; `"integration"` or `"check"` → Integrations tab; other values → default tab. Examples from existing modules: `"check-execution"`, `"autodiscovery"`, `"filesystem"`. New values can be created. |
| `Location` | Where the issue was detected (examples: `"collector"`, `"agent"`, `"autodiscovery"`). New values can be created. |
| `Severity` | One of `ISSUE_SEVERITY_LOW`, `ISSUE_SEVERITY_MEDIUM`, `ISSUE_SEVERITY_HIGH` |
| `Source` | Reporting component (examples: `"agent"`, `"collector"`, `"autodiscovery"`). New values can be created. |
| `Remediation.Summary` | One actionable sentence |
| `Remediation.Steps` | Numbered, ordered from fastest/cheapest to most invasive |
| `Tags` | Lowercase slugs; always include the subsystem and any relevant entity name |
| `Extra` | `structpb.Struct` — include all context keys so the UI can render them |

**Never set `issue.Id`** inside `BuildIssue` — the runner sets it on the returned issue (from `IssueReport.IssueID`) before forwarding to the store. Tests assert `assert.Empty(t, issue.Id)`.

> **Path B callers** who build and report issues directly (not via a `HealthCheckFunc`) must set `issue.Id` themselves — `store.ReportIssue` rejects an empty id.

### Remediation steps

- Step 1 is always the fastest diagnostic command (`agent status`, `agent configcheck`, etc.)
- Include the exact CLI command text in the step string
- Add optional steps conditionally based on context values; keep `Order` contiguous and 1-indexed:
  ```go
  steps = append(steps, &healthplatform.RemediationStep{
      Order: int32(len(steps) + 1),
      Text:  "Check known issues for version " + checkVersion,
  })
  ```
- When the error type determines different remediation paths, use a helper (such as `buildAnnotationContent`) to keep `BuildIssue` readable — see `ad-misconfiguration/annotation_issue.go`

---

## Detection: choosing the right check type

### No built-in check (externally reported)

Use when detection happens in another component (the collector, autodiscovery). Both `BuiltInPeriodicHealthCheck()` and `BuiltInStartupHealthCheck()` return `nil`. Example: `admissionprobe`.

For the simplest externally-reported case where no runner template is needed at all, skip the module entirely and use Path B layout — see `ad-misconfiguration` for an example.

### Startup-only check

Use when the condition can only change at restart (filesystem layout, config schema). Return a `*runnerdef.BuiltInHealthCheck` from `BuiltInStartupHealthCheck()`, `nil` from the periodic method. Example: `invalidconfig`, `rofspermissions`.

### Periodic check

Use when the condition can change while the agent is running (connectivity, remote endpoint). Return a `*runnerdef.BuiltInPeriodicHealthCheck` with an explicit `Interval`. Use `Interval: 0` to fall back to the scheduler's default.

### `IssueNames` — usually leave it unset

`Registry.RegisterModule` appends the owning module's own `module.IssueName()` to `IssueNames` — it does not overwrite the slice. Most modules should still leave `IssueNames` unset and let that auto-append handle it; setting it to your own module's name is redundant.

The one sanctioned exception: pre-populate `IssueNames` with *other* modules' issue names when `Fn` also reports under names owned by template-only modules that contribute no check of their own (see `comp/healthplatform/issues/docker` — the shared check reports both `docker_socket_permission` and `docker_socket_unavailable`, so `dockerPermissionsModule.BuiltInPeriodicHealthCheck` pre-seeds `SocketUnavailableIssueName` so `bundle.go`'s restart-resolution seeding covers both names). Without this, a persisted issue under the second name would never resolve after a restart.

---

## Registration (Path A only)

> Skip this section for issues used only by Path B reporters; shared runner templates still contribute to the issue group.

```go
type Requires struct {
    compdef.In
    Config config.Component
}

type Provides struct {
    compdef.Out
    Module issues.Module `group:"healthplatform_issue"`
}

func Module() fxutil.Module {
    return fxutil.Component(fxutil.ProvideComponentConstructor(newModule))
}

func newModule(reqs Requires) Provides {
    return Provides{Module: &myIssueModule{cfg: reqs.Config}}
}
```

- Import `compdef "github.com/DataDog/datadog-agent/comp/def"` and `"github.com/DataDog/datadog-agent/pkg/util/fxutil"`.
- Request only the dependencies the module uses; omit `Requires` for a zero-argument constructor.
- Use a direct top-level `issues.Module` field tagged `group:"healthplatform_issue"`; no provider wrapper is needed.
- Add the package's `Module()` to `fxutil.Bundle(...)` in `bundle.go` with a normal import.
- Return an empty `Provides` to opt out at construction time; the registry skips nil group members in its registration loop.
- Config is available in the constructor, so config and environment gates are legitimate. Keep gates inside `Fn` when the check must still resolve stale issues after being disabled.
- For build-tagged modules, add an opposite-tag `module_noop.go` exposing `Module()` that returns `fxutil.Component()`; see `rofspermissions`.
- Modules needing `*selfident.SelfIdent` receive the single shared provider from `bundle.go`; workloadmeta is optional.
- Issue names must be unique; the registry warns and ignores duplicates. Fx group order is unspecified.

---

## Reporting from an external component (`IssueReport`)

When your component detects an issue and calls `runner.Run`, populate `IssueReport` like this:

```go
runnerdef.IssueReport{
    IssueID:   pkgname.IssueID + ":" + specificSuffix, // unique per instance
    IssueName: pkgname.IssueName,                       // must match module.IssueName() exactly
    Source:    "mycomponent",                           // or leave empty; runner fills from Run's source arg
    Context:   map[string]string{
        "key": value,                                   // keys must match what BuildIssue reads
    },
    Tags: []string{"optional-extra-tag"},               // appended to template's default tags
}
```

`IssueName` in the report must match the value returned by `module.IssueName()` — the runner uses it as the registry lookup key to find the template.

---

## Testing requirements

### `issue_test.go` — always required

Every `BuildIssue` implementation must have a table-driven test. Mandatory assertions:

```go
assert.Empty(t, issue.Id)                          // Id is set by the caller, never the template
assert.Equal(t, IssueName, issue.IssueName)        // IssueName is stable
assert.Equal(t, IssueType, issue.IssueType)        // IssueType is stable
assert.Equal(t, expectedTitle, issue.Title)
assert.Contains(t, issue.Description, expectedSub)
assert.Equal(t, expectedStepCount, len(issue.Remediation.Steps))
require.NotNil(t, issue.Extra)
// verify all Extra fields are present:
fields := issue.Extra.GetFields()
assert.NotNil(t, fields["entity_name"])
```

Required test cases:
- Happy path with a fully-populated context
- Missing/empty context keys → verify defaults are applied correctly
- One test case per branch of any conditional remediation path
- `nil` context map (must not panic)

### `check_test.go` — required if `check.go` exists

- Test both the "issue found" and "no issue" return paths
- Use real objects (temp dirs, real config) — do not mock the thing being checked

### Integration tests with fakeintake — when the issue is self-contained

Use a fakeintake-backed integration test when the issue can be triggered and verified entirely in-process — no provisioned VM or real agent binary needed. These live in **`comp/healthplatform/bundle_test.go`** alongside the existing bundle tests.

The pattern (see `TestIssueStateLifecycleForwarded`):
1. Start an in-process fakeintake server: `fi := fakeintakeserver.NewServer(...); fi.Start()`
2. Boot the full bundle with `fxutil.Test`, pointing `health_platform.forwarder.dd_url` at `fi.URL()`
3. Trigger the condition by calling `store.ReportIssue(...)` or `scheduler.Schedule(...)`
4. Poll `fiClient.GetAgentHealth()` and assert on issue state (`ISSUE_STATE_ACTIVE`, `ISSUE_STATE_RESOLVED`)

Use this when the issue is triggered by agent-internal logic (a startup check, a config validation) and does not require a specific OS environment.

### E2E tests — when the issue requires a specific environment

Use a full E2E test when triggering the issue requires a specific OS state, Docker daemon, or runtime condition (e.g. a read-only filesystem, a live Docker socket). These live in **`test/new-e2e/tests/agent-health/<module>_test.go`**.

The pattern:
- Use `awshost.Provisioner` for standard host issues, or a Docker-enabled provisioner for Docker-specific ones
- Trigger the condition via `suite.Env().RemoteHost.MustExecute(...)` inside the `IssueDetection` sub-test
- Fix it via `suite.UpdateEnv(...)` (config change) or another `MustExecute` + agent restart in `Resolution`
- Assert only via `fakeIntake.GetAgentHealth()` — never via `agent diagnose`
- See `docker_permission_test.go` and `admission_probe_test.go` for the full pattern
- Use the `/write-agent-health-e2e` skill (invoked from `test/new-e2e/tests/agent-health/`) to scaffold the test file

### Committed tests vs the staging QA

The integration and E2E tests above run on a fakeintake. They guard the reported payload against regressions in CI. They do not prove that the issue is served, calibrated or fixable. That is the staging QA in [QA: Verify Each Hop](https://datadoghq.atlassian.net/wiki/spaces/FRM/pages/7445480972/QA+Verify+Each+Hop), run once per PR with `/fr:verify-agent-health-issue`. You need both.

The CI job `new-e2e-agent-health` inherits the shared E2E triggers of `.on_e2e_main_release_or_rc` in `.gitlab-ci.yml`: main, release and RC pipelines, and changes to the shared E2E framework. It also runs when `comp/healthplatform/**` or `test/new-e2e/tests/agent-health/**` change. Otherwise it is manual on a regular PR pipeline, for example when your reporter lives in the admission probe or the DogStatsD drop detector — start it by hand, or add your path to `.on_healthplatform_or_e2e_changes` in `.gitlab/test/e2e/e2e_agent_health.yml`. The manual fallback is unavailable in light pipelines and in pipelines with E2E disabled: `.on_e2e_main_release_or_rc` applies `when: never` in both cases before the `.manual` rule is reached, so the job does not show up at all.

### Running tests

Unit and integration tests:
```bash
# Unit tests for an issue module
dda inv test --targets=./comp/healthplatform/issues/<pkgname>/...

# Bundle integration tests (includes fakeintake lifecycle tests)
dda inv test --targets=./comp/healthplatform/...
```

E2E tests:
```bash
dda inv new-e2e-tests.run --targets=./tests/agent-health/... --run=^Test<Module>Suite$
```

---

## Code review checklist for AI agents

When reviewing any PR that adds or modifies a health-platform issue, verify every item below before approving.

### Was a new issue added or an existing one modified?

Check whether the diff touches `comp/healthplatform/issues/` or any call site that calls `store.ReportIssue` or `BuildIssue`. If yes, apply the checklist below.

### `IssueID` checks

- [ ] The base `IssueID` constant is kebab-case: `[a-z0-9-]+` (e.g. `"ad-annotation"`, `"rofs-permissions"`)
- [ ] The full instance ID (base + colon-separated suffix) is unique per issue instance and used consistently between the report and resolve call sites
- [ ] No spaces or uppercase letters in the base constant
- [ ] For Path B reporters: `issue.Id` is set to the full instance ID before calling `store.ReportIssue`

### `IssueName` checks

- [ ] `IssueName` matches `^[A-Z][a-zA-Z0-9 -]*$` (Title Case, no special characters)
- [ ] `IssueName` is a `const`, not a string literal — identical at every report site for the same issue type
- [ ] `IssueName` in the filed issue matches the one registered by the module (Path A) or the exported constant (Path B)
- [ ] `issue.IssueName` is **not** set inside `BuildIssue` to a value derived from the context (it must be the fixed `issueName` const)

### `IssueType` checks

- [ ] `IssueType` is a `const`, exported next to `IssueName`, and equals `IssueName` lowercased with spaces replaced by underscores (hyphens preserved)
- [ ] `issue.IssueType` is set inside `BuildIssue` to the fixed `issueType` const — it is not computed at runtime and not left empty
- [ ] Minimal fallback issues built at call sites (when `BuildIssue` errors) also set `IssueType` from the same package constant
- [ ] For Path A modules: the `Module` struct implements `IssueType() string` returning the same const (mirrors `IssueName()`)

### `Title` checks

- [ ] `Title` is set inside `BuildIssue`, not as a constant
- [ ] `Title` embeds at least one instance-specific value (entity name, check name, path) — a title identical for every instance is a red flag
- [ ] `Title` does **not** simply repeat `IssueName`; it adds context (e.g. `IssueName + " on '" + entityName + "'"`)

### Other required proto fields

- [ ] `Description` includes relevant error details without exposing secrets
- [ ] `Category`, `Location`, `Severity`, `Source` are all populated
- [ ] `Remediation.Summary` and at least one `Remediation.Steps` entry are present
- [ ] `Extra` is a `structpb.Struct` containing all context keys
- [ ] `Tags` contains at least the subsystem slug

### Path / layout checks

- [ ] If the issue uses Path A (runner-mediated): `module.go` exposes `Module()` providing a `group:"healthplatform_issue"` member and `bundle.go` includes it
- [ ] If the issue uses only Path B (direct reporter): no Fx issue module is needed; register a template when runner reporters also use the issue
- [ ] `BuildIssue` does **not** set `issue.Id` (Path A) — the runner sets it. Path B callers set it before `store.ReportIssue`
- [ ] Test file asserts `assert.Empty(t, issue.Id)` inside `BuildIssue` tests (Path A) or that `Id` is non-empty before `store.ReportIssue` (Path B)

---

## Anti-patterns

| Anti-pattern | Why it breaks |
|---|---|
| Varying `IssueName` per instance | Breaks registry lookup and UI aggregation |
| Registering issue modules through package globals | Use the Fx value group; constructors receive config and can gate on it |
| Gating a check at construction time when it must resolve stale issues | Keep that gate inside `Fn` so stale issues resolve when the check is disabled |
| Pre-populating `IssueNames` with your own module's `IssueName()` | Redundant — `RegisterModule` appends it automatically |
| Leaving `issue.IssueType` unset in `BuildIssue` | The agent does not backfill it from `IssueName`; the field ships empty |
| Computing `IssueType` at runtime instead of a fixed const | Duplicates logic that belongs to the backend; drifts silently if the naming rule ever changes |
| Indexing `context` without a default | Silently embeds empty strings in titles/descriptions |
| Defining `issueName` or `issueType` as a string literal instead of aliasing the exported const | The two diverge silently; use `const issueName = IssueName` / `const issueType = IssueType` |
| Adding an Fx issue module to `bundle.go` for a pure Path B issue | Unnecessary boilerplate; the runner registry is never consulted for direct reporters |
| Mirroring `IssueName` in `store/def/constants.go` when external reporters already import the issue package | Unnecessary indirection; reference the constant from the issue package directly (e.g. `admisconfig.AnnotationIssueName`) |
| Omitting `check_noop.go` for a build-tag-constrained `check.go` | Package fails to compile on other platforms |
| Hardcoding config values or secrets in context maps | Keep configured values out of issue reports; use the existing scrubber for user-supplied text that must be included |
