#!/usr/bin/env bash
# Buildbarn remote cache auto-selection for local (non-CI) developer builds.
#
# Sourced by tools/bazel. Defines _remote_cache_config, which echoes
# `--config=cache` when the remote cache should be enabled, or nothing.
#
# Policy is controlled by DD_BAZEL_REMOTE_CACHE:
#   auto (default) - enable only when the frontend is reachable and a token
#                    source is available (env token or vault CLI on the host).
#   on             - always enable; a failing credential helper aborts the build.
#   off            - never enable (disk cache stays active).
#
# CI selects its own endpoint in tools/bazel and never sources this logic.

_buildbarn_host=buildbarn-frontend-datadog-agent-cdc.us1.ddbuild.io
# Repo root: this file lives at <root>/bazel/tools/remote-cache-select.sh.
_repo_root=$(CDPATH='' cd -- "$(dirname -- "${BASH_SOURCE[0]}")/../.." 2>/dev/null && pwd) || _repo_root=""

# Container detection, factored out so tests can override it deterministically.
_in_container() {
  [ -e /.dockerenv ] || [ -e /run/.containerenv ]
}

# True when an rc file opts out of the remote cache. The wrapper injects
# --config=cache on the command line, which would otherwise beat an rc-level
# --config=no-remote-cache (Bazel applies command-line options after rc ones).
_rc_opts_out() {
  local rc
  for rc in "${_repo_root:+$_repo_root/user.bazelrc}" "${HOME:+$HOME/.bazelrc}"; do
    [ -n "$rc" ] && [ -f "$rc" ] || continue
    # First non-blank char must not be '#' (skip comments), then an opt-out token.
    grep -Eq '^[[:space:]]*[^#[:space:]].*(--config=no-remote-cache|--remote_cache=[[:space:]]*$)' "$rc" && return 0
  done
  return 1
}

# shellcheck source=bazel/tools/probe.sh
. "${BASH_SOURCE[0]%/*}/probe.sh"

# A positive result is sticky (losing access is almost always a global outage,
# which --remote_local_fallback already tolerates). A negative result is only
# cached for 60s so a VPN reconnect is picked up quickly.
_remote_cache_reachable() {
  _host_reachable remote-cache "$_buildbarn_host" forever 60
}

# True when Vault can mint a Buildbarn token without a browser. `token lookup`
# is not enough: a valid token may lack access to this path, and the credential
# helper would then fall through to an interactive login. The token itself is
# discarded; Bazel mints its own.
_buildbarn_token_readable() {
  command -v vault >/dev/null 2>&1 || return 1
  VAULT_CLIENT_TIMEOUT=5 vault read \
    -address="${VAULT_ADDR:-https://vault.us1.ddbuild.io}" \
    -field=token identity/oidc/token/buildbarn >/dev/null 2>&1
}

_remote_cache_eligible() {
  local have_token=false
  [ -n "${BUILDBARN_ID_TOKEN-}" ] && have_token=true

  if _in_container; then
    # A container may not reach a browser for Vault login: require a token or an existing session.
    if [ "$have_token" != true ] && ! _buildbarn_token_readable; then
      >&2 echo "💡 Bazel remote cache skipped: no Buildbarn token or Vault session in this container. In a Datadog workspace, run 'ddtool auth login --datacenter us1.ddbuild.io'. Otherwise log in on the host, mint a token, and inject it, e.g.:"
      # Sample commands are quoted so the workspace shell prints them unchanged.
      # shellcheck disable=SC2016,SC1003
      {
        >&2 echo '    export VAULT_ADDR=https://vault.us1.ddbuild.io'
        >&2 echo '    export BUILDBARN_ID_TOKEN="$('
        >&2 echo '      vault read -address="$VAULT_ADDR" -field=token identity/oidc/token/buildbarn \'
        >&2 echo '      || { vault login -address="$VAULT_ADDR" -method=oidc \'
        >&2 echo '           && vault read -address="$VAULT_ADDR" -field=token identity/oidc/token/buildbarn; }'
        >&2 echo '    )"'
        >&2 echo "    docker exec -e BUILDBARN_ID_TOKEN -it <container> ..."
      }
      return 1
    fi
  elif [ "$have_token" != true ] && ! command -v vault >/dev/null 2>&1; then
    return 1
  fi
  _remote_cache_reachable
}

_remote_cache_config() {
  # An explicit cache config on the command line, or an rc-file opt-out, wins.
  case " $* " in
    *" --config=cache "* | *" --config=cache:"* | *" --config=no-remote-cache "*) return ;;
  esac
  _rc_opts_out && return
  case "${DD_BAZEL_REMOTE_CACHE:-auto}" in
    off) ;;
    on) echo --config=cache ;;
    auto) _remote_cache_eligible && echo --config=cache ;;
    *) >&2 echo "🔴 Unknown DD_BAZEL_REMOTE_CACHE='${DD_BAZEL_REMOTE_CACHE-}', expected auto|on|off" ;;
  esac
}
