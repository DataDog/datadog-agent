#!/usr/bin/env bash

# Quick exit unless ECS managed instances are explicitly enabled
if [[ "${ECS_MANAGED_INSTANCES:-}" != "true" ]]; then
    exit 0
fi

# Require DD_ECS_DEPLOY_MODE=sidecar
if [[ "${DD_ECS_DEPLOYMENT_MODE:-}" != "sidecar" ]]; then
  exit 0
fi

# shellcheck source=/dev/null # /common-root.sh, installed by the Dockerfile
. /common-root.sh

# Set a default config for ECS Managed Instances if found
# Don't override $DD_CONF_DIR/datadog.yaml if it exists
if [[ ! -e "$DD_CONF_DIR/datadog.yaml" ]]; then
    ln -s datadog-ecs.yaml "$DD_CONF_DIR/datadog.yaml"
fi

# Remove all default checks
find "$DD_CONF_DIR/conf.d" -iname '*.yaml.default' -print0 | \
    xargs -0 -r grep -LZ ad_identifiers | \
    xargs -0 -r rm -f
