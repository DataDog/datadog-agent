# e2ectl — QA environments for the Datadog Agent

Provision a named environment (a local kind cluster, or an EC2 VM) and get
shell access to it — with one CLI and one YAML config language. This is the
first slice of the e2ectl work tracked in
[#55936](https://github.com/DataDog/datadog-agent/pull/55936): infrastructure
provisioning and connection output only. Agent installation, iteration,
fakeintake inspection and running suites against an environment land with the
follow-up PRs — the snapshot written at provision time is the artifact they
will all build on.

```sh
e2ectl environments                          # what environment types exist
e2ectl start   --config kind.yml --name dev  # provision (kind locally; EC2 via the executor)
e2ectl list                                 # my environments
e2ectl connect dev                          # configure shell access (ssh alias / kubeconfig context)
e2ectl stop   --env dev                     # destroy it
```

## Design rules

1. **The CLI never links Pulumi.** Cloud provisioning runs in a separate
   executor binary (`e2ectl-worker`); local operations (kind) are in-process.
   A stale executor is refused by a protocol-version check.
2. **The snapshot is the currency.** One private JSON per environment
   (`snapshot.json`, canonical keys like `remoteHost`, `fakeIntake`,
   `kubernetesCluster`) holds the provisioned resources. Every command after
   `start` re-attaches from it — no re-provisioning, no Pulumi. The format is
   the one `provisioners.StaticStackProvisioner` already reads.
3. **Agent installation is not provisioning.** The executor always brings the
   VM (and the optional fakeintake) up agent-less; installing is a separate,
   Pulumi-free operation in a later sub-PR.
4. **Adding an environment is registration, not plumbing.** A data-only
   config struct, a driver, one `Define(...)` line.

## Install

From the repository root, using the Go toolchain required by `go.work`:

```sh
go install ./test/e2e-framework/cmd/e2ectl

# Optional: also install the matching worker for EC2 provisioning.
go install ./test/e2e-framework/cmd/e2ectl-worker
```

The worker binary must sit next to `e2ectl` (or be pointed at with
`$E2ECTL_WORKER`) — build both from the same checkout. With Bazel:
`bazel build //test/e2e-framework/cmd/e2ectl:e2ectl //test/e2e-framework/cmd/e2ectl-worker:e2ectl-worker`.

For kind environments you also need Docker running and the `kind` and
`kubectl` CLIs. For EC2 you need the usual e2e runner profile
(`dda inv e2e.setup` — AWS credentials and the SSH keypair whose path is
recorded in the snapshot for `connect`).

## First environment (~5 minutes)

```sh
# pick a base and copy its annotated starter config:
cp test/e2e-framework/cmd/e2ectl/examples/kind.yml my-kind.yml
# review/edit my-kind.yml, then:
e2ectl start --config my-kind.yml --name dev
e2ectl connect dev
kubectl --context dev get ns
```

`start` prints how to reach the environment (fakeintake URL, ssh command or
kubeconfig path); `connect` makes the ordinary tools work after a one-time
setup. And to clean up: `e2ectl stop --env dev` (or `e2ectl list` to see what
you have).

## The config

```yaml
schema: 1
environment:
  base: kind            # the driver: `kind` (local) or `ec2-host` (Pulumi executor)
  fakeintake: true      # shared fixture switch (local Docker for kind, ECS Fargate for EC2)
  kind:                 # the driver-owned section — `ec2-host:` for base ec2-host
    version: "1.31.0"   # optional: kindest/node Kubernetes version
    # nodes: 1          # optional: extra worker nodes
```

The `environment` envelope owns `base`, `fakeintake` and exactly one
driver-owned section named after the base. Unknown fields are rejected with
the field path; a section for another base is a copy-paste error, not a
silence. The `agent:` and `workloads:` sections of the full design (#55936)
are rejected with a pointer at the follow-up PRs.

## Shell access to an environment

`e2ectl connect <env>` configures the shell for an existing environment:

- **Host environments** (ec2-host) get a managed block in
  `~/.ssh/config.d/e2ectl` (never touched elsewhere), included from
  `~/.ssh/config`, so `ssh <env>` works; re-running `connect` replaces only
  that environment's block. The private key path comes from the snapshot
  (resolved from the runner profile at provision time). Without one, connect
  prints the one-off `ssh -p <port> <user>@<host>` command instead. A
  passphrase-protected key needs a one-time `ssh-add` — e2ectl never touches
  the user's ssh-agent.
- **Cluster environments** (kind) write their kubeconfig (context renamed to
  the environment name, so several environments never collide) into the
  environment dir and merge the context into your kubeconfig without touching
  unrelated entries or your current context:
  `kubectl config use-context <env>`.

`e2ectl connect <env> --print` shows the plan without writing anything.

## State

State lives in `$E2ECTL_HOME` (default `~/.e2ectl`), one directory per
environment: `meta.json` (identity, status, fakeintake), `snapshot.json` (the
currency), `config.yaml` (the copy used at creation, the source of truth for
teardown) and `kubeconfig` for cluster bases. Credentials are never written
into configs; the snapshot is `0600` because resources can embed secrets.

## What is deferred

Everything beyond provisioning and connecting: `init`, `install`, `update`,
`test`, `fakeintake` inspection, workloads, receivers, the EKS / docker-host
/ local bases, and the typed-config schema engine. See
[#55936](https://github.com/DataDog/datadog-agent/pull/55936) for the full
design; each of these lands as its own sub-PR building on this one.
