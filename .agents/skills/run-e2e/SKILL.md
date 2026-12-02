---
name: run-e2e
description: >-
  Run an existing new-e2e suite locally and get past the setup failures that stop it before its
  first test, choosing where it runs and which Agent build it installs. Use it whenever asked to run
  or try an e2e test locally, or to check a change against one before pushing: "run the flare e2e
  test", "run the containers e2e against pipeline 12345", "test my Bazel-built deb on the status
  suite", "my e2e run fails before any test starts". Not for Windows suites (run-windows-e2e),
  writing tests (write-e2e), or retrying and diagnosing CI e2e jobs (follow-pr, triage-ci-failure).
allowed-tools: Bash, Read, AskUserQuestion
argument-hint: "[target, e.g. ./tests/agent-subcommands/flare] [TestName] [--host] [--pipeline-id <id> | --local-package <dir>] [--keep-stack] [--stack-name-suffix <s>]"
---

Run a single new-e2e target with `dda inv -- new-e2e-tests.run`. Most targets provision real
infrastructure in a cloud account — usually AWS, sometimes GCP or Azure — though the framework also has
local provisioners that cost nothing but time. Run duration is a property of the target: minutes for one
VM, considerably longer for a Kubernetes cluster. Either way, aim for one correct run rather than a fast
iteration loop.

**Owning team:** `@DataDog/agent-devx`

**Prerequisites:** `dda`; Docker on a host that uses the dev env (step 3A); the E2E config that
`dda inv -- e2e.setup` writes (`references/setup.md`); and access to the cloud account the target
provisions into, `agent-sandbox` on AWS for most. `devenv_e2e.py` needs PyYAML, so run it with the
interpreter `dda` uses if yours lacks it.

| Reference | Load when |
|---|---|
| `references/devenv.md` | `devenv_e2e.py` exits non-zero, or the container behaves differently from the host |
| `references/setup.md` | Before offering to run `dda inv -- e2e.setup` |
| `references/troubleshooting.md` | Any failure before the first `--- PASS`/`--- FAIL` line |
| `references/flags.md` | The request needs more than a target and a test name |
| `references/local-package.md` | In step 4a, before building a package: the change touches Agent code no pipeline has packaged, or the user asks to test a local build |

## Step 1 — Get the target, or ask

A target is a package path relative to `/test/new-e2e/`, like `./tests/agent-subcommands/flare`; the
task resolves against that module, so repeating the prefix is wrong.

Requests usually name a test, not a package — "run the flare e2e test" is the normal shape. Use a target
if given, otherwise ask, offering candidates you already know. Don't pick a target from a search of
the tree: a guessed target provisions the wrong thing, and you find out after paying for it. Once the
user has named the suite, do read its code when step 4 needs it.

Anchor a supplied test name (`--run '^TestFlareSuite$'`), or `TestFlare` also selects `TestFlareOpts`.

## Step 2 — Decide where it runs

```bash
if [ -n "$WORKSPACE_NAME" ]; then echo IN_WORKSPACE
elif grep -q '^WORKSPACE_NAME=' /etc/environment 2>/dev/null; then echo ENV_NOT_LOADED
elif [ -f /.started ]; then echo IN_DEVENV
else echo ON_HOST; fi
```

| Printed | Go to | Why |
|---|---|---|
| `ON_HOST` | Step 3A, the usual case | The dev env gives every host the same tools, and keeps the host untouched |
| `IN_DEVENV` | Step 3B | The container already is the environment; nesting another one fails |
| `IN_WORKSPACE` | Step 3C | A workspace already provides what the dev env would build |
| `ENV_NOT_LOADED` | Step 3C, with the workspace prefix below | A workspace whose shell lacks its settings |
| `ON_HOST` or `IN_WORKSPACE`, with `--host` | Step 3C | The user chose their own machine. Inside a dev env, `--host` changes nothing: stay on 3B |

The dev env entrypoint creates `/.started`. `ENV_NOT_LOADED` is a workspace shell that didn't come
from an SSH login: start every later command with the workspace prefix from
`references/troubleshooting.md` § "Workspace environment not loaded", and don't run
`devenv_e2e.py up` from it, which would start a dev env inside the workspace.

