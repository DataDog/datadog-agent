#!/bin/bash

# shellcheck source=/dev/null # /common-root.sh, installed by the Dockerfile
. /common-root.sh

# Set a fallback empty config with no AD
# Don't override $DD_CONF_DIR/datadog.yaml if it exists
if [[ ! -e "$DD_CONF_DIR/datadog.yaml" ]]; then
    touch  "$DD_CONF_DIR/datadog.yaml"
fi
