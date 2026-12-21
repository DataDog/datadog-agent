# Starting E2E and KMT tests on a pull request

On pull request pipelines, E2E and KMT jobs can be manual when their rules say so, and all E2E jobs are once pre-merge tests are disabled (`DDCI_DISABLE_PRE_MERGE_TESTS_AGENT`; KMT jobs are not affected). They then run after merge on `main` and in nightly pipelines. `dda test trigger` starts the ones a change needs on the pull request's **existing** pipeline, without creating a new one. It also starts the manual jobs they depend on, then waits until the selected jobs have started.

To test changes from your checkout, follow [Running E2E tests](e2e/run.md#test-with-local-agent-packages).

Run `dda test trigger` from a datadog-agent checkout on the pull request's branch, or specify the pull request with `--pr`.

```bash
# The tests that would have run for the paths the PR changes (the GitLab rules, evaluated locally)
dda test trigger --changed

# Specific jobs; `*` and `?` are wildcards, brackets are literal (quote the pattern)
dda test trigger --job 'new-e2e-process*'
dda test trigger --job 'kmt_run_sysprobe_tests_x64: [ubuntu_22.04, *]'

# The test jobs a team owns in .gitlab/JOBOWNERS (unit, integration, E2E, KMT, ...)
dda test trigger --team container-experiences

# A group of test-groups.yaml (list them with --list-groups)
dda test trigger --group kmt-system-probe

# See what would start, start nothing
dda test trigger --changed --dry-run
```

Selections can be combined; the union of what they select is started. With more than 50 selected jobs, the command asks for confirmation, unless `--yes` is passed.

## What it does

1. Finds the newest DDCI request for the head commit of the pull request. It never starts a pipeline: push first if the PR's head isn't the commit you want to test.
1. Reads the GitLab CI configuration at that commit to find each selected job's `needs`.
1. On each check (every `--interval` seconds, for at most `--timeout` minutes):
    - starts the manual jobs a selected job needs, such as KMT environment setup or E2E `*-init` jobs,
    - starts the selected job once it is manual and its `needs` are done.
1. Adds the jobs it started to a summary comment on the pull request. Every run on the same commit is merged into that comment, whoever runs it. Use `--no-comment` to skip it.

`--no-wait` checks once and returns. It doesn't start jobs that provision infrastructure (KMT environments, E2E stacks), because their cleanup only runs after the tests that use them. When the wait times out, the KMT environments started for tests that never started are cleaned up.

Authentication uses tokens that `ddtool` mints on demand (`ddtool auth token rapid-devex-ci`, and `ddtool auth gitlab token` to start jobs): there is nothing to configure. Jobs are started under your name.

## Groups

<<<repo("test-groups.yaml")>>> at the repo root defines named groups of test jobs:

```yaml
groups:
  containers:
    description: container, Kubernetes and ECS E2E tests, without the EKS benchmarks
    jobs:
      - new-e2e-containers*
      - new-e2e-orchestrator*
    exclude:
      - new-e2e-containers-benchmarkeks*
  kmt:
    description: every KMT test job
    groups:
      - kmt-system-probe
      - kmt-security-agent
```

Patterns, like `--team`, only match test jobs (unit, integration, functional, E2E, KMT, ...), not their setup, build or cleanup jobs, which are started as dependencies when needed. A unit test checks that every pattern still matches one, so a renamed job fails CI instead of silently emptying a group.

## For scripts and coding agents

`--json` prints one JSON document on stdout, and progress goes to stderr. The exit code tells what happened:

| Exit code | Meaning |
| --- | --- |
| 0 | Every selected job was started (or would be, with `--dry-run`), or `--changed` found nothing to run |
| 1 | Usage error: unknown team or group, nothing selected, not in a checkout |
| 2 | Some selected jobs aren't started yet (`--no-wait`, timeout, or the pipeline is still being created): run the command again later |
| 3 | `ddtool`, ddci-api or GitLab is unavailable, or refused to start a job, or the job list was partial |
| 4 | A selection matches no job, or a selected job isn't on this pipeline |
| 5 | A job could not be started |
| 6 | A job that a selected job needs failed, so it can't run |

Each run is reported in dda's telemetry (`dda test trigger` traces, with the command line and whether a person or a coding agent ran it), plus one `dda test trigger` log event with the selection modes and the number of jobs selected and started.
