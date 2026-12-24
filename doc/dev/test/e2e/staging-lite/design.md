# Staging-lite design

Staging-lite has two separate control paths: **Pulumi provisions the infrastructure**, while **staging-lite CLI commands install and upgrade the Agent outside Pulumi**. The CLI reuses saved infrastructure outputs to deploy the Agent and run workloads without a Pulumi update on each iteration.

Read the [intent](intent.md) for the problem and scope, and the [usage](usage.md) for commands. This document describes the prototype across the staging-lite stack. The CLI, catalog, and profiles arrive in dependent PRs after the framework foundations.

## Components and data flow

```text
Developer / coding agent
         |
         v
DDA experimental --> Bazel-built Go CLI <--> private local state
                            |
                            +-- Pulumi --> EC2 VM + kind + host fakeintake
                            |
                            +-- CLI installers, outside Pulumi
                            |     +-- Helm / Operator --> Agent on existing kind cluster
                            |
                            +-- CLI workloads + checks --> existing cluster + fakeintake

Agent --> fakeintake --> optional forwarding to dddev
Agent / Cluster Agent --> optional orchestrator endpoint in dddev
```

The public entry point is `dda experimental -- staging-lite`. The DDA extension at `.dda/extend/commands/experimental/staging_lite/__init__.py` forwards arguments to the Go command at `test/e2e-framework/cmd/staging-lite` through Bazel. It inherits stdout and stderr separately and returns the child process's exit status, allowing DDA's standard telemetry to record command usage and outcomes.

## Provisioning and state

| Operation | Owner | What changes |
| --- | --- | --- |
| `staging-lite up` | Pulumi, invoked by the CLI | EC2 VM, kind cluster, host fakeintake, and infrastructure outputs |
| `staging-lite deploy` | CLI and standalone installers, outside Pulumi | Agent installation through Helm or the Datadog Operator |
| `staging-lite iterate` | CLI, outside Pulumi | Agent deployment followed by the churn workload and its check |
| `staging-lite workload up/check/down` | CLI, outside Pulumi | Workloads and their observations on the existing environment |
| `staging-lite down` | Pulumi, invoked by the CLI | Infrastructure teardown |

