#!/bin/bash

# shellcheck source=/dev/null # /common-root.sh, installed by the Dockerfile
. /common-root.sh

# Copy the custom checks and confs in the $DD_CONF_DIR folder
find -L /conf.d -name '*.yaml' -exec cp --parents -fv {} "$DD_CONF_DIR/" \;
find -L /checks.d -name '*.py' -exec cp --parents -fv {} "$DD_CONF_DIR/" \;
