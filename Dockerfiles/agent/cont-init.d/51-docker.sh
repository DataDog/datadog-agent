#!/bin/bash
#
# We enable docker if either:
#   - we detect the DOCKER_HOST envvar, overriding the default socket location
#     (in that case, we trust the user wants docker integration and don't check existence)
#   - we find the docker socket at it's default location

if [[ -z "${DOCKER_HOST}" && ! -S /var/run/docker.sock ]]; then
    exit 0
fi

# shellcheck source=/dev/null # /common-root.sh, installed by the Dockerfile
. /common-root.sh

# Set a config for vanilla Docker if no orchestrator was detected
# by the 50-* scripts
# Don't override $DD_CONF_DIR/datadog.yaml if it exists
if [[ ! -e "$DD_CONF_DIR/datadog.yaml" ]]; then
    ln -s  "$DD_CONF_DIR/datadog-docker.yaml" \
           "$DD_CONF_DIR/datadog.yaml"
fi
