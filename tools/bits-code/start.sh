#!/bin/bash
# Run once the session's container-development skill and public CAs are available.
set -euo pipefail
helper=${1:?Pass the absolute path to scripts/prepare_trust.py from the container-development skill}
if [[ ! ${BASH_SOURCE[0]} -ef tools/bits-code/start.sh ]]; then
    echo "Run this script from the Agent checkout root." >&2
    exit 1
fi
bash tools/bits-code/setup.sh --check
trust="$(dirname "$DDA_CONFIG")/trust"
# The helper publishes atomically and refuses to replace a directory that may be mounted.
if [[ ! -e "$trust" && ! -L "$trust" ]]; then
    python3 "$helper" "$trust" --java
elif [[ ! -d "$trust" || -L "$trust" || ! -s "$trust/java-cacerts" ]] ||
    ! cmp -s "$trust/sandbox-proxy-ca.crt" /usr/local/share/ca-certificates/sandbox-proxy-ca.crt; then
    echo "Trust is incomplete or stale. Choose a fresh DDA_CONFIG directory and repeat setup." >&2
    exit 1
fi
# An explicit option makes DDA reject an existing container with saved settings.
dda env dev start --headless
