# E2E Framework

## Overview

The E2E framework provides infrastructure-as-code test harnesses using Pulumi.
It provisions real cloud infrastructure (AWS, Azure, GCP), deploys the Datadog
Agent, and exposes typed environments for tests to interact with.

Tests live in `test/new-e2e/tests/` and import this framework.

## Structure

```
test/e2e-framework/
├── testing/
│   ├── e2e/              # Test harness: BaseSuite, Run(), SuiteOption
│   ├── environments/     # Environment types: Host, DockerHost, Kubernetes, ECS, BenchmarkEKS
│   ├── provisioners/     # Provisioner interfaces + cloud-specific implementations
│   │   ├── aws/          # host, docker, ecs, kubernetes (eks, kindvm, kubeadm, benchmarkeks)
│   │   ├── azure/        # host (linux, windows), kubernetes (aks)
│   │   ├── gcp/          # host (linux), kubernetes (gke, openshiftvm)
│   │   └── local/        # host (podman), kubernetes (kind)
│   └── components/       # Test-side wrappers: RemoteHost, Agent, FakeIntake
├── scenarios/
│   └── aws/              # Pulumi programs: ec2, ec2docker, ecs, eks, kindvm, kubeadm, benchmarkeks
├── components/
│   ├── datadog/          # Pulumi components: agent, agentparams, fakeintake
│   │   ├── agentparams/  # Agent configuration options (WithAgentConfig, etc.)
│   │   └── fakeintake/   # Fakeintake deployment component
│   ├── os/               # OS descriptors (Ubuntu2204, WindowsServer2025, etc.)
│   ├── kubernetes/       # K8s components (KinD, OpenShift, Helm addons)
│   ├── docker/           # Docker compose components
│   └── remote/           # Remote host SSH management
├── resources/
│   └── aws/              # Low-level Pulumi resources (EC2, ECS, EKS, IAM)
│                         # + platforms.json: descriptor -> AMI ID table
├── common/
│   ├── config/           # Configuration (AWS account, key pairs, agent params)
│   └── fakeintakeconfig/ # Pulumi-free fakeintake image pin + shared RC seed
├── cmd/
│   ├── e2ectl/           # QA-environments CLI, Pulumi-free (see cmd/e2ectl/README.md)
│   └── e2ectl-worker/    # The Pulumi executor e2ectl spawns for cloud bases
└── README.md             # Full setup and troubleshooting guide
```

## e2ectl: named environments

