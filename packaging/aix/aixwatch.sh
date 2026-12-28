#!/usr/bin/ksh
#
# aixwatch - paging-space guard + sshd keep-alive for the AIX CI runner.
#
# Deployed to /usr/local/sbin/aixwatch by setup-host.sh and started by init
# through an inittab respawn entry: init is the one process the paging-space
# killer never takes down, so the watchdog always survives and is always
# restarted.
#
#   1. Preempt CI builds BEFORE the kernel's paging-space kill phase
#      (PGSP_KILL) fires. The kernel kills whatever page-faults, with no
#      grace: sshd, srcmstr, cron, ... are all fair game. We signal the
#      CI process groups a warning-margin earlier, so the job fails - a
#      failed job is cheap to retry, a dead host is not - while the host
#      stays alive and reachable.
#      The kernel broadcasts SIGDANGER at vmo npswarn and starts killing
#      at vmo npskill; the graceful pass runs at npswarn, the force pass
#      at twice npskill so it lands before the kernel phase, not at it.
#      Triggers are caught instantly via the SIGDANGER broadcast, or via
#      the 30s heartbeat as backup.
#   2. Keep sshd alive: startsrc -s sshd whenever the SRC subsystem is
#      not positively active (covers srcmstr death and SRC's
#      2-restarts/20s limit).
#
# The only site-specific knowledge is the two patterns below; keep them
# in sync with the CI tooling. Long term, run CI under a dedicated
# non-root user and replace both patterns with a uid match.
#
# Env knobs:
#   AIXWATCH_DRYRUN=1            log what would be killed, kill nothing
#   AIXWATCH_SESSION_PATTERN=re  session-leader scripts (killed by pgid)
#   AIXWATCH_ORPHAN_PATTERN=re   leftover CI processes (killed by pid)
#   AIXWATCH_WARN_PAGES=N        graceful preemption threshold
#   AIXWATCH_KILL_PAGES=N        kernel kill threshold (vmo npskill)
#   AIXWATCH_FORCE_PAGES=N       force pass threshold (default 2x kill)
#   AIXWATCH_LOG=path            log file

PATH=/usr/sbin:/usr/bin:/opt/freeware/bin
export PATH

LOG=${AIXWATCH_LOG:-/var/adm/aixwatch.log}
DRYRUN=${AIXWATCH_DRYRUN:-0}
SESSION_PATTERN=${AIXWATCH_SESSION_PATTERN:-"bash /tmp/aix_run_cmd_"}
ORPHAN_PATTERN=${AIXWATCH_ORPHAN_PATTERN:-"/opt/dd-build"}

# Heartbeat interval, and the grace period given to a TERM'd workload
# before the watchdog forces or re-arms, in heartbeats.
HEARTBEAT=30
GRACE_TICKS=4

# Lifecycle events go to syslog at notice; events an operator should
# see in the syslog stream (preemptions, degradations) at warning.
log()  { _emit daemon.notice  "$*"; }
warn() { _emit daemon.warning "$*"; }

_emit() {
    # Rotate at ~1 MiB so a wedged svmon (one log line per heartbeat)
    # cannot grow the log without bound.
    [ -f "$LOG" ] && [ "$(wc -c <"$LOG")" -gt 1048576 ] && mv "$LOG" "$LOG.old"
    echo "$(date '+%Y-%m-%dT%H:%M:%S') $2" >>"$LOG"
    logger -p "$1" "aixwatch: $2" 2>/dev/null
}

# Kernel thresholds, in 4K pages, read from vmo.
WARN=${AIXWATCH_WARN_PAGES:-$(vmo -o npswarn 2>/dev/null | awk '/npswarn/ {print $NF}')}
KILL=${AIXWATCH_KILL_PAGES:-$(vmo -o npskill 2>/dev/null | awk '/npskill/ {print $NF}')}
WARN=${WARN:-36864}
KILL=${KILL:-9216}
FORCE=${AIXWATCH_FORCE_PAGES:-$((KILL * 2))}
# Keep the two-stage design intact on tuned hosts: with vmo defaults
# npswarn is 4x npskill so FORCE (2x npskill) sits below WARN, but a
# tuned npskill or a bad override must not shadow the graceful pass.
# The clamp must also stay strictly above the kernel kill threshold:
# between KILL and WARN when that window is non-empty, else just above
# KILL - never WARN/2, which drops below KILL whenever WARN <= 2*KILL.
if [ "$FORCE" -ge "$WARN" ]; then
    _gap=$((WARN - KILL))
    if [ "$_gap" -gt 1 ]; then
        FORCE=$((KILL + _gap / 2))
    else
        FORCE=$((KILL + KILL / 8 + 1))
    fi
    warn "force threshold out of order (kill=$KILL, warn=$WARN) - set to $FORCE"
