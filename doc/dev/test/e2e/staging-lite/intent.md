# Staging-lite intent

Staging-lite gives Agent developers and coding agents a reusable environment in which to deploy a candidate build, reproduce a realistic workload, and inspect the result. It shortens the feedback loop between changing code and observing the deployed Agent, while keeping the conditions and evidence explicit enough for another person to repeat the experiment. Pulumi provisions the infrastructure once; staging-lite CLI commands then install or upgrade the Agent and exercise workloads outside Pulumi.

Read the [design](design.md) for the architecture and the [usage](usage.md) for practical workflows. The CLI, workload catalog, profiles, and validation skill are delivered by the dependent PRs in the staging-lite stack. These documents describe that combined workflow; individual checkouts may contain only the framework foundations. Use command help to check the capabilities available.

## The problem

Some regressions appear when the Agent encounters a particular combination of workload, deployment configuration, and resource pressure. A parser test alone cannot establish that a short-lived pod's logs were collected before its files disappeared, or that an Operator deployment rendered the configuration a user expects.

Automated E2E tests preserve those boundaries, but provisioning a fresh environment for each exploratory iteration is expensive in time and cloud resources. A developer may need several attempts to identify the conditions that matter before they can write a focused regression test. A shared staging cluster can expose the problem, but its background traffic and changing configuration make controlled comparisons harder. Maintaining that shared cluster adds cost, and concurrent testing can make its availability and test conditions unreliable.

Staging-lite keeps the infrastructure sandboxed and warm while the build, configuration, and workload change. Developers can investigate an issue with the same command interface that a coding agent uses.

## Intended users and outcomes

| User | Task | Useful outcome |
| --- | --- | --- |
| Feature developer | Exercise a candidate in Kubernetes | Evidence that the deployed build produces the expected behavior |
| Regression investigator | Compare an affected build and a candidate | A repeatable trigger and an assertion that distinguishes them |
| Coding agent | Drive deployment, workloads, and inspection | Structured results with build identity, observations, and failure status |
| Reviewer | Assess a validation claim | Reproduction commands, relevant configuration, and the limits of the evidence |

A successful investigation names the build actually deployed, the conditions exercised, the expected result, and the observed evidence. A healthy pod or a successful install establishes readiness; feature validation also requires an observation of the feature's behavior.

## What “staging-like” means

The environment models selected conditions from staging: workload protocols, log shapes, deployment methods, and node resource profiles. The catalog includes traces, DogStatsD traffic, logs, and integration workloads. The dense-node OOM profile models resource pressure and the relative protection of Agent and application containers.

Each workload should explain which condition it represents and how its evidence is observed. Its relevance comes from preserving the failure mechanism, rather than reproducing the entire staging fleet. A small environment can reproduce a configuration regression without establishing that a change behaves correctly at fleet scale.

## Relationship to automated testing

Staging-lite provides a place to develop and refine new test scenarios. Scenarios that prove useful should become automated regression tests at the [cheapest level that preserves the relevant boundary](../../category.md).

## Scope and limits

The current prototype uses Linux amd64 kind nodes on one EC2 VM. The nodes share a kernel and use nested cgroups; the control plane, workloads, and fakeintake share the VM's resources. These properties matter when interpreting resource-pressure experiments.

Package installation, OS service managers, other architectures, managed-cluster IAM and networking, and fleet-scale behavior need an environment that preserves those boundaries. Choose a [manual QA environment](../../qa/index.md) or the relevant automated suite for those assertions. A local staging-lite pass also leaves the PR's packaged CI validation to complete.

## Extension boundaries

Keep reusable environment components and installers in the E2E framework. Keep experiment orchestration, report composition, and staging-lite-specific workloads in the CLI. A new workload should state its modeled condition, trigger, and observable evidence. A new environment profile should state which environmental property its configuration preserves.
