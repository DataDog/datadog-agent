#!/bin/bash
# Run in the Bits Code repository setup phase, from the checkout root.
set -euo pipefail

# Session startup checks the same pin, tool and configuration without installing anything.
case "$*" in
    "") mode=setup ;;
    --check) mode=check ;;
    *) echo "Usage: bash tools/bits-code/setup.sh [--check]" >&2; exit 1 ;;
esac

if [[ ${DDA_INTERACTIVE:-} != 0 || ${DDA_TELEMETRY_ENABLED:-} != 0 || ${DDA_CONFIG:-} != /* ]]; then
    echo "Configure DDA_INTERACTIVE=0, DDA_TELEMETRY_ENABLED=0 and an absolute sandbox DDA_CONFIG path in Bits Code." >&2
    exit 1
fi

: "${DOCKER_HOST:?Enable container support for this Bits Code environment}"

# The two Linux images are published by the same pipeline. Use the Agent's
# pinned build and the DDA version recorded in that image.
tag=$(awk '$1 == "CI_IMAGE_LINUX:" {print $2}' .gitlab-ci.yml)
[[ $tag =~ ^v[0-9]+-[0-9a-f]+$ ]] || { echo "Invalid CI_IMAGE_LINUX pin: $tag" >&2; exit 1; }
image="registry.datadoghq.com/agent-dev-env-linux:bits-code-$tag"
if [[ $mode == setup ]]; then
    # The managed container API can still be starting when repository setup runs.
    for ((attempt = 0; attempt < 30; attempt++)); do
        if docker version >/dev/null 2>&1; then
            break
        fi
        sleep 1
    done
    docker pull "$image"
fi
version=$(docker image inspect --format '{{index .Config.Labels "dda_version"}}' "$image")
[[ $version =~ ^v[0-9]+\.[0-9]+\.[0-9]+$ ]] || { echo "Missing DDA release label on $image" >&2; exit 1; }
if [[ $mode == setup ]]; then
    uv tool install --python 3.12 "dda==${version#v}"
fi

# Older releases start telemetry even for nested --help. Inspect the installed
# tool before running the CLI or replacing any existing configuration.
tool="$(uv tool dir)/dda"
if [[ ! $(command -v dda) -ef "$tool/bin/dda" ]]; then
    echo "The pinned DDA installed by uv must be first on PATH." >&2
    exit 1
fi
"$tool/bin/python" -I - "$image" "${version#v}" "$mode" <<'PY'
import json
import os
import sys
from importlib.metadata import version
from pathlib import Path

from dda.config.constants import AppEnvVars
from dda.env.dev.types.linux_container import LinuxContainerConfig

image, pin, mode = sys.argv[1:]
if version("dda") != pin:
    sys.exit(f"The installed DDA must match the image's DDA version {pin}. Repeat repository setup.")
if getattr(AppEnvVars, "TELEMETRY_ENABLED", None) != "DDA_TELEMETRY_ENABLED" or not hasattr(LinuxContainerConfig, "headless"):
    sys.exit("The pinned DDA must support DDA_TELEMETRY_ENABLED and headless Linux containers.")

config = Path(os.environ["DDA_CONFIG"])
trust = config.parent / "trust"
expected = f"""[update]
mode = "off"

[envs.linux-container]
headless = true
shell = "bash"
image = {json.dumps(image)}
no_pull = true
repos = [{json.dumps(Path.cwd().name)}]
extra_mount_specs = [{json.dumps(f"type=bind,src={trust},dst=/run/codegen-trust,readonly")}]
"""
if mode == "check":
    if not config.is_file() or config.read_text(encoding="utf-8") != expected:
        sys.exit("Missing or changed Bits Code configuration. Repeat repository setup.")
else:
    config.parent.mkdir(parents=True, exist_ok=True)
    config.write_text(expected, encoding="utf-8")
PY

# Keep authenticated Git on the host. Tags alone cannot bridge a shallow boundary.
if [[ $mode == setup ]]; then
    git fetch --no-tags origin 'refs/tags/7.*:refs/tags/7.*'
    if ! git describe --tags --match '7.*' --candidates=50 >/dev/null 2>&1 && [[ $(git rev-parse --is-shallow-repository) == true ]]; then
        git fetch --unshallow --no-tags origin
    fi
fi
git describe --tags --match '7.*' --candidates=50 || {
    echo "No reachable Agent release tag. Fetch the missing history on the sandbox host." >&2
    exit 1
}
