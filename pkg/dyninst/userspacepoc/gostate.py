# gdb -p <pid> -batch -x gostate.py: prints the Go scheduler's state (the
# counters of runtime.sched, the extra-M list, every P and every M), then a
# "SCHED STUCK" line for each thread that waits for an extra M in a signal
# handler and each P held by an M that cannot run it. run-chaos.sh runs it
# on a target whose probes went silent.
import gdb

# runtime.p.status and runtime.g.atomicstatus values (runtime2.go).
P_RUNNING = 1
G_SYSCALL = 3
G_DEADEXTRA = 11
# Functions in which a thread waits for a free extra M: Go's handler for a
# signal on a thread it takes for one that runs no Go code.
NEEDM_FUNCS = ("runtime.badsignal", "runtime.needm", "runtime.lockextra")


def v(expr):
    try:
        return gdb.parse_and_eval(expr)
    except gdb.error as e:
        return "ERR(%s)" % e


def u(x):
    try:
        return int(x)
    except (gdb.error, TypeError, ValueError):
        return -1


def field(val, name):
    try:
        return val[name]
    except (gdb.error, TypeError, KeyError):
        return None


def atom(x):
    # Unwraps runtime/internal/atomic types ({value} or {u: {value}}).
    if x is None:
        return -1
    for f in ("u", "value"):
        y = field(x, f)
        if y is not None:
            return atom(y)
    return u(x)


def flag(x):
    return atom(x) > 0


def needm_threads():
    # Thread ids of the threads with a frame in NEEDM_FUNCS.
    stuck = {}
    for t in gdb.selected_inferior().threads():
        try:
            t.switch()
            f = gdb.newest_frame()
            for _ in range(24):
                if f is None:
                    break
                name = f.name() or ""
                if name in NEEDM_FUNCS:
                    stuck[t.ptid[1]] = name
                    break
                f = f.older()
        except gdb.error:
            continue
    return stuck


sched = v("'runtime.sched'")
gcwaiting = flag(field(sched, "gcwaiting"))
print("gcwaiting", int(gcwaiting), "stopwait", u(field(sched, "stopwait")),
      "npidle", atom(field(sched, "npidle")), "nmidle", u(field(sched, "nmidle")),
      "nmidlelocked", u(field(sched, "nmidlelocked")),
      "nmspinning", atom(field(sched, "nmspinning")))
for n in ("'runtime.gomaxprocs'", "'runtime.extraMLength'",
          "'runtime.extraMWaiters'", "'runtime.extraMInUse'",
          "'runtime.worldsema'", "'runtime.sched'.sysmonwait",
          "'runtime.sched'.runq.size"):
    print(n, atom(v(n)))

mtype = gdb.lookup_type("runtime.m").pointer()
ms = {}
mp = v("'runtime.allm'")
while u(mp) > 0:
    ms[u(mp)] = mp
    mp = mp["alllink"]

stuck = needm_threads()
held = []
allp = v("'runtime.allp'")
for i in range(u(allp["len"])):
    pp = allp["array"][i]
    status, m = u(pp["status"]), u(pp["m"])
    line = ("P%d status=%d m=%#x schedtick=%d syscalltick=%d runqhead=%d "
            "runqtail=%d runnext=%#x") % (
        i, status, m, u(pp["schedtick"]), u(pp["syscalltick"]),
        u(pp["runqhead"]), u(pp["runqtail"]), u(pp["runnext"]))
    if m > 0:
        line += " -> m%d" % u(gdb.Value(m).cast(mtype)["id"])
    print(line)
    # The M that runs the P, or that it was handed to (nextp). A stop of
    # the world leaves its caller's M parked with its own P, in _Pgcstop.
    owner, handed = (ms.get(m), False) if m > 0 else (None, False)
    if owner is None:
        for mm in ms.values():
            if u(mm["nextp"]) == u(pp):
                owner, handed = mm, True
    if owner is None or (not handed and status != P_RUNNING):
        continue
    why = None
    curg = owner["curg"]
    gstatus = atom(curg["atomicstatus"]) if u(curg) > 0 else -1
    if u(owner["procid"]) in stuck:
        why = "in %s" % stuck[u(owner["procid"])]
    elif flag(owner["blocked"]):
        why = "parked"
    # A P stays with an M in a system call or back in C after a callback
    # until sysmon or a stop of the world takes it: a finding only while a
    # stop waits (golang/go#81759).
    elif not handed and gcwaiting and gstatus == G_DEADEXTRA:
        why = "an extra M back in C during a stop"
    elif not handed and gcwaiting and gstatus == G_SYSCALL:
        why = "in a system call during a stop"
    if why:
        held.append("P%d %s m%d (%s)" % (
            i, "handed to" if handed else "held by", u(owner["id"]), why))

for mm in ms.values():
    curg = mm["curg"]
    gs = ""
    if u(curg) > 0:
        gs = " curg goid=%d status=%#x waitreason=%d" % (
            u(curg["goid"]), atom(curg["atomicstatus"]), u(curg["waitreason"]))
    print(("m%d procid=%d p=%#x nextp=%#x oldp=%#x isextra=%s inC=%s "
           "lockedg=%#x spinning=%s blocked=%s locks=%d%s") % (
        u(mm["id"]), u(mm["procid"]), u(mm["p"]), u(mm["nextp"]),
        u(field(mm, "oldp") or 0), field(mm, "isextra"),
        field(mm, "isExtraInC"), u(mm["lockedg"]), field(mm, "spinning"),
        field(mm, "blocked"), u(mm["locks"]), gs))

names = {}
for mm in ms.values():
    names[u(mm["procid"])] = "m%d" % u(mm["id"])
# One line per finding. A snapshot can catch a P on its way to an M, or a
# thread passing through needm: run-chaos.sh keeps the findings that two
# snapshots share.
for t, f in sorted(stuck.items()):
    print("SCHED STUCK needm: %s (thread %d, %s)" % (names.get(t, "?"), t, f))
for h in held:
    print("SCHED STUCK p: %s" % h)
