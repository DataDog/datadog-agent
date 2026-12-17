#!/bin/bash
set -e

if [[ -z "${DD_INSIDE_CI}" ]]; then
    exit 0
fi

# shellcheck source=/dev/null # /common-root.sh, installed by the Dockerfile
. /common-root.sh

# Set a default config for CI environments
# Don't override $DD_CONF_DIR/datadog.yaml if it exists
if [[ ! -e "$DD_CONF_DIR/datadog.yaml" ]]; then
    ln -s  "$DD_CONF_DIR/datadog-ci.yaml" \
           "$DD_CONF_DIR/datadog.yaml"
fi

# Remove all default checks
find "$DD_CONF_DIR/conf.d/" -iname "*.yaml.default" -delete
