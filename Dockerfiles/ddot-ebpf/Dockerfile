ARG AGENT_BASE_IMAGE_TAG

# ------------------------------
# Inject the full host profiler in the base image
# ------------------------------

FROM $AGENT_BASE_IMAGE_TAG AS release

LABEL org.opencontainers.image.title="DDOT Ebpf"

COPY host-profiler-config.yaml /etc/datadog-agent/host-profiler-config.yaml
COPY seccomp-profile.json /etc/dd-host-profiler/seccomp.json
COPY logging-seccomp.json /etc/dd-host-profiler/logging-seccomp.json

# Find all directories and files in /etc with world-writable permissions and remove write permissions for group and others
RUN find /etc -type d,f -perm -o+w -print0 | xargs -r -0 chmod g-w,o-w

# Install objcopy (binutils) and apply file capabilities to host-profiler in a single layer.
# Bind-mounting the binary avoids an overlayfs copy-up when setcap writes xattrs.
# Backward-compatibility symlink is kept for Helm charts / operator referencing the old binary name.
RUN --mount=type=bind,source=host-profiler,target=/tmp/host-profiler \
    apt-get update && \
    DEBIAN_FRONTEND=noninteractive apt-get install -y --no-install-recommends binutils libcap2-bin && \
    install -D -m 0755 /tmp/host-profiler /opt/datadog-agent/embedded/bin/host-profiler && \
    setcap cap_bpf,cap_perfmon,cap_sys_ptrace,cap_sys_resource,cap_dac_read_search,cap_syslog,cap_checkpoint_restore,cap_ipc_lock=ep \
      /opt/datadog-agent/embedded/bin/host-profiler && \
    ln -s /opt/datadog-agent/embedded/bin/host-profiler /opt/datadog-agent/embedded/bin/full-host-profiler && \
    DEBIAN_FRONTEND=noninteractive apt-get purge -y libcap2-bin && \
    rm -rf /var/lib/apt/lists/* /var/cache/apt/archives/*

ENV PATH="/opt/datadog-agent/embedded/bin:${PATH}" \
    DOCKER_DD_AGENT=true

ENTRYPOINT ["host-profiler"]
CMD ["run", "--config", "/etc/datadog-agent/host-profiler-config.yaml"]
