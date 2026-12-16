---
name: investigating-smp-jobs
description: >-
  Investigates datadog-agent performance with existing SMP reports, logs, metrics, and profiles.
  Use for SMP job IDs, SMP failures on pull requests, CPU or memory regressions,
  throughput changes, and nightly performance quality-gate failures.
---

# Investigate Agent performance with SMP

Owner: `@DataDog/single-machine-performance`

Use Single Machine Performance (SMP) evidence to explain an Agent performance result.
Start with existing data. A request to investigate does not authorize a new job.
For a new workload, use [writing-smp-experiments](../writing-smp-experiments/SKILL.md).
For a requested comparison, use [running-smp-experiments](../running-smp-experiments/SKILL.md).

## Find the evidence

1. Read [the regression guide](../../../test/regression/README.md) for the affected test lane.
2. Get the SMP job ID, CI job, tested revision, selected experiments, and reported failure.
   Read the submitting workflow at that revision to identify the images that ran.
   Do not assume that the baseline is the preceding commit.
3. Read available CI artifacts before installing tools:
   - `outputs/report.md`: rendered results and Agent CI decision.
   - `outputs/report.v1.json`: analysis data used to render the report.
   - `outputs/decision.json`: regression, bounds-check, and job decisions.
4. If artifacts are missing, check job status and CI logs before diagnosing the target.
   Use [the run skill](../running-smp-experiments/SKILL.md#prepare-the-tools) for CLI access only when needed.
   Read `smp --help` and the relevant command help before retrieving job data.

For a general performance question without an SMP run, identify the behavior and metric to measure.
Find a relevant experiment before proposing a new run. If SMP cannot represent the requested workload, explain the gap and stop.
Do not claim to record a gap unless a write succeeds.

## Explain the decision

Read `test/regression/smp_ci.py` and the experiment configuration at the tested revision.
The Agent computes its CI decision from SMP analysis. A raw regression field alone does not determine CI failure.
Separate a measured regression, a bounds violation, a failed experiment, and missing or failed analysis.
Check failed replicates, retries, variability, and experiments marked erratic before stating a cause.
Job completion alone does not establish that every experiment produced valid measurements.

Use the report's logs, metrics, and profile links for the affected experiment and variant.
Preserve their job filters and time range. Compare the same workload phase and measured series.
For a memory question, read the configured series and units instead of substituting a different memory metric.
Check profiling configuration and replicate status before treating missing profiles as an Agent problem.
If access or evidence is missing, state that limit instead of inventing results.

## Investigate a nightly quality gate

Read [the quality-gate guide](../../../test/regression/container/quality_gates/README.md) for this workflow.
Find the last comparable passing run and first failing run.
Verify their experiments, images, architecture, resources, and bounds before identifying a change interval.
Separate a measured usage change from a bound change. Do not add replicate gauges to estimate one Agent's memory use.
Do not raise bounds, mark experiments erratic, or change CI policy as part of diagnosis.

## Return the result

Report the affected experiment, metric and units, build identities, measured change, and CI decision.
Link the evidence. Separate verified observations from proposed causes, and state the next missing evidence.

Example: For "Why did SMP fail on this PR?", identify the failed experiment.
Explain whether the cause was a regression, bound, or execution failure.
If analysis is absent, report that limitation instead of calling the change a regression.
