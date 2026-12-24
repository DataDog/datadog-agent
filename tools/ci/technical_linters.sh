#!/usr/bin/env bash
# Runs the one-line jobs from datadog-agent's .gitlab/build/lint/technical_linters.yml
# as actions of a single run_actions invocation, as a trial of consolidating
# them into one GitLab job. The actions are listed in technical_linters.textproto.
#
# Usage:
#   technical_linters.sh [run_actions flags...]
#
#   Any other flags (e.g. --serial, --noshow_errors_last) go to run_actions.
#
# Jobs left out, and why:
#   lint_licenses, check_modules_replace  need the go_deps / go_tools_deps
#                                         artifacts (.retrieve_linux_go_*deps)
#   validate_experiment_systemd_units,    only run on specific file changes
#   lint_releasenotes_rst,                (rules:), which needs the
#   lint_releasenotes_unique_ids,         changed-files selection we have
#   lint_rtloader                         not built yet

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
