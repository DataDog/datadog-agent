# GitLab CI review guideline

## Jobs that ignore their failures

A job that ignores its failures must never run automatically, on any branch. A red job should mean that something is broken and needs fixing, and nobody looks at failures that don't block the pipeline.

This covers every form of `allow_failure`, including `allow_failure: exit_codes`, set on the job, on one of its `rules:`, or inherited through `extends` or `!reference`. A job with both manual and automatic rules must not set it on the automatic ones. `when: manual` is the only exemption.

Instead of `allow_failure`:
- handle the expected failures or exit codes in the job's script, and let the job fail on anything else;
- make the job manual with `when: manual`;
- fix the flakiness of the job.

### Exceptions

Exceptions are listed in [`allow-failure.yaml`](allow-failure.yaml) with a `status` and a `reason`. The file is owned by agent-devx, so adding an entry requires our review. Try every alternative above first: flakiness is never a valid reason, and such entries are recorded as `debt` and must be fixed.

`dda inv linter.gitlab-ci-allow-failure` enforces this in CI, and can be run locally. It also fails on stale entries, so remove a job from the list once it no longer ignores its failures, and update its entry when you rename it.

## Job retries

A job must not be retried after its own failures. Retrying a whole job hides how often it fails and how long it really takes, so nobody fixes it.

By default, jobs are only retried after infrastructure failures, which they can't handle themselves, or when their script exits with code 42 to ask for a retry. Leave `retry` out to use this policy, or set `retry: 0` for a job that must never run twice.

Instead of `retry`:
- fix the flakiness of the job;
- retry the smallest flaky command in the job's script, for example with `tools/ci/retry.sh`, and let the job fail when it keeps failing.

Only exit with code 42 for a specific failure that a new run is likely to fix. Turning every failure into a 42 bypasses this rule.

### Exceptions

Exceptions are listed in [`retry.yaml`](retry.yaml) with a `status` and a `reason`. The file is owned by agent-devx, so adding an entry requires our review. Flakiness is never a valid reason: such entries are recorded as `debt` and must be fixed.

`dda inv linter.gitlab-ci-retry` enforces this in CI, and can be run locally. It also fails on stale entries, so remove a job from the list along with its `retry`, and update its entry when you rename it.
