#!/usr/bin/env bash
# Cached HTTPS reachability probes for local (non-CI) developer builds.
#
# Defines _host_reachable, which returns 0 when a host answers over HTTPS.

_file_age_secs() {
  local f="${1-}" mtime now
  # GNU/BusyBox stat first (-c %Y), then BSD/macOS (-f %m). Coerce any
  # non-numeric output (e.g. BusyBox printing default human output) to 0 so
  # the arithmetic below stays safe under `set -u`.
  mtime=$(stat -c %Y "$f" 2>/dev/null || stat -f %m "$f" 2>/dev/null || echo 0)
  case "$mtime" in
    '' | *[!0-9]*) mtime=0 ;;
  esac
  now=$(date +%s)
  echo $(( now - mtime ))
}

# Probe cache lives in a per-user tmp dir so it naturally resets on reboot.
# Usage: _probe_file <name> <host>
_probe_file() {
  local uid d
  uid=$(id -u 2>/dev/null || echo 0)
  d="${TMPDIR:-/tmp}/datadog-agent-$uid"
  mkdir -p "$d" 2>/dev/null && chmod 700 "$d" 2>/dev/null || :
  echo "$d/$1-probe-$2"
}

# Usage: _host_reachable <name> <host> <ok_ttl> <no_ttl> [<path> [fail]]
# Probes https://<host>/<path>. Any HTTPS response counts as reachable, or only
# a non-error one (below 400) when `fail` is given; a connection/TLS failure
# always counts as unreachable. A cached result is reused while younger than its
# TTL in seconds, or until the next tmp reset when the TTL is `forever`.
_host_reachable() {
  local name=$1 host=$2 ok_ttl=$3 no_ttl=$4 path=${5-} fail=${6:+--fail} probe result ttl
  probe=$(_probe_file "$name" "$host")
  if [ -f "$probe" ]; then
    result=$(cat "$probe" 2>/dev/null || echo)
    case "$result" in
      ok) ttl=$ok_ttl ;;
      no) ttl=$no_ttl ;;
      *) ttl=0 ;;
    esac
    if [ "$ttl" = forever ] || [ "$(_file_age_secs "$probe")" -lt "$ttl" ]; then
      [ "$result" = ok ]
      return
    fi
  fi
  # shellcheck disable=SC2086 # $fail is empty or a single word
  if curl --silent $fail --output /dev/null --connect-timeout 2 --max-time 4 "https://$host/$path" 2>/dev/null; then
    echo ok >"$probe"
    return 0
  fi
  echo no >"$probe"
  return 1
}
