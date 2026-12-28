#!/usr/bin/ksh
#
# aixwatch - paging-space guard + sshd keep-alive for the AIX CI runner.
#
# Deployed to /usr/local/sbin/aixwatch by setup-host.sh, started by init
# via inittab respawn (init is never taken down by the paging-space killer).
#
# Preempts CI work before the kernel's PGSP_KILL phase SIGKILLs whatever
# page-faults (sshd, srcmstr, cron, ...): SIGTERM at vmo npswarn, SIGKILL
# one heartbeat later if the dip persists, SIGKILL immediately below
# 2 x npskill. Also startsrc's sshd when its SRC subsystem is not active.
#
# Env knobs:
#   AIXWATCH_DRYRUN=1    log what would be killed, kill nothing
#   AIXWATCH_SESSION_PATTERN / AIXWATCH_ORPHAN_PATTERN   victim patterns
#   AIXWATCH_WARN_PAGES / AIXWATCH_KILL_PAGES / AIXWATCH_FORCE_PAGES
#   AIXWATCH_LOG         log file

PATH=/usr/sbin:/usr/bin:/opt/freeware/bin
export PATH

LOG=${AIXWATCH_LOG:-/var/adm/aixwatch.log}
DRYRUN=${AIXWATCH_DRYRUN:-0}
# The two patterns are the only site-specific knowledge; keep them in sync
# with the CI tooling.
SESSION_PATTERN=${AIXWATCH_SESSION_PATTERN:-"bash /tmp/aix_run_cmd_"}
ORPHAN_PATTERN=${AIXWATCH_ORPHAN_PATTERN:-"/opt/dd-build"}

# Heartbeat interval; also the grace between SIGTERM and SIGKILL.
HEARTBEAT=30

# Lifecycle events at syslog notice, preemptions and degradations at warning.
log()  { _emit daemon.notice  "$*"; }
warn() { _emit daemon.warning "$*"; }

_emit() {
    # Rotate at ~1 MiB so a wedged reader cannot grow the log forever.
    [ -f "$LOG" ] && [ "$(wc -c <"$LOG")" -gt 1048576 ] && mv "$LOG" "$LOG.old"
    echo "$(date '+%Y-%m-%dT%H:%M:%S') $2" >>"$LOG"
    logger -p "$1" "aixwatch: $2" 2>/dev/null
}

# Kernel thresholds in 4K pages, from vmo: SIGDANGER at npswarn, the
# kernel's SIGKILL phase at npskill.
WARN=${AIXWATCH_WARN_PAGES:-$(vmo -o npswarn 2>/dev/null | awk '/npswarn/ {print $NF}')}
KILL=${AIXWATCH_KILL_PAGES:-$(vmo -o npskill 2>/dev/null | awk '/npskill/ {print $NF}')}
WARN=${WARN:-36864}
KILL=${KILL:-9216}
FORCE=${AIXWATCH_FORCE_PAGES:-$((KILL * 2))}
# Clamp FORCE strictly between KILL and WARN (the default 2x KILL exceeds
# WARN on tuned hosts); never below KILL, where the kernel kills first.
if [ "$FORCE" -ge "$WARN" ]; then
    _gap=$((WARN - KILL))
    if [ "$_gap" -gt 1 ]; then
        FORCE=$((KILL + _gap / 2))
    else
        FORCE=$((KILL + KILL / 8 + 1))
    fi
    warn "force threshold out of order (kill=$KILL, warn=$WARN) - set to $FORCE"
fi

# SIGDANGER is broadcast at npswarn; the trap wakes the idle loop and
# exempts this process from the kernel's SIGKILL phase (low_ps_handling=1).
DANGER_TRIP=0
trap 'DANGER_TRIP=1' DANGER

free_ps_pages() {
    svmon -G | awk '$1 == "pg" && $2 == "space" {print $3 - $4}'
}

