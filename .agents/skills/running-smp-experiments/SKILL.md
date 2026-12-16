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

## Prepare the tools

Use existing artifacts without installing tools when they answer the question.
When a workflow needs the CLI, check whether `smp` is available. If it is absent, install it with:

```bash
dogbrew install smp
```

If Dogbrew is unavailable, explain the prerequisite instead of substituting an unverified download.
Read `smp --help` and the selected command's help to verify syntax for the installed version.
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
Use the current CLI documentation for the selected workflow instead of guessing commands from CI service credentials.

## Confirm execution scope

Before a new job, show the images, experiments, resources, total planned replicate count, and question it will answer.
Count every selected experiment, variant, and profiling replicate. The `--replicas` value alone is not the total execution count.
Verify the selected command's counting semantics and configured profiling counts before calculating the total.
Explain that retries can increase actual executions beyond the planned count.

A request to run an experiment authorizes one matching submission with at most 50 total planned replicates.
State the scope before submission. Follow any other approval requirements in the user's environment.
An investigation or planning request does not authorize execution.

For more than 50 total planned replicates, explain the larger workload and get explicit approval for that scope.
Reuse explicit approval of the same scope. Do not split work across jobs to avoid the limit.
Do not silently reduce measurement or profiling counts to fit it.

For an approved job with more than 100 total planned replicates, set `optimization_goal: none` in every selected experiment's submission copy.
Explain that this disables comparative analysis. Preserve bounds checks and measurement settings, then verify the final configuration before submission.
Use a separate copy to preserve tracked experiments and CI policy.
If the user needs a statistical regression verdict, agree on a smaller run or another plan before submission.
If the selected workflow cannot apply this setting, explain the limitation and stop.

If submission times out, check whether a job exists before retrying to avoid duplicate work.
Stop after a failed submission and report the error instead of repeating submissions automatically.

## Return the run details

Report the job ID or local output path, actual images, selected experiments, settings, and status.
Use [investigating-smp-jobs](../investigating-smp-jobs/SKILL.md) to explain results from a completed run.
Do not call a local smoke test a statistically supported regression comparison.

Example: For "Compare these two Agent images on the syslog experiment", resolve that experiment and show the full run scope.
Apply the limits above. Return the job identity and status without claiming a result before analysis completes.
