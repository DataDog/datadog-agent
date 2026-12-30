#!/usr/bin/env bash
# Sign a pushed OCI image digest with ddsign and, when it is a multi-arch index,
# sign every runnable per-arch child manifest (required by artifact-gateway).
set -euo pipefail

if [ "$#" -ne 1 ]; then
    echo "usage: $0 <repo>@sha256:<digest>" >&2
    exit 2
fi

ref="$1"
if [[ ! "${ref}" =~ ^[^@]+@sha256:[0-9a-f]{64}$ ]]; then
    echo "invalid pushed digest ref: ${ref}" >&2
    exit 1
fi

repo="${ref%@*}"

fetch_manifest() {
    if [ -n "${CRANE_BIN:-}" ]; then
        "${CRANE_BIN}" manifest "$1"
    else
        bazel run //:crane -- manifest "$1"
    fi
}

ddsign sign "${ref}"

manifest="$(fetch_manifest "${ref}")"
children="$(jq -r '
    if has("manifests") then
        [.manifests[] | select((.platform.architecture // "") != "unknown") | .digest]
        | if length == 0 then error("no runnable child manifests") else .[] end
    elif has("config") then
        empty
    else
        error("unexpected manifest JSON")
    end
' <<< "${manifest}")"

if [ -n "${children}" ]; then
    while IFS= read -r child; do
        if [[ ! "${child}" =~ ^sha256:[0-9a-f]{64}$ ]]; then
            echo "invalid child digest: ${child}" >&2
            exit 1
        fi
        ddsign sign "${repo}@${child}"
    done <<< "${children}"
fi
