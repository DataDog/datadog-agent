#!/bin/bash

# Unless explicitly stated otherwise all files in this repository are licensed
# under the Apache License Version 2.0.
# This product includes software developed at Datadog (https://www.datadoghq.com/).
# Copyright 2016-present Datadog, Inc.


##### Core config #####

if [[ -z "$DD_API_KEY" ]] && [[ -z "$DD_DELEGATED_AUTH_ORG_UUID" ]]; then
    echo "You must set either a DD_API_KEY or DD_DELEGATED_AUTH_ORG_UUID environment variable to run the Datadog Cluster Agent container"
    exit 1
fi

##### Config directory #####
# Follows DD_COMMON_ROOT like pkg/util/defaultpaths: unset keeps /etc/datadog-agent, an empty
# value means /opt/datadog-agent/etc, any other value ROOT means ROOT/etc. Same mapping as
# Dockerfiles/agent/common-root.sh.
DD_CONF_DIR=/etc/datadog-agent
if [[ -n "${DD_COMMON_ROOT+x}" ]]; then
    dd_common_root=${DD_COMMON_ROOT:-/opt/datadog-agent}
    while [[ "$dd_common_root" == */ ]]; do
        dd_common_root=${dd_common_root%/}
    done
    DD_CONF_DIR=$dd_common_root/etc
    unset dd_common_root
    # Copy the configuration the image ships, once per shipped configuration (see dd_seed_conf_dir
    # in Dockerfiles/agent/common-root.sh), keeping any file already there (the user may have
    # mounted it). A file that cannot be written, for example in a read-only mount, only warns.
    dd_seed_stamp=$(cd /etc/datadog-agent && find . -type f -exec cksum {} + 2>/dev/null | sort | cksum)
    if [[ "$(cat "$DD_CONF_DIR/.common-root-seeded" 2>/dev/null)" != "$dd_seed_stamp" ]]; then
        mkdir -p "$DD_CONF_DIR"
        if [[ ! -w "$DD_CONF_DIR" ]]; then
            echo "DD_COMMON_ROOT is set but $DD_CONF_DIR is not writable"
            exit 1
        fi
        if ! tar -C /etc/datadog-agent -cf - . | tar -C "$DD_CONF_DIR" -xpf - --skip-old-files; then
            echo "warning: could not copy every file from /etc/datadog-agent to $DD_CONF_DIR" >&2
        fi
        printf '%s\n' "$dd_seed_stamp" >"$DD_CONF_DIR/.common-root-seeded" || true
    fi
fi

##### Copy the custom confs removing any ".." folder in the paths #####
find /conf.d -name '*.yaml' -o -name '*.yaml.default' | sed -E "s#/\.\.[^/]+##" | xargs -I{} cp --parents -fv {} "$DD_CONF_DIR/"

##### Starting up #####
export PATH="/opt/datadog-agent/bin/datadog-cluster-agent/:/opt/datadog-agent/embedded/bin/":$PATH

exec "$@"
