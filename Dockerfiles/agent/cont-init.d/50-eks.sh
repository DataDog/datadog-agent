#!/bin/bash

if [[ -z "${DD_EKS_FARGATE}" ]]; then
    exit 0
fi

# shellcheck source=/dev/null # /common-root.sh, installed by the Dockerfile
. /common-root.sh

# Set a default config for EKS Fargate if found
# Don't override $DD_CONF_DIR/datadog.yaml if it exists
if [[ ! -e "$DD_CONF_DIR/datadog.yaml" ]]; then
    ln -s  "$DD_CONF_DIR/datadog-kubernetes.yaml" \
           "$DD_CONF_DIR/datadog.yaml"
fi

# Remove all default checks & enable kubelet check
if [[ ! -e "$DD_CONF_DIR/conf.d/kubelet.d/conf.yaml.default" ]]; then
    find "$DD_CONF_DIR/conf.d/" -iname "*.yaml.default" -delete
    mv "$DD_CONF_DIR/conf.d/kubelet.d/conf.yaml.example" \
     "$DD_CONF_DIR/conf.d/kubelet.d/conf.yaml.default"
fi

# Enable eks_fargate check
if [[ ! -e "$DD_CONF_DIR/conf.d/eks_fargate.d/conf.yaml.default" ]]; then
    mv "$DD_CONF_DIR/conf.d/eks_fargate.d/conf.yaml.example" \
     "$DD_CONF_DIR/conf.d/eks_fargate.d/conf.yaml.default"
fi
