ARG CI_IMAGE_LINUX=v162717411-ea3553dc
FROM registry.ddbuild.io/images/benchmarking-platform-tools-ubuntu:latest AS bp-tools
FROM registry.ddbuild.io/ci/datadog-agent-buildimages/linux:${CI_IMAGE_LINUX}

SHELL ["/bin/bash", "-c"]

ENV DEBIAN_FRONTEND=noninteractive
ENV PYENV_ROOT="/pyenv"
# Keep buildimage python ahead of /pyenv; bp-analyzer's venv references /pyenv directly.
ENV PATH="/app/bp-analyzer/cli:/app/benchmark-analyzer:$PATH"

COPY --from=bp-tools /pyenv /pyenv
COPY --from=bp-tools /app/bp-analyzer /app/bp-analyzer
COPY --from=bp-tools /app/benchmark-analyzer /app/benchmark-analyzer

RUN apt-get update && apt-get install --no-install-recommends -y \
    hwinfo jq procps util-linux \
    && apt-get clean && rm -rf /var/lib/apt/lists/*

# Source .bashrc to initialize conda so dda resolves during build.
RUN source /root/.bashrc \
    && benchmark_analyzer --version \
    && go version \
    && dda --version \
    && (command -v aws || test -x /pyenv/shims/aws) \
    && command -v hwinfo

WORKDIR /build
