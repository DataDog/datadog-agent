# Containers e2e tests

## Running TestKindSuite on a local kind cluster

`TestKindSuite` runs on kind on an EC2 VM by default. With `E2E_PROVISIONER=kind-local`, it
runs on a kind cluster on your machine instead, which is handy to test your own Agent and
Cluster Agent builds.

### Prerequisites

- The [kind](https://kind.sigs.k8s.io/) CLI on your `PATH`.
- Docker (tested with Colima). If the kind node fails with "too many open files", you may
  need to raise the inotify limit. On Colima (it resets when Colima restarts):
  `colima ssh -- sudo sysctl -w fs.inotify.max_user_instances=512`
- Port 30080 free: only one local kind environment can run at a time.

### Build your images

Build the Agent and Cluster Agent from your checkout, on top of the latest release:

```bash
TAG=kind-e2e-$(date +%s)
dda env dev run -- dda inv agent.hacky-dev-image-build --target-image=agent:$TAG
dda env dev run -- dda inv cluster-agent.hacky-dev-image-build --target-image=cluster-agent:$TAG
```

- Use a new tag for each build: an image rebuilt under the same tag isn't loaded again
  into an existing cluster.
- Don't put a registry in the name (`agent:$TAG`, not `gcr.io/...`). Images without a
  registry are loaded into kind; the others are pulled from their registry.

### Run the tests

```bash
E2E_PROVISIONER=kind-local E2E_PIPELINE_ID= E2E_IMAGE_PULL_PASSWORD=unused \
E2E_COMMIT_SHA=$(git rev-parse --short HEAD) \
dd-auth --domain dddev.datadoghq.com --api-key \
  --api-key-env E2E_API_KEY --app-key-env E2E_APP_KEY -- \
  dda inv new-e2e-tests.run --targets=./tests/containers --run '^TestKindSuite$' \
    --agent-image agent:$TAG --cluster-agent-image cluster-agent:$TAG
```

| Setting | Why |
|---|---|
| `E2E_PROVISIONER=kind-local` | Runs on local kind instead of kind on an EC2 VM. |
| `E2E_PIPELINE_ID=` | Don't look up a CI pipeline for your commit. If one exists, some images (e.g. the standalone dogstatsd) switch to that pipeline's, from an internal registry. |
| `E2E_IMAGE_PULL_PASSWORD=unused` | Skips the agent-qa ECR login, which a local cluster doesn't need. |
| `E2E_COMMIT_SHA` | `TestVersion` checks that the pods run this commit: set it to the commit your images were built from. |
| `dd-auth ...` | Real API and APP keys for the dddev org, needed by the HPA subtests of `TestNginx` and `TestRedis`. Without it, only those two subtests fail. |

To run part of the suite, narrow `--run`, e.g. `'^TestKindSuite$/^TestCLI$'`.

To keep the cluster for the next run, add `E2E_DEV_MODE=true`. With the same images, the
next run skips the cluster setup (about 2 minutes). Start from a fresh cluster when you
change images: tests can fail on Agents that just restarted or on the previous images'
data still in the fakeintake.
