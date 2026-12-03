#!/usr/bin/env bash

set -euo pipefail

export RUNFILES_DIR="${RUNFILES_DIR:-${PWD%/*}}"
cd "$BUILD_WORKING_DIRECTORY"
GOROOT="$OLDPWD/{{goroot}}" GOTOOLCHAIN=local PATH="$OLDPWD/{{go_dir}}:$PATH" exec "$OLDPWD/{{tool}}" "$@"