## Step 3A — On the host (the usual case)

```bash
python .agents/skills/run-e2e/scripts/devenv_e2e.py up --json
```

This starts a dev env at id `e2e-run` if needed, gives it the host's E2E config and keypair,
establishes Pulumi's backend, checks AWS access, and prints the `run_prefix` for step 5, as a list to
join with spaces:

```json
{"run_prefix": ["dda", "env", "dev", "run", "-t", "linux-container", "--id", "e2e-run", "--", "env", "E2E_STACK_NAME_SUFFIX=alice"]}
```

Running it again is safe and cheap: it is idempotent, so a reused env pays the setup cost once. Add
`--no-aws-check` for a locally-provisioned target to skip the SSO acceptance; the host still needs
AWS config, because the run task requires it whatever the target is.

The AWS check needs the user present — authorizing a new container means completing an SSO flow whose
browser tab opens on their desktop. Warn them, and if it gives up, relay the `aws-vault login` it prints
and rerun `up`. That is normal on a new env.

Every failure prints an actionable message; relay it. The table picks the reference file and says which
machine the remedy belongs on.

| Exit | Meaning | What to do |
|---|---|---|
| 0 | Ready | Step 4, using the printed `run_prefix` |
| 2 | Host has no usable `~/.test_infra_config.yaml` | Read `references/setup.md`, run `dda inv -- e2e.setup --team=<github-team>` **on the host** (ask the user for their team first; never the interactive form), retry |
| 3 | The container would not hold this working tree | Follow the printed remedy; `references/devenv.md` per case. Offer `--host` if the checkout cannot be used |
| 4 | The container cannot authenticate to AWS | Run the printed `aws-vault login` **inside the env**, then retry |
| 5 | Already inside a dev env | Step 2 misread the marker; go to 3B |
| 6 | Env is in `error`, so its stacks cannot be checked | Do not remove it for them; relay the message, which says when recreating is safe |
| 7 | `WORKSPACE_NAME` is set: this is a workspace, not a host that needs a dev env | Step 3C — run directly on the workspace |
| other | No dedicated remedy | Relay the message; `references/troubleshooting.md` |

Azure and GCP targets are not handled — only AWS credentials reach the container. Use `--host`.

## Step 3B — Already inside a dev env

```bash
test -f ~/.test_infra_config.yaml && echo CONFIG_OK || echo CONFIG_MISSING
bazel run @pulumi whoami >/dev/null && echo BACKEND_OK || echo BACKEND_MISSING
```

`BACKEND_MISSING` → `dda inv -- e2e.setup --no-interactive`. `CONFIG_MISSING` → stop; this env
has no E2E identity, so have them recreate it with `devenv_e2e.py up` from the host. Don't run the
interactive `dda inv -- e2e.setup` here: it names a new keypair after the container user `dd`, which
every container shares (`references/setup.md`).

This container needs its own AWS authorization, which nothing on the host provides. Have them run
`aws-vault login sso-agent-sandbox-account-admin-8h`, the profile of the default `agent-sandbox`
account, first, rather than discovering it ten minutes in.

Then go to step 4. The step 5 command for this route sets `E2E_STACK_NAME_SUFFIX`, because stack names
take the container user name `dd` and would otherwise collide. Use the same suffix `devenv_e2e.py up`
sets on 3A, so a stack kept from one route is found from the other: the user's host login with dots
turned into dashes (`alice.smith` → `alice-smith`). It can't be read from inside the container, so
ask the user for it.

## Step 3C — Run directly (workspace, or `--host`)

Here this machine's own setup counts, so check it before step 4. On `ENV_NOT_LOADED`, start each
line with the workspace prefix:

```bash
test -f ~/.test_infra_config.yaml && echo CONFIG_OK || echo CONFIG_MISSING
bazel run @pulumi whoami >/dev/null && echo BACKEND_OK || echo BACKEND_MISSING
aws-vault exec sso-agent-sandbox-account-admin-8h -- aws sts get-caller-identity >/dev/null && echo AWS_OK || echo AWS_MISSING
```

