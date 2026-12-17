#!/bin/bash

# shellcheck source=/dev/null # /common-root.sh, installed by the Dockerfile
. /common-root.sh

# Disable the host network check if /host/proc is not mounted
if [[ ! -d /host/proc ]]; then
    rm -f "$DD_CONF_DIR/conf.d/network.d/conf.yaml.default"
fi
