#!/usr/bin/env bash
# ADMS dependency mirror auto-selection for local (non-CI) developer builds.
#
# Defines _adms_config, which echoes `--config=adms` when Bazel downloads
# should go through the Datadog internal mirror, or nothing.
#
# Policy is controlled by DD_BAZEL_ADMS:
#   auto (default) - enable only when the mirror is reachable.
#   on             - always enable.
#   off            - never enable.

_adms_host=depot-read-api-bzl.us1.ddbuild.io
_adms_repo_root=$(CDPATH='' cd -- "${BASH_SOURCE[0]%/*}/../.." 2>/dev/null && pwd) || _adms_repo_root=""

# shellcheck source=bazel/tools/probe.sh
. "${BASH_SOURCE[0]%/*}/probe.sh"

# True when an rc file sets its own downloader config. The wrapper injects
# --config=adms on the command line, which would otherwise beat it. Only lines
# for a plain command count: a named config (`common:foo`) applies only when
# selected, and anything after `#` is a comment.
_adms_rc_opts_out() {
  local rc
  for rc in "${_adms_repo_root:+$_adms_repo_root/user.bazelrc}" "${HOME:+$HOME/.bazelrc}"; do
    [ -n "$rc" ] && [ -f "$rc" ] || continue
    grep -Eq '^[[:space:]]*[a-z-]+[[:space:]]+([^#]*[[:space:]])?--downloader_config([=[:space:]]|$)' "$rc" && return 0
  done
  return 1
}

# The mirror blocks every other host, so a wrong positive result breaks all
# downloads: require a non-error response for a path it serves, and only cache
# it for 60s. A negative result is cached for 10min since downloading from
# upstream works anyway.
_adms_reachable() {
  _host_reachable adms "$_adms_host" 60 600 bcr.bazel.build/bazel_registry.json fail
}

_adms_config() {
  # An explicit downloader config on the command line, or in an rc file, wins.
  case " $* " in
    *" --config=adms "* | *" --downloader_config"*) return ;;
  esac
  _adms_rc_opts_out && return
  case "${DD_BAZEL_ADMS:-auto}" in
    off) ;;
    on) echo --config=adms ;;
    auto) _adms_reachable && echo --config=adms ;;
    *) >&2 echo "🔴 Unknown DD_BAZEL_ADMS='${DD_BAZEL_ADMS-}', expected auto|on|off" ;;
  esac
}