The last check covers the default `agent-sandbox` account; for a target in another account or
cloud, check that provider's login instead.

`CONFIG_MISSING` or `BACKEND_MISSING` → `references/setup.md`. `AWS_MISSING` → the command prints a
sign-in URL: relay it, since the user has to complete it. Running directly is faster on a configured
Linux or macOS machine, and Pulumi state survives there. It isn't the default for hosts because an
unconfigured or Windows host fails in ways the dev env does not.

## Step 4 — Choose the Agent build, then confirm

### 4a — Choose the Agent build

By default the run doesn't install your working tree. The task looks, among the checked-out
branch's pipelines, for one built from your exact `HEAD` commit whose `packaging` and
`deploy_packages` stages passed, and otherwise installs the latest nightly. That fallback is
silent: one local commit after the push, a detached worktree or a failed packaging job each test
something you didn't mean to. Choose from what the run has to exercise:

| The change under test | Agent build |
|---|---|
| Only test code (`test/new-e2e/`, `test/e2e-framework/`) | A pinned existing build: `--pipeline-id <id>`, or `-c ddagent:version=<release>` with `E2E_PIPELINE_ID=""` |
| Agent code a pipeline of a pushed commit has packaged | That pipeline: `--pipeline-id <id>` |
| Agent code no pipeline has packaged | A local package, if the suite can install one: follow `references/local-package.md` before building. If it can't, say why and offer the branch's pipeline once pushed |

Blank `E2E_PIPELINE_ID` whenever the build isn't a pipeline. Otherwise the task still looks for one
and logs what it found: the version or local package still wins, but the log reads as if a pipeline
was tested.

### 4b — Confirm before provisioning

A run spends money in a shared cloud account and can take a long time, so get an explicit yes on
exactly what will happen. If you can't tell what it provisions, say so: that is worth confirming
before paying for it.

```
About to run — <target> [--run <regex>]
- Where:       dev env `e2e-run` | host | workspace
- Command:     <exact command>
- Provisions:  <VM / cluster / containers> in <account>
- Agent build: pipeline <id> | local package <file> | latest nightly | <version>
- Duration:    ~<minutes>
- Stack:       destroyed afterwards | kept (--keep-stack)
Go ahead?
```

For the duration, count roughly 10 minutes for one VM and 30 or more for a Kubernetes cluster, plus
several minutes the first time a test binary compiles in a fresh env.

## Step 5 — Run it

Run the command for the route step 2 chose:

| Route | Command |
|---|---|
| 3A, dev env | `<run_prefix> [VAR=value ...] dda inv -- new-e2e-tests.run --targets=<target> [--run <regex>] [flags]` |
| 3B, inside a dev env | `E2E_STACK_NAME_SUFFIX=<suffix from step 3B> dda inv -- new-e2e-tests.run ...` |
| 3C, workspace or `--host` | `dda inv -- new-e2e-tests.run ...`, after the workspace prefix on `ENV_NOT_LOADED` |

On 3A:

- Put any variable the run needs, such as `E2E_PIPELINE_ID=`, right after the `run_prefix`, which
  ends with `env E2E_STACK_NAME_SUFFIX=...`.
- Give a custom stack suffix to `devenv_e2e.py up --stack-name-suffix`, not to the test command:
  there it would replace the suffix that keeps your stacks apart from other people's.
- Use paths relative to the checkout, such as `--local-package=bin/e2e-pkg`: the container mounts
  the checkout and runs in it. Container paths of your own don't survive, because on Windows Git
  Bash rewrites them before they reach the container.

Start it as a background process whose output you can read later (in Claude Code,
`run_in_background: true`): runs outlast a foreground command. The first run in a fresh
env is much the slowest — the test binary compiles from a cold cache before any infrastructure is
touched, so several minutes of silence is normal.

