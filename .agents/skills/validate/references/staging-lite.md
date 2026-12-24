# Agent-driven validation with staging-lite

Use this route for a warm Linux amd64 kind cluster on an EC2 VM in agent-sandbox, with fakeintake. Read `doc/dev/test/e2e/staging-lite.md` and inspect the checkout's command implementation when a detail is uncertain. Check the workload catalog and available profiles in this checkout before planning the run.

Use `dda experimental -- staging-lite ...` for every staging-lite operation. This preserves DDA's usage tracking and forwards all command options. `dda experimental -- staging-lite help` and `... <command> -h` are the option reference. A missing command is a capability gap; do not invent a flag or silently change revisions to get it.

## Select the build and environment

Without an artifact option, `deploy` builds the local checkout as a Linux amd64 development image through `dda build docker`, using the dedicated `staging-lite-build` environment and `--no-push`, then side-loads it into kind. `iterate` uses the same default; `oom-experiment` builds once for both variants. The quick build layers local binaries on a base image, so confirm it rebuilds the components involved in the change. Record the source revision/local edits and the running image identity.

Explicit artifact options skip the automatic build:

- `--agent-image` for a CI image whose pipeline/commit and architecture match the change; pin the Cluster Agent image too when its behavior is in scope.
- `--local-image` for a built image that contains the change, with recorded source and build provenance.
- `--overlay <src>=<dst>` for known built Linux amd64 files over an explicit compatible `--overlay-base`. Record the overlaid file hashes and the base: the base image's commit alone does not identify the modified binary. Overlaying one binary does not exercise package installation or omitted binaries/libraries.

The current CLI does not accept image digests. Use a commit-specific tag and record the running pod image IDs plus the Agent's reported version where available. The automatic build targets amd64 even from an arm64 workstation. Images supplied with `--local-image` and files supplied with `--overlay` must also target Linux amd64.

The local environment snapshot is encrypted with the existing E2E Pulumi passphrase, resolved from `PULUMI_CONFIG_PASSPHRASE`, `PULUMI_CONFIG_PASSPHRASE_FILE`, or the runner profile. Keep that configuration available when reusing an environment. Legacy plaintext snapshots are encrypted before use; missing or incorrect passphrases and invalid state stop the command. Use the CLI to load state rather than parsing the encrypted file directly.

Choose Helm or Operator according to the scenario, with an explicit chart version and the relevant `--values` or `--datadog-agent` file. Switching installer removes the other installation. A profile can force Operator deployment, and changing a profile can recreate the cluster; account for those changes before reusing an environment.

Use an owner/run-specific environment name (lowercase letters, digits and dashes, at most 40 characters) rather than the shared default. Check an existing environment's ownership, active use and configuration before mutating it. Follow the repository's non-interactive E2E setup if needed, including asking for the team only when unknown.

## Drive a bounded workload

Example sequence for a newly authorized disposable environment. Replace the variables with the exact approved values; choose the workload for the assertion. Keep the command's stdout report and stderr progress separate in a private artifact directory.

```bash
dda experimental -- staging-lite up --name "$validation_name"
dda experimental -- staging-lite deploy --name "$validation_name" \
  --chart-version "$chart_version" \
  --values "$values_file"
dda experimental -- staging-lite workload up --name "$validation_name" logs-generator
dda experimental -- staging-lite workload check --name "$validation_name" logs-generator
dda experimental -- staging-lite workload down --name "$validation_name" logs-generator
dda experimental -- staging-lite down --name "$validation_name"
```

This is a sequence, not a cleanup implementation: arrange teardown for owned resources on errors and interruptions too. For a borrowed warm environment, omit `up`/`down` unless its owner authorized them, remove only the workloads created by this run, and follow the agreed restoration plan.

Choose only the relevant catalog workload, not `all`; inspect its evidence definition to see what it actually checks. `churn` checks coverage of short-lived pods' log lines. `iterate` is deploy plus churn, so it is useful for that loop and does not validate arbitrary features. For a feature not covered by those checks, drive its workload and inspect its actual output with scoped kubectl/SSH/fakeintake queries. A generic catalog pass is only a smoke result if the claim needs stronger assertions.

`workload check` flushes fakeintake by default, then waits for fresh evidence. Serialize checks and do not clear someone else's active intake. `--no-flush` can admit data from the previous build, so it cannot by itself establish candidate behavior. Distinguish a current-run trigger from old payloads.

Fakeintake is the check's source of truth. Use `up --dddev` only when forwarding/backend inspection belongs to the authorized plan: it sends data to dddev and can set up a shared dashboard and log index. Keep backend queries scoped to this environment, build and time window. A delayed or empty dashboard alone does not prove a forwarding failure. Do not print state files or unrestricted Kubernetes Secrets; state contains kubeconfig credentials.

For the `dense-node-oom` profile, free the node with `workload down` before redeploying. `oom-experiment` reports observations, not a verdict: define the comparison and acceptance criteria first. Treat `mix_differs` or `incomplete_window` as limitations that can prevent the comparison from supporting a conclusion. Node pressure can affect the control plane and fakeintake on the same VM; select this destructive workload only for a matching, authorized scenario.

## Interpret the result

A pass supports only the assertions and environment actually exercised. Kind nodes share the VM kernel, use nested cgroups and lack real managed-cloud networking/IAM/metadata; use the appropriate QA route when those are part of the behavior. Backend resemblance and a staging-derived workload do not establish fleet-scale equivalence.

Keep the JSON summaries, selected fresh payloads/Kubernetes observations, actual running images and relevant sanitized configuration. Report the evidence per assertion, any baseline comparison, and whether the environment was destroyed or retained.
