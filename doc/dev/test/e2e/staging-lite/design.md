# Staging-lite design

Staging-lite separates infrastructure provisioning from repeated Agent deployment and workload
execution. The provisioning layer creates a reusable environment; the iteration layer loads its
saved outputs and operates against the running cluster.

Read the [intent](intent.md) for the problem and scope, and the [usage](usage.md) for commands.
This document describes the prototype across the staging-lite stack. The CLI, catalog, and profiles
arrive in dependent PRs after the framework foundations.

## Components and data flow

```text
Developer / coding agent
         |
         v
DDA experimental --> Bazel-built Go CLI <--> private local state
                            |
                            +-- Pulumi --> provision / repair / destroy
                            |
                            +-- SSH + Kubernetes API --> EC2 VM
                                                        |
                                   +--------------------+------------------+
                                   | kind: workloads --> Agent             |
                                   |                        |              |
                                   | host fakeintake <------+              |
                                   +----------+-------------+--------------+
                                              |             |
                                     optional payloads   optional
                                              |          orchestrator data
                                              v             v
                                                   dddev
```

The CLI also reads fakeintake payloads and Kubernetes container state to evaluate assertions.


The public entry point is `dda experimental -- staging-lite`. The
DDA extension at `.dda/extend/commands/experimental/staging_lite/__init__.py` forwards
arguments to the Go command at `test/e2e-framework/cmd/staging-lite` through Bazel. It
inherits stdout and stderr separately and returns the child process's exit status, allowing DDA's
standard telemetry to record command usage and outcomes.

## Provisioning and state

`up` uses the E2E framework's `kindvm` scenario to create the VM, kind cluster, and host fakeintake.
The default instance type is `t3.2xlarge`. The environment initially has no Agent; installation belongs
to `deploy`. A profile can add a worker node and configuration for a particular experiment.

The CLI saves cluster, fakeintake, and remote-host outputs under
`~/.cache/staging-lite/<name>.json`. `STAGING_LITE_STATE_DIR` changes that location. The file includes
the kubeconfig and is written with mode `0600`; the state directory is created with mode `0700`.
The saved profile identifies the environment shape to use on subsequent commands. Changing a profile
can recreate the kind cluster and should be treated as an infrastructure update.

Iteration commands reconstruct typed framework components through `StaticStackProvisioner`, then use
the Kubernetes API and SSH without running the provisioning program again. Pulumi still owns
infrastructure creation, updates, and destruction. Installer resources and workloads are managed by
their respective deployment commands.

The environment name selects local state and contributes to the owner-qualified Pulumi stack name.
Use a distinct environment for independent validation runs. Serialize operations against a borrowed
warm environment: deployment changes its Agent, and a workload check can clear its intake data.

## Installing the candidate

The CLI supports three artifact paths:

| Input | Deployment behavior | Identity to record |
| --- | --- | --- |
| Registry image | The cluster pulls the selected image | Commit-specific tag, running image ID, and reported version |
| Local image | The CLI transfers the image and imports it into the kind nodes | Source revision, image identity, and architecture |
| File overlay | The CLI copies selected files to the VM, builds over a base image, and imports the result | Base image plus the hashes and build provenance of the overlaid files |

Without an explicit artifact, the CLI resolves the main Agent nightly to a tag naming its commit.
That default is useful for an environment smoke check, but a local source change needs an artifact
that contains it. The Cluster Agent has a separate image selection and should also be pinned when
its behavior matters. The current CLI accepts image tags rather than digest-form image references.

The Helm installer (`test/e2e-framework/testing/installers/kubernetes/helm`) and
Operator installer (`test/e2e-framework/testing/installers/kubernetes/operator`) operate
on the same typed environment. Helm accepts values overrides; Operator accepts a `DatadogAgent`
overlay and reconciles the Agent through the operator. Switching installer removes the other
installation because the node Agents would compete for the same host ports. Profiles can select
Operator automatically. The built-in historical regression scenarios use Helm.

Both installation paths configure supported Agent payloads for fakeintake. The optional dddev mode
also configures orchestrator endpoints, because that data needs a backend route beyond fakeintake's
forwarding path.

## Workloads and assertions

The embedded workload catalog at `test/e2e-framework/cmd/staging-lite/workloads` keeps
an entry's description, evidence definition, and Kubernetes manifests together. An optional build
context produces an image on the VM; its content determines the workload image tag. Each catalog
workload has its own namespace and can remain running across Agent redeployments.

Payload evidence can require metrics with identifying tags, a trace service, or a log service.
`workload check` clears fakeintake by default and waits for evidence to arrive again. This separates
fresh observations from payloads left by a previous build, while requiring exclusive coordination
with other users of that intake.

The built-in loops serve different assertions:

- `churn` creates short-lived pods with identifiable log lines and measures how many reach fakeintake.
- `iterate` deploys the selected artifact and then runs churn.
- `repro` runs known affected/fixed release scenarios with their reproduction conditions.
- `workload up|check|down` manages selected catalog workloads.
- `oom-experiment` compares two Agent configurations under a controlled workload mix and reports where
  OOM kills go. It provides measurements for interpretation rather than an automatic verdict.

OOM checks read Kubernetes container state, because an Agent cannot reliably report its own death.
The pressure workload and the experiment must account for the VM's shared control plane and intake.
A changed pod mix or an incomplete observation window limits the comparison.

## Results and observation

Commands emit JSON reports on stdout and progress or errors on stderr. Reports include the selected
operation and its measurements; commands with an acceptance check return a failure status when that
check fails. Setup failures and unsupported conditions should be reported separately from a product
assertion failure by the caller.

Fakeintake provides direct evidence for payload checks. Optional dddev forwarding adds dashboards,
logs, and Kubernetes views for exploration. Those views can have indexing or ingestion delays, so
backend visibility and direct intake evidence answer different questions. Scope observations to the
environment, artifact, and run window.

## Recovery and credentials

The sandbox cleaner can remove an idle VM while its Pulumi state still contains remote commands for
the VM's former private IP. Recovery verifies the recorded instance against AWS account and region
identity before removing orphaned remote commands and their dependent resources from state. `up`
and `down` perform this check; `recover` exposes the repair separately. This prevents old deletion
commands from running against an address reassigned to another instance.

The CLI refreshes activity through SSH during environment use. Retained infrastructure still has an
owner and incurs cost; explicit `down` is the normal end of its lifecycle.

Pulumi secret handling and progress redaction protect kubeconfig captures, but the saved state remains
a credential-bearing artifact. Registry tokens become image-pull credentials, and dddev forwarding
uses credentials resolved through the configured environment. Keep kubeconfigs, state, and raw
credential inspection out of shared validation reports.

## Extension boundaries

Keep reusable environment components and installers in the E2E framework. Keep experiment
orchestration, report composition, and staging-lite-specific workloads in the CLI. A new workload
should state its modeled condition, trigger, and observable evidence. A new environment profile
should state which environmental property its configuration preserves.

When an exploratory assertion becomes regression coverage, put it at the appropriate automated test
level through `/write-test`. Reuse assertion logic across harnesses when practical; keep a deployed
check when it preserves an additional material boundary.
