#!/bin/sh

# Unless explicitly stated otherwise all files in this repository are licensed
# under the Apache License Version 2.0.
# This product includes software developed at Datadog (https://www.datadoghq.com/).
# Copyright 2016-present Datadog, Inc.

# The Agent directories, derived from DD_COMMON_ROOT the way pkg/util/defaultpaths does:
#
#   DD_COMMON_ROOT     DD_CONF_DIR          DD_LOG_DIR          DD_RUN_DIR
#   unset              /etc/datadog-agent   /var/log/datadog    /opt/datadog-agent/run
#   set but empty      /opt/datadog-agent/etc, /opt/datadog-agent/logs, /opt/datadog-agent/run
#   set to ROOT        ROOT/etc             ROOT/logs           ROOT/run
#
# Sourced, it sets DD_CONF_DIR, DD_LOG_DIR and DD_RUN_DIR as shell variables, without exporting
# them, and defines dd_seed_conf_dir. Run with conf, log or run, it prints that directory, for the
# execline run scripts that cannot source a file.

# shellcheck disable=SC2034 # The directories are for the scripts that source this file.
if [ -n "${DD_COMMON_ROOT+x}" ]; then
    dd_common_root=${DD_COMMON_ROOT:-/opt/datadog-agent}
    # filepath.Join drops trailing slashes, so a root of / gives /etc.
    while [ "${dd_common_root%/}" != "$dd_common_root" ]; do
        dd_common_root=${dd_common_root%/}
    done
    DD_CONF_DIR=$dd_common_root/etc
    DD_LOG_DIR=$dd_common_root/logs
    DD_RUN_DIR=$dd_common_root/run
    unset dd_common_root
else
    DD_CONF_DIR=/etc/datadog-agent
    DD_LOG_DIR=/var/log/datadog
    DD_RUN_DIR=/opt/datadog-agent/run
fi

# Copies the configuration the image ships in /etc/datadog-agent (or $1) to DD_CONF_DIR, so the
# Agent finds it under the common root. Files already in DD_CONF_DIR are kept, since the user may
# have mounted them. Does nothing when DD_COMMON_ROOT is unset. A file that cannot be written, for
# example in a read-only mount, only warns, so the rest of the configuration is still copied.
# The copy happens once per DD_CONF_DIR, like the image layer it replaces: a shipped file that a
# cont-init script removed must not come back when a persistent DD_CONF_DIR is reused.
dd_seed_conf_dir() {
    dd_seed_from=${1:-/etc/datadog-agent}
    if [ -z "${DD_COMMON_ROOT+x}" ] || [ "$DD_CONF_DIR" = "$dd_seed_from" ] || [ ! -d "$dd_seed_from" ] ||
        [ -e "$DD_CONF_DIR/.common-root-seeded" ]; then
        return 0
    fi
    mkdir -p "$DD_CONF_DIR" || return 1
    if [ ! -w "$DD_CONF_DIR" ]; then
        echo "error: DD_COMMON_ROOT is set but $DD_CONF_DIR is not writable" >&2
        return 1
    fi
    # --skip-old-files keeps existing files, and the owner and mode of existing directories (an
    # emptyDir mount point may belong to another user). -p keeps the shipped modes, such as the
    # group write bit for OpenShift random UIDs, when this runs as non-root.
    if ! tar -C "$dd_seed_from" -cf - . | tar -C "$DD_CONF_DIR" -xpf - --skip-old-files; then
        echo "warning: could not copy every file from $dd_seed_from to $DD_CONF_DIR" >&2
    fi
    touch "$DD_CONF_DIR/.common-root-seeded" || true
}

case "${0##*/}" in
common-root.sh)
    case "${1:-}" in
    conf) printf '%s\n' "$DD_CONF_DIR" ;;
    log) printf '%s\n' "$DD_LOG_DIR" ;;
    run) printf '%s\n' "$DD_RUN_DIR" ;;
    *)
        echo "usage: $0 conf|log|run" >&2
        exit 2
        ;;
    esac
    ;;
esac
