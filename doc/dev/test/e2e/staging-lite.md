# Staging lite: a warm kind cluster for fast iterations

`staging-lite` keeps a [kind](https://kind.sigs.k8s.io/) cluster running on an EC2 instance of the
`agent-sandbox` account, so that you, or a coding agent, can deploy an Agent build under test, run a
workload against it and check the result in a few minutes, without provisioning a cluster for each run.

It reuses the `kindvm` scenario of the E2E framework and the fakeintake. Only `up` and `down` go through
Pulumi: the other commands load the state file `up` wrote and talk to the cluster directly, installing the
Agent with the <<<repo("test/e2e-framework/testing/installers/kubernetes/helm", "Helm installer")>>>, or the
<<<repo("test/e2e-framework/testing/installers/kubernetes/operator", "Operator installer")>>>.

/// note
This is a prototype. Its workloads reproduce three past regressions, see [Reproducing regressions](#reproducing-regressions).
///

## Prerequisites

- The [E2E one-time setup](index.md#one-time-setup) (`dda inv e2e.setup --team=<github-team>`): the keypair, the
  AWS SSO profiles staging-lite uses.
- To deploy a locally built image, Docker on the machine running the commands. If its CLI is missing, staging-lite prints Docker installation instructions before building or transferring the image.
- Your SSH key loaded, e.g. 1Password's SSH agent unlocked: Pulumi reaches the VM over SSH. `up` checks the agent holds
  the key of the keypair (`aws.publicKeyPath` of `~/.test_infra_config.yaml`) before it starts, rather than wait on
  the connection.

Run staging-lite from the repository root through DDA, which records usage through its standard telemetry.
The wrapper forwards every command and option to the standalone Go command, built by Bazel when its sources
change. For example, `dda experimental -- staging-lite deploy --name my-sbx --installer operator`.
The examples below use this alias:

```bash
alias staging-lite='dda experimental -- staging-lite'
```

The command documents itself: `staging-lite help` lists every command with all its flags and their defaults, and
`staging-lite <command> -h` prints one command's. This guide covers the workflows; the help is the reference for the
options.

## Commands

```bash
# Once: the VM, the kind cluster and the fakeintake, without any Agent.
staging-lite up --name my-sbx

# Install or upgrade the Agent, from one of:
staging-lite deploy --name my-sbx                     # build and side-load the local checkout
staging-lite deploy --name my-sbx --agent-image <registry>/agent:<tag>
staging-lite deploy --name my-sbx --local-image my-agent:dev
staging-lite deploy --name my-sbx \
  --overlay ./bin/agent/agent=/opt/datadog-agent/bin/agent/agent

# Create short-lived pods and check that each one's log line reaches fakeintake.
staging-lite churn --name my-sbx --pods 50 --lifetime 2s

# Both, timed: the loop to run after each change.
staging-lite iterate --name my-sbx --overlay ./bin/agent/agent=/opt/datadog-agent/bin/agent/agent

# When done.
staging-lite down --name my-sbx
```

Each command prints a JSON summary on stdout, with the time spent in each step; `churn` and `iterate`
exit with a non-zero status when fewer pods than `--min-coverage` (default: all of them) had their log line
in fakeintake. `staging-lite help` lists every flag. An environment name (`--name`, default `staging-lite`) is made of
lowercase letters, digits and dashes, as Pulumi would otherwise give two names the same stack.

### Deploying a change without a CI pipeline

Without `--agent-image`, `--local-image` or `--overlay`, `deploy` and `iterate` automatically build the local checkout with `dda build docker --arch amd64 --id staging-lite-build --registry staging-lite --tag <unique-tag> --no-push`. The quick build uses `agent.hacky-dev-image-build`, layering local binaries on a base image. The CLI copies the resulting `staging-lite/agent-e2e-tests:<unique-tag>` image to the VM and imports it into kind. A fresh tag rolls the Agent out on each iteration. Build progress goes to stderr, and the JSON report includes `local_build` and `side_load` timings. A build failure stops deployment.

The dedicated `staging-lite-build` DDA environment keeps architecture selection separate from your other development environments. The image remains local. Pass an explicit artifact option to reuse an existing local image, deploy a CI image, or overlay selected binaries. The Cluster Agent stays on the latest release, `registry.datadoghq.com/cluster-agent:latest`; pin it separately when its behavior matters.

`--overlay src=dst` copies your file to the kind VM, which builds `FROM --overlay-base` (without one, the
latest main nightly, pinned to its commit) with the file at `dst` and imports the image into the kind nodes. Only the overlaid files leave your
machine, so a change takes about a minute to reach the cluster. Build the binary for Linux amd64, the architecture
of the VM, first, e.g. with `dda inv agent.build` on an amd64 machine: on an arm64 one (Apple silicon, Datadog
workspaces), `agent.build` doesn't cross-compile, so deploy the image of a CI pipeline instead (see
[Deploying a CI build](#deploying-a-ci-build)).

`--local-image` deploys an image you built yourself, by copying the whole image to the VM: expect several
minutes for an Agent image. `--agent-image` deploys an image the cluster pulls itself, from a registry that
needs no credentials, such as `registry.datadoghq.com`.

`--values` deep-merges a Helm values file over the defaults, to enable the features your change needs.

### Deploying a CI build

A pipeline publishes its Linux Agent image as `agent-qa:<pipeline-id>-<first 8 characters of the commit SHA>-linux`
(`-linux-jmx`, `-fips-linux` and `-7-full` for the other flavors), and its Cluster Agent image as
`cluster-agent-qa:<pipeline-id>-<sha8>`, in the agent-qa ECR (see `.gitlab/deploy/dev_container_deploy/e2e.yml`). Pass
them like any other image:

```bash
staging-lite deploy --name my-sbx \
  --agent-image 669783387624.dkr.ecr.us-east-1.amazonaws.com/agent-qa:<pipeline-id>-<sha8>-linux \
  --cluster-agent-image 669783387624.dkr.ecr.us-east-1.amazonaws.com/cluster-agent-qa:<pipeline-id>-<sha8>
# Or your change overlaid on the build of a pipeline, e.g. of main:
staging-lite iterate --name my-sbx \
  --overlay-base 669783387624.dkr.ecr.us-east-1.amazonaws.com/agent-qa:<pipeline-id>-<sha8>-linux --overlay ./bin/agent/agent=/opt/datadog-agent/bin/agent/agent
```

When an image flag names the agent-qa or the agent-sandbox ECR, staging-lite gets a token for it, as `new-e2e-tests.run`
does, with the AWS profiles `dda inv e2e.setup` configures: `exec-sso-agent-qa-agent-dev` for agent-qa, or, when your
SSO access lacks the `agent-dev` permission set, the aws-vault profile `sso-agent-qa-read-only`. Both installers make it the `registry-credentials` image pull
Secret of the Agent workloads, and the VM logs in with it to pull an `--overlay-base`. The token lasts 12 hours, and
the next `deploy` or `iterate` naming such an image renews it.

### Deploying with the Datadog Operator

`--installer operator` installs the Agent the way operator users do: the `datadog-operator` chart, then a
`DatadogAgent` named `dda`, with the same defaults as the Helm installation (the logs of every container, every
product pointed at fakeintake, the Kubernetes resources sent to dddev with `--dddev`). The image flags work the
same way.

```bash
staging-lite deploy --name my-sbx --installer operator
staging-lite iterate --name my-sbx \
  --installer operator --datadog-agent dda.yaml --overlay ./bin/agent/agent=/opt/datadog-agent/bin/agent/agent
```

`--datadog-agent` deep-merges a `DatadogAgent` YAML file over the defaults, the operator counterpart of
`--values`, e.g. `{spec: {features: {apm: {enabled: true}}}}`; an `env` list under `spec.override` adds to the
installer's. `--operator-chart-version` pins the operator chart, the way `--chart-version` pins the datadog chart.

The Agent of one installer replaces the other's: deploying with `--installer operator` uninstalls the Helm
release first, and deploying with Helm deletes the `DatadogAgent` and the operator, as both would run a node Agent
on the same host ports. `repro` always deploys with Helm, as its scenarios are Helm values.

### What an iteration costs

Measured on a `t3.xlarge`, driven from a workspace in `us-east-1`:

| Step | Time |
|---|---|
| `up` on an existing environment (no change) | about 70 seconds |
| `iterate` with `--overlay` (build on the VM, import, Helm upgrade, 30 pods, fakeintake check) | about 2.5 minutes |
| `iterate` with an image already on the nodes | about 1.5 minutes |

A first `up` creates the VM in about 3 minutes, then kind pulls its node image: allow 5 to 10 minutes.

## Machine

`up` creates one EC2 instance, a t3.2xlarge (8 vCPU, 32 GB), with one kind node and fakeintake next to it, as a
container on the VM at port 9080 (`kindvm.WithFakeintakeOnHost`): there is no ECS task nor load balancer to provision,
and the Agent reaches fakeintake inside the VM. The commands reach it at the VM's private IP, as they reach the VM over
SSH: the VM's security group lets the Appgate gateway in on every port. An environment created before fakeintake moved
onto the VM gets the new one on its next `up`, which then asks for a `deploy`, as its Agent still sends to the old one.
`--instance-type …` gives it another machine, for a manual validation that needs one.

There is no `arm64` environment yet: it needs a kind AMI for arm64, which `resources/aws/platforms.json` doesn't have
(see [Custom AMIs](ami.md)).

### Profiles

`up --profile <name>` gives the environment the shape of a kind of node staging runs; the state file keeps it, so a
later `up` without `--profile` leaves it as it is, `--profile none` removes it, and changing it recreates the kind
cluster. `deploy` and `iterate` then install the Agent with the Datadog Operator, with the profile's `DatadogAgent`
under `--datadog-agent`; `repro` keeps its Helm scenarios.

| Profile | Nodes | Agent | Modeled on |
| --- | --- | --- | --- |
| `dense-node-oom` | A kind worker node, labeled `staging-lite/profile=dense-node-oom`, which runs the workloads. Its kubelet reserves no memory, as on large nodes where the system's share is small: its pods can request all of the VM's, which also runs the control plane and fakeintake, so they can run it out. The kernel's OOM killer then only picks among the pods' processes, as the kubelet gives them an `oom_score_adj` near 1000, and scores them as on such a node: by how far each one uses more memory than its container requests. A reservation would cap the pods' cgroup below the capacity the kubelet computes `oom_score_adj` from, and shrink the weight of the requests | system-probe with NPM (conntrack, DNS stats), CWS (network, sent from system-probe), compliance, the OOM kill and TCP queue length checks and the eBPF check; the Agent Data Plane for DogStatsD; and the container resources of those nodes: memory requests of 32 to 58 MiB under limits of 0.5 to 4 GiB | Staging's dense shared compute clusters: nodes full of services, mostly Rapid Go services, and the Agent the Operator installs there |

```bash
staging-lite up --name oom --profile dense-node-oom
staging-lite deploy --name oom                      # the Operator, with the profile's DatadogAgent
staging-lite workload up --name oom dense-node-oom
staging-lite workload check --name oom dense-node-oom
```

The workload keeps the node out of memory: run `workload down` before a `deploy`, whose pods couldn't start
otherwise, then `workload up` again.

#### Comparing two Agent configurations

Protecting the node Agent from the OOM killer, with larger memory requests, a priority class or a lower
`oom_score_adj`, moves the kills onto other pods. `oom-experiment` measures where they go, with no verdict: for a
baseline and a candidate `DatadogAgent` overlay, it frees the node, deploys that configuration, runs the same mix
of Guaranteed and Burstable pods for the same window, and counts the OOM kills from the kubelet's restart counts,
by QoS class, by workload and of the node Agent's containers:

```bash
staging-lite oom-experiment --name oom --candidate protected.yaml --duration 10m   # baseline: the profile's
staging-lite oom-experiment --name oom --baseline today.yaml --candidate protected.yaml --guaranteed 25 --burstable 5
```

With no artifact option, the experiment builds the local checkout once and reuses that image for both configurations. Explicit image or overlay options skip the local build. This keeps the comparison on one Agent build throughout the run.

The report gives each variant's kills and kills per minute, and the change from the baseline to the candidate.
Read `mix_differs` before comparing: it tells that fewer pods ran than asked for, e.g. Pending next to an Agent
that requests more memory, which lowers the pressure; `incomplete_window` tells that the rates cover only the part
of the window observed.
The kernel only picks a Guaranteed pod (`oom_score_adj` -997) when no other process of the pods is left above it,
so their share depends on the mix: run it with the mix of each cluster the change goes to, as `--guaranteed` and
`--burstable` (30 pods of 1 GiB in all on a t3.2xlarge).

The workload's restarts with a SIGKILL (exit code 137) count as OOM kills, as the kubelet reports some kills of
a node out of memory that way and the workload has no probe; the node Agent's are reported apart, as
`other_restarts`, since a liveness probe ends the same way. The control plane shares the VM, so the API server
can time out while the node is out of memory: the count, from cumulative restart counts, misses nothing. `check` looks at the node Agent only: the Operator and the Cluster Agent, which can also be
OOM-killed on that node, keep their own resources whatever the node Agent's.

## Seeing the data in dddev

`up --dddev` makes the environment's fakeintake forward everything it receives to the
[dddev](https://dddev.datadoghq.com) org, where you look at it as in staging:

```bash
staging-lite up --name my-sbx --dddev
```

The dashboard and the log index below are set up through `dd-auth --domain dddev.datadoghq.com`, which gives the
command a short-lived personal access token: sign in with `dd-auth --domain dddev.datadoghq.com -- true` when it asks.

- **The API key** is one dddev key shared by every staging-lite environment, kept in the SSM parameter
  `/datadog-agent-sandbox/staging-lite/dd-api-key-dddev` (`SecureString`) of the agent-sandbox account. The commands
  that need it read it with your agent-sandbox credentials and keep it in memory: no file holds it, and fakeintake
  gets it on the standard input of the command that starts its container: Docker keeps it in the container's
  configuration, so `docker inspect` on the VM shows it. To rotate it, create a new key in dddev, overwrite the parameter
  (`aws ssm put-parameter --overwrite --type SecureString`), recreate the environments that forward to dddev
  (`down`, `up --dddev`, then `deploy` again: a running fakeintake container and running Agent pods keep the value
  they started with),
  then revoke the old key. `up --dddev` marks the environment with `~/.cache/staging-lite/<name>.dddev` once the key
  is read and dddev set up, and an `up` without `--dddev` removes the mark: forwarding follows the last `up`.
- **The dashboard** "Staging lite" is created once, and shared by all your staging-lite environments through its `cluster` and
  `version` template variables: Agent containers' CPU, memory and restarts, Agent logs by status, Agent errors and
  warnings, and the workload logs.
- **The log index** `staging-lite` keeps the staging-lite environments' logs: dddev's catch-all `main` index reaches its daily
  quota most days (see the "[Log Management] Daily quota reached" events), and then drops what it receives until
  its reset at 14:00 UTC. It takes every log tagged `kube_cluster_name:staging-lite-*` (20M logs/day, 15 days),
  and sits before `main`, as dddev stores each log in the first index that matches. Every environment's Agent reports
  the cluster name `staging-lite-<stack>` for that, from its owner-qualified stack name, so that two people's
  environments of the same name don't mix (names past 40 characters end with a hash).
- **Kubernetes resources** go straight from the Agent and the Cluster Agent to dddev's orchestrator intake as well,
  as an additional endpoint, for the Kubernetes app: fakeintake forwards everything to `app.datadoghq.com`, which
  doesn't serve the orchestrator routes. The key reaches them through the `staging-lite-dddev` Secret.
- **Links**: with `--dddev`, the reports of `deploy`, `iterate` and `repro` carry a `dddev` section of links, filtered
  on the environment's cluster (`kube_cluster_name`), and for logs and the dashboard on the Agent image tag under test
  (`image_tag`) and the time of the run:
    - `dashboard`, `agent_logs`, `agent_errors`, `workload_logs`;
    - the Kubernetes app: `k8s_cluster`, `k8s_nodes`, `k8s_agent_pods`, `k8s_agent_daemonset`, `k8s_deployments`,
      `k8s_workload_pods`.

  `repro` gives one set per variant, so the affected and the fixed versions can be compared side by side.

fakeintake stays the source of truth for the checks: dddev is for looking.

## When the VM goes away

test-infra-cleaner deletes the instances of the agent-sandbox account whose `last-activity` tag is old. The environment
VM refreshes that tag whenever an SSH session opens (`ddinfra:aws/trackSSHActivity`), and every `deploy`, `iterate`,
`churn` and `repro` opens one, so an environment in use stays. One left unused, over a weekend for instance, loses its VM. AWS soon gives the VM's private IP to someone else's instance, while the Pulumi state still holds the
commands that ran on the VM over SSH at that address. `up` and `down` detect it, and drop those commands from the
state before anything else, so that their delete scripts never run against the other instance: `up` then recreates
the VM and the cluster. `staging-lite recover --name my-sbx` does only that repair.

## Workload catalog

The catalog runs workloads modeled on what staging runs, each in a namespace of its own, and checks that their
data reaches fakeintake:

```bash
staging-lite workload list
staging-lite workload up --name my-sbx all
staging-lite workload check --name my-sbx redisdb postgres
staging-lite workload down --name my-sbx all
```

`check` flushes fakeintake, then waits, up to `--timeout` (5 minutes by default), until it has each workload's evidence again,
and exits with a non-zero status otherwise: with every workload running, fakeintake soon holds more series than it
returns before its client times out. `--no-flush` keeps what it has (`staging-lite workload -h` for every flag). The workloads keep running across `deploy`s, so the loop is to deploy a change, then
`check`.

| Workload | Category | What runs | What stands for staging |
|---|---|---|---|
| `traces-go` | traces | A Go service traced with dd-trace-go, over the APM socket | Go: 50% of staging's spans |
| `traces-python` | traces | A Python service traced with ddtrace, over the APM socket | Python: 15% of staging's spans |
| `dogstatsd-go-uds-stream` | dogstatsd | A datadog-go client sending every metric type over the Unix stream socket | Go over UDS stream: 66% of staging's DogStatsD traffic |
| `logs-generator` | logs | JSON lines, multi-line Java stack traces (with a `multi_line` rule), and plain text | The shapes of staging's container logs |
| `redisdb` | integrations | Redis with a client, and the redisdb check | 14 of 39 staging clusters |
| `zookeeper` | integrations | ZooKeeper with a client, and the zk check | 8 of 39 |
| `etcd` | integrations | etcd with a client, and the etcd check on its OpenMetrics endpoint | 8 of 39 |
| `postgres` | integrations | PostgreSQL with pgbench, and the postgres check with a `pg_monitor` user | 7 of 39, and the third source of staging's log volume |
| `dense-node-oom` | nodes | 30 pods of 1 GiB on the `dense-node-oom` profile's worker node (it needs that profile): 15 Guaranteed ones (request = limit) holding a little less, and 15 Burstable ones holding 32 MiB more than they request, less than the Agent's containers, which request a few dozen MiB and use a hundred or more. Together they exhaust the VM's memory, and the kernel's OOM killer picks the pods' process furthest above its request. `check` reads the kubelet's container statuses, as the Agent can't report the kill of its own processes: it fails as soon as a node Agent container was OOM-killed or restarted during the check, or a node Agent pod replaced, and passes once workload containers were OOM-killed, and none of the Agent's for two minutes with a ready node Agent on their node. The Agent the profile deploys fails it, as on those nodes; larger memory requests for the Agent's containers (a `--datadog-agent` overlay) make it pass | A full node of staging's dense shared compute clusters, where the OOM killer picks the Agent's containers, whose small memory requests leave them the furthest above theirs |

The staging figures come from the Agents' own telemetry on staging (`datadog.trace_agent.receiver.spans_received`
by `lang`, `datadog.dogstatsd.client.metrics` by `client` and `client_transport`, and the clusters running each
check). The apps reach the Agent through the socket directory both installers mount from the host,
`/var/run/datadog`: `deploy` turns on the DogStatsD stream socket there (`dsd-stream.socket`), which the Agent
doesn't open by default.

To add a workload, create `test/e2e-framework/cmd/staging-lite/workloads/<name>/` with:

- `workload.yaml`: its `category`, `summary`, what it stands for on `staging`, its `source`, the `profile` it needs if
  any, and its `evidence` (the `metrics` fakeintake must have, a `traceService` with spans, or a `logService` with
  logs, or `oomKills`, which reads whom the kernel's OOM killer picked from the kubelet's container statuses);
- `manifests.yaml`: the objects `up` applies, without a namespace;
- optionally `build/`, the context of an image built on the kind VM, tagged with a hash of its content and named
  `${IMAGE}` in the manifests. Name Go files `.go.txt`, so that the e2e-framework module doesn't compile them.

Still to come: traces of the C++ (nginx and Envoy), .NET and Rust tracers, DogStatsD from Rust over UDP and Java,
more of the integrations staging runs (redis_sentinel, elastic, pgbouncer, gunicorn), and a large database with
real data, restored from a snapshot.

## Reproducing regressions

`repro` deploys an Agent version that has a regression, runs the workload that triggers it and checks the
result, then does the same with the version that fixed it. The regression is reproduced when the first check
fails and the second passes. Each variant also counts a log line characteristic of the regression.

```bash
staging-lite repro --name my-sbx --scenario trace-agent-container-env
staging-lite repro --name my-sbx --scenario all
# Check a fix candidate against the scenario's workload:
staging-lite repro --name my-sbx --scenario ad-short-lived-pod-logs --only bad --agent-version <version>
```

| Scenario | Affected → fixed | Workload and check | Evidence in the logs |
|---|---|---|---|
| `ad-short-lived-pod-logs` | 7.85.3 → 7.85.4 | No Cluster Agent, 60 short-lived pods with an annotation for a container they don't have, each deleted 5s after it ends; every pod's log line must reach fakeintake | `dropped N event(s) after` |
| `trace-agent-container-env` | 7.85.0 + chart 3.269.0 → 7.85.2 + chart 3.269.1 | `DD_APM_IGNORE_RESOURCES` set on the trace-agent container only; traces for that resource must not reach fakeintake | `local env-var layer disabled` |
| `ad-kubelet-host-template-var` | 7.86.0-rc.2 → 7.86.0 | An `http_check` annotation using `%%env_DD_KUBERNETES_KUBELET_HOST%%`, next to a control one; both must report metrics | `envvar DD_KUBERNETES_KUBELET_HOST is not allowed in check configs` |

Measured results:

| Scenario | Affected version | Fixed version | Run time |
|---|---|---|---|
| `ad-short-lived-pod-logs` | 29/60 pods had their logs, 2 drops logged | 60/60, no drop | about 5.5 minutes |
| `trace-agent-container-env` | 13 spans that should have been dropped reached the intake | 0 | about 2.5 minutes |
| `ad-kubelet-host-template-var` | the check using the variable never ran | it ran | about 4.5 minutes |

Two lessons from writing them, worth keeping for the next scenario:

- **Pin the chart when the regression involves it.** Agent behavior can come from the chart that renders it:
  `trace-agent-container-env` only reproduces with a chart from before 3.269.1, which turned config streaming off. `deploy`
  doesn't set `agents.image.doNotCheckTag` for released images, since the chart derives defaults from the
  version in the tag.
- **Reproduce the conditions, not only the trigger.** `ad-short-lived-pod-logs` delays logs on 7.85.3 whatever the
  setup, but only loses them when the cluster ID is unavailable and the pods' log files are deleted soon after
  the pods end, as on busy batch nodes.

### State

`up` encrypts the environment snapshot, including the kubeconfig, in `~/.cache/staging-lite/<name>.json`. It uses Pulumi’s passphrase crypter with a fresh salt and writes atomically with mode `0600` in a directory created with mode `0700`. Set `STAGING_LITE_STATE_DIR` to keep snapshots elsewhere.

The passphrase follows the E2E/Pulumi settings: `PULUMI_CONFIG_PASSPHRASE`, then `PULUMI_CONFIG_PASSPHRASE_FILE`, then the E2E runner profile’s secret store (`E2E_PULUMI_PASSWORD` locally). Keep the passphrase in an OS credential store and export it into the command environment; do not add it to the YAML configuration. An empty passphrase is refused. Existing plaintext snapshots are encrypted before use; failed migration leaves the original snapshot intact. Incorrect passphrases, corrupt state, and unsupported versions stop the command.

### Kubernetes access

Commands decrypt the snapshot only in memory and pass its descriptor directly to the framework’s in-memory loader. Snapshot decryption creates no plaintext temporary descriptor. The Helm integration separately uses a mode-`0600` temporary kubeconfig during an installation and removes it afterward. The encrypted snapshot cannot be inspected with `jq` to obtain a kubeconfig. If direct Kubernetes access is needed, retrieve the kubeconfig explicitly from the existing Pulumi stack through the configured E2E workspace and keep any exported credentials private. Do not include decrypted kubeconfigs or secret values in validation reports.

## Limits

kind runs its nodes as containers on one VM, so the environment doesn't reproduce everything a real cluster does:
the nodes share the VM's kernel, cgroups are nested one level deeper, the kubelet certificate isn't verified,
and there is no cloud provider (instance metadata, node IAM roles, cloud tags). Use an
[EKS environment](../qa/aws/eks.md) for those, and the dogfooding fleet for problems that only show
at scale.