fi

# SIGDANGER (33 on AIX): the kernel broadcasts it when free paging space
# crosses vmo npswarn. The handler only flags; the loop acts on the fresh
# measurement right after the interrupted wait returns. Registering the
# handler also makes the kernel's SIGKILL phase skip this process
# (low_ps_handling=1).
DANGER_TRIP=0
trap 'DANGER_TRIP=1' DANGER

free_ps_pages() {
    svmon -G | awk '$1 == "pg" && $2 == "space" {print $3 - $4}'
}

ensure_sshd() {
    # Require a positive "active" status: an unreadable lssrc (dead
    # srcmstr) must not read as healthy.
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

# Signal all CI work: process groups of live CI sessions (a whole session
# shares one process group, so the compiler tree dies in one shot), plus
# any leftover CI process - orphans of a session that already died, which
# the group pass cannot see. The caller passes the measured free-page
# count so the emergency path never forks svmon again just to log it.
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
TICKS=0
log "aixwatch started (pid $$, warn=$WARN pages, force=$FORCE pages, dryrun=$DRYRUN)"

while :; do
    f=$(free_ps_pages)
    case $f in
        ''|*[!0-9]*)
            # svmon failed to report a number - most likely under the very
            # memory pressure this guard exists for. If the kernel's
            # SIGDANGER flag is up, act on it; otherwise skip the heartbeat
            # rather than act on a bogus reading.
            if [ "$DANGER_TRIP" = 1 ]; then
                warn "free_ps unreadable but SIGDANGER received - acting"
                # SIGDANGER is the warn-level broadcast, so the substituted
                # reading must land in the TERM band, not the force band.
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
        if [ "$ARMED" = 1 ]; then
            if [ "$f" -lt "$FORCE" ]; then
                preempt KILL "$f"
                ARMED=0
                TICKS=0
            elif [ "$f" -lt "$WARN" ]; then
                preempt TERM "$f"
                ARMED=0
                TICKS=0
            fi
        else
            TICKS=$((TICKS + 1))
            if [ "$f" -lt "$FORCE" ]; then
                preempt KILL "$f"
                TICKS=0
            elif [ "$f" -ge $((WARN * 2)) ]; then
                log "recovered (free_ps=$f) - rearming"
                ARMED=1
            elif [ "$f" -lt "$WARN" ]; then
                # Still below the warn line: if the earlier TERM has not
                # recovered us within the grace period, force.
                if [ "$TICKS" -ge "$GRACE_TICKS" ]; then
                    preempt KILL "$f"
                    TICKS=0
                fi
            elif [ "$TICKS" -ge "$GRACE_TICKS" ]; then
                # Settled above the warn line without full recovery: rearm
                # so the next dip gets a fresh graceful pass.
                log "rearming after grace period (free_ps=$f)"
                ARMED=1
            fi
        fi
    fi

    # The SRC calls in ensure_sshd block on srcmstr with no timeout. Run
    # them in the background so a wedged srcmstr can never keep the guard
    # from measuring: at most one check is outstanding, and a new one is
    # spawned only once the previous has finished.
    if [ -z "${_sshd_pid:-}" ] || ! kill -0 "$_sshd_pid" 2>/dev/null; then
        ensure_sshd &
        _sshd_pid=$!
    fi

    # Idle between heartbeats. wait returns early (>128) when a trapped
    # signal arrives, so SIGDANGER breaks the sleep immediately; otherwise
    # the poll above simply re-runs when the sleep expires. Only the
    # interrupted path leaves the sleeper alive: on the normal one wait
    # reaped it, and killing a freed PID could hit a reused one.
    sleep "$HEARTBEAT" & sleeper=$!
    wait "$sleeper" 2>/dev/null
    _rc=$?
    [ "$_rc" -gt 128 ] && kill "$sleeper" 2>/dev/null
done