`up` uses the E2E framework’s <<<repo("test/e2e-framework/scenarios/aws/kindvm/run.go", "`kindvm` scenario")>>> to create the VM, kind cluster, and host fakeintake. The default infrastructure is an EC2 `t3.2xlarge` instance in the AWS `agent-sandbox` account. The environment initially has no Agent; installation belongs to [`deploy`](usage.md#deploy-and-check-a-candidate). Profiles customize the infrastructure and Agent configuration, including adding worker nodes. The CLI can deploy realistic application workloads from an extensible catalog.

The CLI encrypts cluster, fakeintake, remote-host, and profile outputs under `~/.cache/staging-lite/<name>.json` using Pulumi’s passphrase crypter and a fresh salt for each snapshot. `STAGING_LITE_STATE_DIR` changes that location. The passphrase comes from `PULUMI_CONFIG_PASSPHRASE`, then `PULUMI_CONFIG_PASSPHRASE_FILE`, then the E2E runner profile configured by `dda inv e2e.setup`, matching the Pulumi setup used by E2E tests and `inv create-*`. The file contains a versioned encrypted payload and is written atomically with mode `0600`; the state directory is created with mode `0700`. Commands decrypt credentials in memory, including when reading the saved profile. Changing a profile can recreate the kind cluster and should be treated as an infrastructure update.

Pulumi owns infrastructure creation, updates, and destruction. Installer resources and workloads are managed by their respective CLI deployment commands. Iteration commands reconstruct typed framework components through the in-memory <<<repo("test/e2e-framework/testing/provisioners/static_stack_provisioner.go", "`StaticStackProvisioner`")>>> descriptor loader. The Agent installation is handled outside Pulumi: the Helm installer uses the Helm SDK, and the Operator installer uses Helm plus Kubernetes APIs. The Operator then reconciles the `DatadogAgent` through its normal controller. This separation allows repeated Agent upgrades while the Pulumi-managed VM and cluster remain unchanged.

The environment name identifies the infrastructure instance: use a distinct environment for independent validation runs. Serialize operations against a borrowed warm environment: deployment changes its Datadog Agent under test, and CLI helpers can clear the intake data between iterations.

## Installing the candidate

When no artifact is specified, `deploy` and `iterate` automatically build a development image from the local checkout with `dda build docker --arch amd64 --id staging-lite-build --registry staging-lite --tag <unique-tag> --no-push`. This uses the quick-build path based on `agent.hacky-dev-image-build`, then transfers the image to the VM and imports it into kind before installing the Agent through the CLI outside Pulumi. Each build receives a fresh tag so a redeploy rolls out the new image. Build output goes to stderr; JSON reports remain on stdout. A failed build stops deployment.

Explicit `--agent-image`, `--local-image`, or `--overlay` options skip the automatic build. The dedicated DDA environment keeps amd64 selection separate from other development environments. The quick build layers local binaries on a base image; select a CI image when validating packaged artifacts or components absent from that build.

The CLI supports three artifact paths:

| Input | Deployment behavior | Identity to record |
| --- | --- | --- |
| Registry image | The cluster pulls the selected image | Commit-specific tag, running image ID, and reported version |
| Local image | The CLI transfers the image and imports it into the kind nodes | Source revision, image identity, and architecture |
| File overlay | The CLI copies selected files to the VM, builds over a base image, and imports the result | Base image plus the hashes and build provenance of the overlaid files |

An overlay without `--overlay-base` uses a main nightly pinned to its commit as the base image. The Cluster Agent has a separate image selection and should also be pinned when its behavior matters. The current CLI accepts image tags rather than digest-form image references.

The Helm installer (`test/e2e-framework/testing/installers/kubernetes/helm`) and Operator installer (`test/e2e-framework/testing/installers/kubernetes/operator`) operate on the same typed environment. Helm accepts values overrides; Operator accepts a `DatadogAgent` overlay and reconciles the Agent through the operator. Switching installer removes the other installation because the node Agents would compete for the same host ports. Profiles can select Operator automatically. The built-in historical regression scenarios use Helm.

Both installation paths configure supported Agent payloads for fakeintake. With dddev enabled, fakeintake forwarding is sufficient for supported payloads such as metrics, logs, and traces. Kubernetes resource data used by the Kubernetes app is the exception in the current implementation: fakeintake forwards to `app.datadoghq.com`, whose endpoint does not serve the orchestrator routes. The installers therefore configure additional orchestrator endpoints on the Agent and Cluster Agent to send those resources directly to dddev. This routing can be handled in fakeintake’s forwarding logic, which already selects a separate destination for logs. A follow-up should route orchestrator payloads to `orchestrator.datadoghq.com` and cover that path with forwarding tests before removing the installers’ additional endpoints. The current CLI retains the workaround until that forwarding support is implemented.

## Workloads and assertions

Workloads represent realistic data sources observed by the Datadog Agent: application traces, DogStatsD clients, container logs, integration services, and node-pressure conditions. Their protocols, data shapes, and lifecycle events are modeled on conditions observed in staging.

The embedded [workload catalog at `test/e2e-framework/cmd/staging-lite/workloads`](https://github.com/DataDog/datadog-agent/pull/62109/files) keeps an entry's description, evidence definition, and Kubernetes manifests together. An optional build context produces an image on the VM; its content determines the workload image tag. Each catalog workload has its own namespace and can remain running across Agent redeployments.

Payload evidence can require metrics with identifying tags, a trace service, or a log service. `workload check` clears fakeintake by default and waits for evidence to arrive again. This separates fresh observations from payloads left by a previous build, while requiring exclusive coordination with other users of that intake.

The built-in loops serve different assertions:

- `churn` creates short-lived pods with identifiable log lines and measures how many reach fakeintake.
- `iterate` deploys the selected artifact and then runs churn.
- `repro` runs past incident scenarios with their reproduction conditions.
- `workload up|check|down` manages selected catalog workloads.
- `oom-experiment` compares two Agent configurations under a controlled workload mix and reports where
  OOM kills go. It provides measurements for interpretation rather than an automatic verdict.

OOM checks read Kubernetes container state, because an Agent cannot reliably report its own death. The pressure workload and the experiment must account for the VM's shared control plane and intake. A changed pod mix or an incomplete observation window limits the comparison.

## Results and observation

Commands emit JSON reports on stdout and progress or errors on stderr. Reports include the selected operation and its measurements; commands with an acceptance check return a failure status when that check fails. Setup failures and unsupported conditions should be reported separately from a product assertion failure by the caller.

Fakeintake provides direct evidence for payload checks. Optional dddev forwarding adds dashboards, logs, and Kubernetes filtered views for exploration. Those views can have indexing or ingestion delays, so backend visibility and direct intake evidence answer different questions. Scope observations to the environment, artifact, and run window.

These example links use `staging-lite-example` as the cluster and `candidate-example` as the image tag; replace those filters with your run’s values and select its observation window. Dashboard IDs depend on setup, so prefer the report’s `dashboard` link if it points to a different dashboard. Kubernetes views show current resource state.

| View | Filters |
| --- | --- |
| [Dashboard](https://dddev.datadoghq.com/dashboard/5hx-kc3-dfw?tpl_var_cluster%5B0%5D=staging-lite-example&tpl_var_version%5B0%5D=candidate-example) | Cluster and Agent image tag |
| [Agent logs](https://dddev.datadoghq.com/logs?query=kube_cluster_name%3Astaging-lite-example+kube_namespace%3Adatadog+image_tag%3Acandidate-example) | Cluster, Agent namespace, and image tag |
| [Agent pods](https://dddev.datadoghq.com/orchestration/explorer/pod?query=kube_cluster_name%3Astaging-lite-example+kube_namespace%3Adatadog) | Cluster and Agent namespace |

## Recovery and credentials

The sandbox cleaner can remove an idle VM while its Pulumi state still contains remote commands for the VM's former private IP. Recovery verifies the recorded instance against AWS account and region identity before removing orphaned remote commands and their dependent resources from state. `up` and `down` perform this check; `recover` exposes the repair separately. This prevents old deletion commands from running against an address reassigned to another instance.

The CLI refreshes activity through SSH during environment use. Retained infrastructure still has an owner and incurs cost; explicit `down` is the normal end of its lifecycle.

Pulumi secret handling and progress redaction protect provisioning captures. The separate local snapshot, including its kubeconfig credentials, is encrypted with the same configured passphrase; decryption does not write a plaintext temporary file. Existing plaintext snapshots are atomically encrypted before use. Missing or incorrect passphrases, damaged ciphertext, and unsupported snapshot versions stop the command. Registry tokens become image-pull credentials, and dddev forwarding uses credentials resolved through the configured environment. Encryption of the local snapshot is separate from Kubernetes Secret encryption at rest. Keep passphrases, decrypted kubeconfigs, state, and raw credential inspection out of shared validation reports.

## Extension boundaries

Keep reusable environment components and installers in the E2E framework. Keep experiment orchestration, report composition, and staging-lite-specific workloads in the CLI. A new workload should state its modeled condition, trigger, and observable evidence. A new environment profile should state which environmental property its configuration preserves.

When an exploratory assertion becomes regression coverage, put it at the appropriate automated test level through `/write-test`. Reuse assertion logic across harnesses when practical; keep a deployed check when it preserves an additional material boundary.
