# Using staging-lite

Use staging-lite to deploy an explicit Agent candidate, exercise a selected workload, and collect fresh evidence from a reusable Kubernetes environment. Read the [intent](intent.md) for its scope and the [design](design.md) for how provisioning, deployment, and observation fit together.

Run commands from the repository root in a checkout containing the CLI ([#61634](https://github.com/DataDog/datadog-agent/pull/61634)) and workload catalog ([#62109](https://github.com/DataDog/datadog-agent/pull/62109)). The OOM examples also require the profile and experiment support from [#62917](https://github.com/DataDog/datadog-agent/pull/62917).

## Prepare the environment

Complete the [E2E setup](../index.md#one-time-setup) for your GitHub team:

```bash
dda inv e2e.setup --team=<github-team>
```

This form is non-interactive and should run on the host. You also need AWS access to agent-sandbox, the configured SSH key available to the SSH agent, and network access to the VM's private address. The setup command prepares the E2E identity and Pulumi configuration. The E2E framework supplies the pinned Pulumi CLI and plugins through its Bazel-managed Pulumi home when provisioning starts; no separate manual Pulumi installation step is needed.

The local environment snapshot is encrypted with the same non-empty Pulumi passphrase as the E2E setup. The CLI checks `PULUMI_CONFIG_PASSPHRASE`, then `PULUMI_CONFIG_PASSPHRASE_FILE`, then the E2E runner profile. Keep that passphrase available when reusing an environment; commands decrypt the snapshot only in memory.

Docker is needed on the driving machine when transferring a local image. The current VM and kind nodes use Linux amd64. Build the local image for that architecture with the DDA command below. A binary built natively on an arm64 workstation is unsuitable for an amd64 overlay.

Use the DDA entry point so command usage is tracked. Its help is the reference for the options available in the checkout:

```bash
dda experimental -- staging-lite help
dda experimental -- staging-lite deploy -h
dda experimental -- staging-lite workload -h
```

Before a cloud run, agree on the environment owner, build, workload, duration, backend destination, and whether the environment will be destroyed or kept. Obtain the authorization required by the repository workflow. The examples below describe commands to run after that decision.

## Deploy and check a candidate

Choose a distinct name using lowercase letters, digits, and dashes, at most 40 characters. With no artifact option, `deploy` builds a development image from the local checkout automatically, side-loads it into kind, and installs it outside Pulumi. It runs the quick `agent.hacky-dev-image-build` workflow through `dda build docker`, targets Linux amd64 in the dedicated `staging-lite-build` development environment, and uses `--no-push` to keep the image local. Each invocation builds a fresh image tag.

This example uses the logs workload; choose a workload whose evidence matches the behavior under investigation.

```bash
validation_name=alice-logs-fix

dda experimental -- staging-lite up --name "$validation_name"
dda experimental -- staging-lite deploy --name "$validation_name"
dda experimental -- staging-lite workload up --name "$validation_name" logs-generator
dda experimental -- staging-lite workload check --name "$validation_name" logs-generator
```

Record the actual running image ID and version as well as the requested tag. Inspect pod image IDs through Kubernetes access using the private kubeconfig saved in the environment state; keep any extracted kubeconfig private. Pin the Cluster Agent separately with `--cluster-agent-image` when the change involves it. Use `--chart-version` and `--values` to reproduce a particular Helm configuration.

`workload check` clears fakeintake before waiting for fresh evidence and exits unsuccessfully if the required evidence does not arrive within its timeout. Coordinate checks on a reused environment. `--no-flush` retains previous data, which can include evidence produced by an earlier build.

A catalog check proves the assertions in that workload's evidence definition. If the change concerns a metric value, a tag, filtering, or another specific contract, inspect that output too. Readiness alone does not establish the contract. An absence assertion also needs evidence that its trigger was produced and that a control signal traversed the collection path.

## Choose an artifact path

The automatic local build is the default. Explicit artifact options skip it. Select a published image when validating a CI build or a release, or build an image yourself when you need additional build options.

| Situation | Deployment options |
| --- | --- |
| CI published the candidate (explicit override) | `--agent-image <image>` and, when relevant, `--cluster-agent-image <image>` |
| Local development image built from the checkout (preferred) | `--local-image <image>` |
| Only selected built files need replacing | `--overlay-base <image> --overlay <src>=<dst>`; repeat `--overlay` for more files |

For example, build once with your chosen DDA options and reuse the resulting image:

```bash
image_tag=alice-logs-fix
candidate_image="staging-lite/agent-e2e-tests:$image_tag"
dda build docker --arch amd64 --id staging-lite-build --registry staging-lite \
  --tag "$image_tag" --no-push
dda experimental -- staging-lite deploy --name "$validation_name" \
  --local-image "$candidate_image"
```

For an overlay, choose an explicit base image available to the VM, such as a published CI or release image. Record the base image, the source revision and local edits used to build the binary, and the overlaid file hashes. For example, after building a compatible binary with repository tools:

```bash
dda experimental -- staging-lite deploy --name "$validation_name" \
  --overlay-base "<published-base-image>" \
  --overlay ./bin/agent/agent=/opt/datadog-agent/bin/agent/agent
```

Overlaying the core Agent alone leaves the other binaries and libraries from the base image in place. Use an artifact and environment that preserve every component involved in the claim. CI publishes Agent images as `agent-qa:<pipeline-id>-<sha8>-linux` and Cluster Agent images as `cluster-agent-qa:<pipeline-id>-<sha8>` in the agent-qa ECR. Use the registry access configured by E2E setup; consult the CLI help for image options.

## Iterate on the relevant behavior

Keep selected catalog workloads running while changing the Agent. Each default deployment rebuilds the checkout, then you can check those workloads again:

```bash
dda experimental -- staging-lite deploy --name "$validation_name"
dda experimental -- staging-lite workload check --name "$validation_name" logs-generator
```

The build and Agent-installation commands above run outside Pulumi; only infrastructure lifecycle operations use Pulumi.

For short-lived pod log collection, use churn with an explicit workload and observation bound:

```bash
dda experimental -- staging-lite churn --name "$validation_name" \
  --pods 50 --lifetime 2s --timeout 3m --min-coverage 1
```

`iterate` combines deployment and churn. It is convenient for that assertion; use the catalog or a feature-specific workload for other behavior. `repro --scenario <name>` runs the built-in historical regressions, including their affected/fixed release setup. Keep chart and workload conditions consistent when comparing a baseline with a candidate.

Commands print JSON reports to stdout and progress to stderr. Save them separately when collecting artifacts, preserve the command's exit status, and share sanitized results with the reproduction commands.

## Validate an Operator deployment

Use `--installer operator` and a `DatadogAgent` overlay instead of Helm values:

```bash
dda experimental -- staging-lite deploy --name "$validation_name" \
  --installer operator \
  --datadog-agent candidate.yaml
```

Use `--operator-chart-version` to pin the Operator chart. Switching between Helm and Operator removes the previous installation. Confirm that a borrowed environment can be changed before doing so.

## Run a resource-pressure experiment

Use a dedicated environment for node-wide memory pressure:

```bash
oom_name=alice-oom-check
dda experimental -- staging-lite up --name "$oom_name" --profile dense-node-oom
dda experimental -- staging-lite deploy --name "$oom_name"
dda experimental -- staging-lite workload up --name "$oom_name" dense-node-oom
dda experimental -- staging-lite workload check --name "$oom_name" dense-node-oom
```

This profile selects Operator deployment. The example check evaluates Agent survival under pressure; its default configuration can fail that check. Stop the pressure workload before redeploying, so the new Agent's pods have room to start:

```bash
dda experimental -- staging-lite workload down --name "$oom_name" dense-node-oom
```

To compare two Agent configurations on the same candidate build, provide the overlays and a bounded observation window:

```bash
dda experimental -- staging-lite oom-experiment --name "$oom_name" \
  --baseline baseline.yaml --candidate candidate.yaml --duration 10m
```

Define acceptance criteria first. Inspect `mix_differs` and `incomplete_window` before drawing a conclusion: reduced workload pressure or a shortened window can invalidate a comparison. The command reports how kills move between Agent and application containers; fewer Agent kills alone does not describe the total impact.

## Inspect data and capture a validation result

Fakeintake is the direct observation point for payload checks; Kubernetes container state is used for OOM observations. If backend exploration is part of the plan, provision with `up --dddev`. That option forwards data and can set up shared dddev dashboards and a log index. Each subsequent `up` must keep `--dddev` to retain forwarding. Use the report's environment/build/time-scoped links when inspecting the data.

A useful report includes:

| Item | Record |
| --- | --- |
| Claim | Trigger and expected observable result |
| Build | Source revision/local edits, deployed artifact identity, and relevant chart versions |
| Environment | Name, installer, profile, architecture, and relevant configuration |
| Evidence | Fresh payloads or pod observations, command results, and the observation window |
| Outcome | Pass, fail, blocked, or inconclusive, with a reason per assertion |
| Limits | Unexercised platforms, environment differences, and remaining CI checks |
| Lifecycle | Destroyed, or retained with an owner and teardown command |

The `/validate` skill ([#63630](https://github.com/DataDog/datadog-agent/pull/63630)) can drive this workflow for a coding agent. For example: `/validate this log-collection fix, including manual validation with staging-lite`. It uses <<<repo(".agents/skills/write-test/SKILL.md", "`/write-test`")>>> for automated coverage and records deployed observations separately. Manual validation can be driven entirely by the coding agent; the developer specifies the scope and authorizes the resource use rather than executing every command. Turn a newly discovered regression into a focused automated test at the appropriate level.

## How to assess its usefulness

During the experimental phase, collecting developer feedback and data about staging-lite’s usefulness is a primary objective. Include the following observations in validation reports so we can assess the quality and cost of the feedback it enables:

- Time from a local code change or an available candidate artifact to an observed result, separating build, provisioning, deployment, workload, and observation time.
- Whether the same scenario distinguishes an affected build from a fixed one.
- Whether a reviewer can repeat the run from its build identity, configuration, and commands.
- Whether discoveries lead to durable regression coverage.
- Whether retained environments have an owner and a clear teardown plan.

Timing measurements describe a particular machine, artifact, and workload. Record those conditions alongside the measurements rather than treating one run as a general performance guarantee.

## Recovery and cleanup

Existing plaintext snapshots are encrypted automatically before use. A missing or incorrect passphrase, damaged encrypted snapshot, or unsupported snapshot version stops the command; a failed migration leaves the original file intact.

If an idle VM was removed by the sandbox cleaner, `up` can repair the stale state and recreate it; redeploy the candidate and reapply workloads afterwards. `recover --name <name>` performs the state repair separately. Do not manually execute deletion commands against an old VM address.

When finished with an environment created for the run:

```bash
dda experimental -- staging-lite workload down --name "$validation_name" logs-generator
dda experimental -- staging-lite down --name "$validation_name"
```

If you also created the dedicated OOM environment, destroy it separately:

```bash
dda experimental -- staging-lite down --name "$oom_name"
```

Arrange cleanup after failures and interruptions too. On a borrowed environment, follow its owner's restoration plan and remove only the resources created for the validation. Keep state and kubeconfig files private; they contain credentials. Explicitly record any environment retained for debugging.
