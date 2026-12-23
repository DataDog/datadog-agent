# Report health issues without dependency bloat

Reuse the Health Platform already wired into the process. A reporter should receive `store/def.Component` or `runner/def.Component`, or use an existing language or RPC bridge. Creating another store or importing the bundle from reporting code broadens the dependency graph without improving reporting.

For host Agent reporting changes, “without increasing RSS” means showing no measurable idle PSS regression and staying within the existing artifact size gates. PSS is the memory measure used by the runtime experiment; it is not interchangeable with RSS or package size. This guide does not change SMP's existing CI failure policy or introduce a new blocking memory gate.

## Understand the two costs

| Cost | What determines it | Existing evidence |
| --- | --- | --- |
| Artifact size | Linked code and data, including transitive imports and package initialization | The static quality gates measure on-disk and on-wire package size; see <<<repo("tasks/static_quality_gates/gates.py", "their implementation")>>> and <<<repo("test/static/static_quality_gates.yml", "flavor budgets")>>>. |
| Runtime memory | Allocations, retained issues, queues, goroutines, detector state and reporting work | SMP's <<<repo("test/regression/container/quality_gates/quality_gate_idle/experiment.yaml", "idle experiment")>>> bounds `total_pss_bytes`; see the <<<repo("test/regression/README.md", "regression workflow")>>> for baseline comparisons. |

The import `github.com/DataDog/datadog-agent/comp/healthplatform` reaches <<<repo("comp/healthplatform/bundle.go", "the bundle")>>>, its issue modules, and Fx wiring. The core Agent already includes that bundle in <<<repo("cmd/agent/subcommands/run/command.go", "its composition root")>>>. Reusing an already-linked dependency does not link another copy per call site, so the dependency contribution can be approximately zero; new call-site code and runtime work can still cost space and memory.

Check every affected flavor. A dependency that is already present in the full Agent can introduce a substantial closure into smaller binaries. Pay particular attention to the `dogstatsd_*`, `iot_agent_*`, and `docker_cws_instrumentation_*` static gates. The IoT flavor already has some Health Platform wiring; adding a previously absent detector dependency can still make it grow.

Go dependencies are package-scoped. Importing an issue package just for `IssueName` or `BuildIssue` also reaches the detector and registration code compiled in that package, subject to build tags and linker elimination. A template-only issue package can be appropriate, but an issue package containing Docker or Kubernetes detection is not a free constants library. Inspect its entire import closure for each affected flavor.

`health_platform.enabled: false` controls runtime behavior; it cannot remove linked imports. It also does not prove reporting has zero allocations. The real store's <<<repo("comp/healthplatform/store/impl/store.go", "`ReportIssue` implementation", match="^func .* ReportIssue")>>> validates the issue, clones the protobuf and queues the mutation. The worker retains issue state, while reads and egress can make further copies. Bound payload sizes and issue cardinality, reuse stable issue IDs, and resolve recovered conditions through the existing lifecycle.

## Choose the reporting path

| Caller | Supported pattern | Wiring and example |
| --- | --- | --- |
| Built-in health check | Implement `issues.Module`, return startup or periodic `HealthCheckFunc` values, and let the runner and scheduler report them. | Register with `issues.RegisterModuleFactory(NewModule)` in `init()` and blank-import the module in the bundle. See <<<repo("comp/healthplatform/issues/module.go", "the module contract")>>> and <<<repo("comp/healthplatform/issues/invalidconfig/module.go", "a module")>>>. This checkout uses the factory registry; it has no `healthplatform_issue` Fx group. |
| Fx component | Add `store/def.Component` to `Requires` and call `ReportIssue` with a complete issue. Inject `runner/def.Component` when a registered template and `HealthCheckFunc` are appropriate. | The application composition root supplies the existing bundle. See <<<repo("comp/core/autodiscovery/impl/configmgr.go", "Autodiscovery reporting")>>>. |
| Legacy Go package | Accept the reporting interface as a constructor or function parameter and pass it from the owning component. | Keep bundle, Fx module and implementation construction in the composition root. Do not create a second store in the reporter. |
| Go integration check | Implement `check.IssueAwareCheck.SetIssueReporter(store/def.Component)`. | The collector's <<<repo("comp/collector/collector/impl/internal/middleware/check_wrapper.go", "`middleware.NewCheckWrapper`")>>> injects the reporter when available; the integration does not import this internal middleware. See <<<repo("pkg/collector/corechecks/gpu/gpu.go", "the GPU check")>>> and handle an absent reporter. |
| Python integration | Call `datadog_agent.report_issue(check_name, report_json)` and `datadog_agent.resolve_issue(issue_id)`. | `report_json` is protobuf JSON for a complete Health Platform `Issue`; the bridge sets `Source` to `check_name`. See <<<repo("pkg/collector/python/datadog_agent.go", "the bridge")>>>. |
| Cluster Agent component | Receive the store already wired into the Cluster Agent. | <<<repo("cmd/cluster-agent/subcommands/start/command.go", "The startup composition root")>>> includes the bundle; inject the interface into consumers. There is no Cluster Agent RSS budget today; its <<<repo("test/static/static_quality_gates_cluster_agent.yml", "static gates")>>> measure size. |
| Remote agent / Remote Agent Registry (RaR) client | Send a complete issue through `AgentSecure.ReportHealthIssue`, then resolve its ID through `AgentSecure.ResolveHealthIssue`. | Reuse the authenticated Agent connection and <<<repo("pkg/proto/datadog/api/v1/api.proto", "the RPC contract")>>>. Registered remote agents must pass their live `remote_agent_session_id`; unregistered sub-agents may omit it. Keep the store in the core Agent. |

