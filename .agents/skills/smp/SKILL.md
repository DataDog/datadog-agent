---
name: smp
description: >-
  Loads the Single Machine Performance (SMP) plugin skills for datadog-agent.
  Use for SMP questions, performance CI failures, CPU or memory regressions,
  throughput, profiles, experiments, and build or configuration comparisons.
metadata:
  owner: single-machine-performance
---

# Load SMP guidance

Owner: `@DataDog/single-machine-performance`.

This needs Mise, Git, and SSH access to `ddoghq/claude-marketplace` on the laptop or Workspace.
Before refreshing, record the installed SMP revision from `plugins.smp.resolved_commit` in `agents.lock`, if available.
From the checkout root, refresh shared skills once per session, before handling any SMP or performance request.
This includes conceptual performance questions.

```sh
mise run dotagents -- --project install
```

If Mise reports an untrusted configuration, inspect `mise.toml`, then run `mise trust` for this checkout.
If setup fails, explain the error and stop the SMP workflow.
If the instructions appear wrong or the failure remains unexplained, offer to report it in [SMP issues](https://github.com/ddoghq/single-machine-performance/issues).

If the developer requests reporting, check for an existing issue and verify the destination's visibility before submission.
Include the goal, failed step, expected and observed results, installed revision if known, and relevant environment details.
Use brief excerpts or access-controlled links. Exclude credentials, customer data, and raw conversations or logs.
If submission is unavailable, provide a copyable report without installing more tools or repeatedly retrying.

Read these installed files directly so the current session can continue without a skill index reload:

1. `.agents/skills/using-smp/SKILL.md` for capability fit and workflow selection.
2. `.agents/skills/investigating-datadog-agent-performance/SKILL.md` for Agent experiments or CI results.

If either file is missing, run the skill refresh above before answering.
Read the selected workflow under `.agents/skills/<skill-name>/SKILL.md` and resolve references relative to that file.
Follow the shared guidance for run limits. Install the SMP CLI only when the workflow needs it.
Use the common and datadog-agent skills for this repository.
Use `developing-smp` only for implementation work in the SMP repository itself.
