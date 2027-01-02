# Datadog Agent - Project Overview for AI coding assistant

## Project Summary
The Datadog Agent collects metrics, traces, logs, and security events and forwards them to the Datadog platform. Written primarily in Go; this is the main repository for Agent versions 6 and 7.

## Project Structure

### Core Directories
- `/cmd/` - Entry points for various agent components
  - `agent/` - Main agent binary
  - `cluster-agent/` - Kubernetes cluster agent
  - `dogstatsd/` - StatsD metrics daemon
  - `trace-agent/` - APM trace collection agent
  - `system-probe/` - System-level monitoring (eBPF)
  - `security-agent/` - Security monitoring
  - `process-agent/` - Process monitoring
  - `privateactionrunner/` - Executing actions

- `/pkg/` - Core Go packages and libraries

- `/comp/` - Component-based architecture modules (Fx components)

- `/tasks/` - Python invoke tasks for development
  - Build, test, lint, and deployment automation

- `/rtloader/` - Runtime loader for Python checks

- `/packages/` - The declarations of what goes into each package we build for distribution.

- `/omnibus/` - The legacy build system. Still in use, but we are trying not to add to it.


## Development Workflow

### Developer documentation

`doc/` is the sole source of Datadog Agent developer documentation. Consult `docs/README.md` before moving or deleting files remaining in `docs/`.

### Critical: Use repository tooling for Agent code

This project uses extensive custom Go build tags. Most source files are ignored
by the standard Go toolchain unless the correct tags are passed. The `dda inv`
wrapper tasks (defined in `tasks/`) compute the right flags and build tags automatically.

**For Agent code, do not run these commands directly:**

| Instead of | Use |
|---|---|
| `go build …` | `dda inv agent.build`, `dda inv cluster-agent.build`, etc. |
| `go test …` | `dda inv test --targets=./pkg/…` |
| `go mod tidy` | `dda inv tidy` |
| `go vet …` | `dda inv linter.go` |
| `golangci-lint run …` | `dda inv linter.go` |

This also applies to indirect usage for Agent code — do not shell out to
`go build` or `go test` for compilation checks. To verify that Agent code
compiles, build the relevant component with `dda inv *.build`.

The `go test` restriction applies only to testing or compiling Agent code.
Running `go test` directly is fine for code outside the Agent, such as testing
a third-party dependency in the Go module cache or running an isolated throwaway
test of Go language or standard-library behavior.

### Bazel dependency downloads