For a legacy caller, the dependency boundary looks like this:

```go
import storedef "github.com/DataDog/datadog-agent/comp/healthplatform/store/def"

type Reporter struct {
    store storedef.Component
}

func NewReporter(store storedef.Component) *Reporter {
    return &Reporter{store: store}
}
```

Follow the <<<repo("comp/healthplatform/README.md", "issue identity and lifecycle contract")>>> when constructing a complete issue. Direct callers set `Id` themselves. The store is asynchronous: successful reporting means queued, and a full queue drops the mutation. Go callers receive `ErrQueueFull`, RPC callers receive `RESOURCE_EXHAUSTED`, and the Python bridge suppresses the queue-full error after the store logs and counts it. Reporting success does not prove delivery to intake.

## Enforced import boundary

Run the dependency check before submitting a reporting change:

```bash
dda inv linter.healthplatform-imports
dda inv invoke-unit-tests.run --tests=healthplatform_imports
```

The <<<repo("tasks/libs/linter/healthplatform_imports.py", "Go AST linter")>>> scans every Go source under `cmd/`, `comp/`, and `pkg/`, including build-constrained files for other operating systems and flavors. It checks actual import paths, including aliases and raw or escaped strings. Missing, unreadable, empty-scope, or syntactically invalid inputs fail the check, as do malformed or duplicate `//go:build` constraints. Use repeatable `--path` arguments for a focused local scan; CI always runs the full scan. The linter uses Go's standard-library parser and requires the repository's Go toolchain, with no additional Python parser dependency.

The rules are:

1. Reporting code cannot import the `comp/healthplatform` bundle or Health Platform `fx`, `fx-noop`, `impl`, `impl-*`, or `noop-impl` packages. Receive an interface instead.
1. Wiring is permitted under `cmd/`, in `pkg/cli/subcommands/check`, and within Health Platform internals. Issue modules under `comp/healthplatform/issues` are reporters, so they do not receive the internal wiring exemption.
1. `store/def` and `runner/def` cannot depend on implementation or Fx packages, issue modules, or other Health Platform packages beyond those two reporting interfaces. This rule takes precedence over wiring and test exemptions. These interfaces are the reporting boundary, not a promise that every `def` package is cost-free or safe in every dependency graph.
1. Test files ending in `_test.go` and helpers with a conjunctive build constraint requiring `test` (such as `python && test`) may construct real stores. A filename starting with `test_` or a constraint such as `test || linux` does not exempt production code. Test sources still have to parse.

The check enforces direct imports. It does not compute transitive dependencies, prove absence of cycles, measure linker output, or measure runtime memory. Review those aspects separately, including shared issue-template packages and dependencies introduced behind build tags.

## Record evidence for a reporting change

For a host Agent change, record the base and comparison revisions, the relevant flavors and build tags, and the static gate results. Include the existing SMP idle comparison and its `total_pss_bytes` result, with the experiment configuration and report link, to support a claim of no measurable idle memory regression. Use the existing <<<repo("test/regression/container/quality_gates/README.md", "performance quality-gate workflow")>>> and <<<repo(".gitlab/childs/smp-regression-child-pipeline.yml", "SMP CI policy")>>>; passing a size check alone is not memory evidence.

If the change adds periodic detection or heavier reporting, also inspect the affected workload's memory and allocation behavior. An idle result does not cover unbounded issue cardinality or large queued payloads. For Cluster Agent reporting, record applicable size and functional evidence and identify the absence of an RSS budget; do not present the host Agent experiment as a Cluster Agent memory measurement.
