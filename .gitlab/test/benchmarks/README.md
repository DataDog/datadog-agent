# Trace-agent benchmarks

Two suites live in this directory:

- `benchmarks.yml`: the microbenchmark suite for `pkg/trace` (described here). It runs `BenchmarkAgentTraceProcessing` 10 times on the PR and on the base branch, compares the two runs pairwise, posts the report on the PR, and uploads artifacts to S3.
- `macrobenchmarks.yml`: the k6 macro suite. It still clones `benchmarking-platform` and is out of scope for this README.

## Jobs

- `benchmark`: runs the suite. Triggers on `pkg/trace/**` and `.gitlab/test/benchmarks/*` changes, or manually. Runs on `team:apm-k8s-tweaked-metal-datadog-agent` metal runners so the numbers stay comparable across runs.
- `benchmark_commenter`: posts `artifacts/report.md` on the PR.
- `build-benchmark-ci-images`: manual job that builds the CI image the `benchmark` job runs on.

## The CI image

The `benchmark` job runs on the image pinned in `TRACE_AGENT_BENCHMARKS_CI_IMAGE` in `benchmarks.yml`. The image is built in-repo from `container/` by the manual `build-benchmark-ci-images` job in `benchmarks.yml`, inlined from the Benchmarking Platform's shared `build-ci-images` GitLab template rather than included cross-project: the CI config validation job runs with a token that cannot resolve private cross-project includes. It is a multi-stage build: the first stage is the Benchmarking Platform's own base image (`registry.ddbuild.io/images/benchmarking-platform-tools-ubuntu`), from which `pyenv`'s Python 3.9 and the preinstalled `benchmark_analyzer` are copied; the final image is based on the standard agent CI image, `registry.ddbuild.io/ci/datadog-agent-buildimages/linux` (passed via `--build-arg CI_IMAGE_LINUX=$CI_IMAGE_LINUX` from `.gitlab-ci.yml`), which already carries the Go matching `go.work`, `dda`, python, git, curl and `awscli`. On top of the base image it carries:

- `hwinfo`, `jq`, `procps` and `util-linux` for the `apm_scripts` hardware and software capture.
- The Benchmarking Platform's `benchmark_analyzer`, copied from the platform's base image: the wrapper runs from a self-contained Python 3.9 venv whose interpreter lives under `/pyenv`.

It builds `amd64` only: the `benchmark` job runs on amd64 metal runners, and the image's heavy build steps would run emulated on an arm64 leg.

### Rebuild and repin

1. Push your branch. On its pipeline, run the manual `build-benchmark-ci-images` job. It pushes `registry.ddbuild.io/ci/benchmarking-platform:trace-agent-microbenchmarks-<pipeline id>`.
2. Copy the exact tag from the job trace.
3. Set `TRACE_AGENT_BENCHMARKS_CI_IMAGE` in `benchmarks.yml` to that tag and push. The next `benchmark` run uses the new image.

The image is not rebuilt automatically. Rebuild it when the Dockerfile or the Benchmarking Platform tools change, or when the base image tag drifts from `CI_IMAGE_LINUX`. Until the pin is updated, the `benchmark` job keeps running on the previously pinned image, so a Dockerfile change alone doesn't change what runs.

### Run locally

Run inside the pinned image, which has `benchmark_analyzer` and the agent dev dependencies:

```bash
docker run -it "$TRACE_AGENT_BENCHMARKS_CI_IMAGE" bash
```

Then inside, from a checkout of this repo, mimic the job script:

```bash
export ARTIFACTS_DIR="$(pwd)/artifacts" && mkdir -p "$ARTIFACTS_DIR"
export BASE_BRANCH="$(cat release.json | jq '.base_branch' | tr -d '\"')"
git fetch origin "$BASE_BRANCH" && export BASE_BRANCH="origin/$BASE_BRANCH"
# run-benchmarks.sh and analyze-results.sh check out CI_COMMIT_REF_NAME after running
# the baseline; without it the checkout fails and the repo stays on the baseline.
export CI_COMMIT_REF_NAME="$(git rev-parse --abbrev-ref HEAD)"
# Same as the job: keep debug logs out of the GoBench output the analyzer parses.
export DD_LOG_LEVEL=off
./test/benchmarks/apm_scripts/capture-hardware-software-info.sh
./test/benchmarks/apm_scripts/run-benchmarks.sh
./test/benchmarks/apm_scripts/analyze-results.sh
```

`run-benchmarks.sh` shells out to `dda inv trace-agent.benchmarks --bench="BenchmarkAgentTraceProcessing$"`, so a quicker feedback loop is to run that task directly with the benchmark regex you care about, skipping the report generation.