Post a status line about once a minute while it runs: the phase (compiling · provisioning · running
tests · tearing down) and the last meaningful output line. Read the background output each time you
are woken up, and use a monitor or wait tool, if your harness has one, to come back within a minute.
Long silent stretches are inherent to the run, and the user cannot see your terminal, so an agent
that goes quiet for 10 minutes looks exactly like a hung one. If the phase hasn't changed, say so
with the elapsed time rather than skipping the update: `still provisioning, ~6m in, no new output`,
or `running tests, 2/5 subtests started, 9m in`.

To tell the phases apart, look for Pulumi resource events (`creating`, `**failed**`) in the output.
The test events go to `e2e_test_output.json.<attempt>.part` at the repository root: `run` lines
stream live, but testify subtests only report `pass`/`fail` when the whole suite ends, so don't
read missing results as a hang. The "Monitoring a local run" section of
`/doc/how-to/test/e2e/running.md` lists every output.

## Step 6 — Report

```
### E2E run — <target> [--run <regex>]
- Where:       dev env `e2e-run` | host | workspace
- Agent build: pipeline <id> | local package <file> | latest nightly | <version> | not installed
- Command:     <exact command as executed>
- Result:      PASS | FAIL | SETUP FAILURE (failed before any test ran)
- Duration:    <mm:ss>
- Stack:       <name> — destroyed | kept (--keep-stack)
- Failures:
  - <TestSuite/TestName> — <one-line reason>
- Diagnostics: <path: `~/e2e-output/latest` on a host or workspace; in a dev env, the container's `~/e2e-output` and the `docker cp` from references/devenv.md>
- Next step:   <the single most useful action>
```

Fill in `Agent build` the way the framework picks it, first match wins, and don't infer it from the
pipeline lines alone: the task's pipeline lookup runs, and logs its result, even when a version or a
local package decides what gets installed.

1. `-c ddagent:version=<release>` was passed: that version.
2. The log has `Found local package to install <path>`: that package.
3. The log has `Using pipeline <id>` or `Auto-detected pipeline <id> for commit <sha>`: that pipeline.
4. Otherwise: the latest nightly.

Options in the suite's code change this. `agentparams.WithVersion` replaces all four.
`WithPipeline(<id>)` replaces rules 3 and 4 with that pipeline, and `WithLatest` replaces rule 4 with
the latest stable release, but neither overrides a local package: rule 2 still applies.
Read the suite if it might set one. If the run failed before installing anything, write
`not installed`.

For a `SETUP FAILURE`, take the symptom to `references/troubleshooting.md` rather than reporting raw
stderr, and report the cause and its remedy, for example:

```
- Result:      SETUP FAILURE (failed before any test ran)
- Failures:
  - Provisioning — `cannot run the host on ubuntu:22-04:arm64 (default OS, architecture from local package ...)`: the default `ubuntu:22-04` has no arm64 AMI
- Next step:   rerun with `-c ddinfra:osDescriptor=debian:12` (references/local-package.md)
```

## Step 7 — Tear down

The env is reusable and costs nothing idle, so leave it unless asked. When asked:

```bash
python .agents/skills/run-e2e/scripts/devenv_e2e.py down
```

It exits 6 rather than removing an env whose Pulumi stacks are live or uncheckable — that state exists
nowhere else, so an orphaned cluster is the cost of getting this wrong. It prints the destroy command.
`--force` overrides it; only reach for that once you have confirmed nothing is running. `--keep-stack`
implies keeping the env too.

## Examples

> "run TestVMSuite in ./examples" — the default path, from a host that may not be configured

```bash
python .agents/skills/run-e2e/scripts/devenv_e2e.py up --json
dda env dev run -t linux-container --id e2e-run -- env E2E_STACK_NAME_SUFFIX=alice \
  dda inv -- new-e2e-tests.run --targets=./examples --run='^TestVMSuite$'
```

> "just run it here, my machine is already set up" — `--host`, skipping the container

```bash
dda inv -- new-e2e-tests.run --targets=./examples --run='^TestVMSuite$'
```

> "test my unpushed change to `agent status` with the status suite" — Agent code no pipeline has
> packaged: build and stage a local package, then pass `--local-package=bin/e2e-pkg`.
> `references/local-package.md` walks through it from the request to the report.
