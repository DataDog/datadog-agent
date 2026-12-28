ARG BASE_IMAGE_DD_VERSION=latest
FROM registry.datadoghq.com/agent:$BASE_IMAGE_DD_VERSION AS baseimage

FROM baseimage

# copy otel requirements
COPY otel-agent /opt/datadog-agent/embedded/bin/
COPY otel-config.yaml /etc/datadog-agent/otel-config.yaml

COPY s6-services/otel /etc/services.d/otel

# Update entrypoints and what not
COPY entrypoint.d /opt/entrypoints
RUN chmod 755 -R /opt/entrypoints \
  && chown dd-agent:root /etc/datadog-agent/otel-config.yaml \
  && rm -rf /var/run && mkdir -p /var/run/s6 && mkdir -p /var/run/datadog && mkdir -p /opt/datadog-agent/run \
  && mkdir -p /var/run/datadog-procmgrd && mkdir -p /var/run/datadog-procmgr-staging && chown root:root /var/run/datadog-procmgr-staging && chmod 01777 /var/run/datadog-procmgr-staging \
  && chown -R dd-agent:root /etc/datadog-agent/ /etc/s6/ /var/run/s6/ /var/log/datadog/ /var/run/datadog/ /var/run/datadog-procmgrd/ /opt/datadog-agent/run \
  && chmod g+r,g+w,g+X -R /etc/datadog-agent/ /etc/s6/ /var/run/s6/ /var/log/datadog/ /var/run/datadog/ /var/run/datadog-procmgrd/ /opt/datadog-agent/run

# Restrict built-in Rust shared-library checks to root and the root group (no-op when none are present).
# Group-readable so init containers can copy them on OpenShift, where containers run with a
# random UID in the root group (same reasoning as the private-action-runner config in the base image).
RUN find /etc/datadog-agent/checks.d -name 'libdatadog-agent-*.so' -exec chmod 0550 {} \;
