#!/usr/bin/env bash
# Runs the small lint jobs for datadog-agent as a single job.
#
# Usage:
#   technical_linters.sh [run_actions flags...]
#
#   Any other flags (e.g. --serial, --noshow_errors_last) go to run_actions.
#

set -ue

script_dir="$(cd "$(dirname "${BASH_SOURCE[0]}")" && pwd)"
repo=$(cd "${script_dir}/../../" ; /bin/pwd)
runner_dir=/tmp
passthrough=()

while [[ $# -gt 0 ]]; do
  case "$1" in
    *) passthrough+=("$1"); shift ;;
  esac
done

# Install the runner, then execute it as a distinct step.
# bazel run @better_gitlab//run_actions must not be used because the
# individual actions might use bazel, and thus recurse.
bazel run --noshow_progress @better_gitlab//run_actions:run_actions_install -- --destdir="$runner_dir"
run_actions="${runner_dir}/run_actions.pyz"

# The actions, named after the former GitLab jobs, are in technical_linters.textproto.
"${run_actions}" --actions_file="${script_dir}/technical_linters.textproto" \
  "${passthrough[@]+"${passthrough[@]}"}"