ADMS is enabled by default for Bazel dependency downloads through
`common --config=adms` in `.bazelrc`. If the Datadog intranet is unavailable,
remove or comment out that line before invoking Bazel or `dda inv test`.
See [Bazel's ADMS guidance](bazel/AGENTS.md#adms-dependency-mirror) for a local override.

### Common Commands

```bash
dda inv install-tools                                 # one-time: install dev tooling
dda inv agent.build --build-exclude=systemd           # build the main agent
dda inv <component>.build                             # build a component (dogstatsd, trace-agent, system-probe, …)
./bin/agent/agent run -c bin/agent/dist/datadog.yaml  # run the built agent
```

### Development Configuration
Place the dev config at `dev/dist/datadog.yaml` (e.g. `echo "api_key: 0000001" > dev/dist/datadog.yaml`); after building it is copied to `bin/agent/dist/datadog.yaml`.

### Before you push

Run these checks on the final tree before each push, and commit the files that they change:

1. `bazel run //:gazelle -- <dir>` for each package with changed `.go` files or imports.
2. `dda inv tidy` after any new import, test files included. A package in its own Go module (see
   `modules.yml`) can need a new `require` in its `go.mod`. The `bazel:lint` CI job fails
   when tidy changes a file.
3. `bazel run //bazel/buildifier:test` when the change touches Bazel files (see [Linting](#linting)).
4. `dda inv test --targets=<package>` and `dda inv linter.go` for each changed package or module.
5. When the change alters behavior an existing E2E suite covers, propose running that suite locally
   before the push (see [When to run an E2E test locally](#when-to-run-an-e2e-test-locally)).

## Key Components

### Check System
- Checks are Python or Go modules that collect metrics
- Located in `cmd/agent/dist/checks/`
- Can be autodiscovered via Kubernetes annotations/labels

### Configuration
- Configuration access in paths covered by the `pkgconfigusage` depguard rule must use an injected config component or a `model.Reader` passed by the caller. See `.golangci.yml` for the covered paths; do not add legacy exceptions.
- Main config: `datadog.yaml`
- Check configs: `conf.d/<check_name>.d/conf.yaml`
- Supports environment variable overrides with `DD_` prefix
- Never edit or commit the schema-generated `pkg/config/example/<build-type>_<os>.yaml.example`
  files: release automation refreshes them after each release. Change `pkg/config/schema/yaml/`
  instead, and revert any rewrites left by `dda inv schema.template-all`. See
  `pkg/config/example/README.md` (the static `security-agent` and `application_monitoring`
  examples are the exception)
- Never edit or commit the generated settings code. `pkg/config/setup/generatedsettings/` is a
  snapshot that release automation refreshes, so don't run `dda inv schema.codegen-snapshot`.
  The generated `*.go` files in `pkg/config/setup/generatedsettings_local/` are gitignored and
  rebuilt by every `dda inv` task. See the README in each directory

### eBPF-based System Checks
- Checks using eBPF probes require system-probe module running
- Examples: tcp_queue_length, oom_kill, seccomp_tracer
- Module code (system-probe): `pkg/collector/corechecks/ebpf/probe/<check>/`
- Check code (agent): `pkg/collector/corechecks/ebpf/<check>/`
- System-probe modules: `cmd/system-probe/modules/`
- Configuration: Set `<check_name>.enabled: true` in system-probe config
- See `pkg/collector/corechecks/ebpf/AGENTS.md` for detailed structure
- Quick reference: `.cursor/rules/system_probe_modules.mdc` for common patterns and pitfalls

### eBPF Bazel Build
eBPF programs, runtime-compilation bundles, and cgo godefs are built with Bazel — see `bazel/AGENTS.md` (§ eBPF programs and code generation).

## Testing Strategy

Put each assertion in the cheapest test category that still catches the failure it exists for:
a unit test, then an integration test (real components wired with fx, a local fakeintake),
then a binary test (built binaries running locally under `rules_itest` with a local fakeintake),
and E2E only when the installed Agent or its real environment is part of the behavior (or
temporarily during binary-test rollout when the harness does not yet support the required binaries, platform, build flavor, or runtime capabilities; see
`doc/dev/test/category.md#rollout`).
A kernel-specific failure is an integration test run on the kernel matrix.
The criteria are in `doc/dev/test/category.md`: read it before choosing where a
test goes. To choose the level and write the test, use the `/write-test` skill.

### Unit Tests
Go tests run via `dda inv test --targets=<package>` (see the `dda inv` table above) or `bazel test //pkg/... //comp/...`; Python checks use pytest.
Both go through Bazel, so a new package has no test target until `bazel run //:gazelle -- <dir>` generates its `BUILD.bazel`.
Run the same command after adding, removing, or renaming a `.go` file (tests included) or changing imports in an existing package, and commit the `BUILD.bazel` diff with it; otherwise the `bazel:lint` CI job fails.
After adding a package or changing imports or build constraints, also run `dda inv go.write-tag-manifest` and commit the generated `bazel/go_tags/closure_tags.bzl` diff. A stale manifest can drop required build tags and cause duplicate-package linker errors; see `bazel/AGENTS.md` for details.

### System-probe and eBPF Tests
Kernel code needs a Linux kernel to test, and results hold only for the build modes and kernels that ran; see `pkg/ebpf/AGENTS.md` before testing or claiming a system-probe or eBPF change works.

### End-to-End Tests
- E2E tests live in `test/new-e2e/tests/` and use the framework in `test/e2e-framework/`
- Tests provision real AWS, GCP or Azure infrastructure, deploy the agent, and assert payloads
  arrive in **fakeintake**. By default it forwards payloads to `dddev` org account.
- Key docs: `test/e2e-framework/AGENTS.md` (framework), `test/fakeintake/AGENTS.md`
  (intake mock), `doc/dev/test/e2e/` (setup, running, dependencies, AMIs)
- Use `/write-e2e` skill or read those docs directly to write new E2E tests
- Run locally: `dda inv new-e2e-tests.run --targets=./tests/<area>/...`, or use the `/run-e2e`
  skill, which runs the test in a `dda env dev` sandbox and triages setup failures
- Run in CI on a PR: E2E and KMT jobs that are manual on the PR pipeline (all of them once
  pre-merge tests are disabled) are started on the PR's existing pipeline with
  `dda test trigger --changed` (or `--job`, `--team`, `--group`); `--json` and the exit codes are
  meant for agents. See `doc/dev/test/ci-trigger.md`

#### When to run an E2E test locally

In CI, an E2E job only runs after the branch is pushed and packaged, and on a PR only when its
`rules: changes` paths match (otherwise it is manual), so a local run is the way to get E2E
feedback before pushing. Propose one when the change alters behavior a suite asserts on a
deployed Agent: packaging and install contents, service or process lifecycle,
CLI output, merged configuration, cross-process communication, or payloads reaching fakeintake.
Skip it for changes a unit or integration test fully covers (the criteria are in
`doc/dev/test/category.md`; the `e2e-audit` skill applies them to a suite). To find the suite, look in `.gitlab/test/e2e/*.yml` for the job whose `rules: changes`
paths match the change, and use its `TARGETS` and `EXTRA_PARAMS`.

- A run costs cloud resources and time, and may need the user to complete an AWS SSO login, so
  get their yes first. The `run-e2e` skill covers the confirmation, the run and the report.
- By default the run installs a pipeline's packages for your commit, or else the latest
  nightly, not your working tree. To test unpushed Agent code, build it with Bazel
  (`bazel build //packages/agent/linux:debian`) and pass `--local-package`, even though releases
  still ship from omnibus. A suite that sets no OS gets a host of the package's architecture; an
  arm64 package also needs `-c ddinfra:osDescriptor=debian:12`, since the default OS has no arm64 AMI.
  `doc/dev/test/e2e/run.md` has the steps, the suites that can't use a local package
  (install-script, installer, fleet, container suites), and how to follow a run.
- A local pass doesn't replace the suite's CI job. CI installs the Agent the PR's pipeline
  builds, which can behave differently from a nightly or a release, so wait for that job to
  succeed before calling a change validated.
- On a Datadog workspace, if `$WORKSPACE_NAME` is empty, load `/etc/environment` first, or
  resources are named after the shared `bits` user. It also sets a minimal `PATH`, so keep yours:
  `P=$PATH; set -a; . /etc/environment; set +a; PATH=$P`.

**One-time E2E setup — AI agents must run it non-interactively.** Never launch the
interactive setup (it blocks on prompts an agent cannot answer). Instead:

1. Ask the user for their GitHub team (kebab-case, e.g. `agent-platform`) if you
don't already know it — it tags cloud resources for cost attribution.
2. Run on the host, with the team passed via the flag:

```bash
dda inv e2e.setup --team=<github-team>
```

This is fully non-interactive: the AWS SSO profile and keypair are configured
automatically with no confirmation prompts (a keypair/SSO already configured is
skipped — the task is idempotent, so re-running is always safe). If the SSH key
cannot be added to ssh-agent, the task prints a non-blocking warning with the
commands to fix it; continue and only revisit if SSH-based tests fail.
Never run this interactive form inside a dev container (`dda env dev`) — it
derives the keypair name from the container username; use the host instead.

### Manual QA
- When the agent needs to be inspected in a given environment (e.g. EKS, ECS, a cloud VM) that is not easily reproducible locally, use the manual QA infrastructure.
- Full guide (scenarios, commands, stack lifecycle): `doc/dev/test/qa/index.md`

#### Testing on Windows from Linux/macOS
To run Windows unit tests or test Windows binaries before CI without a Windows machine:
1. Ensure E2E setup is complete (`dda inv e2e.setup --team=<github-team>`, with `/etc/environment` loaded on workspaces) and provision a VM:
   ```bash
   dda inv aws.create-vm -o=windows --no-interactive
   ```
   The first run can take ~10 minutes (Pulumi compile + Windows boot + Agent MSI install). Destroy it when done with `dda inv aws.destroy-vm`.
2. Cross-compile Windows `*_test.exe` or Go/C binaries with Bazel:
   ```bash
   bazel build --platforms=//bazel/platforms:windows_x86_64 //pkg/<path>:<pkg>_test
   ```
   (Targets pulling in `//rtloader`, such as `//cmd/agent:agent`, cannot currently cross-link from Linux because the hermetic LLVM Windows toolchain does not ship `libc++`; pure-Go tests and binaries without `//rtloader` such as `//cmd/trace-agent:trace-agent` build cleanly.)
3. Copy the `.exe` with `scp -C` and run it over SSH:
   - On workspaces where `ssh-agent` is forwarded, `e2e.setup`'s encrypted key is not loaded into the agent; use `SSH_ASKPASS` + `SSH_ASKPASS_REQUIRE=force` reading `configParams.aws.privateKeyPassword` from `~/.test_infra_config.yaml`.
   - The default Windows SSH shell is PowerShell 5.1: separate commands with `;` (not `&&`), and put `--%` before Go test flags (`C:\Windows\Temp\foo_test.exe --% -test.v -test.run=...`) so PowerShell does not split `-test.v`.

### Linting
- Go: `dda inv linter.go` (see the `dda inv` table above)
- AST rules (`ast-grep`): `dda inv linter.ast-grep` (hermetic binary: `//internal/tools:ast-grep`; rule tests: `bazel test //internal/tools/ast-grep:ast_grep_rules_test`; legacy ceilings: `internal/tools/ast-grep/allowlists/`)
- Python: various linters via `dda inv linter.python`
- YAML: yamllint
- Shell: shellcheck
- Core check config specs: `dda inv checks.spec-sync` — the `conf.yaml.default` / `conf.yaml.example`
  files in `cmd/agent/dist/conf.d/` are rendered from `cmd/agent/dist/assets/<check>/spec.yaml` with
  datadog-checks-dev (as in integrations-core's `ddev validate config`); regenerate with `--write`.
  Free-form banner comments that the spec cannot express live in `conf_preamble.txt` next to the spec.
- Bazel: when the change touches `BUILD`, `BUILD.bazel`, `*.bzl`, `MODULE.bazel`, or `*.bazelrc`,
  run `bazel run //bazel/buildifier:test`. If it fails, `bazel run //bazel/buildifier` and re-run
  the test.

#### Typechecking code for another platform
Build-tagged files are invisible to the host test run, so `//go:build windows`
code can be broken for a long time before CI says so. Prefix the linter with
`GOOS`/`GOARCH` to typecheck it locally:

```bash
GOOS=windows GOARCH=amd64 dda inv linter.go --module=<module path>
```

Cross-linting for Windows needs mingw-w64 on `PATH` (`brew install mingw-w64` on
macOS). `CGO_ENABLED=0` is not a substitute: core packages reach
`pkg/util/winutil`, which requires real cgo. Note that
`bazel build --platforms=//bazel/platforms:windows_x86_64` builds libraries
and `*_test` targets alike with cgo enabled (`@rules_go//go/toolchain:windows_amd64`
sets `CGO_ENABLED=0`), but `bazel test` cannot run Windows tests on Linux/macOS —
copy the built `*_test.exe` to a Windows VM instead (see [Testing on Windows from Linux/macOS](#testing-on-windows-from-linuxmacos)).

## Build System

### Invoke Tasks
The project uses Python's Invoke framework for custom tasks. Run `dda inv -l` to list them.

### Build Tags
Go build tags control feature inclusion, some examples are:
- `kubeapiserver` - Kubernetes API server support
- `containerd` - containerd support
- `docker` - Docker support
- `ebpf` - eBPF support
- `python` - Python check support
- and MANY more, refer to `tasks/build_tags.bzl` (the source of truth) for a full reference.

Bazel/Gazelle build-tag handling is documented in `bazel/AGENTS.md` ("Go build tags and flavors").

## Important Files
- `datadog.yaml` - Main agent configuration
- `modules.yml` - Go module definitions
- `release.json` - Release version information
- `.gitlab-ci.yml` - CI/CD pipeline configuration

## CI/CD Pipeline

### DDCI

For failed or stuck DDCI requests—including a DDCI request ID, a Mosaic URL, or
a branch, PR, or commit whose DDCI run failed—use the
`ddci:fixing-ddci-failure` skill before investigating or acting.

### GitLab CI
- Primary CI system
- Defined in `.gitlab-ci.yml` and `.gitlab/` directory
- Runs tests, builds, and deployments

#### Fetching CI job logs locally

Use `ddgl` for this: it can be found either in a `dda` dev env (`dda env dev ...`) or set up locally with:
```bash
dda tools ddgl setup
```
This installs [`ddgl`](https://github.com/DataDog/ddgl-cli) with uv and writes its config file (`gitlab.ddbuild.io` as the GitLab host, the project taken from the git remote, and short-lived tokens from `ddtool auth gitlab token`). It needs `ddtool`; run `ddtool auth gitlab login` once if you have never logged in to GitLab with it.

Installing `ddgl` directly with `uv tool install` (from PyPI or from git) is not enough: without that config, `ddgl` defaults to `gitlab.com` and has no token. If `ddgl` is already installed, `dda tools ddgl setup` refuses to run unless you pass `--force`, which reinstalls it and overwrites its config. To only upgrade it, use `dda tools ddgl update`.

For example:
 - `ddgl logs --name <pattern>` will fetch all logs for jobs in the current ref's latest pipeline that match the pattern
 - `ddgl logs --failed` will fetch all logs for _failed_ jobs in the current ref's latest pipeline
 - `ddgl logs --job <some-id>` will fetch the logs for the job with the given ID

 > Note these flags (e.g. `--name` and `--failed`) can be combined. Check `ddgl` help text for more info if needed.

### GitHub Actions
Secondary CI: pull-request/repository-configuration checks and release automation.

### Contributing
PRs should follow `.github/PULL_REQUEST_TEMPLATE.md` and the guidelines in
`doc/contrib/`, along with topic-specific guidance such as
`doc/impl/framework/component/guideline.md`.

When re-landing a reverted PR, generate a new release note with `reno new`
rather than restoring the original file. reno keys notes by the UID in the
filename and attributes a reused UID to the release it first appeared in, so
the note silently drops out of the changelog
(`dda inv linter.releasenote-reused-uids` catches this).

### Code ownership
`.github/CODEOWNERS` is partly generated. The block between `# BEGIN COMPONENTS`
and `# END COMPONENTS` is built from the `// team:` annotation in each
component's `def/component.go` (or bundle's `bundle.go`). To change who owns a
component or bundle, edit that annotation and run
`dda inv components.lint-components --fix`, which also regenerates
`comp/README.md`; never hand-edit lines inside the block (CI's `lint_components`
job fails if they disagree with the annotations). Edit `CODEOWNERS` directly for
everything else. To override part of a component (a subfolder or single file),
add the line after `# END COMPONENTS`: rules are last-match-wins.

## Code Review

Code reviewer plugins for Go and Python are available from the
Datadog Claude Marketplace (ddoghq/claude-marketplace, internal-only repo):

- `/go-review`, `/go-improve` - Go code review and iterative improvement
- `/py-review`, `/py-improve` - Python code review and iterative improvement

See the marketplace README for installation instructions.

Area-specific review rules live in `codereview_guideline.md` files co-located with the code they cover (e.g. `bazel/codereview_guideline.md` for Bazel changes). When reviewing a PR, search the repo for `codereview_guideline.md` files and load every one that is relevant to the changed files. Always load the one at the root of the repository in addition.

## Security Considerations

### Sensitive Data
- Never commit API keys or secrets
- Use secret backend for credentials

### FedRAMP significant changes
The Agent is in the scope of Datadog's FedRAMP Moderate (GovCloud) authorization, so some changes need
an assessment by the compliance team, and possibly approval by the FedRAMP sponsor, before they ship.
This applies to changes to:
- cryptography, in any language: the crypto libraries and providers Agent binaries use or build with
  (for example OpenSSL and its FIPS provider, the Go crypto backend, the Rust rustls providers and the
  FIPS or non-FIPS build of `aws-lc-rs`, Windows CNG), and the TLS versions, cipher suites or key
  exchange algorithms the Agent uses or enables by default;
- authentication: how the Agent authenticates, or how it handles API keys and other credentials;
- data flows: data sent to a new destination, data other than system monitoring data, or new commands
  sent from Datadog to the Agent;
- third-party services or technologies the Agent connects to or depends on for the first time.

Routine dependency bumps, bug fixes and optimizations are not significant changes, unless they change
one of the above.

For a change in these categories:
1. Open a ticket on the [FedRAMP Jira board](https://datadoghq.atlassian.net/jira/software/projects/FEDRAMP/boards/779),
   or ask in `#fedramp-significant-change` when unsure. The
   [guidance](https://datadoghq.atlassian.net/wiki/spaces/COMPLY/pages/1287848624) has the full criteria.
2. Link the PR in the ticket, and the ticket in the PR description.
3. Don't merge until the compliance team has assessed the change. Plan for at least 45 days.

External contributors can't access the board or the guidance. They only say in the PR description that
the change may fall in these categories, and the Datadog team reviewing the PR opens the ticket.

When a change you write or review falls in one of these categories, say so, and check that
the PR links a FEDRAMP ticket.

## Platform Support
Ships on Linux (amd64, arm64), Windows (amd64), and macOS (amd64, arm64), plus containers (Docker/Kubernetes/ECS/containerd). AIX is not yet supported but in progress.

## Troubleshooting Development Issues

### Common Build Issues
- **Missing tools**: Run `dda inv install-tools`
- **CMake errors**: Remove `dda inv rtloader.clean`

### Testing Issues
- **Flaky tests**: Check `flakes.yaml` for known issues
- **Coverage issues**: Use `--coverage` flag

## Review guidelines

See `codereview_guideline.md` in this directory for the full project-specific review checklist (test coverage, CI blind spots, multi-platform divergence, concurrency, graceful degradation, FedRAMP significant changes, stale docs, Go-specific rules). Load it when reviewing any PR against this repo, and self-check your own diff against it before pushing.

## Keeping AI context accurate

AI agents read `AGENTS.md`, `CLAUDE.md`, and skill files to understand the
codebase. These files must stay accurate — stale guidance causes recurring
mistakes across sessions.

### File hierarchy

```
AGENTS.md                          ← repo-wide: architecture, workflow, review guidelines
├── bazel/AGENTS.md                ← Bazel build system: conventions, pitfalls, rule writing
├── tasks/AGENTS.md                ← invoke tasks: categories, libs layout, Bazel migration idioms
├── test/e2e-framework/AGENTS.md   ← E2E framework: environments, provisioners, agentparams
├── test/new-e2e/AGENTS.md         ← E2E test tree: layout, suite naming, build tags
├── test/fakeintake/AGENTS.md      ← fakeintake: endpoints, client API, extension guide
├── pkg/ebpf/AGENTS.md             ← testing system-probe and eBPF changes: KMT workflow, build modes, evidence
├── pkg/.../AGENTS.md              ← package-level: structure, patterns, pitfalls
└── .agents/skills/*/SKILL.md      ← task-specific: step-by-step procedures
```

Nested context files should not reference those in parent directories as they
are already loaded by agents during initialization. Keep information at the
right level; don't duplicate repo-wide rules in sub-project files.

### What to update and when

| File | Update when |
|------|-------------|
| `AGENTS.md` (root) | Architecture, workflow, build commands, or review guidelines change |
| Sub-project `AGENTS.md` | APIs, conventions, or extension patterns in that sub-project change |
| `.agents/skills/*/SKILL.md` | A skill's steps, examples, or recommendations become outdated |

Keep rules generalizable. A good guideline covers a class of bugs, not a single
incident. Think bias/variance: too specific and it only catches one bug; too
generic and it's noise.

### Mechanical enforcement before prose

- **Prefer deterministic checks over prose:** When a recurring review rule is syntactic (such as `require.NoError` vs `assert.NoError` or `time.Sleep` in `*_test.go`), graduate it into a deterministic linter and trim only the covered cases from `codereview_guideline.md` in the same PR. Retain review guidance for cases the new check does not enforce (such as aliased imports, helper-hidden calls, or uncovered platforms/build tags) and for judgment calls that linters cannot decide.
- **Fix diagnostics rather than suppressing them:** Do not add bare `//nolint` directives or append new files to legacy exclusion lists (such as `pkgconfigusage` in `.golangci.yml`). When an exemption is genuinely required, name the specific linter and explain why.
- **Fail-closed checkers with negative controls:** Every new linter or CI check must exit non-zero on missing, unreadable, or invalid inputs and include positive (accepted) and negative (planted violation rejected) tests exercising its real entry point—a clean repository scan alone does not prove a rule works.
- **Keep allowlists monotone:** Legacy allowlists and exclusion lists are ceilings, never growth buckets. Remove entries when fixed or deleted.
- **Verify defect sensitivity and avoid sleeps in tests:** For bug fixes, verify the focused regression test fails with the defect present and passes with the fix. Do not use real `time.Sleep` polling in tests; prefer `testing/synctest` or `clock.Mock`.

### Self-improvement expectation

**AI agents:** when working on any task (reviewing, writing code, running
tests), if you notice a gap or inaccuracy in an `AGENTS.md` or skill file, fix
it — either in the same PR or as a follow-up. Small, incremental improvements
are preferred over large rewrites. This creates a feedback loop where every
session leaves the context more accurate for the next one.
