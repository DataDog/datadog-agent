#!/bin/bash

if [[ -z "${KUBERNETES}" ]]; then
    exit 0
fi

# shellcheck source=/dev/null # /common-root.sh, installed by the Dockerfile
. /common-root.sh

# Set a default config for Kubernetes if found
# Don't override $DD_CONF_DIR/datadog.yaml if it exists
if [[ ! -e "$DD_CONF_DIR/datadog.yaml" ]]; then
    ln -s "$DD_CONF_DIR/datadog-kubernetes.yaml" \
        "$DD_CONF_DIR/datadog.yaml"
fi

# The apiserver check requires leader election to be enabled
if [[ "$DD_LEADER_ELECTION" == "true" ]] && [[ ! -e "$DD_CONF_DIR/conf.d/kubernetes_apiserver.d/conf.yaml.default" ]]; then
    mv "$DD_CONF_DIR/conf.d/kubernetes_apiserver.d/conf.yaml.example" \
    "$DD_CONF_DIR/conf.d/kubernetes_apiserver.d/conf.yaml.default"
else
    echo "Disabling the apiserver check as leader election is disabled"
fi

