#!/bin/sh

# shellcheck source=/dev/null # /common-root.sh, installed by the Dockerfile
. /common-root.sh

mkdir -p "$DD_LOG_DIR" 2>/dev/null || true
echo "$1" | s6-tai64n | s6-tai64nlocal >> "$DD_LOG_DIR/init.log"
echo "$1"
