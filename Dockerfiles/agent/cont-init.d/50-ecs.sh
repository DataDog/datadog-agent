#!/bin/bash

if [[ -z "${ECS_FARGATE}" ]]; then
    exit 0
fi

# shellcheck source=/dev/null # /common-root.sh, installed by the Dockerfile
. /common-root.sh

# Set a default config for ECS Fargate if found
# Don't override $DD_CONF_DIR/datadog.yaml if it exists
if [[ ! -e "$DD_CONF_DIR/datadog.yaml" ]]; then
    ln -s  "$DD_CONF_DIR/datadog-ecs.yaml" \
           "$DD_CONF_DIR/datadog.yaml"
fi

# Remove all default checks, AD will automatically enable fargate check
find "$DD_CONF_DIR/conf.d/" -iname "*.yaml.default" -print0 | xargs -0 -r grep -LZ 'ad_identifiers' | xargs -0 -r rm -f