ensure_sshd() {
    # An unreadable lssrc (dead srcmstr) must not read as healthy.
    _status=$(lssrc -s sshd 2>/dev/null | awk 'NR == 2 {print $NF}')
    if [ "$_status" != "active" ]; then
        if [ "$DRYRUN" = 1 ]; then
            warn "sshd not active (status: ${_status:-unreadable}) - dryrun: would run startsrc -s sshd"
        else
            warn "sshd not active (status: ${_status:-unreadable}) - running startsrc -s sshd"
            startsrc -s sshd
        fi
    fi
}

# Kill CI sessions by process group (a session shares one group), plus
# orphans matching the build tree. Never fork svmon on this path.
preempt() {
    sig=$1
    fps=$2
    warn "preempt: SIG$sig to CI processes (free_ps=$fps, warn=$WARN, force=$FORCE)"

    # Snapshot first so the greps below never match themselves.
    psef=$(ps -ef)

    echo "$psef" | grep -E "$SESSION_PATTERN" | awk '{print $2}' | while read -r p; do
        pgid=$(ps -o pgid= -p "$p" 2>/dev/null | tr -d ' ')
        [ -n "$pgid" ] || continue
        if [ "$DRYRUN" = 1 ]; then
            log "  dryrun: kill -$sig -$pgid (session pid $p)"
        else
            kill -"$sig" -"$pgid" 2>/dev/null
        fi
    done

    echo "$psef" | grep -E "$ORPHAN_PATTERN" | awk -v me="$$" '$2 != me {print $2}' | while read -r p; do
        if [ "$DRYRUN" = 1 ]; then
            log "  dryrun: kill -$sig $p ($(ps -o args= -p "$p" 2>/dev/null | cut -c1-100))"
        else
            kill -"$sig" "$p" 2>/dev/null
        fi
    done
}

ARMED=1
log "aixwatch started (pid $$, warn=$WARN pages, force=$FORCE pages, dryrun=$DRYRUN)"

while :; do
    f=$(free_ps_pages)
    case $f in
        ''|*[!0-9]*)
            # svmon unreadable, usually under the pressure we guard
            # against: act only if the kernel flagged SIGDANGER.
            if [ "$DANGER_TRIP" = 1 ]; then
                warn "free_ps unreadable but SIGDANGER received - acting"
                # SIGDANGER is warn-level: land in the TERM band.
                f=$((WARN - 1))
            else
                warn "free_ps unreadable - heartbeat skipped"
                f=
            fi
            ;;
    esac
    if [ "$DANGER_TRIP" = 1 ]; then
        warn "SIGDANGER received (free_ps=${f:-unreadable})"
        DANGER_TRIP=0
    fi

    if [ -n "$f" ]; then
        # KILL below FORCE; between FORCE and WARN, TERM once then KILL if
        # the dip persists a heartbeat; at or above WARN, re-armed.
        if [ "$f" -lt "$FORCE" ]; then
            preempt KILL "$f"
            ARMED=0
        elif [ "$f" -lt "$WARN" ]; then
            if [ "$ARMED" = 1 ]; then
                preempt TERM "$f"
                ARMED=0
            else
                preempt KILL "$f"
            fi
        elif [ "$ARMED" = 0 ]; then
            log "recovered (free_ps=$f) - rearming"
            ARMED=1
        fi
    fi

    # SRC calls have no timeout: at most one background check outstanding,
    # so a wedged srcmstr cannot stall the paging loop.
    if [ -z "${_sshd_pid:-}" ] || ! kill -0 "$_sshd_pid" 2>/dev/null; then
        ensure_sshd &
        _sshd_pid=$!
    fi

    # wait wakes early (>128) on a trapped signal, so SIGDANGER interrupts
    # the sleep; only then is the sleeper still alive to kill.
    sleep "$HEARTBEAT" & sleeper=$!
    wait "$sleeper" 2>/dev/null
    _rc=$?
    [ "$_rc" -gt 128 ] && kill "$sleeper" 2>/dev/null
done
