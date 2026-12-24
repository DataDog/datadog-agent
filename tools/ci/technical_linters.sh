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
runner_target="@better_gitlab//run_actions:run_actions"
passthrough=()

while [[ $# -gt 0 ]]; do
  case "$1" in
    *) passthrough+=("$1"); shift ;;
  esac
done

# We need to build and execute the runner as distinct steps.
# bazel run @better_gitlab//run_actions must not be used because the
# individual actions might use bazel, and thus recurse.
bazel build --noshow_progress "$runner_target"
# We could probably replace this with a genrule that copies the file out
# to /tmp directly, perhap pkg_install.
runner=$(bazel info bazel-bin)/external/+http_archive+better_gitlab/run_actions/run_actions.pyz
tmp_runner=/tmp/$(basename $runner)
/bin/rm -f $tmp_runner
cp $runner $tmp_runner
run_actions=$tmp_runner

# The actions, named after the former GitLab jobs, are in technical_linters.textproto.
"${run_actions}" --actions_file="${script_dir}/technical_linters.textproto" \
  "${passthrough[@]+"${passthrough[@]}"}"
