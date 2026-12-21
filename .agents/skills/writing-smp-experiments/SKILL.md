---
name: writing-smp-experiments
description: >-
  Creates or changes datadog-agent container SMP performance experiments and their CI selection.
  Use to add a regression workload, model load, edit experiment.yaml,
  or choose label, CODEOWNERS, or always selection in container/selection.yaml.
---

# Write an Agent SMP experiment

Owner: `@DataDog/single-machine-performance`

Turn a performance question into a workload and measurable result.
Read [the selection guide](../../../test/regression/experiment-selection-guide.md) before changing an experiment.
Use [the regression guide](../../../test/regression/README.md) to identify the test lane.

The steps below apply to the container lane.
For Kubernetes experiments, use [the KJob guide](../../../test/regression/kjob/README.md).
For eBPF experiments, inspect the existing `test/regression/ebpf/` suite and its CI workflow before proceeding.
Do not apply the container manifest or resolver to either lane.

## Define the workload

Identify the behavior, input rate or volume, target resources, measured metric, and expected result.
Find the closest maintained experiment and read its configuration and shared `container/config.yaml`.
Reuse its supported structure. If SMP or the load generator cannot express the request, explain the gap before proposing a run.

For Lading fields or defaults, use [explain-lading-config](../explain-lading-config/SKILL.md).
That skill identifies the Lading source and prerequisites needed to verify the configuration.
Do not invent configuration keys from a description of the desired load.

## Extend Lading for a missing workload

If the gap is missing load generation support, encourage the developer to propose a PR in [Lading](https://github.com/DataDog/lading).
Describe the missing generator or payload behavior and the workload it would enable.
Distinguish a Lading gap from an SMP execution limitation. A Lading change does not resolve every unsupported request.

To test a published development build, replace `lading.version` in `test/regression/container/config.yaml` with that build's exact published version.
Verify that the artifact exists for the selected workflow and architecture. Do not assume that opening a PR publishes a build.
Read the matching Lading revision when writing its workload configuration.
Use a separate configuration copy for a one-off test instead of changing the shared CI version.
Follow [the run skill](../running-smp-experiments/SKILL.md) for execution and run limits.

## Add the experiment and selection

Place container experiments below `test/regression/container/` in a relevant group.
SMP discovers `experiment.yaml` recursively. Intermediate directories group experiments.
Experiment directory names must be unique without case differences across `container/`.
Keep referenced workload and Agent configuration assets with the experiment.

Choose selection with the user:

- `labels`: run when a PR has the exact configured label.
- `codeowners`: run when a configured team owns a changed file.
- `always`: run on every PR and `main` commit.

Use path globs relative to `container/`. Read the guide's glob rules before adding a pattern.
Every experiment must match a manifest entry. Folder ownership alone does not select an experiment.
Use the lowercase team slug without `@DataDog/` for a `codeowners` key.

Reserve `quality_gate_` for designated gates. Read the gate contract before proposing a new gate.
Do not change bounds or CI policy merely to make a new experiment pass.

## Validate without submitting a job

If CLI validation needs setup, use [the run skill](../running-smp-experiments/SKILL.md#prepare-the-tools).
From the repository root, run:

```bash
smp experiments resolve \
  --target-config-dir test/regression/container \
  --manifest test/regression/container/selection.yaml
```

Use the guide's `--involved-team` and `--label` inputs to verify conditional selection.
Compare resolver results with and without the requested team or label.
Check whether another matching entry already selects the experiment without that input.
Check that the intended experiment appears and unrelated experiments do not enter its bucket.

Resolve checks selection and discovery. It does not prove that a workload executes or measures the intended behavior.
For execution validation, use [running-smp-experiments](../running-smp-experiments/SKILL.md).

Report the experiment path, workload, metric, selection rule, and validation results.
List prerequisites that remain, such as creating a repository label or running a smoke test.
A label change alone does not start an SMP job. Do not restart CI or submit a job as part of an authoring-only request.

Example: For "Add a syslog load experiment that runs on demand", propose a grouped experiment and a label entry.
Verify the selected set and report any missing label. Do not put the experiment in `always` without agreement.

For incorrect guidance or workflow problems, use [the feedback guidance](../investigating-smp-jobs/SKILL.md#report-a-skill-or-workflow-problem).
