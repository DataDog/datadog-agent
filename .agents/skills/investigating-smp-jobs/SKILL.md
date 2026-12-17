---
name: investigating-smp-jobs
description: >-
  Investigates datadog-agent performance with existing SMP reports, logs, metrics, and profiles.
  Use for SMP job IDs, SMP failures on pull requests, CPU or memory regressions,
  and throughput changes in existing runs.
---

# Investigate Agent performance with SMP

Owner: `@DataDog/single-machine-performance`

Use Single Machine Performance (SMP) evidence to explain an Agent performance result.
Start with existing data. A request to investigate does not authorize a new job.
For a new workload, use [writing-smp-experiments](../writing-smp-experiments/SKILL.md).
Compare existing reports in this skill. For a requested new run, use [running-smp-experiments](../running-smp-experiments/SKILL.md).

## Find the evidence

1. Read [the regression guide](../../../test/regression/README.md) for the affected test lane.
2. Get the SMP job ID, CI job, tested revision, selected experiments, and reported failure.
   Read the submitting workflow at that revision to identify the images that ran.
   Do not assume that the baseline is the preceding commit.
   Identify the experiment the user means, even if it is not a quality gate. Check whether the job selected it.
3. Read available CI artifacts before installing tools:
   - `outputs/report.md`: rendered results and Agent CI decision.
   - `outputs/report.v1.json`: analysis data used to render the report.
   - `outputs/decision.json`: regression, bounds-check, and job decisions.
4. If artifacts are missing, check job status and CI logs before diagnosing the target.
   Use [the run skill](../running-smp-experiments/SKILL.md#prepare-the-tools) for CLI access only when needed.
   Read `smp --help` and the relevant command help before retrieving job data.

For a general performance question without an SMP run, identify the behavior and metric to measure.
Find a relevant experiment before proposing a new run. If SMP cannot represent the requested workload, explain the gap.

For missing load generation support, encourage a PR to [Lading](https://github.com/DataDog/lading).
Read [the authoring guidance](../writing-smp-experiments/SKILL.md#extend-lading-for-a-missing-workload) for development builds and `config.yaml`.
Stop before running an unsupported workload.
Do not claim to record a gap unless a write succeeds.

## Explain the decision

Read `test/regression/smp_ci.py` and the experiment configuration at the tested revision.
The current performance policy fails `decision.job` for `quality_gate_*` bounds failures or missing expected optimization analysis on those gates.
Statistical regressions do not fail this policy decision. Bounds failures in other experiments do not fail it either.
Investigate the experiment the user asks about, regardless of its gate status or the overall CI result.
Separate CI execution errors from the performance policy decision.

Separate a measured regression, a bounds violation, a failed experiment, and missing or failed analysis.
Check failed replicates, retries, variability, and experiments marked erratic before stating a cause.
Job completion alone does not establish that every experiment produced valid measurements.

Use the report's logs, metrics, and profile links for the affected experiment and variant.
Preserve their job filters and time range. Compare the same workload phase and measured series.
For a memory question, read the configured series and units instead of substituting a different memory metric.
Check profiling configuration and replicate status before treating missing profiles as an Agent problem.
If access or evidence is missing, state that limit instead of inventing results.

## Check for an existing main failure

For a PR quality-gate failure, check whether the same gate also fails in the most recent relevant nightly run.
If the branch is behind main, use the most recent nightly built from an ancestor of the PR.
Compare the same gate and bound.
The failure can come from main already exceeding its performance bounds.
An earlier nightly failure does not rule out another regression in the PR.

Check `#single-machine-performance` for incident announcements before attributing the failure to the PR.
Report the existing failure and its relevance to the PR. Leave diagnosis of nightly regressions to the SMP team.
Read [the quality-gate guide](../../../test/regression/container/quality_gates/README.md) for the current gate contract.
Do not raise bounds, mark experiments erratic, or change CI policy as part of diagnosis.

## Return the result

Report the affected experiment, metric and units, build identities, measured change, and CI decision.
Link the evidence. Separate verified observations from proposed causes, and state the next missing evidence.

Example: For "Why did SMP fail on this PR?", identify the failed experiment.
Explain whether the cause was a regression, bound, or execution failure.
If analysis is absent, report that limitation instead of calling the change a regression.

## Report a skill or workflow problem

For incorrect guidance or a failed workflow, contact `#single-machine-performance` or use [SMP issues](https://github.com/ddoghq/single-machine-performance/issues).
Prepare a short report with the user's goal, skill name and revision, CLI version, expected result, and observed result.
Use relevant excerpts and access-controlled links. Exclude credentials, sensitive data, and raw conversations or logs.

Submit a report only when the developer asks you to do so. Check for an existing issue before creating one.
There is no automatic gap recording. State whether submission succeeds, and provide a copyable report if it fails.
