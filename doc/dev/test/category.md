# Test categories

Every test pays for the boundary it keeps real: a unit test pays milliseconds, an E2E test pays a cloud VM and tens of minutes. Put each assertion in the cheapest category that still catches the failure it exists for, and keep the expensive categories for failures nothing cheaper can catch. This page is the set of criteria for that choice. The <<<repo(".agents/skills/e2e-audit/SKILL.md", "`e2e-audit`")>>> and <<<repo(".agents/skills/write-test/SKILL.md", "`write-test`")>>> skills apply it, and reviewers can apply it by hand.

## Choosing a category

| The failure you need to catch | Category |
| --- | --- |
| Code gives a wrong answer for known inputs | [Unit](#unit) |
| Two of our components disagree, and everything outside them can be faked or run locally | [Integration](#integration) |
| A real local dependency, such as a daemon, driver, or hardware, behaves differently from our fake | [Integration](#integration), against the real dependency |
| The binary we built misbehaves as a program on one machine | [Binary test](#binary-test) |
| The failure appears only when the installed Agent runs in a real environment | [E2E](#e2e) |
| The failure appears only on some kernels | [Integration](#integration), on the [kernel axis](#environment-axes) |
| The failure appears only on some distros or package formats | [E2E](#e2e), on the [platform axis](#environment-axes) |

## How to decide

Analyze observable claims and failure modes, not test files or individual `assert` and `require` calls. Group the checks that validate the same contract into one assertion, including implicit claims such as a successful installation, startup, or command execution.

Do not ask only whether an assertion *can* be made with mocks. Ask what the assertion would stop validating if its dependencies were replaced. Two questions usually settle it:

1. **Which components must the test keep real?** List the hops the behavior flows through, from where its input enters to where its output is observed. When they are all our own code and can run in one process, the assertion is an integration test at most.
1. **Do those components depend on the platform?** Platform-specific code that builds and runs on a CI runner, such as a `_windows.go` file or a registry read, is still testable in a unit or integration test on that platform's unit test job. Only a dependency on the deployed system, such as the service manager, the installed package, or its permissions, pushes the assertion higher. A dependency on the kernel puts it on the [kernel axis](#environment-axes) instead.

When reviewing, ask three questions of each test:

1. What failure does this test catch?
1. What is the cheapest category that still catches it?
1. If the same claim is also tested in a more expensive category, what does that test catch that the cheaper one does not?

## Unit

**Owns:** a wrong answer from code whose inputs are known: parsers, aggregators, config validation, encoding, state machines, tag computation.

**Use when** the behavior is isolated logic that does not require a real component graph, process, or external dependency. Unit tests run in-process with `dda inv test`, in milliseconds, with no network or sleeps, and in any order.

**Does not catch:** wiring between components, the assembled binary, the kernel, the package, or the deployed configuration.

**Avoid:** mocking so much that the test restates the implementation, and kernel-independent tests that run once per kernel because they share a package with kernel tests.

## Integration

**Owns:** two of our components disagreeing through their real interfaces, or our code disagreeing with a real local dependency.

**Use when** the important boundary can be preserved locally: components wired for real with `fxutil.Test`, an HTTP client against a local server, configuration merged from real files, `DD_*` environment variables, and fleet policies by the real config components, a local fakeintake, or a real local daemon, driver, or hardware. A real local dependency does not by itself require E2E. Integration tests are still Go tests, and take seconds.

An integration test is only as good as what it keeps real:

- Use the real `fx` module of every hop the behavior flows through. Mock only dependencies outside the boundary, and be able to say why each one is outside. A mock on the very boundary the test exists to check makes the test pointless.
- Feed the input the way production does. Write configuration to real files and load it with the real config components rather than the config mocks, which skip the Agent's post-load fixups.
- Capture the output where it becomes observable: an in-process fakeintake for payloads, the component's provider for status, diagnose, or flare output.

`dda inv test` leaves out the test targets tagged for a local dependency (the `tagset_*` filters in <<<repo("bazel/configs/go_tests.bazelrc")>>>). Such a test runs in CI only in a job that selects its tag on a runner that provides the dependency.

The `write-test` skill's <<<repo(".agents/skills/write-test/references/integration.md", "integration reference")>>> has the wiring patterns, and <<<repo("comp/healthplatform/invalidconfig_payload_integration_test.go")>>> is a worked example: it replaced a nine-scenario E2E suite with the same scenarios and golden payloads, in seconds.

**Does not catch:** anything that only appears in a shipped binary or a running service, or kernel behavior that differs from the kernel the test runs on.

### Testing through Fx

Most Agent code is an Fx component, and the component graph is what lets a change be validated end to end without a binary:

- **The graph shows what a change reaches.** A component's `Requires` struct lists what it consumes, and the importers of its `def` package are what consume it. For a set of changed paths, <<<repo(".agents/skills/write-test/scripts/map_components.py")>>> lists the components reached, their consumers, and the `fx` modules and mocks that wire them. Those are the hops an integration test keeps real.
- **Tests reuse production wiring.** `fxutil.Test[T]` starts the same `fx` modules and bundles the binaries start, so one test can follow a behavior from where its input enters, such as a config file, a socket, or a check, to where its output is observed, such as fakeintake, status, or flare. A missing or duplicate dependency fails the test at start, as it would fail the binary.
- **Mocks mark the boundary.** Replace a real `fx` module with its `mock` or `fx-mock` only for components outside the boundary.

| Question | Helper | Category |
| --- | --- | --- |
| Does this component compute the right result? | Its constructor with mocked `Requires`, no Fx | Unit |
| Can this bundle or command build its graph? Does the command build the right parameters from its flags? | `fxutil.TestBundle`, `fxutil.TestOneShotSubcommand`, `fxutil.TestRun` | Unit |
| Do these components start and agree when wired for real? | `fxutil.Test[T]` with real `fx` modules | Integration |
| Does the assembled binary start, serve, and answer its CLI? | `rules_itest` (`itest_service`, `service_test`) and Go binary-test helpers | Binary test |

`fxutil.TestOneShotSubcommand` parses a command line, checks the parameters the command builds from it, and validates the command's real graph, `agent run` included, with `fx.ValidateApp`. It skips the command body and starts only what its verify function and the command's own `fx.Invoke` options request. `fxutil.Test[T]` builds and starts every component `T` requests, so a component that fails when it starts is caught by an integration test that requests it. A failure that needs the whole assembled binary, or a CLI talking to a running Agent, still needs a binary test.

Configuration merging is an integration test: real files, `DD_*` variables, and fleet policies go through the real config module the way the binary loads them. A binary test keeps what only the running binary shows, such as the configuration other processes receive from the core Agent.

## Binary test

**Owns:** the binary we built misbehaves as a program, on one machine: starting and stopping, CLI output against a running Agent, or two of our binaries talking over local sockets and files, such as the configuration other processes sync from the core Agent.

**Use when** the assertion needs the built binaries running, but not the installed package, an OS service manager, a specific kernel, a cloud API, or an orchestrator. Such a test starts the built binaries in a temporary directory with a local configuration and fakeintake, and takes minutes.

### What a binary test is

A binary test runs one or more Bazel-built Agent binaries as real OS child processes on a single host, wired to an isolated scratch directory (`$TMPDIR`), dynamically assigned loopback ports, and a local `fakeintake` process. A Go test binary drives them over their real interfaces (HTTP/IPC, DogStatsD, CLI invocations, signals) and asserts on observable outcomes (intake payloads, command output, exit codes, files written under `$TMPDIR`).

In scope:

- **Single or multiple Agent binaries:** only the core `agent` (plus `fakeintake`), or several Agent binaries together (`agent`, `trace-agent`, `process-agent`, `security-agent`) sharing a config root and IPC certificate.
- **Self-contained native and runtime dependencies:** cgo libraries, shared-library fixtures, helper binaries (such as `secret-generic-connector`), and embedded CPython (`@cpython`), as long as Bazel provides them in the test's runfiles.
- **Running commands:** invoking Agent CLI subcommands (`agent health`, `agent config`, `agent status`, `agent check`, `agent diagnose`, `agent secret refresh`, and similar) as subprocesses against the running daemon(s) with the same `-c` config root, plus local helper scripts or binaries.
- **Reading and writing files:** config files, `conf.d`, `auth_token`, IPC certificates, run/log/flare outputs, and test fixtures writable inside `$TMPDIR`. Writes to fixed system paths (`/etc/datadog-agent`, `/var/log/datadog`, `/etc/hosts`) are not in scope; code that hard-codes them needs a configuration override or stays in E2E.
- **Loopback networking only:** `127.0.0.1` on ephemeral ports to each other, `fakeintake`, or in-test `httptest` servers (no internet access, cloud metadata API, or container orchestrator).
- **Unprivileged process lifecycle:** unprivileged user without an OS service manager (`systemd`, Windows SCM), package installation, or root/kernel capabilities.

Where it sits next to neighboring categories:

- **Fx integration tests** (`fxutil.Test`, `fxutil.TestOneShotSubcommand`): in-process component wiring, faster, no spawned binaries.
- **Binary tests:** assembled binary, CLI-to-daemon communication, signal handling, or multiple Agent binaries interacting.
- **E2E tests:** packaging/install/upgrade, OS service manager, cloud APIs, an orchestrator, or root, kernel, and eBPF behavior that requires the installed Agent or OS environment or cannot be reproduced in kernel-matrix integration tests (see [Environment axes](#environment-axes)).

### Harness (`rules_itest`)

Binary tests use `rules_itest` as the agreed Bazel harness, providing one shared mechanism for all Agent binaries as it rolls out through the phases below (unlike single-binary harnesses such as <<<repo("cmd/trace-agent/test")>>>, which runs as `trace_agent_integration_tests`). For each test, its wrapper runner starts the declared processes (`fakeintake` and the Agent binaries under test, which `rules_itest` calls "services") as child processes on free ports in dependency order, waits for their health checks, and stops them at the end.

The harness has three parts:

- **Services (`itest_service`):** each binary is declared as a service — `fakeintake` (<<<repo("test/fakeintake/cmd/server")>>>, started with `-port=$${PORT}` and checked on `/fakeintake/health`), the core Agent (<<<repo("cmd/agent")>>>, depending on `fakeintake` and the setup task), and `trace-agent` (<<<repo("cmd/trace-agent")>>>), `process-agent` (<<<repo("cmd/process-agent")>>>), and `security-agent` (<<<repo("cmd/security-agent")>>>) depending on the core Agent. Ports, `$${TMPDIR}`, and peer service ports are substituted into args and env: `DD_DD_URL`, listener ports (`cmd_port`, `agent_ipc.port`, `expvar_port`, the APM receiver, DogStatsD, and the process and security cmd ports), and writable run, log, and auth-token paths.
- **Setup task (`itest_task`):** seeds the Agent scratch root under `$${TMPDIR}`: `conf.d` from <<<repo("cmd/agent/dist/conf.d")>>> and a `datadog.yaml` with a fixed hostname and `cloud_provider_metadata: []`. On Linux, <<<repo("pkg/util/defaultpaths")>>> resolves executable-relative defaults by walking upward from the real executable directory for a `.install_root` marker (following symlinks via <<<repo("pkg/util/executable")>>>), so the harness must either stage the executable under that scratch root (with `.install_root` beside it) or pass explicit config/path overrides (`DD_CONFD_PATH`, `DD_RUN_PATH`, `DD_LOG_FILE`, and related paths). The core Agent creates `auth_token` and the IPC certificate under the scratch root, and CLI subprocesses started with the same `-c` authenticate with them.
- **Test helpers:** a small Go package reads the assigned ports, returns a `fakeintake` client, runs CLI subcommands with the Agent's environment (returning stdout, stderr, and exit code), stops, starts, and waits on services through the `rules_itest` control API, and dumps logs on failure.

A test that needs another configuration is another target rather than an in-test restart, so each scenario is cached on its own.

**Fakeintake:** binary tests run the real `fakeintake` binary as an `itest_service`. It serves series, logs, traces, flares, and remote configuration, and supports response overrides (for example, a 403 on `/api/v1/validate`). Integration tests keep the in-process server (<<<repo("test/fakeintake/server")>>>) because they rely on its mock clock.

### Bazel wiring and CI

Services wrap the existing `dd_agent_go_binary` targets (`//cmd/agent`, `//cmd/trace-agent`, `//cmd/process-agent`, `//cmd/security-agent`) instead of calling `go build` inside the test (unlike <<<repo("cmd/trace-agent/test")>>>, which is tagged `manual` for that reason), keeping tests hermetic and cacheable. The wiring sketch below shows the target shape:

```starlark
itest_service(
    name = "fakeintake",
    exe = "//test/fakeintake/cmd/server",
    args = ["-port=$${PORT}"],
    autoassign_port = True,
    http_health_check_address = "http://127.0.0.1:$${PORT}/fakeintake/health",
)

itest_service(
    name = "agent",
    exe = "//cmd/agent",  # stage under $${TMPDIR} if relying on .install_root; otherwise pass explicit path overrides
    args = ["run", "-c", "$${TMPDIR}/agent"],
    named_ports = ["cmd", "ipc", "dogstatsd"],
    env = {
        "DD_DD_URL": "http://127.0.0.1:$${@@//test/binary:fakeintake}",
        "DD_CMD_PORT": "$${@@//test/binary:agent.cmd}",
        "DD_CONFD_PATH": "$${TMPDIR}/agent/conf.d",
        "DD_RUN_PATH": "$${TMPDIR}/run",
        "DD_LOG_FILE": "$${TMPDIR}/agent/agent.log",
    },
    health_check = "//cmd/agent",
    health_check_args = ["health", "-c", "$${TMPDIR}/agent"],
    deps = [":agent_root", ":fakeintake"],
)

service_test(
    name = "dogstatsd_test",
    test = ":_dogstatsd_test",  # go_test tagged manual
    services = [":agent"],
)
```

As the harness rolls out through the phases below, a shared macro such as `agent_binary_test(binaries, config, srcs)` will generate the services, setup task, and `service_test` so feature teams write only the Go test, and `bazel run` on an `itest_service_group` of the core Agent and `fakeintake` provides a local development environment.

In CI, the rollout introduces a dedicated Linux `amd64` job (modeled on `trace_agent_integration_tests`) that runs `service_test` targets selected by tag on both pull requests and `main` (so `main` history can verify harness and test stability before E2E removal during rollout). Windows follows later, running `agent.exe` outside the OS service manager with an explicit `-c`.

### Rollout

| Phase | Binaries | Scope |
| --- | --- | --- |
| Phase 0 | `fakeintake`, `agent` | Prototype: a DogStatsD metric reaches fakeintake, and the Agent stops cleanly on `SIGTERM`. Validates health checks, writable paths, and port substitution. |
| Phase 1 | `agent` (Linux `amd64`, without Python) | `run` (already running, Ctrl-C), `health` (healthy and a 403 from intake), `config --all`, `diagnose` (ports, `cmd_port`), `hostname` over IPC, `check disk`, secret refresh, the `/agent` API routes, and a DogStatsD smoke test. |
| Phase 2 | `agent`, `trace-agent`, `process-agent`, `security-agent` | Shared IPC certificate, configuration synced after a secret refresh, status sections, flare profiling, and inventory-agent features. |
| Phase 3 | `agent` with embedded CPython (`@cpython`) | Python checks, multiprocessing, and check metadata. |

While the rollout does not yet support the binaries, platform, build flavor, or runtime capabilities (such as embedded Python) an assertion needs, cover that assertion temporarily in E2E (noting the binaries involved) so changes remain tested. When replacing existing E2E assertions with binary tests, prove assertion coverage upfront with a failure probe (just as for any downgrade to a cheaper category) — waiting on `main` does not validate coverage equivalence. During the initial rollout of the `rules_itest` harness and CI job, keep the matching E2E assertion until the replacement has soaked green and flake-free in the dedicated `main` CI job so harness, cleanup, or CI-selection flakiness is caught before removing E2E coverage; once the harness and CI job are proven stable, no extra soak is needed.

**Does not catch:** the installed package, upgrade, packaging, permissions it creates, OS service-manager behavior, `system-probe` or eBPF (which need root and a kernel and stay in E2E or on the [kernel axis](#environment-axes)), cloud metadata APIs, or orchestrators. Assertions that rely on hard-coded system paths (such as `check --flare` writing to `/var/log/datadog/checks`) need a config override or stay in E2E, and root-only cases (`/etc/hosts` edits, DogStatsD replay credentials, shared-library owner checks) need root or a container. Because the `rules_itest` control API sends `SIGTERM` and `SIGKILL`, tests exercising `SIGINT` (Ctrl-C) start the process themselves unless the control API supports it.

**Avoid:** re-testing parser branches through the binary, restarting a service to swap configuration inside one target, and depending on paths that only the package creates.

## E2E

**Owns:** a failure that appears only when the installed Agent runs in a real environment.

**Use when** the deployed Agent or its real environment is part of the behavior being validated. This includes boundaries such as:

- installation, packaging, permissions, or configuration merged from the installed package's files;
- service lifecycle under the real service manager, or cross-process communication and CLI behavior that need the installed Agent rather than the built binaries alone (see [Binary test](#binary-test));
- operating-system, cloud, container-orchestrator, or network behavior that cannot be represented faithfully by a local dependency, and kernel behavior that kernel matrix testing cannot reproduce;
- user-visible data reaching fakeintake when the installed Agent's assembly, configuration, encoding, or forwarding path is material to the test; a built binary sending to a local fakeintake is a [binary test](#binary-test).

A behavior is not E2E-worthy merely because the current test reaches it through SSH, a CLI, or remote infrastructure. If those layers add no relevant coverage, use a cheaper category. Signs that an E2E test belongs in a cheaper category:

- most of its time goes into provisioning and restarting the Agent, not into the behavior under test;
- it waits with long `EventuallyWithT` windows, or watches a fixed time to prove that something did not happen;
- its scenarios differ only in configuration or input files;
- asked whether the behavior depends on the platform, the answer is no.

E2E tests live in <<<repo("test/new-e2e")>>>. Each suite provisions its own VM, cluster, or ECS environment with Pulumi, and a run takes 10 to 40 minutes. <<<repo("test/new-e2e/codereview_guideline.md")>>> has the reliability rules and time budgets.

**Does not catch:** every kernel, every distro, or every branch of a parser. Those belong lower or on an axis.

**Avoid:** asserting logic already covered lower down with nothing added, one suite per edge case, and tests that read another test's payloads from a shared fakeintake.

## Environment axes

Running the same tests on many kernels or distros does not make them a higher category; it multiplies the cost of the category they belong to. Put a test on an axis only when its result can change with that environment.

- **Kernel axis:** kernel matrix testing runs Go test packages in micro VMs, once per kernel. It owns failures that exist only on some kernels: a verifier rejection, a missing hook, a changed struct offset. A costly kernel-independent test in those packages belongs in the regular unit test jobs instead.
- **Platform axis:** E2E install suites on real distro images. They own failures that exist only for some distros or package formats: a missing systemd unit, wrong permissions, a broken upgrade path. Do not repeat product feature tests per distro when only the installation differs.

## Layered coverage

Running the same assertion at multiple levels (for example, in both a binary test and an E2E test, or in an integration test and E2E) is acceptable—and often useful—when the cheaper loop gives faster pull request feedback, more deterministic failures, and easier debugging while the higher loop adds real signal. Do not treat multi-level coverage as waste by itself.

**Define the assertion once and reuse it across loops.** Running an assertion at multiple levels is acceptable when the test or assertion logic is defined once and shared across both harnesses (such as a shared assertion helper or suite body run in both a binary test and E2E), rather than copy-pasted into separate implementations that can drift.

After accounting for the cheaper coverage, reevaluate what the higher-level test uniquely validates. Running an assertion through the deployed Agent can still be valuable when it catches assembly, configuration, packaging, lifecycle, or forwarding failures that the cheaper test cannot. If nearly all material assertions have equivalent cheaper coverage and the E2E test preserves no meaningful additional boundary, remove it from E2E: its feedback no longer justifies its provisioning, runtime, and maintenance cost (during the initial binary-test rollout, wait until the replacement is proven stable and flake-free in the dedicated `main` CI job before deleting the E2E assertion; see [Rollout](#rollout)). Base that decision on residual failure coverage, not on the number of assertions shared across levels.

## Other checks

Some questions are not about behavior and belong to dedicated checks rather than any category above:

- **Static checks:** is this a valid program, schema, or generated file? Linters, generated-code checks, dependency diffs.
- **Artifact verification:** is the artifact we ship right before anyone runs it? Files inventory, binary and package size, static quality gates.
- **Performance:** did latency, CPU, memory, or throughput move? Benchmarks and the regression detector in <<<repo("test/regression")>>>.
- **Fuzzing:** does a parser accept or crash on input nobody wrote a case for?
