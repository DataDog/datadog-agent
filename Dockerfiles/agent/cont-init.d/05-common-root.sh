#!/bin/bash

# When DD_COMMON_ROOT is set, the Agent reads its configuration from $DD_COMMON_ROOT/etc
# (/opt/datadog-agent/etc when empty). Copy the configuration the image ships there, keeping any
# file the user mounted, before the next scripts complete it.
# shellcheck source=/dev/null # /common-root.sh, installed by the Dockerfile
. /common-root.sh
dd_seed_conf_dir
