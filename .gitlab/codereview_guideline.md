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