`cmd/e2ectl` is the QA-environments CLI (first slice of #55936): it provisions
named environments — a local kind cluster or an EC2 host — and configures
shell access to them (`e2ectl connect`: managed ssh entry / kubeconfig
context). The core binary never links Pulumi: cloud provisioning runs in the
separate `e2ectl-worker` executor, and everything after `start` re-attaches
from the per-environment snapshot (`testing/provisioner`, canonical keys like
`remoteHost`, `fakeIntake`, `kubernetesCluster`). Agent installation, workloads,
receivers, test execution and the EKS/docker-host/local bases are deferred to
follow-up sub-PRs. Adding an environment base is a registration: a data-only
config struct under `cmd/internal/envconfig/`, a driver under
`cmd/e2ectl/internal/drivers/`, one `Define(...)` line in the registry. See
`cmd/e2ectl/README.md` for usage and design rules.

## Key concepts

### Environments

An environment defines what infrastructure a test needs:

| Type | Components | Provisioner | Use when |
|------|-----------|-------------|----------|
| `environments.Host` | VM + Agent + FakeIntake | `awshost.Provisioner()` | System checks, agent commands, file-based config |
| `environments.DockerHost` | VM + Docker + FakeIntake | `awsdocker.Provisioner()` | Container checks, Docker integrations |
| `environments.Kubernetes` | K8s cluster + Agent + FakeIntake | `kindvm.Provisioner()` (kind; also `eks`, `kubeadm`) | K8s checks, DaemonSet, Cluster Agent |
| `environments.ECS` | ECS cluster + Agent + FakeIntake | `ecs.Provisioner()` | ECS-specific tests |
| `environments.BenchmarkEKS` | EKS cluster + two Agent installations (variants a and b) on node pools of their own, no FakeIntake | `aws/kubernetes/benchmarkeks.Provisioner()` | Comparing the resource usage of two Agent versions (see `doc/how-to/test/e2e/benchmarkeks/`) |
| custom environment | user-defined struct | `e2e.WithPulumiProvisioner()` | Agent on host + workloads on docker, multi-VM, extra services |

### Provisioners

Provisioners create the environment's infrastructure. Built-in provisioners
live in `testing/provisioners/` organized by cloud provider (aws, azure, gcp, local).
The Kubernetes provisioners live one level deeper, in `aws/kubernetes/{kindvm,eks,kubeadm,benchmarkeks}`;
tests commonly alias the kind one as `awskubernetes`, and the ECS one as `awsecs`, which are
import aliases rather than package names. Azure, GCP and local provisioners take their options
directly (`azurehost.WithAgentOptions(...)`) rather than nesting them inside `WithRunOptions`
as the AWS example below does.

```go
// Host on AWS EC2
awshost.Provisioner(
    awshost.WithRunOptions(
        ec2.WithEC2InstanceOptions(ec2.WithOS(e2eos.Ubuntu2204)),
        ec2.WithAgentOptions(
            agentparams.WithAgentConfig(config),
            agentparams.WithIntegration("check.d", checkConfig),
        ),
    ),
)
```

Every `platforms.json` image is a Packer-built AMI with Docker, the AWS CLI, `jq`,
`ansible` and friends prebaked, so a test never installs them at runtime. Keys and
descriptors carry no `-e2e` suffix: that distinction only exists in ami-builder, whose
`platforms_key` maps its `-e2e` builds to our keys. Passing no OS at all is also
correct (`UbuntuDefault = Ubuntu2204`, `WindowsServerDefault = WindowsServer2025`).
There is no generic runtime install: `PackageManager.RuntimeInstallDocker` 
(Docker and docker-compose) is the only one, for GCP, Azure and local VMs, 
and it fails on AWS. Add new dependencies to the AMI instead.
Descriptors resolve through `resources/aws/platforms.json` via `aws.GetAMI`. See
`doc/how-to/test/e2e/custom-amis.md` and
`doc/how-to/test/e2e/dependencies.md`.

### Choosing the host OS at run time

`ec2.Run` (behind `awshost.Provisioner` and `ec2.VMRun`) picks the host from the stack config
(`-c` on `dda inv new-e2e-tests.run`) through `applyHostSelection` in
`scenarios/aws/ec2/host_selection.go`. It runs on every provisioning, so `UpdateEnv` keeps the
choice. Resolution order, first match wins:

1. macOS and Windows hosts set by the suite are never changed. A suite that sets no OS can still get
   one from `ddinfra:osDescriptor` (`dda inv aws.create-vm --os-family windows-server` relies on it).
2. Suites that set their own AMI (`WithAMI`) are not changed.
3. Suites that set their own OS or architecture (`WithOS`, `WithOSArch`) keep it, except that an
   explicit `ddinfra:osArch` still sets the architecture of their Linux host, so running a suite
   locally against a package of another architecture needs no code change. `ddinfra:osDescriptor`,
   `osImageID` and the local package's architecture don't change them.
4. Any other suite uses `ddinfra:osDescriptor` or `ddinfra:osImageID` for the OS (`defaultHostOS`,
   Ubuntu 22.04, otherwise), and `ddinfra:osArch` (`x86_64`/`arm64`) for the architecture of a Linux
   host. Without `osArch`, a suite that installs the Agent from `ddagent:localPackage` gets the
   architecture of that package (from its file name).

When the architecture changes, an explicit instance type is mapped to the same size in it
(`t3.xlarge` → `t4g.xlarge`), or the run fails if there is none. A selection that amounts to the
default host (e.g. the amd64 packages of an x64 CI job) leaves the suite's options untouched, apart
from an explicit instance type of the other architecture.

A combination without an AMI in `platforms.json` fails before provisioning, and the error lists the
available versions. `ubuntu:22-04` has no arm64 AMI, so add `-c ddinfra:osDescriptor=ubuntu:24-04`
or `debian:12` when the package is arm64. CI passes `--local-package` to every e2e job and never sets `osArch`,
so rule 3 is what keeps arm64-pinned suites on arm64 there.

Other provisioners (Windows host, docker host, kind, Azure, GCP) don't read `osArch`. The
Windows provisioner reads `osDescriptor` with the same "code wins" precedence.

### Kubernetes internet access

AWS Kubernetes test provisioners (`kindvm`, `kubeadm`, and `eks`) default to
no internet access. Override with `WithRunOptions(kindvm.WithInternetAccess())`,
the equivalent kubeadm option, or
`WithRunOptions(eks.WithEKSOptions(eks.WithInternetAccess()))` for EKS.
Register explicit opt-outs in `test/new-e2e/internet-access.yaml`. Direct scenario
callers do not inherit these provisioner defaults. EKS Auto Mode requires an
explicit opt-out; EKS Fargate pods are not covered by the egress restriction.

EKS private networking must allow all IPv4 CIDRs associated with the VPC, not
just its primary CIDR: nodes and custom-CNI pods can use secondary networks.
The restricted security groups also allow HTTPS to regional S3 through its
gateway endpoint, which ECR needs for image layers. Keep the node, pod, and
control-plane egress rules aligned through `eks.NoInternetEgressRules`.

### Kubernetes resource ownership

Pulumi resource names and component parents only make Pulumi URNs unique. Kubernetes
resource identity is still the combination of kind, namespace, and metadata name. When
components can be installed together, give independently owned resources distinct
Kubernetes names or make one component the explicit owner; do not create the same
Kubernetes object under multiple Pulumi parents.

### BaseSuite

All E2E tests embed `e2e.BaseSuite[Env]` and use `e2e.Run()`:

```go
type mySuite struct {
    e2e.BaseSuite[environments.Host]
}

func TestMySuite(t *testing.T) {
    t.Parallel()
    e2e.Run(t, &mySuite{}, e2e.WithProvisioner(awshost.Provisioner()))
}
```

Key helpers on BaseSuite:
- `s.Env()` — access the provisioned environment
- `s.UpdateEnv(provisioner)` — change agent config mid-suite
- `s.EventuallyWithT(fn, timeout, interval)` — retry assertions until they pass;
  use `require` (not `assert`) inside the callback so failures short-circuit the
  current retry iteration instead of accumulating silently
- `s.Env().WaitForAgentReady(ctx, options...)` — for Kubernetes environments,
  wait for selected Node Agent, Cluster Agent, Cluster Checks Runner, or auxiliary
  DaemonSet pods to be ready without duplicating a `Test00UpAndRunning` loop. Call
  it from `SetupSuite` when readiness is a prerequisite for every test; use
  `WithAgentReadinessStableFor` when asynchronous Agent subsystems need warm-up time.
  `environments.WaitForKubernetesAgentReady(ctx, cluster, agent, options...)` does the same
  for an Agent that isn't the one of a `Kubernetes` environment, e.g. one of the two
  installations of `environments.BenchmarkEKS`, looking up each workload in the namespace it
  was installed in; pair it with `WithLinuxNodeAgentNodeSelector` for an installation pinned to
  a subset of the nodes. Auxiliary workloads that must be ready
  alongside the Agent use `WithPodsReadyForNodes` (one pod per selected node, e.g. a
  DaemonSet) or `WithPodsReady` (a minimum number of pods, all ready, e.g. a Deployment).
  `WithAgentRestartsAllowed` accepts Agent pods that restarted, e.g. once at a node's cold
  start, as long as they are ready; auxiliary workloads must still never restart.

## Agent configuration

Use `agentparams` to configure the agent on provisioned infrastructure:

- `WithAgentConfig(yaml)` — override `datadog.yaml`
- `WithIntegration(name, yaml)` — add check config under `conf.d/`
- `WithLogs()` — enable log collection
- `WithSystemProbeConfig(yaml)` — system-probe config
- `WithFile(path, content, useSudo)` — place arbitrary files on the host

The Agent version defaults to the latest nightly. `agentparams.NewParams` overrides that default
from the config, in increasing precedence: `E2E_PIPELINE_ID`, `ddagent:localPackage`
(`--local-package`), `ddagent:version`. Explicit options are applied after the defaults, but only
change the fields they set: `WithVersion` replaces the whole version, `WithPipeline` sets only the
pipeline, and `WithLatest` only the stable channel (keeping a `PipelineID` from the config). Both
leave a `LocalPath` from the config in place, and `HostAgent` installs a local package whenever
`LocalPath` is set. A local
package goes through `HostAgent.directInstallInstallation`, which copies the file to the host and
installs it with the package manager, skipping the install script. `GetPackagePath` picks it by
extension, architecture and FIPS flavor.

For `environments.DockerHost`, use `dockeragentparams.WithAgentServiceEnvVariable`
or `AgentServiceEnvironment` for environment variables that must be visible
inside the Agent container. `dockeragentparams.WithEnvironmentVariables` only
sets the environment for the `docker-compose` command and compose-file variable
interpolation.

## Driving the framework outside of `go test`

The client and component layers no longer depend on `*testing.T` (PR #51954), so the
framework can be driven from a standalone binary. Use the `testing/standalone` package:

```go
ctx := standalone.NewContext(localOutputDir) // implements common.Context (T() returns nil)
provisioner := awshost.Provisioner(awshost.WithRunOptions(...))
env, err := standalone.Provision[environments.Host](ctx, "my-stack", provisioner)
defer standalone.Destroy(ctx, "my-stack", provisioner)
// env.RemoteHost.Execute(...), env.RemoteHost.GetFolder(remote, local), etc.
```

`standalone.Provision` mirrors `BaseSuite.reconcileEnv` (CreateEnv → ProvisionEnv →
`environments.BuildEnvFromResources` → `Init`) without any test dependency.
`environments.BuildEnvFromResources` is the shared import loop, used by both `BaseSuite`
and the standalone driver — keep them in sync.

Reference consumer: `cmd/ai-sandbox/main.go` (provisions a host, runs an AI agent on it,
retrieves a directory), wrapped by the `dda inv ai-sandbox.run` invoke task.

## GCP authentication

GCP provisioning uses ADC, while generated GKE kubeconfigs use the active gcloud
CLI account through `gke-gcloud-auth-plugin`. Local GKE creation checks CLI credentials
before provisioning because they can expire independently of ADC. When
`GOOGLE_APPLICATION_CREDENTIALS` is supplied, preserve the existing service account
activation path and skip the local CLI check.

## Agent installers outside Pulumi

`testing/installers` exposes agent installation independently of a Pulumi program.
Packages are organized first by environment type, then by installation method:

- `testing/installers/kubernetes/helm` installs the Helm chart in an
  `environments.Kubernetes` through `helm.Install(ctx, env, params)`.
- `testing/installers/host/installscript` runs the official install script in an
  `environments.Host` through `installscript.Install(ctx, env, params)`. It configures
  the environment's FakeIntake automatically and accepts additional Agent YAML and
  integration configs through `installscript.Params`.

Installers resolve API and application keys through the active runner profile's
secret parameter store. They take initialized environments rather than state files or other
provisioner-specific representations and update `env.Agent`. The same installer
therefore works with Pulumi, `StaticStackProvisioner`, or another provisioner.
State serialization and persistence belong to the caller that owns that state.

## Beyond out of the box environments

The stock environments are highly customizable via provisioner options (OS,
agent config, with/without fakeintake, etc.) — explore the `With*` options on
each provisioner before creating a custom environment.

Fakeintake or not:

- Opt out when no assertion reads `Env().FakeIntake`, with `ProvisionerNoFakeIntake` or
  `WithoutFakeIntake()`: each fakeintake is an ECS Fargate task holding a CI subnet IP for the life
  of the stack.
- Keep it when the suite waits on a call the Agent makes to its intake: without one the Agent talks
  to the real Datadog endpoints, which CI test VMs can't reach (`dial tcp ...:443: i/o timeout`),
  though agent-sandbox can, so that call passes locally and fails in CI.
- Make the same choice in every `UpdateEnv`: switching destroys and re-creates the Fargate task.
- Before opting out, search the suite for calls that trigger outbound traffic: API key rotation,
  Remote Config, flares sent with `--send`. For example, `datadog-agent secret refresh` validates
  the rotated key synchronously; without a fakeintake that takes about 30 s in CI, the CLI's 30 s
  `server_timeout` expires, and the error reads `tls: bad record MAC`.

When that's not enough, common advanced patterns:

- **Custom environment structs** — define your own struct with extra components
  (e.g., a second `RemoteHost`, multiple fakeintakes, an HTTPBin service).
  Use `e2e.WithPulumiProvisioner()` to wire it up with inline Pulumi code.
  Start from the examples in `test/new-e2e/examples/customenv_*` and see
  `test/new-e2e/tests/npm/` and `test/new-e2e/tests/ha-agent/` for real usage.
- **Custom provisioners** — environments also support custom provisioners beyond
  the stock ones. Implement the `provisioners.Provisioner` interface to
  target different infrastructure.
- **`e2e.WithUntypedPulumiProvisioner()`** — escape hatch for fully custom Pulumi
  programs when no typed environment fits.
- **`s.UpdateEnv(provisioner)`** — re-provision the agent mid-suite (e.g., change
  config, toggle features) without destroying the underlying infra. Widely used
  but error-prone; may be removed in the future.
- **Faster kind-on-VM stacks** — opt-in `kindvm` run options:
  `WithFakeintakeOnHost()` runs the fakeintake as a container on the kind VM instead
  of on ECS Fargate (minutes off the stack up and destroy; dddev forwarding is off
  by default there, as the test provisioners create VMs without internet access); `WithoutVPA()` and
  `WithoutCSIDriver()` skip components a suite doesn't use.
- **Fast destroys with `DeletedWith`** — give every resource a component creates
  `pulumi.DeletedWith`: the Kubernetes provider for Kubernetes resources, the host
  for remote commands (`RemoteRunner` already sets it). The destroy then skips
  their deletes, as they go away with the cluster or the VM; the engine passes it
  down to the children of a component. Do the same in workload apps
  (`WithWorkloadApp` and the like), which the scenario can't do for them.
- **`kindvm.WithPreAgentWorkloadApp(app)`** — deploy Kubernetes resources such
  as CRDs before the Agent. Use it when Agent startup discovery must observe the
  resource; it cannot be combined with a standalone OTel Agent deployment.

### Useful suite options

- **`e2e.WithDevMode()`** — keep infrastructure alive after test for faster iteration.
- **`e2e.WithStackName(name)`** — custom Pulumi stack naming for parameterized tests.

### Example tests by pattern

| Pattern | Look at |
|---------|---------|
| Stock host test | `test/new-e2e/tests/agent-runtimes/` |
| Custom environment (extra hosts/services) | `test/new-e2e/tests/npm/`, `test/new-e2e/tests/ha-agent/` |
| K8s + Helm | `test/new-e2e/tests/ssi/` |
| Multi-fakeintake | `test/new-e2e/tests/agent-runtimes/forwarder/` |
| GPU / specialized hardware | `test/new-e2e/tests/gpu/` |
| Windows | `test/new-e2e/tests/windows/` |
| Docker Compose | `test/new-e2e/tests/agent-health/` |
| ECS / Fargate | `test/new-e2e/tests/cws/` |

When provisioning multiple AWS ECS fakeintakes in one stack, pass
`fakeintake.WithTaskFamilyName("fakeintake-<name>-ecs")` with a distinct name for
each instance. The stack name is prepended automatically. By default, fakeintakes
use the historical `<stack>-fakeintake-ecs` task definition family.

## Validating E2E tests

E2E tests provision real cloud infrastructure (~10 min per run). **Always run
the test locally before pushing** — `go vet` catches compilation errors but not
runtime failures:

```bash
dda inv new-e2e-tests.run --targets=./tests/<area>/...
```

Use `e2e.WithDevMode()` to keep infrastructure alive after a failure so you can
SSH in and inspect the agent directly.

### Supporting Dev Mode with `bazel test`

`bazel test` recreates `TEST_TMPDIR`, its default `HOME`, before each attempt,
and `home.SetTestEnv` puts the Pulumi backend in `HOME` and the stack
workspaces in `TEST_TMPDIR`.

Moving to `bazel test` would therefore need:
1. forwarding the caller's `HOME`, for the Pulumi backend in `~/.pulumi`,
   `~/.test_infra_config.yaml` and `~/.aws`, `REAL_USER` and `WORKSPACE_NAME`,
   which name the stacks on a Datadog workspace, `E2E_DEV_MODE`, and
   `E2E_PIPELINE_ID`, for the packages of a CI pipeline, either:
    - as `--test_env` flags that `dda inv new-e2e-tests.run` passes,
    - or in the `env_inherit` of the E2E targets of `dd_agent_go_test`, which
      takes exact names only,
2. as the sandbox mounts the home read-only, one of:
    - `bazel test --sandbox_writable_path=$HOME/.pulumi`,
    - or the `no-sandbox` tag on E2E targets,
    - or the `local` tag on E2E targets,
3. `PULUMI_FALLBACK_TO_STATE_SECRETS_MANAGER=true` in the `auto.EnvVars` of
   `buildWorkspace`, so a missing `Pulumi.<stack>.yaml` gets its salt from the
   state (https://github.com/pulumi/pulumi/issues/16412),
4. so a rerun isn't a cached pass, either:
    - the `external` tag on E2E targets,
    - or `bazel test --nocache_test_results`.

## macOS hosts

`awshost.Provisioner` supports macOS (`ec2.WithOS(e2eos.MacOSDefault)`), but two
constraints shape how a macOS suite must be wired into CI:

- **Dedicated hosts.** `scenarios/aws/ec2/vm.go` allocates a `mac1.metal`
  (amd64) or `mac2.metal` (arm64) dedicated host, which AWS bills with a 24-hour
  minimum. Keep macOS jobs manual, except on the nightly deploy pipeline
  (`.on_deploy`) and, at most, on branches that change the suite itself.
- **The agent comes from a DMG in the macOS testing bucket.** `host_macos.go`
  installs via the install script with `DD_REPO_URL` pointing at
  `pipeline-<id>-<arch>`, which only exists once `deploy_dmg_testing-a7_<arch>`
  has run. That job has its own rules, so a macOS e2e job must either gate on
  `.on_deploy` and mark the `needs` optional, or add its own trigger to the
  rules of `agent_dmg-<arch>-a7` and `deploy_dmg_testing-a7_<arch>`, as
  `new-e2e-fleet-config-macos` does with `.on_fleet_config_macos_test_changes`.
  Note the arch segment there is `x64`, not the descriptor's `x86_64` —
  `macosPipelineArch` does the mapping.

Existing macOS suites: `tests/agent-platform/tests/macos_install_test.go`
(installs by hand, `ec2.WithoutAgent()`), `tests/fleet/config_macos_test.go`
(installs by hand) and `tests/agent-data-plane/preflight-mode` (stock
provisioner with agentparams).

## Default image registry

Three `config.Env` accessors decide where an image comes from; never hardcode a registry
host in a component or scenario.

| Accessor | Use for | AWS | GCP / Azure / local |
|----------|---------|-----|---------------------|
| `DatadogPublicRegistry()` | publicly released Datadog images (agent, cluster-agent, ddot-collector, operator, dogstatsd, fakeintake) | `<internal ECR>/ecr-public/datadog` | `registry.datadoghq.com` |
| `InternalDockerhubMirror()` | anything published to Docker Hub, including the unstable `agent-dev` FIPS images | `<internal ECR>/dockerhub` | `registry-1.docker.io` |
| `DatadogDevRegistry()` | the default `agent-dev` image of the `-full` flavor (Agent with embedded DDOT collector); never an anonymous Docker Hub pull | `<internal ECR>/dockerhub/datadog` (tse-playground: `registry.datadoghq.com`) | `registry.datadoghq.com` |

On AWS both are pull-through cache prefixes, so the pull stays inside the account. The AWS
value is per-environment (`resources/aws/environmentDefaults.go`) and overridable through
`ddinfra:aws/defaultDatadogPublicRegistry`; a test asserts every AWS environment sets it.

`components/datadog/agent/docker_image.go` owns the resolution order: an explicit image tag
> `ddagent:fullImagePath` > pipeline + SHA (`<InternalRegistry()>/agent-qa:<id>-<sha>`) >
the `-full`/FIPS dev repository > the default repository above. Only the last branch is
registry-dependent, so a test targeting a pipeline is unaffected by any of this.

Two deliberate exceptions, commented where they occur:

- **Fargate** (`components/datadog/agent/ecsFargate.go`, `scenarios/aws/fakeintake/`) pins
  `public.ecr.aws`. The ECS control plane pulls the image with the task execution role as
  part of the service definition, so there is no host to authenticate against the cache on.
- **`injector-dev`** (used by `tests/ssi`) is not published to public ECR, so those images
  stay on `registry.datadoghq.com` and remain internet-dependent on AWS.

## Fakeintake image version

Every fakeintake default (`scenarios/{aws,azure,gcp}/fakeintake/params.go`,
`components/datadog/fakeintake/docker.go`) resolves through
`components/datadog/fakeintake.ImageURL(...)`: it uses the
`FakeintakeImageOverride` runner parameter (`E2E_FAKEINTAKE_IMAGE_OVERRIDE`) when
set — read through the runner parameter store like any other `E2E_*` value, not
`os.Getenv` — otherwise the pinned tag from `test/fakeintake/version.Tag`.
`WithImageURL(...)` on any fakeintake provisioner still wins over both.

CI wiring (`.gitlab-ci.yml`): the `.on_e2e_main_release_or_rc` rule — inherited
by every e2e job through its team rule (`.on_<team>_or_e2e_changes`) — sets
`E2E_FAKEINTAKE_IMAGE_OVERRIDE` to the PR-built `v<sha>` image on a fakeintake
*server* change (`.fakeintake_server_paths`). So such a PR runs the **whole**
e2e suite against the PR's image (including mixed PRs), and no e2e job can miss
the override. `.needs_new_e2e_template` gains optional needs on `publish_fakeintake`
(PR `v<sha>`) and `publish_fakeintake_pinned` (main pinned tag) so e2e waits for
the image to exist. Plain `.on_fakeintake_changes` is for non-consuming
build/publish/version-check jobs only. See `test/fakeintake/AGENTS.md`
§ "Image version pinning" for the full workflow (bumping VERSION, the
strictly-increasing CI check, publish jobs).

## Key files

- `testing/e2e/suite.go` — `BaseSuite` and `Run()` (test entry point)
- `testing/e2e/suite_params.go` — `SuiteOption` (WithProvisioner, WithDevMode, etc.)
- `testing/standalone/standalone.go` — non-test driver (`Provision`/`ProvisionE`/`Destroy`/`Context`)
- `testing/provisioner/` — Pulumi-free provisioner interfaces + snapshot writer/reader (aliases live in `testing/provisioners`)
- `cmd/e2ectl/` — QA-environments CLI (provision + connect; see cmd/e2ectl/README.md)
- `cmd/e2ectl-worker/` — the Pulumi executor binary for cloud bases
- `cmd/ai-sandbox/main.go` — standalone consumer (provision + run AI agent + retrieve dir)
- `testing/environments/host.go` — Host environment definition
- `testing/environments/environments.go` — `CreateEnv` / `BuildEnvFromResources` (shared import loop)
- `testing/provisioners/aws/host/host.go` — AWS host provisioner
- `components/datadog/agentparams/params.go` — agent configuration options
- `scenarios/aws/ec2/run.go` — EC2 + Agent + FakeIntake Pulumi program
- `common/config/environment.go` — Pulumi config management
- `components/os/{linux,windows}_descriptors.go` — OS descriptors and flavor defaults
- `resources/aws/platforms.json` + `platforms.go` — descriptor -> AMI ID table and `GetAMI`
- `README.md` — setup guide, troubleshooting, examples

## Keeping this file accurate

This file is part of the `AGENTS.md` hierarchy (see root `AGENTS.md` §
"Keeping AI context accurate"). Update it when environments, provisioners,
agentparams, or key APIs change. AI agents should fix inaccuracies they
encounter during tasks.

The developer docs in `doc/how-to/test/e2e/`, the `benchmarkeks` scenario
included, and `doc/how-to/test/manual-qa/` also describe this framework: update
them in the same PR when a change alters what they describe.
