---
name: running-smp-experiments
description: >-
  Plans and runs requested datadog-agent SMP performance experiments locally or remotely.
  Use to compare builds or configurations, reproduce a regression, submit an SMP job,
  or smoke-test an existing performance experiment.
---

# Run an Agent SMP experiment

Owner: `@DataDog/single-machine-performance`

Select the smallest experiment set that answers the user's question.
Use [the regression guide](../../../test/regression/README.md) to identify the test lane and current instructions.
For a new workload, first use [writing-smp-experiments](../writing-smp-experiments/SKILL.md).

Prefer remote runs for performance comparisons. The remote platform provides a more stable environment and receives new features first.
Use local runs to debug Lading configuration or experiment setup. Local feature support can lag, and machine activity can affect measurements.

For Kubernetes workloads, follow [the KJob guide](../../../test/regression/kjob/README.md) and its existing PR label workflow.
Keep KJob configuration and submission separate from the container commands below.

## Prepare the tools

Use existing artifacts without installing tools when they answer the question.
When a workflow needs the CLI, check whether `smp` is available. If it is absent, install it with:

```bash
dogbrew install smp
```

If Dogbrew is unavailable, explain the prerequisite instead of substituting an unverified download.
Verify command syntax with the installed CLI's help before recommending or executing commands.
If help is unavailable, use the documented templates and state that you could not verify the syntax.
For local execution, read [the SMP local-run guide](https://github.com/ddoghq/single-machine-performance/blob/main/docs/guides/local-run.md).
For other CLI workflows and access requirements, read [the SMP documentation](https://github.com/ddoghq/single-machine-performance/tree/main/docs).

Install only the dependencies the selected workflow needs.
If documentation or credentials are unavailable, explain what blocks the workflow and stop before submission.
Do not assume that SMP access also grants access to a private image registry.

## Resolve the run

Identify the question, architecture, target resources, experiment paths, and measured result.
For a build comparison, identify both images and the revisions they contain.
For a configuration comparison, identify the build and the settings that differ.
Keep one-off configuration changes in a separate copy instead of changing tracked CI policy.

Read the experiment and shared configuration before choosing settings.
For container experiments, use [the selection guide](../../../test/regression/experiment-selection-guide.md) to resolve the intended set.
Do not submit the full suite merely because the configuration directory contains it.
Preserve recursive discovery and grouped directories. Do not move experiments into a new `cases/` layout.

For container-based Agent jobs, select the SMP client with `--team-name agent`.
This client name is separate from a CODEOWNERS team passed with `--involved-team`.
Other test lanes can use a different client. Read their current workflow before choosing one.

## Start with the CI settings

Read [the CI submission workflow](../../../.gitlab/childs/smp-regression-child-pipeline.yml) at the relevant revision before choosing settings.
Check its `SMP_VERSION` against `smp --version`. Use the matching CLI version when reproducing a CI result.
Reuse that revision's experiment and shared configuration, including the Lading version, resources, profiling counts, optimization goal, and bounds.

CI inherits measurement counts, sample counts, warmup, and statistical settings from the SMP client unless it passes overrides.
Start with the same settings, subject to the run limits below. Do not substitute the shorter local-run defaults.
For PR reproduction, use the actual CI images and SHAs, plus the same selection manifest, labels, and involved teams.
Explain any difference from CI before submission. Keep one-off overrides in a separate configuration copy.

## Confirm execution scope

Start with 10 measurement replicates per variant per experiment unless the user requests another count within the limits below.
A request to run authorizes one submission for the stated scope. An investigation or planning request does not authorize execution.

Use `--total-samples 600` for a 10-minute measurement window per replicate. Warmup time is separate.
SMP currently focuses on 10-minute runs. Longer runs can encounter unexpected issues, so discuss them with SMP before extending the duration.

Use 50 measurement replicates per variant per experiment as the soft limit.
Consider more only when the initial run gives unclear results.
More replicates can expose uncommon behavior, but they increase run time and compute cost.
For 51 to 100, explain that tradeoff and get explicit confirmation for the larger run.

The hard limit is 100 measurement replicates per variant per experiment.
Larger runs are outside this skill's supported submission workflow. A request for more does not approve an exception.
Stop without submitting and direct the developer to `#single-machine-performance` to discuss a larger run.
Do not split work across jobs to avoid the limit.

Before submission, show the images, experiments, resources, counts, and question the job will answer.
Report profiling replicates separately, then show the total planned executions across all variants and experiments.
Report job and experiment counts separately. One job can contain multiple experiments.

For example, 10 measurements plus two profiling replicates per variant gives 24 planned executions for a two-variant experiment.
The measurement limits exclude profiling. Retries can increase actual executions beyond the planned count.

Preserve the configured analysis and bounds policy. Do not reduce measurement or profiling counts silently.

## Submit the selected job type

Replace the shell variables below with values from the verified run plan. Use a new submission metadata path for each job.

For manual submissions, set `SMP_AUTHOR` to the human submitter's lowercase Datadog username.
Read `.name` from `ddtool auth whoami --format json`.
If the command is unavailable, fails, or identifies a shared or service account, ask for the human's Datadog username.
Set `purpose=agent_manual`, and show both tag values in the run plan.

### Compare two builds

Use `job submit-regression` with both images and their commit SHAs.
Resolve the selection manifest first. Add the same `--involved-team` and `--label` inputs to submission when needed.
Without these inputs, the manifest selects only the `always` bucket.

```bash
smp --team-name agent job submit-regression \
  --target-config-dir "$SMP_CONFIG_DIR" \
  --manifest "$SMP_CONFIG_DIR/selection.yaml" \
  --baseline-image "$SMP_BASELINE_IMAGE" \
  --comparison-image "$SMP_COMPARISON_IMAGE" \
  --baseline-sha "$SMP_BASELINE_SHA" \
  --comparison-sha "$SMP_COMPARISON_SHA" \
  --replicas 10 \
  --total-samples 600 \
  --tags "author=${SMP_AUTHOR},purpose=agent_manual" \
  --submission-metadata "$SMP_SUBMISSION_METADATA"
```

For an explicit experiment set, the CLI also supports `--experiment-name-allow-filter` instead of `--manifest`.
This filter matches name prefixes. Verify every match before submission to avoid selecting extra experiments.

### Compare two configurations of one build

Use `job submit-experimental-config-only` with one image and SHA for both variants.
Express the configuration differences through environment maps in `config_only.baseline` and `config_only.comparison`.
See the existing [config-only example](../../../test/regression/ebpf/config-only/cases/tcp_rr/config-only-experiment.yaml) for the file format.

Prepare a separate suite with `config.yaml` and `cases/<name>/config-only-experiment.yaml` for each selected case.
This command does not accept the standard selection manifest. Do not rename or move tracked container experiments to fit it.
Read [the config-only guide](https://github.com/ddoghq/single-machine-performance/blob/main/docs/experimental-config-only.md) before preparing this suite.

```bash
smp --team-name agent job submit-experimental-config-only \
  --target-config-dir "$SMP_CONFIG_ONLY_DIR" \
  --target-image "$SMP_TARGET_IMAGE" \
  --target-sha "$SMP_TARGET_SHA" \
  --replicas 10 \
  --total-samples 600 \
  --tags "author=${SMP_AUTHOR},purpose=agent_manual" \
  --submission-metadata "$SMP_SUBMISSION_METADATA"
```

If submission times out, check whether a job exists before retrying to avoid duplicate work.
Stop after a failed submission and report the error instead of repeating submissions automatically.

## Return the run details

Report the job ID or local output path, actual images, selected experiments, settings, and status.
Use [investigating-smp-jobs](../investigating-smp-jobs/SKILL.md) to explain results from a completed run.
Do not call a local smoke test a statistically supported regression comparison.

Example: For "Compare these two Agent images on the syslog experiment", resolve that experiment and show the full run scope.
Apply the limits above. Return the job identity and status without claiming a result before analysis completes.

For incorrect guidance or workflow problems, use [the feedback guidance](../investigating-smp-jobs/SKILL.md#report-a-skill-or-workflow-problem).
