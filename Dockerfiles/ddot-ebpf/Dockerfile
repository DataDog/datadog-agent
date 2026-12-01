ARG AGENT_BASE_IMAGE_TAG

# ------------------------------
# Build the Full Host Profiler
# ------------------------------
FROM $AGENT_BASE_IMAGE_TAG AS builder

# Set environment variables
ARG DD_GIT_COMMIT_SHA
ENV DEBIAN_FRONTEND=noninteractive

ENV PATH="/usr/local/go/bin:${PATH}"
ENV GOPATH=/go


# Set the working directory
WORKDIR /workspace
# Copy from the CI build context, no-op when doing a stand alone build
COPY host-profiler* /workspace

# Update and install necessary packages
RUN \
        apt-get update && \
        apt-get install -y --no-install-recommends libcap2-bin && \
        mkdir -p /workspace/datadog-agent/bin/host-profiler/dist && \
        cp /workspace/host-profiler /workspace/datadog-agent/bin/host-profiler/ && \
        cp /workspace/host-profiler-config.yaml /workspace/datadog-agent/bin/host-profiler/dist/host-profiler-config.yaml && \
        setcap cap_bpf,cap_perfmon,cap_sys_ptrace,cap_sys_resource,cap_dac_read_search,cap_syslog,cap_checkpoint_restore,cap_ipc_lock=ep \
          /workspace/datadog-agent/bin/host-profiler/host-profiler && \
        rm -rf /var/lib/apt/lists/* /var/cache/apt/archives/*

# ------------------------------
# Inject the full host profiler in the base image
# ------------------------------

FROM $AGENT_BASE_IMAGE_TAG AS release

LABEL org.opencontainers.image.title="DDOT Ebpf"
# Copy the built full host profiler from the builder stage
COPY --from=builder /workspace/datadog-agent/bin/host-profiler/host-profiler /opt/datadog-agent/embedded/bin/host-profiler
COPY --from=builder /workspace/datadog-agent/bin/host-profiler/dist/host-profiler-config.yaml /etc/datadog-agent/host-profiler-config.yaml
COPY seccomp-profile.json /etc/dd-host-profiler/seccomp.json
COPY logging-seccomp.json /etc/dd-host-profiler/logging-seccomp.json
# Find all directories and files in /etc with world-writable permissions and remove write permissions for group and others
RUN find /etc -type d,f -perm -o+w -print0 | xargs -r -0 chmod g-w,o-w
# Host profiler requires objcopy.
RUN apt-get update && \
    apt-get install -y --no-install-recommends binutils && \
    rm -rf /var/lib/apt/lists/* /var/cache/apt/archives/*
# backward-compatibility symlink as some existing Helm charts / operator may reference the old binary name
RUN ln -s /opt/datadog-agent/embedded/bin/host-profiler /opt/datadog-agent/embedded/bin/full-host-profiler

ENV PATH="/opt/datadog-agent/embedded/bin:${PATH}" \
    DOCKER_DD_AGENT=true

ENTRYPOINT ["host-profiler"]
CMD ["run", "--config", "/etc/datadog-agent/host-profiler-config.yaml"]
