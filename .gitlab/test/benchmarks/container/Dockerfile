# Multi-stage build: copy the Benchmarking Platform tools (pyenv's Python 3.9 and the
# preinstalled benchmark_analyzer) from the platform's own base image onto the standard
# agent CI image, which already ships the Go matching go.work, dda, python, git, curl,
# awscli and the agent's build toolchain. Keep the tag below in sync with CI_IMAGE_LINUX
# in .gitlab-ci.yml.
ARG CI_IMAGE_LINUX=v162717411-ea3553dc
FROM registry.ddbuild.io/images/benchmarking-platform-tools-ubuntu:latest AS bp-tools
FROM registry.ddbuild.io/ci/datadog-agent-buildimages/linux:${CI_IMAGE_LINUX}

SHELL ["/bin/bash", "-c"]

ENV DEBIAN_FRONTEND=noninteractive
ENV PYENV_ROOT="/pyenv"
# Prepend only benchmark-analyzer (and keep agent buildimage's python first on PATH);
# /app/bp-analyzer/cli/.venv references /pyenv/versions/3.9.15 directly.
ENV PATH="/app/bp-analyzer/cli:/app/benchmark-analyzer:$PATH"

COPY --from=bp-tools /pyenv /pyenv
COPY --from=bp-tools /app/bp-analyzer /app/bp-analyzer
COPY --from=bp-tools /app/benchmark-analyzer /app/benchmark-analyzer

RUN apt-get update && apt-get install --no-install-recommends -y \
    hwinfo jq procps util-linux \
    && apt-get clean && rm -rf /var/lib/apt/lists/*

# Sanity check: ensure copied bp-analyzer works on this base image's shared libraries
# and that go, dda, aws, and hwinfo are all available. dda only resolves once conda is
# initialized: at job runtime the image entrypoint sources /root/.bashrc (conda init),
# so this build step must do the same.
RUN source /root/.bashrc \
    && benchmark_analyzer --version \
    && go version \
    && dda --version \
    && (command -v aws || test -x /pyenv/shims/aws) \
    && command -v hwinfo

WORKDIR /build
