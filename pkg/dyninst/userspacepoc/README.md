# Userspace probes for Go without eBPF (proof of concept)

This directory is a throwaway proof of concept. It shows that the Live
Debugger's probe mechanism can run without a privileged process. No eBPF, no
uprobes and no ptrace are involved. Instead:

- a small runtime library is loaded into the running Go program by a
  pure-Go loader that a tracer calls; the library links no libc, so the
  loader works in cgo and static `CGO_ENABLED=0` builds alike,
- the library patches the program's own text in place,
- each probe hit runs a native handler on the goroutine's `g0` stack, which
  runs dyninst's event program compiled as native code and writes the
  snapshot to a ring in shared memory, and
- the tracer hands the runtime to the agent over a Unix socket (the
  shared memory and the executable, as file descriptors), and the core
  Agent, unprivileged and not system-probe, tells the library what to patch
  and consumes the events (see [The agent side](#the-agent-side)).

It is part of the repository's main module, because `cmd/dnagent` reuses
dyninst's packages, but it is built with plain `go build` rather than the
repository's tooling. Nothing in the agent proper depends on it.

Live Debugger probes go through dyninst's own pipeline (irgen, the stack-machine compiler, the loader's serialization,
  the decoder). The dyninst event program, `pkg/dyninst/ebpf/event.c`, is
  compiled as native code into `libdynpoc.so` and runs in the handler, so
  snapshots (pointer chasing, slices, maps, strings, stacks) are captured by
  the same code that runs in the kernel today. See [The dyninst program in process](#the-dyninst-program-in-process).
(The first handler copied the argument registers into fixed-size events
instead of running the dyninst program; it has been removed. Some results
below were measured with it, and say so.)

## Compared with Go SSI

The Injection Platform team's Go hooks for Single Step Instrumentation
([`libdd_go_hook`](https://github.com/DataDog/dd-trace-c/tree/main/libdd_go_hook)
in `DataDog/dd-trace-c`, design doc
[`doc/go-walkthrough.md`](https://github.com/DataDog/dd-trace-c/blob/main/doc/go-walkthrough.md))
also run code inside Go functions without eBPF, Frida or privileges. It
creates APM spans for HTTP, gRPC and `database/sql` calls.

What the two share:
- The hook runs on the thread's scheduler stack (`g0`), found from the
  current goroutine (R14 on amd64, x28 on arm64) through `g.m.g0`, not on
  the goroutine's stack, which has no guard page and little room. This is
  what Frida (and so bpftime) gets wrong for Go.
- Trampoline pages are not registered with the Go runtime: its design found
  that a fake `moduledata` breaks GC stack scans and tracebacks. Go then
  never async-preempts a goroutine inside a trampoline, and profiles show
  its samples as unknown.
- Arguments are read from Go's ABI registers, and nothing foreign is ever
  left on a goroutine stack as a return address.

The main difference is when code is patched, and it makes the PoC's
problem the harder one. `libdd_go_hook` patches once, at startup, while Go
has a single thread and nothing is executing the code it rewrites, and it
keeps its hooks for the life of the process. Live Debugger probes come and
go while the program runs, so the PoC patches and restores live code with
every thread running:
- It stops every thread first (a chained `SIGURG`), and retries while any
  thread is inside the patch region, has a return address into it on its
  stack, or was interrupted inside another signal handler.
- On arm64, rewriting an instruction another thread may be executing is
  allowed only between a few instruction kinds, which is another reason for
  the stop.
- The sites of one Live Debugger probe (its entry, returns and lines)
  change together, in one stop of the world: a call must not see its entry
  patched without its returns.
- Probes must go away when the Agent dies (the lease), and a fault in a
  probe must not kill the program, since the probes are not code the
  program shipped with.

Where else they differ:

| | `libdd_go_hook` | This PoC |
|---|---|---|
| Loaded by | `LD_PRELOAD`, or the SSI injector's plugin (`DD_INJECT_PLUGINS=go`). A static binary needs a launcher that switches it to cgo mode, on x86-64 only. | The tracer, with the pure-Go loader (`goload`); cgo and static builds, on both architectures |
| When it patches | Once, at startup: in its constructors, or at the first `pthread_create` where constructors do not run (musl), while Go has one thread | Any time, into live code, as probes arrive, under its own stop-the-world (see [How a probe is installed](#how-a-probe-is-installed)) |
| Probe kinds | Function entry, after the stack check, so that a restart through `morestack` does not run it twice. A span ends at an entry hook on the function called next (`finishRequest`); exit trampolines, which replaced return addresses, were dropped. | Entry, line and return probes (returns patch the start of each epilogue; panics are seen through `runtime.recovery`) |
| Instructions displaced | PC-relative branches and loads relocated, on both architectures | amd64 adjusts RIP-relative operands and emulates calls, other branches make the site refused; arm64 emulates `B`, `BL`, `BLR`, conditional branches, `ADR` and `ADRP` at a line, and refuses literal loads, and any PC-relative instruction between an entry site and its injection PC |
| Writing code | `mprotect` of text to RWX around the write; trampolines on RWX pages | Writes through `/proc/self/mem`; trampolines on double-mapped memfd pages, so no page is ever writable and executable |
| Struct offsets | From Go's type metadata in the binary (Go 1.20 to 1.28), so it needs no DWARF | From DWARF |
| What runs in the hook | Handwritten C handlers, one per integration, which read Go memory with plain `memcpy` | dyninst's event program, compiled natively, so captures match eBPF's |
| Register state | General registers saved; the handlers are ordinary C | General registers and flags saved; the runtime is built and checked to use no FP or vector register (see [Trampolines](#trampolines)) |
| Faults | A bad pointer in a handler crashes the program | Guarded reads, aborted runs, a watchdog, probes disabled after repeated faults (see [Fault isolation](#fault-isolation-and-agent-crashes)) |
| Who decides what to hook | The library, from its list of integrations | The core Agent, from Remote Config: it compiles the probes and decodes the events |

Both need something in the process to cooperate: the injector or
`LD_PRELOAD` for one, the tracer for the other. Neither reaches a process
that started without it, since getting in afterwards takes ptrace. Attaching
SSI to running processes is planned (INPLAT-1342). Whether the PoC's
runtime should become a plugin of `libdd_go_hook` or stay separate is open.

## Pieces

| Path | What it is |
|---|---|
| `runtime/` | `libdynpoc.so`, which is C plus a trampoline body per arch (`tramp_amd64.S`, `tramp_arm64.S`). `dynpoc.h` is the shared-memory protocol. `sys.c` is the platform layer that replaces libc (see [Starting the runtime](#starting-the-runtime)). |
| `goload` | Maps `libdynpoc.so` into a Go program without libc or the dynamic loader, and starts it. |
| `internal/proto` | The Go mirror of `dynpoc.h`: the command mailbox and the byte ring consumer. |
| `internal/binfo` | Reads the target's executable, from the descriptor it passed. ELF symbols locate the function, `.gopclntab` gives its unsafe points and flags, and DWARF gives the `runtime.g`/`runtime.m` field offsets. |
| `internal/plan` | Picks the patch region for each arch, checks that it is safe, and generates the per-probe stub and the patch bytes. |
| `cmd/testprog` | The stress program described below. `load.go` starts the runtime with `goload`; `cgo.go` holds its cgo call and `nocgo.go` the stand-in for static builds. |
| `native/` | `prog.c` compiles `pkg/dyninst/ebpf/event.c` against the stand-in BPF headers in `shim/`; `native.c` implements the maps and helpers. |
| `cmd/dnagent` | Compiles Live Debugger probes with dyninst, loads the program's constants and maps into the runtime, attaches, and decodes snapshots with dyninst's decoder. |
| `internal/driver` | What an agent does, for `cmd/dnagent` and `agentprobes`: compiles probes with dyninst for one process, loads the program into its runtime, patches the attach points, and decodes the snapshots. |
| `run-dn.sh` | Builds everything and runs `dnagent` against `testprog`: `./run-dn.sh [agent secs] [target secs]`. `TARGET_FLAGS` and `AGENT_FLAGS` pass extra flags through (`AGENT_FLAGS=-toggle-interval=1ms` removes and restores the patches every millisecond); the target is a static binary, or a cgo one with `LOAD=cgo`, and starts the runtime with `goload`. |
| `cmd/benchprog`, `run-bench.sh` | The cost of a hit, with the runtime and with eBPF (`dnagent -ebpf`). See [Cost of a probe hit](#cost-of-a-probe-hit-compared-to-ebpf). |
| `run-faults.sh`, `run-crash.sh` | `dnagent` and `testprog` with misbehaving probe runs, and with an agent that dies with probes installed. See [Fault isolation](#fault-isolation-and-agent-crashes). |
| `handoff` | How a process gives its runtime to the agent: one message on the agent's Unix socket with a hello (runtime ID, service, tags) and two descriptors. See [Handing the runtime to the agent](#handing-the-runtime-to-the-agent). |
| `tracerprobes` | The tracer's whole part: a hook dd-trace-go calls when Dynamic Instrumentation starts, which loads the runtime and hands it over. |
| `agentprobes` | The agent's part, for each process that hands over its runtime: follows its Remote Config, compiles, installs, decodes, uploads snapshots, statuses and symbols. See [The agent side](#the-agent-side). |
| `cmd/fakeagent`, `run-tracer.sh` | A stand-in core Agent: serves probes through Remote Config, runs `agentprobes` on the probes socket, and checks what reaches its intake; the script runs it against `testprog`. |
| `cmd/weblog` | The system-tests Go weblog's debugger endpoints, with the tracer and `tracerprobes`. See [system-tests](#system-tests). |
| `cmd/linestat` | Classifies the line starts of a Go binary by the patch a line probe would get there. See [Line probes](#line-probes). |
| `run-chaos.sh`, `soak.sh`, `cmd/chaos` | The chaos test and the soak loop over it. See [The chaos test](#the-chaos-test). |
| `run-real.sh`, `realprog/`, `cmd/sigstorm` | The chaos agent against a real program (etcd, TiDB, CockroachDB), and a signal flood for any process. |

## The design in diagrams

The sections after this one describe each part in detail; these diagrams
show how the parts fit together. GitHub renders them (Mermaid).

### The parts

The tracer starts the runtime inside the program and hands it to the core
Agent over a Unix socket. From then on, the agent and the runtime talk only
through the shared memory: the agent writes commands and probe settings,
the runtime's control thread carries the commands out, and probe runs write
snapshots to rings that the agent drains.

```mermaid
flowchart LR
  subgraph T["Target process (the Go program)"]
    direction TB
    tracer["Tracer hook<br/>(tracerprobes)"]
    stopg["Stop goroutine<br/>(goload)"]
    ptext["Program text<br/>with patched sites"]
    stubs["Trampoline page<br/>one stub per attach point"]
    subgraph RT["Runtime (libdynpoc.so)"]
      ctl["Control thread<br/>commands; housekeeping:<br/>watchdog, lease"]
      handler["Handler<br/>guarded runs of the<br/>dyninst program"]
      sigs["Signal handlers<br/>stops, faults, aborts"]
    end
  end
  subgraph SHM["Shared memory (sealed memfd)"]
    cmd["Command mailbox"]
    slots["Probe slots"]
    sites["Site table"]
    rings["Output and drop rings"]
    hb["Heartbeat and<br/>lease period"]
  end
  subgraph AG["Core Agent"]
    ap["agentprobes<br/>(one per process)"]
    drv["driver<br/>compile, install"]
    dec["sink, decoder,<br/>uploader"]
  end
  rc["Remote Config<br/>subscription"] --> ap
  tracer -. "socket: hello,<br/>shared memory and exe fds" .-> ap
  ap --> drv
  ap --> dec
  drv -- "commands" --> cmd
  drv -- "enable, disable" --> slots
  ap -- "heartbeat" --> hb
  cmd --> ctl
  ctl -- "patch, restore" --> ptext
  ctl -- "write" --> stubs
  ctl -- "record" --> sites
  ctl <-->|"stop requests"| stopg
  ptext --> stubs --> handler
  handler --> rings --> dec
  dec --> intake["Trace agent<br/>intake"]
```

### Starting and handing over

```mermaid
sequenceDiagram
  participant TR as Tracer hook
  participant GL as goload
  participant RT as Runtime
  participant AG as Agent
  TR->>GL: Start(image)
  GL->>RT: map the segments, relocate, call dynpoc_start
  RT->>RT: create and seal the shared memory, start the control thread
  RT-->>GL: shared memory fd
  GL->>GL: start the stop goroutine
  TR->>AG: connect to the probes socket and send hello, shared memory fd, exe fd
  AG->>AG: map the shared memory, read the executable from its fd
  AG->>RT: RESET, which removes whatever an earlier agent left
  loop four times per lease period
    AG->>RT: bump the heartbeat
  end
```

### Installing probes

The driver compiles the probes with dyninst's pipeline, loads the program's
constants and maps, writes the stubs, and then patches. Each patch command
(`PATCH_SET`) carries every site of a group of Live Debugger probes, and the
runtime changes them all in one stop of the world, or none of them.

```mermaid
sequenceDiagram
  participant RC as Remote Config
  participant AG as Agent (driver)
  participant CT as Control thread
  participant TH as Other threads
  RC->>AG: probe definitions for the runtime ID
  AG->>AG: compile with dyninst (irgen, stack machine, SerializeNative)
  AG->>CT: CONFIG, DN_VAR, DN_MAP, DN_MAP_WRITE
  AG->>CT: ALLOC_NEAR, then WRITE the stubs
  AG->>AG: fill the probe slots, link the probes of shared sites, enable them
  loop each group of Live Debugger probes
    AG->>CT: PATCH_SET with every site of the group
    CT->>CT: check each site (bounds, overlaps, stub, lease)
    CT->>TH: stop the world
    CT->>CT: check the live bytes, write each site
    CT->>TH: release
    CT-->>AG: result, for all the sites or none
  end
```

How attach points become sites and groups: an attach point is one place a
Live Debugger probe runs (its entry, each return, a line). Two probes on
the same function share sites: the second one's attach points are twins
that use the first one's patch and stub, and the runtime runs the probes
of a site in turn. Probes that share a site are in one group, so they go
in and come out together and see the same calls.

```mermaid
flowchart LR
  subgraph G1["Group 1: one PATCH_SET"]
    direction LR
    subgraph PA["Live Debugger probe A, on f"]
      a1["entry"]
      a2["return"]
    end
    subgraph SF["Sites of f"]
      s1["f's entry"]
      s2["f's return"]
    end
    subgraph PB["Live Debugger probe B, on f"]
      b1["entry"]
      b2["return"]
    end
    a1 --> s1
    a2 --> s2
    s1 -. "shared with its twin" .- b1
    s2 -. "shared with its twin" .- b2
  end
  subgraph G2["Group 2: one PATCH_SET"]
    direction LR
    subgraph PC["Live Debugger probe C, on g"]
      c1["line 42"]
    end
    subgraph SG["Sites of g"]
      s3["g, line 42"]
    end
    c1 --> s3
  end
```

### Stopping the world

Every patch, restore and stub reclaim happens with the program's other
threads stopped, in one of two ways. By default the control thread asks
the stop goroutine, which calls Go's own `stopTheWorld`; each request goes
through these states, in `dynpoc_gostw.state`:

```mermaid
stateDiagram-v2
  [*] --> IDLE
  IDLE --> REQ: the control thread posts a request
  REQ --> IDLE: not taken in 2s, the command fails with ETIME
  REQ --> STOPPING: the goroutine takes it
  STOPPING --> STOPPED: stopTheWorld returns
  STOPPED --> DONE: the control thread writes, then membarrier
  DONE --> IDLE: the goroutine calls startTheWorld
```

While it waits in `REQ`, `STOPPING` and `DONE`, the control thread keeps
running the watchdog (see below): `stopTheWorld` waits for every thread to
reach a safe point, and a thread stuck in a probe run reaches one only once
the watchdog aborts the run.

With `DYNPOC_GOSTW=0`, or where the goroutine is missing, the control
thread stops each thread with a signal:

```mermaid
sequenceDiagram
  participant CT as Control thread
  participant TH as Each other thread
  loop until a pass finds no new thread
    CT->>CT: list /proc/self/task
    CT->>TH: tgkill SIGURG, or SIGSEGV to a thread that blocks SIGURG
  end
  TH->>TH: the stop handler records the PC and SP
  TH-->>CT: acknowledge
  TH->>TH: sleep on a futex
  alt a PC in a region, a saved PC on a stack, or a nested handler
    CT->>TH: release them all, retry
  else every thread is clear
    CT->>CT: write through /proc/self/mem
    CT->>TH: release
    TH->>TH: cpuid or isb, then back to the program
  end
```

### A probe hit

```mermaid
flowchart TD
  hit["A goroutine reaches a patched site"] --> how{"jmp or int3?"}
  how -- "jmp" --> stub
  how -- "int3: the trap handler<br/>sets the PC to the stub" --> stub
  stub["Stub: stack-bound check (amd64), pushes scratch<br/>registers, the probe id and a resume address"]
  stub --> body["Shared body: switch to the g0 stack,<br/>save the registers and flags"]
  body --> hnd["Handler: the slot's generation, enabled,<br/>the thread id from m.procid"]
  hnd --> run["Guarded run on a run context's stack:<br/>the dyninst event program"]
  run --> out["Maps; a snapshot into the output ring"]
  run --> next["The next probe of the site, if any"]
  next --> run
  run --> back["Restore the registers, back to the goroutine stack"]
  back --> resume["The stub runs the displaced instructions<br/>and jumps back into the function"]
  out -. "the agent drains it" .-> agent["Decode and upload"]
```

### Guarded runs and the watchdog

A probe run is code the program did not ship with, so the runtime contains
it. A run that faults is aborted by the fault handler. A run that never
ends (a loop that does not terminate, say) is aborted by the **watchdog**:
a check the control thread makes every millisecond, which looks at every
run in progress and, once a run has used more than its budget of CPU time
(20ms by default), sends that thread the runtime's stop signal. The signal
handler sees that the thread is inside that run and makes it abort.
Either way the thread resumes at the run's recovery point, the run's lock
and ring record are released, and the probe counts the abort; at the
fault limit the runtime disables the probe, and the agent unpatches it.

```mermaid
sequenceDiagram
  participant TH as Thread running a probe
  participant CT as Control thread
  TH->>TH: claim a run context, mark it busy, record the recovery SP
  TH->>TH: run the program, which loops forever
  Note over CT: every 1ms, the watchdog looks at busy run contexts
  Note over CT: after the budget of wall time, read the thread's CPU clock
  Note over CT: after the budget of CPU time since then
  CT->>TH: tgkill the stop signal, again every budget until the run ends
  TH->>TH: the stop handler finds the SP in the run's context
  TH->>TH: sigreturn to dynpoc_guarded_abort, on the recovery SP
  TH->>TH: release the run's lock, discard its ring record
  TH->>TH: count the abort, disable the probe at the fault limit
```

The watchdog needs the control thread, so the control thread must not
wait on something that a stuck run holds up. Go's stop is such a thing,
which is why its waits run the watchdog. Before they did, a stuck run
hung the whole process:

```mermaid
flowchart LR
  ctl["Control thread waits<br/>for Go's world to stop"] -- "so it does not run" --> wd["the watchdog"]
  wd -- "which would abort" --> run["a probe run stuck in a loop,<br/>with no safe point"]
  run -- "which holds up" --> stw["stopTheWorld, waiting<br/>for every thread"]
  stw -- "which holds up" --> ctl
```

### The agent's lease

```mermaid
sequenceDiagram
  participant AG as Agent
  participant SH as Shared memory
  participant CT as Control thread
  AG->>SH: set the lease period, bump the heartbeat four times per period
  CT->>SH: housekeeping watches the heartbeat
  Note over AG: the agent dies, or stalls for longer than the period
  CT->>CT: no heartbeat for a period
  CT->>CT: disable every probe, then restore each site in its own stop
  CT->>CT: refuse new patches (ESTALE) until a new lease or a reset
  Note over AG: the next agent attaches
  AG->>CT: RESET disables, restores, and skips the old ring records
```

### A session in the driver

A session knows which of its sites are patched as long as every patch
command either completed or changed nothing. A command that timed out, or
that the runtime could not undo, leaves that unknown, and the session can
only be abandoned: its reset restores every site from the runtime's own
table.

```mermaid
stateDiagram-v2
  [*] --> Attached: Attach
  Attached --> Attached: a patch set completed, or failed with an errno and changed nothing
  Attached --> Unknown: a patch set timed out, or ENOTRECOVERABLE
  Attached --> LeaseLost: the lease expired
  Unknown --> Abandoned: Abandon resets, then ends the lease
  LeaseLost --> Detached: Detach skips the sites the runtime restored
  Attached --> Detached: Detach
  Abandoned --> [*]
  Detached --> [*]
```

## How a probe is installed

1. **Inspect the binary.** The agent reads the binary, from the descriptor
   the process passed, and takes its load bias from the runtime, which
   computes it from its auxiliary vector. It then plans the patch region
   from the function's bytes in the file.
2. **Set up the runtime.** The agent sends `CONFIG` with the struct offsets,
   then `ALLOC_NEAR`, which maps a trampoline page within branch range of the
   site. The page is a `memfd` mapped twice: executable near the site and
   writable elsewhere, so no page is ever writable and executable (an
   anonymous RWX page is the fallback when the kernel refuses an executable
   memfd). The agent generates the per-probe stub for that address and sends
   `WRITE`, which goes through the writable alias. It also fills in the
   probe's argument description (registers, kinds) in shared memory.
3. **Patch.** The agent sends `PATCH_SET` with the new bytes and the
   region bounds of every site of one Live Debugger probe. The runtime
   changes them all in one stop of the world, or none of them. Its control
   thread stops every other thread:
   - It reads `/proc/self/task` with `getdents64` into a static buffer. No
     malloc is allowed while threads are stopped.
   - It sends each thread `SIGURG` with `tgkill`, and repeats both steps
     until a pass finds no new threads. `SIGURG` is Go's async-preemption
     signal: Go does not block it, not even in the thread `os/signal` keeps
     with every other signal blocked, and its handler tolerates spurious
     deliveries. The runtime's handler runs the stop logic and then forwards
     the delivery to the handler it replaced, except its own stop signals
     when the program runs with async preemption off (see "Go runtime bugs
     the stress test hits" in
     [Shortcuts and cases not covered](#shortcuts-and-cases-not-covered)).
     The installation is
     re-checked before each round, in case something (`signal.Reset`, a C
     library) replaced it. The runtime chains to the handler that its
     install replaced, as `rt_sigaction` returns it: a C library that
     installs its handler between the runtime's look and its install would
     otherwise be dropped from the chain.
   - Handlers that chain to each other could pass a signal around forever.
     A C library's handler that ours replaced, installed again in front of
     ours (so that it saved ours as the one to forward to), and ours put
     back in front of it: each forwards to the other. So while ours
     forwards a signal on a thread, a signal that comes back to it on that
     thread, deeper on the stack, goes to the next handler: the one ours
     replaced first, then the Go runtime's (the one ours replaced on
     `SIGURG`, which never chains back to ours), skipping one already
     tried; past them, a fault gets the default action. A handler that
     leaves with `siglongjmp` never returns to ours: a later signal on that
     thread, at the same depth or above, is taken for a new one. The chaos
     test's `sigjmp` case (testprog, cgo) is such a library: before this,
     its target died within seconds ("fatal error: newproc1: new g is not
     Gdead", "stack not a power of 2"), as the two handlers recursed through
     the signal stack into Go's memory. It now runs clean, with 1.4M
     signals that came after a `siglongjmp` in a 45s run.
   - Ours keeps the threads that are forwarding a signal in a table of 256
     slots. A thread whose handler left with `siglongjmp` keeps its slot
     until it forwards again, so a thread that exits after that leaves its
     slot taken. Once the table is full, ours frees the slots of the threads
     that exited (`tgkill` with signal 0 fails with `ESRCH`). Before this,
     after 256 such threads, every fault went to the last handler, Go's,
     which killed the process ("signal arrived during cgo execution" in an
     amd64 soak, after 422 threads). The `sigjmp` case now also faults on
     threads that exit right after; with the old table, its target died
     within seconds. A new thread can get the id of one that exited: a slot
     says the signal came back only if the frame it recorded lies on the
     stack the handler now runs on (the thread's signal stack, or without
     one, a little above).
   - Threads that find the table full at the same time all free the slots of
     exited threads, and the first to get to them frees them all. Before
     this, a thread that freed none took the table for one full of live
     threads and sent its fault to the last handler: an amd64 soak of the
     `sigjmp` case died once in about 300 runs, with "signal arrived during
     cgo execution" on a Go thread in the case's C code (a C thread dies of
     the `SIGSEGV` without a word). Now a thread searches the table again
     after freeing slots, whether it freed any or not. The `sigjmp` case now
     also faults on 64 threads at once, which exit after: with the old
     search, its target died in each of 5 runs, within 35s, and with the new
     one it ran clean in 20.
   - With async preemption off (`GODEBUG=asyncpreemptoff=1`), Go does block
     `SIGURG` in that `os/signal` thread, for good. A thread that blocks
     `SIGURG` (its `SigBlk` in `/proc/self/task/<tid>/status`) gets the stop
     request as a `SIGSEGV` instead, or a `SIGBUS` if it blocks that, sent
     with `tgkill`. Go never blocks either (they are `_SigUnblock`), and
     ignores either one if `kill` sent it. The runtime's fault handler,
     chained in front of Go's, tells the request from a fault by its
     `si_code` (`SI_TKILL`) and sender (the target's own pid), and by the
     slot's pending flag. It stops the thread and does not forward the
     signal. The request is sent only while that handler is installed.
   - Each signal handler records its interrupted PC and SP. It notes whether
     the SP lies on the thread's alternate signal stack, which means the signal
     interrupted another signal handler (Go's). It then acknowledges and sleeps
     on a futex.
   - If any thread's PC is strictly inside one of the regions, or any
     thread is in such a nested handler, the control thread releases
     everyone and retries.
     A nested handler's own saved context may point inside the region.
     So may a signal frame above the stopped thread's SP (a handler that runs
     on the thread's stack, or on an alternate stack that `SS_AUTODISARM`
     hides): the control thread scans the stack for a saved PC in the region
     followed by a user-mode PSTATE or RFLAGS and CS. The scan ends at the
     top of the Go stack that holds the SP, found from the g register (r14,
     x28) the thread stopped with: Go places stacks next to one another, and
     those above keep other threads' stale signal frames, which blocked
     every retry until they were overwritten. On no Go stack, it covers
     32KB. On arm64 it takes only 4-aligned words for saved PCs: Go's
     tracebacks leave an interrupted frame's PC + 1 on stacks, often
     followed by a zero, which passes for a PSTATE. Such a word is the only
     kind that lies strictly inside a 4-byte region. Before this, one on
     the stack of an M that slept for seconds refused every retry until a
     patch failed with `EAGAIN`, once in a soak of 66 runs (a live
     reading caught `site + 1` and a zero on a thread in `runtime.futex`).
     testprog's `DYNPOC_STALE_PCS=1` (cgo builds) starts a C thread that
     sleeps on such words for each instruction of the hot functions: with
     the old scan, every patch in them failed.
   - Otherwise it writes the bytes through `/proc/self/mem`, which writes
     through the read-only text mapping (breaking copy-on-write) so text never
     becomes writable, and flushes the instruction cache. On kernels that
     refuse forced writes (`proc_mem.force_override=never`) the runtime does
     not start: `mprotect` of text, the alternative, is refused on the same
     hardened hosts (`MemoryDenyWriteExecute`, SELinux `execmod`).
   - Before it writes anything, it checks that each site still holds the
     bytes the agent expects (`ESTALE` otherwise). If a write fails, it
     puts back the sites it already wrote, so a failed `PATCH_SET` changed
     nothing, and the agent's view of the patches stays right. Only when
     putting one back fails too does the command fail with
     `ENOTRECOVERABLE`; the agent then abandons the session, whose reset
     restores every site.
   - Finally it releases the threads. Each runs `cpuid` (x86) or `isb`
     (arm64) before going back to the program.
4. **Remove.** Removal is the same `PATCH_SET` with the original bytes.
   A toggle or a probe update changes one Live Debugger probe at a time,
   each in its own stop of the world; the probes it did not get to when
   one fails stay as they were. A site that several probes share (twins,
   see below) stays patched while one of them is on.

### Go's stop of the world (the default; `DYNPOC_GOSTW=0` turns it off)

By default, the runtime stops Go's world for its patches and stub reclaims
instead of stopping every thread with signals; `DYNPOC_GOSTW=0` in the
target's environment keeps the signal stop:
- `goload.Start` starts a goroutine, locked to its thread, that serves a
  struct the runtime exports (`dynpoc_gostw`). For a stop, the control
  thread posts a request; the goroutine calls `runtime.stopTheWorld`,
  reports that the world is stopped, waits on a futex with raw system calls
  (a `syscall.Syscall` would give up its P) while the control thread writes,
  then calls `runtime.startTheWorld`. After the write, the control thread
  calls `membarrier` (`MEMBARRIER_CMD_PRIVATE_EXPEDITED_SYNC_CORE`) so that
  every thread executes a core-serializing instruction before it runs the
  new bytes; without it (Linux before 4.16), the mode stays off.
- The runtime does not let other packages link to `stopTheWorld`, so the
  goroutine finds it in Go's function table (`.gopclntab`, which every Go
  binary has, stripped or not; `.data.rel.ro.gopclntab` in PIE binaries
  before Go 1.26). It walks the process's own copy in place, with no copy:
  about 0.15ms in a small program. It checks each address against the
  runtime's lookup (`runtime.FuncForPC`), and calls it through a func value
  that holds the address. One signature works from Go 1.21 on:
  `stopTheWorld(stwReason)` returns a `worldStop` of a `uint8` and one int64
  (1.22) or three (1.23 to 1.27), or nothing (1.21), and `startTheWorld`
  takes it back (or nothing). The goroutine declares the result as a `uint8`
  and eight `int64`s, every integer register of amd64's calling convention,
  and passes it back unchanged, so whatever comes back goes back. Go 1.20
  and older (a string reason) keep the signal stop. The function table has
  no types, but it records each function's argument size (results not
  counted): the goroutine checks that `stopTheWorld` takes 8 bytes and
  `startTheWorld` 0, 16 or 32 (Go 1.21, 1.22, 1.23 to 1.27: the
  `worldStop` that `stopTheWorld` returns), and keeps the signal stop
  otherwise. A build of each release from 1.21.13 to 1.27.5 (default, PIE
  and stripped) found both, with those sizes. That cannot tell an `int64`
  from a `float64` or a pointer: the agent could check the types against the
  binary's DWARF; not built.
- What it guarantees: every goroutine is at a safe point, every P is
  stopped, and no thread can run code that needs a P. A thread in a system
  call, in C, or calling into Go through cgo waits for a P before it runs Go
  code, so threads that block every signal (librdkafka's) no longer fail
  patches with `EBUSY`. The per-thread checks of the signal stop (a PC in
  the region, a saved PC on a stack, a nested handler) have nothing to
  check: the agent patches only regions with no safe point inside, and a
  goroutine stopped in a probe run or a signal handler is not at a safe
  point. It sends no stop signals, so it does not add to the Go extra-M
  deadlock (see "Go runtime bugs the stress test hits").
- What it does not cover: code that runs without a P (Go's signal handlers,
  `sysmon`, code between `entersyscall` and `exitsyscall`) keeps running;
  probes there need the signal stop. With `GODEBUG=asyncpreemptoff=1`, a
  loop with no calls delays the stop until it ends, as it delays every
  garbage collection; a stop cannot be called off once the goroutine took
  the request. The functions are internal to the runtime, with no
  compatibility promise.
- While it waits for the goroutine, the control thread runs the run
  watchdog (see [Guarded runs](#guarded-runs)). `stopTheWorld` waits for
  every thread to reach a safe point, and a thread stuck in a probe run
  reaches one only once the watchdog aborts the run: before the waits ran
  the watchdog, the fault test's `hang` case (a run that never ends) hung
  the whole process at the next stop.
- A request the goroutine has not taken within 2s is withdrawn, and the
  command fails with `ETIME`, with no retry. The signal stop retries a
  thread that did not stop for up to 10s. A process too short of CPU to
  schedule the goroutine for 2s is one more stop requests would only slow
  down: under `CONTEND`, with the target at about 5% of a CPU, a few
  thousand stops leave a few untaken, and the slowest one that was taken
  took 6s. The target's storms (`STW` and `STORM`) do it too, more
  rarely: they resize `GOMAXPROCS` down to 1 and back every 100µs to 10ms
  and keep a collection running and stops coming back to back, and the
  goroutine, woken from its futex, can wait for a P for over 2s. That
  happened once in about 40,000 stops under `STW` and once in 18,633
  under `STORM`; the slowest taken request in such runs takes 0.4 to
  0.7s. The chaos test tolerates `ETIME` under `CONTEND`, `STW` and
  `STORM` only (`-allow-busy`), and `run-real.sh` under `STW`: it ends the
  round and abandons the session. After a failed patch, a session
  no longer knows which of its sites are patched: `Poll`, `Toggle` and
  `Detach` refuse it, and the agent abandons it (`Session.Abandon`). The
  reset disables every probe and restores every site in one command. Not
  built: the agent does not try the probes again on its own after it
  abandons a session; they come back with the next probe update. A reset
  that fails too (it stops the world as well) marks the process broken
  for good, even when the cause was a passing shortage of CPU.
- A program without the goroutine (one the tracer or goload did not start,
  or Go before 1.21) keeps the signal stop. The toggle, fault and
  agent-crash suites use the default; `soak.sh` picks the mode at random
  for its chaos, flood and real runs. testprog prints the stops the goroutine served, and
  how long they took, at its exit.
- Open question, for when the soaks have tested it: whether to remove the
  signal stop. Most of its machinery (the stop signals, the per-thread
  checks, the fault-signal requests for threads that block `SIGURG`) would
  go. What would still need it, or a replacement: Go 1.20 and older,
  programs without the goroutine, and probes in code that runs without a P.
  The run watchdog uses the same `SIGURG` handler, so that handler would
  stay.
- Alternative, not built: a goroutine, not the control thread, serves the
  agent's commands. The agent decides which probes to install and sends
  low-level commands (write a stub, patch a site, restore one, reset); the
  runtime's C control thread only carries them out, and asks the stop
  goroutine for each stop. Instead, a goroutine locked to its thread would
  read the command ring and, for a command that patches, call
  `stopTheWorld`, then the runtime's C patch routine, then
  `startTheWorld`, with no handoff between threads. C would keep the
  mechanics (patching, stubs, trampolines, guarded copies) and a thread of
  its own for what must happen when Go does not run: removing the probes
  when the lease expires, which a starved or wedged process may never
  schedule a goroutine for, and stub reclaims. Those would still ask a
  goroutine for Go's stop, or use the signal stop. The costs: the targets
  can be built without cgo, so the goroutine would enter C through an
  assembly trampoline that moves to a large system stack, as the runtime's
  `asmcgocall` does (which other packages cannot link to); its thread would
  need the signal mask, alternate signal stack and fault handling that the
  C code expects of the control thread; and two callers, the goroutine and
  the lease thread, would reach the patch code, so they would need a lock
  or a rule that one runs at a time. The gain: one futex handoff less per
  stop for the agent's commands (microseconds, against stops of
  milliseconds), and Go running the control flow while C does the
  patching.

### Patch region (amd64)

The region is the prologue's stack-bound check: `CMPQ SP|R12, 16(R14)`
followed by `JLS morestack`. For small frames that is 4+2 bytes at the entry.
For medium frames it is the same pair after a `LEAQ`. A 5-byte `jmp rel32`
replaces it, and any remaining bytes become `int3`. This region is safe to
overwrite with live threads for three reasons:

- **No parked goroutine has a PC inside the region.** The compiler marks
  everything from the `JLS` through the end of the prologue as an
  async-preemption unsafe point (`StartUnsafePoint` in
  `cmd/internal/obj/x86/obj6.go`). So no goroutine can be parked with a saved
  PC inside the region. The agent does not take this on trust: it decodes the
  function's `PCDATA_UnsafePoint` table from `.gopclntab` and rejects the
  site unless every instruction boundary strictly inside the region (the
  `JLS`) is unsafe (or restart-at-entry). On arm64 the patched instruction is itself a safe point,
  which is fine: the region is one instruction, so it has no interior, and a
  goroutine parked at it resumes at whichever instruction is there.
- **No return address points into it.** The region contains no call.
- **The region start stays valid.** Both the async-preemption PC and the
  morestack path's jump back to the function entry land on the `CMP`, which
  is the region start.

What remains is threads executing inside the region right now, and signal
frames that interrupted it. The stop-the-world check excludes both. As a
safety net, the agent also rejects the patch if any direct branch in the
function targets the interior of the region.

### Patch region (arm64)

The patch replaces the single instruction after the prologue's `B.LS
morestack`, usually the `str x30, [sp, #-N]!` that allocates the frame, with a
`B` to the trampoline. A 4-byte patch has no interior. The instruction must
not be PC-relative. arm64 also goes through stop-the-world, because the
architecture only allows concurrent modification of code when both the old
and the new instruction are in a short list (B, BL, NOP, ...), and a store is
not on it.

### Trampolines

Both arches run the probe *after* the relocated stack-bound check. A call
that goes through `morestack` restarts at the entry and fires once.

The **per-probe stub** is generated by the agent:

1. On amd64 only, it runs the relocated check (`CMP`, then `JBE rel32` back
   to the function's `morestack` call).
2. It pushes a few scratch registers, the probe id and a resume address onto
   the goroutine stack: 40 bytes on amd64, 64 on arm64. The check guarantees
   far more headroom than that. On arm64 the top 16 of the 64 bytes are left
   alone: Go saves the caller's frame pointer at `-8(SP)`, below the stack
   pointer, and reloads it from there in the epilogue. (An earlier 48-byte
   stub stored its resume address in that slot. Nothing crashed, but the
   caller of a probed function then returned with a frame pointer into the
   trampoline, which breaks frame-pointer unwinding. The target's
   `fpAround` now checks that slot around a probed call.)
3. It jumps to the **shared body** in `libdynpoc.so`.

The shared body:

1. Walks `g → m → g0` and switches `SP` to `g0.sched.sp`, or to
   `g0.stack.hi` if that is zero. This is the technique dd-trace-c's
   `libdd_go_hook` uses.
2. Saves the integer registers and the flags (RFLAGS; NZCV). Nothing else
   needs saving: the runtime is built with `-mgeneral-regs-only`, and the
   Makefile fails the link if the library has any x87, SSE, AVX or FP/SIMD
   instruction, so the FP and vector state stays as the program had it.
3. Calls the C handler.
4. Restores state and switches back to the goroutine stack.
5. Returns to the stub, which pops its scratch registers, runs the displaced
   instructions (arm64, and amd64 line probes) and jumps back into the
   function.

No C code ever runs on the goroutine stack, which is the problem that rules out
Frida's interceptor (about 800 bytes of context spilled before any C runs) and
therefore bpftime.

The **handler** checks the probe id's slot and generation, takes the thread
ID from `m.procid` (Go records it there for every M), and runs the dyninst
program as a guarded run (see [The dyninst program in process](#the-dyninst-program-in-process)
and [Guarded runs](#guarded-runs)).

`DYNPOC_CLOBBER=1` makes the handler overwrite the argument registers and the
flags after the run, before returning, so the stress target detects any state the
trampoline fails to restore. It, `DYNPOC_NO_STW=1` and the injected
misbehavior of the fault tests (`dnagent -inject`) work only in
`libdynpoc-test.so`, which the Makefile builds next to `libdynpoc.so` with
`-DDYNPOC_TEST`; `LIB=libdynpoc-test.so ./run-dn.sh` uses it, and
`run-faults.sh` always does.

## Starting the runtime

`libdynpoc.so` links no libc and uses no thread-local storage. `sys.c`
provides what it used libc for: raw system calls, the `mem`/`str`
functions, a small formatter for its log lines, mmap-backed allocation, the
environment (from `/proc/self/environ`), the page size and the vDSO's
`clock_gettime` (from `/proc/self/auxv`), and a control thread made with a
raw `clone`, which starts with every signal blocked and which neither libc
nor Go knows about. The stop handler is installed with `rt_sigaction` and a
restorer of its own. The build checks that the library has no dependencies,
nothing undefined and only relative relocations, which is what makes the
pure-Go loader possible. It also checks, from `-fstack-usage`, that no C
function's frame is larger than 2KB or of dynamic size, so that a run that
overflows its context's stack faults in the 4KB guard page instead of
stepping over it. On arm64 it is built with `-ffixed-x28`: non-cgo
Go programs keep `g` in x28, and their signal handlers trust x28 whatever
code they interrupted (cgo programs reload `g` from TLS instead).

The runtime, goload and handoff open these files, `maps`, `mem` and `exe`
through `/proc/thread-self` rather than `/proc/self`, and the runtime's
`process_vm_readv` names the calling thread rather than the process:
`/proc/self` and the pid name the thread group leader, and a program can end
its leader thread while the others go on, after which the leader's memory
cannot be read through them. testprog's `TESTPROG_EXIT_LEADER=1` runs it
that way.

The entry point is `dynpoc_start()`: it creates the shared memory and the
control thread, and returns the shared memory's descriptor or a negative
errno. `goload.Start(image)`
reaches it in any build: it maps the PT_LOAD segments of the image, applies
the relative relocations, gives each page the union of the protections of
its segments, and calls `dynpoc_start` on a 256KB stack of its own through
an assembly shim. A tracer would `go:embed` the image; `testprog -load`
reads it from a path, two seconds into the run, while every worker is
hitting the probe targets. (Earlier versions could also be started with
`LD_PRELOAD`, through a constructor, or with `dlopen` in cgo builds; the
results below say which start each run used. Both were removed: a tracer
starts the runtime, and `goload` serves every build.)

Signals that arrive while the C code runs on a Go thread are handled by Go
as signals in non-Go code: `SIGURG` finds no async safe point and does
nothing, and `SIGPROF` charges the sample to external code.

The vDSO is the exception on arm64. When a signal interrupts a non-cgo Go
program inside the vDSO, Go's handler does not trust x28, which the vDSO may
use, and reads `g` from the bottom word of the thread's signal stack
(`m.gsignal.stack.lo`) instead. Go fills that word around its own vDSO calls
and clears it after (`sigFetchG` in `signal_unix.go`, `nanotime1` and
`walltime` in `sys_linux_arm64.s`; the same in Go 1.25 and 1.27). The
runtime's `clock_gettime` does the same on a Go thread. Without it, a
`SIGURG` landing in that call killed the target ("fatal: bad g in signal
handler"); the chaos test found it. The field offsets come from DWARF, like
the others; without them the runtime makes the system call instead, which
is safe because Go then reads x28. This relies on a convention internal to
Go's runtime (see [Shortcuts](#shortcuts-and-cases-not-covered)).

### Handing the runtime to the agent

The runtime's shared memory is a memfd: it has no name, and only processes
the target gives the descriptor to can map it. The runtime seals its size
(`F_SEAL_SHRINK`, `F_SEAL_GROW`, `F_SEAL_SEAL`), so neither side can
shrink it under the other's mapping and make it fault; the agent refuses
an unsealed one.

The tracer starts the runtime with `goload.Start`, which returns that
descriptor, and `handoff.Offer` connects to the agent's Unix socket
(`DD_LIVE_PROBES_SOCKET`, by default `/var/run/datadog/live-probes.sock`)
and sends one message: a JSON hello (protocol version, runtime ID,
service, env, version, git metadata) with two descriptors in `SCM_RIGHTS`,
the shared memory and `/proc/self/exe`, opened by the process itself. The
agent takes the peer's PID and UID from `SO_PEERCRED`, not from the
message. It then needs nothing else from the process: it compiles against
`/proc/self/fd/<n>` (its own copy of the executable's descriptor), drives
the runtime through the mapping, and needs no access to `/proc/<pid>`, no
shared filesystem or user, and no ptrace permission, so it works across
containers.

The connection stays open, and nothing more crosses it. The agent reads
end-of-file when the process exits, and drops the session without trying
to remove the probes (nothing would execute the removal). When the agent
goes away, the tracer reconnects every second, and the next agent takes
over: opening the runtime resets it, which removes whatever the last one
left, and the runtime's lease removes them by itself sooner if the next
agent is late (see [Agent liveness](#agent-liveness)).

Decisions and what they leave out:

- The socket is mode 0722, like the trace agent's: any process may hand
  its runtime over, since the processes to probe run as other users. A
  process could lie about its executable; the probes would then be
  compiled for the wrong binary, but the runtime checks a site's original
  bytes before patching it, and the only process that can be hurt is the
  one that lied. The agent parses that executable's ELF and DWARF, as
  system-probe parses arbitrary binaries.
- The hello's runtime ID keys the Remote Config subscription. A second
  connection with the same runtime ID from the same process (it
  reconnected) replaces the session: the old one leaves its probes for the
  new session's reset, or for the lease. Another process claiming the
  runtime ID of one still connected is refused, since any local user can
  connect; one claiming the ID of a process that disconnected gets that
  ID's probes, as a process could by asking Remote Config for them.
- The shared memory's PID is the target's in its own PID namespace, and
  `SO_PEERCRED`'s is in the agent's, so the agent does not compare them.
- The executable's load bias comes from the runtime: `AT_PHDR` less the
  `PT_PHDR` address (protocol version 12). PIE executables are not tested.

## The stress target

`cmd/testprog` calls `main.probed(worker, seq int, s string, f float64)` with
`s == fmt.Sprintf("w%d-%d", worker, seq)` and `f` derived from `seq`, and
every 8th call also calls `main.handle(r *request, worker int)` with a
struct holding a string, a `[]string`, a `map[string]int` and a nested
pointer. This happens under the following conditions:

- 16 workers on 8 CPUs.
- Recursion depth 0 to 48 with 512-byte frames, so stacks keep growing and
  being copied.
- Every 16th call is made in a new short-lived goroutine.
- Every 64th call goes through a cgo call (a plain call in static builds).
- `runtime.GC()` runs every 20ms.
- The CPU profiler runs at 1kHz, so SIGPROF arrives constantly.
- Ordinary async preemption (SIGURG).

The target checks every result, so a clobbered register or a corrupted stack
makes it panic. With `-tight N`, N more goroutines call `probed` in a tight
loop as workers 1000+, which keeps threads near the patch site.

`dnagent` decodes every snapshot with dyninst's decoder and fails on a
decode error, on a ring record it could not consume, and on aborted runs it
did not ask for (see [Fault isolation](#fault-isolation-and-agent-crashes)).

### The chaos test

`run-chaos.sh` runs `cmd/chaos`, an agent that installs random probes on
random library functions and lines of `testprog -chaos`, in rounds:
- Each round attaches up to 24 probes, entry and line, with fault limit 1.
- It toggles them on and off at random while it reads their events.
- Then it detaches them.

The target runs deterministic library workloads (JSON, compression,
regular expressions, sorting, big numbers, templates, panics through
`sort.Slice`), checks each result against a value computed before any
probe, and meanwhile grows stacks, creates and exits locked threads, runs
`exec` in a loop and churns timers and locks. After every round the agent
checks:
- the runtime's counters (aborts, budget, disabled probes);
- that the event ring was drained;
- that the target is alive;
- that its text segment, read from `/proc/pid/mem`, equals the ELF's.

`CRASHES=n` first runs n agents that kill themselves at a random moment,
so that the next one finds what the lease restored.

`STORM=1` adds to the target's workload:
- floods of SIGURG to each of its threads, every 20µs;
- floods of signals it handles itself (SIGUSR1, SIGUSR2, SIGCHLD, SIGWINCH);
- GOMAXPROCS switching between 1 and the CPU count, a 5% GC target,
  `debug.FreeOSMemory` and goroutine profiles.

`STOPCONT=1` freezes the target with SIGSTOP for up to 200ms, several
times a second, while the agent patches it.

`STALL=1` freezes the agent instead, for up to 1s every 1 to 3 seconds,
with a 300ms lease: the runtime removes its probes while it is stopped, in
the middle of an attach, a toggle or a poll. The run fails unless some
session lost its lease; each one that does waits for the runtime to
finish restoring the sites (`restoring`, which it sets before it counts the
expiry), checks the target's text and is then detached.

`CONTEND=1` pins the target and the agents to one or two CPUs, shared
with twice as many busy loops, and runs the target at nice 10: threads
are preempted in probe runs and stubs, stops of the world wait for threads
that get little CPU, and the agent can miss its lease. Contended runs on
one host take separate pairs of CPUs (0-1, 2-3, ...) under a lock, and
wait while every pair is taken: busy loops shared with another run would
outlast this run's agents, and its target would look hung.

`-dup-frac` (0.2 by default) gives that fraction of each round's probes a
twin at the same place. After each round the agent fails if one twin ran
at least 50 times while the other, still enabled, never ran.

`-sweep-frac` makes that fraction of the rounds sweeps: instead of one
probe per function, a round probes the entry and every line of whole
functions, up to `-max-probes`. With `-want-all-fire`, every line site of a
swept function that ran must fire (the hot functions run every line on
every call), or the run fails; a sweep round goes on, with its probes on,
until they all have (up to `-fire-wait`). On amd64, a line whose jmp region would
cover another probe's place gets an int3 instead.

What makes sure the chaos is about probes that run:
- Each round picks 70% of its probes (`-hot-frac`) among those that fired in
  earlier rounds, and the rest at random. A run fails unless a quarter of
  its attached probes fired (a tenth with `CONTEND=1`, `-min-fired`), and
  prints how many did. The probes of a round that starts before the target
  starts its workers, while it computes its reference results one case at
  a time, are not counted, nor are those of a round that lost its lease.
  With fewer than 10 probes counted, the fraction is not checked: under
  `CONTEND` with agent stalls, a run once counted a single round of 50ms,
  too short for its one probe's code to run at 5% of a CPU.
- With `libdynpoc-test.so`, in 30% of the rounds (`-spin-frac`), one run
  in every 1 to 8 (picked per round) of each probe busy-waits for about
  100µs (`DYNPOC_INJECT_SPIN`), so that signals and stops land in the middle
  of runs.
- The runtime counts the stop signals that interrupted its code or a stub
  (`stat_sig_in_probe`); with `STORM=1`, a run fails if there were none,
  except under `CONTEND` with Go's stop and async preemption off. There
  the only SIGURGs are the storm's, sent by a goroutine of a target at
  about 5% of a CPU, and two of the first two such soak runs saw none.
- The target's `hot` case runs small functions (`main.hot*`) in which every
  line runs on every call: nested calls, a loop, floating point, strings, a
  panic recovered on three calls in four, and many arguments. `-pkgs main.hot
  -want-all-fire` probes only them, keeps each round going until all its
  probes fired (for up to 20s, `-fire-wait`), and fails unless every
  probe fired. Some lines run once per long call: `hotRun`'s, which runs
  the other hot functions 400 times, those of the cgo hot functions, which
  each `hotCgoRun` call runs, and `hotGC`'s collecting lines, which run on
  one call in 8 and wait for a GC. A silent probe on them is left out of a
  round in which no call started and ended in one stretch of the probes
  being on: testprog counts the calls that start and those that end
  (`main.hotRunsStarted`, `main.hotRunsDone` and the like), which the agent
  reads when it turns the probes on and off. More calls ended by the end of
  a stretch than had started at its beginning only if one ran whole in it;
  a call that merely ended in it can have started with the probes off, and
  a sweep round of 4ms once counted a `runtime.GC()` line so. A silent
  probe on a line inlined from a callee is not counted either: `hotSigjmpRun`'s
  `sigjmpBurstMu.Unlock` has the mutex's slow path, which runs only when a
  goroutine waits in `Lock`, and the case only calls `TryLock`. Sweeps
  leave such lines out of their check for the same reason.
  `soak.sh` runs a third of its chaos runs so.
- The hot case also allocates lists of pointers (`hotAlloc`), makes round
  trips through a server goroutine (`hotChan`: its goroutine parks and
  resumes, maybe on another thread), starts goroutines that recurse with
  512-byte frames (`hotSpawn`, `hotDeep`: the runtime grows their stacks,
  copying probed frames) and runs `runtime.GC` on every eighth input
  (`hotGC`).
  With `libdynpoc-test.so`, the runtime counts the probe runs during a GC
  cycle (Go's write barrier on, `stat_run_in_gc`), and a hot run fails if
  there were none.

- With `LOAD=cgo`, the hot case also includes `cgo`: Go functions that
  call C, which calls back into Go (`hotCgoBack`) several times, and C
  threads created with `pthread_create` that call back into Go, so that
  probes run on Ms the runtime made for C threads. A cgo build also has
  `sigjmp`: a C library that catches faults of its own with `siglongjmp`
  from a `SIGSEGV` handler, which it installs in front of whatever is there
  every 5s, interleaved with Go code that panics and recovers, on
  short-lived threads of its own (one in 20 calls), and on 64 such threads
  at once (once a call, one burst at a time). Its C code
  marks the jump buffer's pointer and the loop's index `volatile`: gcc on
  amd64 dropped the pointer's store as dead, and moved the index's
  increment before the fault, which killed the target, the runtime loaded
  or not.
  `-chaos-cases` picks the target's cases by name.
- A "flood" run probes only the hot functions with up to 64 probes, an
  unlimited rate and rounds of up to a minute, so that each probe runs
  millions of times. On the arm64 VM, a 45s flood run of the target makes
  12-20M program runs and writes 12M events. It overflows the rings: in a
  20s flood the output ring dropped 4.7M records and the drop-notice ring
  (16 KiB, as on the eBPF path) 697K, which the agent's summary prints.
  When both an entry and its drop notice are lost, the return that follows
  has no entry to pair with: `pkg/dyninst/eventbuf` keeps it until its
  budget evicts it, and logs "panic-unwound range hit key ... with 1
  return fragments already present" for each later panic on that
  goroutine whose range covers it (up to 700K lines in a flood run). The
  eBPF path has the same rings and the same buffer, so it would do the
  same under such a load; nothing here is PoC-specific.
- The agent fails a run that had any decode error, and one in which a
  detach gave up waiting for a run in progress.

`soak.sh <hours>` runs these tests in a loop until a deadline, each with a
random mix of the options above, the agent's probe counts and rates, cgo or
static loading, or else the flood, toggle, fault and agent-crash suites. It
writes one line per run to `summary.txt`, with the target's program runs and
the running total, and keeps the log of each failure. A run's options are
not drawn independently: of 50 random draws, a run takes the one whose
pairs of option values have run the least, relative to how often each pair
is meant to run (an option's values come with weights, such as crashes in two
runs of five). `~/.dynpoc-soak-history` keeps the options of every run,
across the soaks on a machine. In a simulation of 30 chaos runs, this left 3
of the 711 pairs of values untried, against 12 with independent draws.

The soaks run with async preemption on. `forced_async=1` runs them with
`GODEBUG=asyncpreemptoff=1`, which programs rarely set, and under which the
target's signal storm hits the Go bug below on its `SIGURG`s (see "Go
runtime bugs the stress test hits"); the runtime's own handling of that
setting (it then forwards none of its stop signals to Go) is left to such
runs.

`run-real.sh <program> [agent secs]` runs the chaos agent against a real
program instead: `etcd` (v3.5.17), `tidb` (v8.5.1) or `cockroach`. It clones and
builds the program with a small file added to its main package
(`realprog/dynpoc_load.go.txt`) that starts the runtime with `goload` two
seconds into the run and offers it to the agent, as the tracer would. While the agent probes the server's
packages (etcdserver, mvcc, raft, bbolt, wal, gRPC, HTTP/2, protobuf), the
script runs two loops of etcd's own benchmark (puts, ranges, transactions,
watches), a CPU profile and goroutine dumps through pprof, and a checker
that writes and reads back keys. `STORM=1` adds `cmd/sigstorm`, which sends
SIGURG, SIGPROF, SIGWINCH and SIGCHLD to random threads of the program,
20,000 a second; `STOPCONT`, `CRASHES` and `STALL` work as for
`run-chaos.sh`. The run fails if the agent fails, the program dies or logs a
panic, or the checker reads back a wrong value. The checker retries a
request that fails (up to three tries of 20 s each) and fails the run only
if none succeeds: with probes on bbolt's hot paths and the benchmark
running, a request took longer than etcdctl's 5 s.

TiDB runs on its embedded store (unistore), with the agent probing its
executors, expression evaluation, planner, session and server code, the
store, codecs and parser. The load is TPC-C from `go-tpc` (four warehouses,
loaded before the agent starts), the checker writes and reads back rows in
SQL (`realprog/sqlcheck.go.txt`, built with TiDB's module), and after the
agent, with the load stopped, `go-tpc tpcc check` verifies TPC-C's
consistency conditions, which a wrong result in any of the transactions
breaks.

CockroachDB (v26.2.15, `cockroach`) runs as one node, with the agent probing
its replicas and their concurrency control and command evaluation, the KV
client, storage and Pebble, raft, the SQL wire protocol, executors and
optimizer. It is built as CockroachDB builds it, with Bazel and its fork of
the Go runtime (Go 1.25): the `bazel` build tag selects code that needs the
fork, such as the run-queue samples its admission control refills tokens
from. A build with the go tool and stock Go leaves those out, and its
admission control then admits 100,000 SQL reads and stalls every later one.
Its repository has no generated code (protobufs, optgen), so the first run
on a host has Bazel generate it into the tree. Each build adds the loader's
packages with `BUILD.bazel` files, links with `-checklinkname=0` and keeps
the DWARF (`--strip=never`); Bazel runs on `CRDB_CPUS` CPUs (default 3).
The load is CockroachDB's own workloads (TPC-C with four warehouses, kv and
bank), the checker is `sqlcheck` with the pgx driver, and after the agent
`cockroach workload check tpcc` verifies TPC-C's consistency conditions.

Probes on etcd showed what decoding costs for large values: the decoder
(`pkg/dyninst/decode`, which the eBPF path uses too) renders an array held
in a captured value element by element, with no cap on the count, so a
snapshot of a bbolt cursor, with an 8 KiB array in it, takes 8,192 JSON
values. A chaos round that decoded 2,000 such snapshots ran for minutes,
which looked like the agent hung. The chaos agent now stops decoding a
round's events 3 s in, and only counts the rest. The decoder is left as
it is here: capping arrays would change the snapshots of the product.

Probes on TiDB found worse: the decoder encodes an object again on every
path that reaches it, and stops only at cycles on the current path
(`recordPointer`), not at the probe's reference depth. The capture follows
pointers up to that depth from the roots, but the decoder follows any
pointer whose target was captured, so in a graph whose objects point at one
another, such as TiDB's plans and sessions, the output grows with the
number of paths through the captured objects. With no depth set (the PoC's
probes had none: `GetMaxReferenceDepth` is then unlimited), one TiDB
snapshot made the chaos agent's decoder grow to 28 GB, and the kernel killed
it. The eBPF path runs the same decoder on the same captures. The real-program
runs on TiDB now ask for a depth of 3, as the UI does by default
(`-max-reference-depth` of the chaos agent). That makes the captured graphs
smaller, but it does not bound the output: the decoder follows any pointer
whose target was captured, along paths longer than the depth. The product's
fix is a bound on the size of a snapshot's encoding (PR #63800).

At a depth of 3, a TiDB run still grew the chaos agent to 25 GB. This was a
different decoder bug. irgen gives channel types a size of 0: Go's DWARF
describes a channel as a typedef with no byte size. The decoder renders a
slice of zero-sized elements one element per unit of the slice's length, and
nothing bounds that length. The capture records no bytes for zero-sized
elements, so its collection limit does not apply. A line probe in
`session.(*execStmtResult).NewChunk` reached `StatementContext.StatsLoad.ResultCh`,
a `[]<-chan singleflight.Result`, through `SessionVars.cachedStmtCtx`. The
captured header held text (`utf8mb4_general_c`, a collation name), not a
slice header, which gave a length of 7.4e18. The decoder wrote elements until
the kernel killed the agent. The decoder now lists at most 100 elements of a
zero-sized type, with a `collectionSize` reason for the rest (in
`pkg/dyninst/decode`, for the product too). Channels still have a size of 0
in the IR. The chaos agent now fails once its resident memory passes
`-max-rss-mib` (8 GiB by default). Before failing, it logs the goroutines'
stacks and the probe being decoded, and writes a heap profile to
`-heap-profile` if that is set. Each round logs any snapshot over 1 MiB, and
the summary reports the largest.

The soaks also log dyninst's event buffer reporting a broken invariant,
`eventbuf: panic-unwound range hit key ... with 1 return fragments already
present`, thousands to millions of times in some runs. The chaos agent
counts the cause, returns without an entry (`returns without an entry` in
its summary): a few hundred in a 90-second run. In every one checked, the
entry's event never reached the agent, and the run had dropped records
because the output ring was full (the agent stalled, or a flood outran
it). The probe program inserts a call's in-progress slot before it
submits the entry's event, and an entry whose event is dropped before any
fragment was sent sends no drop notification. So the call's return finds
the slot and sends a return event that nothing pairs with. The buffer holds
it, and each later recovered panic on the goroutine whose unwound range
covers its depth logs the error again. The eBPF path does the same:
system-probe's periodic `EvictOlderThan`, which the PoC's sink does not
call, frees such records, but they log the error until then. A fix (remove
the slot, or send a drop notification, when the entry's event is dropped)
is left for the product. One arm64 run logged a single such return with no
ring drops counted, while the agent kept losing its lease; its cause is
not known.

## Results

Each run is one invocation of the first handler's agent script (the
"steady" and "toggle" rows) or of `run-dn.sh` (the "dyninst" rows). Every
run below passed: the target reported `target OK`, and the agent found
nothing wrong (the first handler's agent checked every event's order and
captured values; `run-dn.sh` found no decode errors). The steady and toggle
runs used the same patching, trampolines and stop-the-world as the dyninst
program; `run-dn.sh` with `-toggle-interval`
repeats the toggle runs (arm64, 15s at 1ms: 1,734 toggles, 8,680
stop-the-world rounds, max 7.3ms). `-check-whole-func`, which widened the
bounds a patch waits on to the whole function to force retries, cannot be
repeated: the runtime now also refuses a patch while a return address
inside the bounds is on a stopped thread's stack, and a function that calls
out is nearly always on some stack, so every patch times out.

**Current code (libc-free runtime), arm64 Parallels VM, 8 vCPU, kernel 6.8,
Go 1.27.5.** "Start" is how the runtime got into the target; `go` is a
static `CGO_ENABLED=0` target that loads it with `goload` two seconds into
the run.

| Run | Start | Probe hits | Patches | Notes |
|---|---|---|---|---|
| steady 6s | `LD_PRELOAD` | 20.0M | 2 | 0 drops, stop-the-world 358µs |
| steady 6s | `go` | 20.8M | 2 | 0 drops, stop-the-world 1.3ms |
| toggle 8s, `-tight 4 -steal-signal 23` | `go` | 14.6M | 1,050 | the target takes `SIGURG` with `signal.Notify` after 5s; it still got 1,368 deliveries through the chained handler; max stop-the-world 5ms |
| toggle 1ms, 20s, `-workers 4 -tight 6 -check-whole-func` | `go` | 31.0M | 6,767 | 1,781 retries, all resolved; max stop-the-world 8.7ms |
| steady 5s, `DYNPOC_CLOBBER=1` | `LD_PRELOAD` | 16.9M | 2 | the handler zeroes argument and vector registers; the target saw no lost state |
| steady 5s, `DYNPOC_CLOBBER=1` | `go` | 17.1M | 2 | the same |
| toggle 1ms, 20s, `-workers 4 -tight 6`, `DYNPOC_NO_STW=1` | `LD_PRELOAD` | 35.6-37.6M | ~7,000 | 3 out of 3 passed: see below |
| dyninst, 5s | `LD_PRELOAD` | 25.3M program runs | 2 sites | 12,000 snapshots, 0 decode errors |
| dyninst, 5s | `dlopen` | 32.8M program runs | 2 sites | the same; measured with the libc build, and passed again with the libc-free one |
| dyninst, 5s | `go` | 23.6M program runs | 2 sites | the same, full stacks and `*request` snapshots |

**Current code, amd64 EC2 c7i.2xlarge (Sapphire Rapids), 8 vCPU, kernel
7.0, Go 1.27.5.**

| Run | Start | Probe hits | Patches | Notes |
|---|---|---|---|---|
| steady 10s | `LD_PRELOAD` | 23.4M | 2 | 0 drops, stop-the-world 3.9ms |
| steady 10s | `dlopen` | 22.4M | 2 | stop-the-world 1.8ms |
| steady 10s | `go` | 22.6M | 2 | stop-the-world 3.1ms |
| toggle 1ms, 20s | `LD_PRELOAD` | 30.5-32.5M | 2,896-3,092 | 2 runs; max stop-the-world 11.5ms |
| toggle 1ms, 20s, `-workers 4 -tight 6 -check-whole-func` | `LD_PRELOAD` | 34.3M | 2,258 | 242 retries, all resolved |
| toggle 1ms, 15s | `go` | 25.1M | 2,120 | max stop-the-world 12ms |
| toggle 1ms, 20s, `DYNPOC_NO_STW=1` | `LD_PRELOAD` | | | negative control: the target died with `fatal error: fault` |
| dyninst, 10s | `LD_PRELOAD` | 40.5M program runs | 2 sites | 22,000 snapshots, 0 decode errors |
| dyninst, 10s | `dlopen` | 40.0M program runs | 2 sites | the same |
| dyninst, 10s | `go` | 40.5M program runs | 2 sites | the same |

The first amd64 run of the current code found one bug: the PCDATA check
looked at every byte inside the patch region rather than at instruction
boundaries, and the `CMP`'s preemptible range covers its own interior bytes,
so every entry probe was refused. For line probes, see
[Line probes](#line-probes).

The table below has the results of the first version on both arches.

| Arch | Machine | Run | Probe hits | Patches | Notes |
|---|---|---|---|---|---|
| arm64 | Parallels VM, 8 vCPU, kernel 6.8, Go 1.26.12 | steady 5s | 11.6M | 2 | 0 drops |
| arm64 | same | toggle 5ms, 20s | 9.6M | 1,314 | before the futex change: stop-the-world p50 ~7ms |
| arm64 | same | toggle 5ms, 10s | 11.0M | 1,326 | futex wait: typical stop-the-world ~130µs, max 11.5ms |
| amd64 | EC2 c7i.2xlarge, 8 vCPU, kernel 7.0, Go 1.26.12 | steady 5s | 11.9M | 2 | install 1.1ms |
| amd64 | same | toggle 1ms, 30s | 58.8M | 4,012 | max stop-the-world 7ms |
| amd64 | same | toggle 1ms, 30s, `-workers 4 -tight 6` | 54.4M | 3,104 | 0 retries (see below) |
| amd64 | same | same, `-check-whole-func` | 54.3M | 3,065 | 181 retries, all resolved |
| amd64 | same | toggle 5ms, 120s | 209.3M | 10,020 | max stop-the-world 8.9ms |
| arm64 | Parallels VM | toggle 1ms, 30s, `-workers 4 -tight 6` | 31.3M | 7,756 | 0 retries |
| arm64 | same | same, `-check-whole-func` | 31.5M | 10,661 | 2,661 retries, all resolved |

**Cost per hit** (first version). This was measured with one goroutine
calling `probed` in a tight loop, comparing calls/s with no agent against
events/s while the probe was installed (about 4s). The handler captures two
ints and one string.

| Arch | Unprobed call | Probe hit |
|---|---|---|
| amd64, c7i.2xlarge | 6.9ns | ~510ns |
| arm64, VM | 2.1ns | ~260ns |

These numbers cover the whole path:

- the trampoline,
- the switch to g0,
- the `fxsave` (now XSAVE) or q-register save,
- the ring claim,
- `clock_gettime`, and
- one `process_vm_readv` syscall for the string (since replaced by a
  guarded copy).

These were measured before the guarded copy; the syscall was likely the
largest part. For the comparison with uprobes, see
[Cost of a probe hit](#cost-of-a-probe-hit-compared-to-ebpf).

**Negative control.** With `DYNPOC_NO_STW=1`, the runtime writes the patch
bytes with no stop-the-world. In 3 out of 3 x86 toggle runs, the target
crashed within 20s, jumping to a partially written `jmp` target (for example
`pc=0x765d7fe0`). The synchronization is necessary. On arm64 the same test
passed 3 out of 3 times: the patch is one aligned 4-byte store, which the
hardware performs atomically in practice, but the architecture only
guarantees that a concurrently executing core sees the old or the new
instruction when both are in its short list (B, BL, NOP, ...), so arm64
keeps the stop-the-world.

**"PC inside" retries on x86.** With the first version on Go 1.26, the
region check never fired on amd64 without `-check-whole-func`, even with
tight loops; a plausible reason is that the core macro-fuses `CMP` + `Jcc`,
so an interrupt is never taken between them. The first handler's tight-loop
runs used `-check-whole-func`, which widened the checked range to the whole
function and showed that the retry-until-clear loop works under load (see
above for why it cannot be repeated). The check is required for correctness either way: a core that does not fuse
the pair would expose the gap.

## Shortcuts and cases not covered

**What can be probed**

- **Entry, line and return probes.** A return event is patched at its
  injection point like a line, so the rules of
  [Line probes](#line-probes) apply to it (see
  [Return probes](#return-probes)).
- **Supported prologues.**
  - amd64: small and medium frames, meaning `CMPQ SP|R12, 16(R14); JLS`.
  - arm64: `ldr x16, [x28,#16]` with a `B.LS` within the first six
    instructions, followed by a non-PC-relative instruction. The frame
    setup can be the small-frame `MOVD.W R30, -n(RSP)` or the large-frame
    sequence through R20.
  - Both: every instruction from the patch to dyninst's injection PC must
    be neither a branch nor PC-relative (beyond a RIP-relative operand,
    which is adjusted): the stub runs copies of them.
  - Rejected: nosplit and frameless leaf functions (no stack check) and huge
    frames (more than 4KB, a different sequence). Those would need another
    site choice or the int3 fallback.
- **pclntab layout.** The unsafe-point reader handles the Go 1.20+ 64-bit
  `.gopclntab` layout only, and takes the text start from `runtime.text` when
  the header field is left for a relocation (external linking).
- **Branch-target analysis covers direct branches only.** On amd64, an
  entry probe in a function with an indirect jump (a jump table) is not
  checked against it, and a line probe there gets an int3 rather than a
  jmp region. A function that `x86asm` cannot decode entirely (AVX in
  assembly functions) is rejected.
- **One agent per target.** The protocol has 64 probe slots.

**Register state.** The runtime never touches the FP, vector, SVE or AMX
registers (see the trampoline's step 2), so probes anywhere in code that
uses them, Go or assembly, leave that state alone. The cost is that the C
code cannot use floating point, which the dyninst program does not need
(BPF has none).

**Process requirements**

- **The runtime has to get into the process.** Code already in the process
  (a tracer) starts it with `goload`. Processes without such code are out
  of scope: injecting into an
  arbitrary running process takes ptrace or an equivalent privilege.
- **The control thread is invisible to libc and to Go.** Signals are blocked
  on it, and it calls neither. After `fork()` the child has no control thread
  and keeps the parent's shared memory (not handled). It sleeps on a futex
  on the command counter, which the agent wakes, and otherwise wakes every
  millisecond while a probe is installed (the watchdog) and every 100ms
  when none is.
- **`goload` never unloads** the image.
- **Run contexts.** Each run of the dyninst program needs a free context
  (512 of them, made on demand, 64KB each, never freed); when all are busy
  the hit is dropped and counted.
- **vDSO lookup** uses the vDSO's section headers (the kernel maps the whole
  image); `clock_gettime` falls back to the system call if it is not found.
- **Memory is never freed.** The runtime has no `malloc`: each allocation
  is its own anonymous mmap, so it takes at least a page, and nothing
  unmaps it. The runtime allocates in three places: when the agent attaches
  probes, for the program's maps (arrays, and the keys, values and slot
  states of hash maps); when it makes a run context; and when a run context
  first uses a per-CPU map, since each context keeps its own copy. A probe
  hit allocates nothing after that. Every attach creates the array maps
  again: a new one takes over the old one's buffer when it is large enough,
  and otherwise leaks it (a stray run of the old program could still write
  to it), so a process grows only when its program does, and buffers'
  power-of-two sizes keep what it leaks under twice the largest.
- **Memory protections.** Text is written through `/proc/self/mem` and
  trampolines are double-mapped memfd pages, so nothing is writable and
  executable at once. The trampolines' fallback, an RWX page, breaks under
  SELinux `execmem` denial; the runtime counts the pages that took it.
- **Several probes at one place** share a site: the driver patches the
  first probe's site once and chains the others to it through their slots'
  `next` field, and the handler runs each probe of the chain in turn, each
  on its own copy of the registers. The site stays patched while any probe
  of the chain is enabled. A chain is followed only while each slot's
  generation matches, so a slot that was reassigned ends it. A toggle
  enables every probe of a chain before it patches the site (an attach
  links them before it patches): the chaos test caught a toggle stopped
  (`STALL`) between the two, with one twin run 3,680 times and the other
  never. Turning probes off works the other way round: the site's patch
  comes out first, then its probes are disabled together. Disabling each
  probe as its turn came left the later twins running alone while the
  driver unpatched the sites in between, about 10 ms per toggle; the chaos
  test caught primaries with no run and twins with hundreds, with no chaos
  on. The probes of a chain often belong to different Live Debugger
  probes (two probes on one function), so the driver puts Live Debugger
  probes that share a site in one group, changed in one stop of the world.
  When it changed one Live Debugger probe at a time, the chaos test caught
  twins that ran 0 and 644 times: the first probe was disabled while the
  site stayed patched for the second.
- **A slot's run count survives its reuse.** Preparing a slot for a new
  probe clears every field but `inflight`: a thread that entered the
  earlier probe's stub can still be between its increment and decrement of
  the count, and would otherwise leave it at 2^32-1, which the attach-time
  wait would then never see end.
- **Detach waits for runs in progress.** Each probe slot counts the
  handler calls between their check of `enabled` and the end of the run
  (`inflight`, sequentially consistent with the agent's clearing of
  `enabled`). After it unpatches and disables its probes, the agent waits
  for every count to reach zero (up to 5s, then it reports the probes it
  gave up on) and drains the output ring once more, so no record of a
  detached probe is left for the next session, which reuses its ids. An
  attach that fails part-way does the same before it returns. Neither
  covers a session that lost its lease, or whose restore failed: so before
  it loads its program, an attach waits (up to 5s, else it fails with
  `ErrRunsInFlight`) until no run of any slot is in progress, then
  discards both rings. A run left in progress there, by a thread the
  stress test stopped with the whole process, would otherwise go on with
  the new program's maps and settings, and its records would decode as
  the new session's. The chaos test hit that on arm64: 3,556 decode errors
  ("expected event of type root first") right after a lease expiry.
- **Stubs are reused, trampoline pages are not freed.** Stubs share
  trampoline pages, 64-byte aligned. When a session detaches, the agent
  frees each site's stub (`DYNPOC_OP_FREE`), and a reset that restores every
  site (one an agent sends, or a lease expiry) frees them all. The runtime
  refuses to free a stub that a patched site still branches to, and refuses
  to patch a site to a stub that is not handed out (say, one that a lease
  expiry took back while a stalled agent kept patching). A freed stub is
  quarantined: a thread can still be running it, or a probe handler it
  called. Once 32 stubs are quarantined, or a page would have to be mapped,
  the runtime stops every thread, and frees them if none is in a signal
  handler, in the runtime's code or in a trampoline, and no signal frame on
  a thread's stack saved a PC in a trampoline. It then clears the fault
  handlers' entries that point into them and fills them with trapping
  instructions. A reclaim that finds a thread in the way is retried for
  200ms, then left for the next allocation. Limits: the pages themselves
  stay mapped (at most 256), the runtime tracks at most 16384 stubs (one
  beyond that is never freed), and an agent that dies leaves its stubs
  quarantined until the next reset.
- **Threads that do not acknowledge the stop.** A thread that has not
  acknowledged within 1ms and blocks `SIGURG` gets the request again as a
  fault signal (see step 3 of the patch). If it blocks `SIGSEGV` and
  `SIGBUS` too, or it is stopped, it ends the round at once, and the round
  is retried 1ms later; a runnable thread gets 100ms. Go blocks every
  signal only for moments: while one of its signal handlers runs, and
  around thread creation and exit. The chaos test (see
  [The stress target](#the-stress-target)) hit such a thread within
  seconds. A thread that still cannot take a signal after 3s fails the
  patch with `EBUSY`: one stopped by a debugger, or a C thread that blocks
  every signal. Before the fault-signal request, every patch in a program
  run with `GODEBUG=asyncpreemptoff=1` failed this way; the chaos test now
  passes with it (7,236 of 7,278 stop rounds used the fault signal).
  - Such C threads are common: librdkafka, which confluent-kafka-go links
    in, blocks every signal in the threads it creates, so no probe can be
    installed in a program that uses it. testprog's
    `DYNPOC_MASKED_THREAD=1` starts such a thread: with it, every attach of
    a chaos run failed with `EBUSY`.
  - Leaving such a thread running while the bytes are written is not safe.
    It is in C code (Go unblocks `SIGSEGV` and `SIGBUS` on any thread
    that runs Go code), but it can call into Go at any moment, through a
    cgo callback, and reach the region while it is half written. On arm64
    even a one-instruction write needs the thread stopped (see
    [Patch region (arm64)](#patch-region-arm64)). Holding Go's extra-M
    lock to keep callbacks out still leaves a callback that took its M
    just before. Making the text page non-executable for the write kills
    a thread that faults on it with the fault signal blocked, and hardened
    hosts refuse making it executable again.
  - What would work: stopping such a thread with `ptrace`, which does not
    depend on its signal mask. A thread cannot trace its own process, so
    a helper process would do it: a child of the target, allowed by
    `PR_SET_PTRACER` under Yama, or the agent where it may trace the
    target. The helper would `PTRACE_SEIZE` and `PTRACE_INTERRUPT` the
    thread, read its registers for the region check, and detach once the
    bytes are written. Not built.
- **Unhandled thread states.**
  - vfork children (Go's `os/exec`) share the address space but are not in
    `/proc/self/task`. They run only `syscall` package code before `exec`.
- **Nested signal frames.** The retry path for these was never observed.
- **More than 256 threads forwarding a signal.** The runtime's handlers keep
  the threads that are forwarding a signal, or whose handler left with
  `siglongjmp`, in a table of 256 slots. A fault on a thread that finds the
  table full of threads that are alive goes to the last handler, Go's, and
  kills the process, even if the handler in front of ours would have
  caught it.

**Go runtime bugs the stress test hits**

Both bugs below stall the target in a stop of the world (Go 1.27.5). The
first never ends, and the agent then fails its next patch with `EBUSY`: a
thread that blocks every signal never takes the stop request.

- **A signal on a C thread in a cgo callback can deadlock Go.** Go's
  signal handler takes a thread whose M is an extra M (a C thread that
  called into Go) with `m.isExtraInC` set for one that runs no Go code,
  and calls `needm` for it, which takes a free extra M and, when there
  is none, waits for one in `lockextra` with every signal blocked. But
  `cgocallbackg` sets `isExtraInC` before it reenters the system call at
  the end of a callback, and clears it only after `exitsyscall` at the
  start of one. That is where a C thread that keeps its M between
  callbacks waits for a P (`stoplockedm`), for as long as it takes. A
  new extra M is made only on a P, and a stop of the world waits for the
  P that the stuck thread holds or was handed, so the wait never ends.
  [golang/go#70529](https://github.com/golang/go/issues/70529) describes
  the same window for `SIGPROF`, where it mislabels profile samples. With
  async preemption on, Go's handler returns before `needm` for `SIGURG`,
  so only other signals can trigger it.
  - The runtime made it likely: it forwarded its stop signal, `SIGURG`, to
    Go's handler on every thread, C threads included, and a program with
    async preemption off has Go's handler go to `needm` for each one that
    lands on such a thread. The chaos test with `STORM=1`, `LOAD=cgo` and
    `GODEBUG=asyncpreemptoff=1` hung this way in soak runs and in repro
    loops (1 of 13 runs with a 2ms `STW`, 1 of 11 with 200µs). gdb showed the stuck thread in
    `badsignal` → `needm` → `lockextra` on a `SIGURG` that the runtime's
    handler forwarded, with `extraMLength` 0 and a P handed to its M.
  - So with async preemption off, which the runtime reads from
    `runtime.debug.asyncpreemptoff`, the runtime no longer forwards its own
    stop signals to Go: Go sends no `SIGURG` then, and its handler has
    nothing to do with ours. A slot flag set before the `tgkill` tells
    ours from others. With async preemption on, ours are still forwarded:
    a Go preemption request that the kernel merged with ours would be lost,
    and with it every later one to that M, because Go sends the next only
    once its handler has seen the last (`m.signalPending`).
  - In 60 runs each of that configuration with a 2ms `STW`, the runtime
    without this change hung twice on its own `SIGURG`, and with it never.
  - What is left is the Go bug: any other signal that reaches such a thread
    can trigger it, with or without the runtime, and with async preemption
    on too. The chaos test still hangs this way, rarely, on the signals of
    the target's `-storm`: a `SIGURG` it sends to every thread (with async
    preemption off), and a `SIGUSR1` it sends to the process, which the
    kernel can give to such a thread (with async preemption on and off).
    So can a `SIGURG` of the runtime's watchdog that arrives after the run
    it was meant to stop has ended. A plain cgo program, with no runtime
    loaded, hangs the same way when gdb delivers a `SIGURG` in the window
    while the extra-M list is empty. And the chaos target itself, with no
    runtime loaded and no agent (`-chaos 8 -storm -stw-storm 2ms`), hung
    the same way on its storm's `SIGUSR1` after about 40 runs, its world
    stopped by `runtime.ReadMemStats`. The runtime does not cause the
    deadlock, though its stops, which hand Ps around, may make the window
    easier to hit.
- **A stop of the world can miss a goroutine that enters a system call**
  ([golang/go#81759](https://github.com/golang/go/issues/81759), a Go 1.26
  regression fixed for Go 1.28; the 1.26 and 1.27 backports are open).
  Since Go 1.26 a P in a system call stays `_Prunning`. The stop takes
  such Ps once, before it waits, and a goroutine that checked for a
  pending stop just before entering its system call is missed. The P is
  then taken only by sysmon, which during a stop sleeps until the next
  timer, or for 60s, and takes the P on its second wake: with no timer
  pending, the stop lasts up to two minutes, and a round's workload stops
  with it. So the target keeps a timer pending (`keepTimerPending`). The
  chaos test hit it with async preemption on and off, a P held
  by a goroutine in a system call or by an extra M back on the free list;
  the runtime's own stops kept working (5,009 rounds in one such run). The
  runtime's stops may make it more likely, by holding a thread between
  that check and its entry, but the issue reproduces without them.

**Deployment model**

- **Same host as the target, any user.** The agent gets the shared memory
  only from the target, over its socket (see
  [Handing the runtime to the agent](#handing-the-runtime-to-the-agent)).
  Whoever holds the descriptor can make the target execute arbitrary code,
  which is ptrace-equivalent power over that one process, granted by the
  process itself.
- **Faults are contained in probe runs only.** See
  [Fault isolation and agent crashes](#fault-isolation-and-agent-crashes).
- **The arm64 vDSO call follows Go's convention** for finding `g` in a
  signal that interrupts the vDSO (see
  [Starting the runtime](#starting-the-runtime)). It is internal to Go's
  runtime and was checked in Go 1.25 and 1.27; if a Go release changed it,
  a signal in that call would kill the target again. The alternative that
  depends on nothing is to make the system call on every Go thread, at a
  few hundred nanoseconds per timestamp, which would roughly double the
  cost of a probe hit; checking the binary's Go version against the
  versions verified, and making the system call outside them, would bound
  the risk.
- **DWARF is required.** It supplies the struct offsets and the parameters.
  Stripped binaries would need offsets per Go version and pclntab-based
  lookup.

## The dyninst program in process

`event.c` and its headers compile unchanged. `native/shim/` replaces the
kernel and libbpf headers it includes:

- **Maps.** A BPF map definition keeps its shape, but each `__uint`/`__type`
  attribute becomes a pointer member whose type encodes the value, so the
  helper macros recover map type, key and value sizes and capacity at compile
  time. `__uint(type, ...)` also adds a pointer to the map's runtime state,
  created on first use. `prog.c` lists the maps and load-time constants by
  name for the agent.
  - ARRAY: a shared array. The agent sizes and fills the ones the loader
    sizes and fills for the kernel (`stack_machine_code`, `type_info`,
    `probe_params`, ...).
  - PERCPU_ARRAY: one copy per run context. Each run executes on the
    private 64KB stack of a context (found by masking the stack pointer),
    which stands in for the CPU: a context runs one program at a time, which
    is what the program relies on, and a thread usually gets the same
    context. The context also holds the probe's cookie.
    Running off the g0 stack matters for non-cgo programs, whose Ms have
    16KB g0 stacks.
  - HASH and LRU_HASH: open addressing under a spinlock.
  - RINGBUF: a byte ring in the shared memory with the kernel's record format
    (8-byte header with a busy bit, data padded to 8).
- **Helpers.** `bpf_probe_read_user` is a guarded copy
  (`dynpoc_copy_user`), so a bad pointer is an error, not a crash. `bpf_loop` is a loop,
  `bpf_ktime_get_ns` is `CLOCK_MONOTONIC` (the same clock), and
  `bpf_get_attach_cookie` returns the cookie of the probe being run.
- **Load-time constants** (`volatile const`) are in read-only data; the
  runtime writes them through `/proc/self/mem`, as it writes text, so their
  page, which may hold code too, never becomes writable.

`loader.SerializeNative` produces what `loader.Load` puts into the kernel:
the constants and the array-map contents, from the same serialization.

**Entry probes fire after the prologue.** dyninst attaches entry probes
after the frame setup (the PC after `MOVQ SP, BP` on amd64, the line after
the prologue end on arm64), and the stack machine's register and CFA
expressions are for that PC. The patch site is the stack-bound check (amd64)
or the instruction after it (arm64), before the frame setup: there, a jmp
fits in 92-93% of functions, against 25-32% at the injection PC, where the
instruction is usually a 4-byte `SUBQ $n, SP` (`linestat -entry`), and an
int3 costs a signal per hit. So the stub runs copies of the instructions from
the site to the injection PC (the frame setup, and the argument spills of
method value wrappers), then the probe, with the registers and stack as they
are at the injection PC, and then jumps there. The original instructions
are not changed, so a thread already among them, or a branch to them, runs
them as before. The stack-bound check has already passed, so the frame
fits.

**Inlined copies fire at the copy.** An entry probe on a function that the
compiler inlined has an attach point at the start of each copy (dyninst's
injection PC for it), in the enclosing function's body, and its expressions
are for that PC. The enclosing function's code before the copy often calls
or branches, so a stub cannot run it from the stack-bound check. The agent
plans these attach points like a line's instead (`plan.AMD64At`,
`plan.ARM64At`): the patch is at the copy itself, and the probe sees the
registers and stack as they are there. Of the 252,137 inlined copies of
CockroachDB's own functions in its amd64 binary (`linestat -inlined
github.com/cockroachdb/`), 6.7% can be planned from the stack-bound check
(in 83% a call comes before the copy, and 10% are in functions with no
check), and all of them at the copy: 49% with a jmp, 51% with an int3. As
with eBPF, an inlined copy has no return event (dyninst's
`NoReturnReasonInlined`). The test target's `main.scaled` is only inlined,
into `main.withInlined` after a call (`dnagent -funcs main.scaled`, one of
dnagent's default probes).

Results on the arm64 VM: probes on `main.probed` (ints and a string) and
`main.handle` (a `*request` with a string, a `[]string`, a
`map[string]int` and a nested pointer) captured full snapshots with
correct stacks, with the runtime preloaded, loaded with `dlopen`, and
loaded with `goload` into a static binary. 23-33M probe hits ran the
program in 5 seconds; 12,000 snapshots passed the throttler (1000/s per
probe); 0 decode errors, 0 ring drops, and the target's results stayed
correct (see [Results](#results)).

Decisions and differences from the kernel path:

- `-fsigned-char`: `probe_params.top_pc_offset` is a plain `char`, which is
  signed on the BPF target but unsigned on arm64.
- Return probes and the `runtime.recovery` probe are on, as with eBPF (see
  [Return probes](#return-probes)). Line probes work on both architectures
  (see [Line probes](#line-probes)).
- Float arguments are reported as unavailable, as with eBPF (the program
  sees only general-purpose registers).
- Hash-map values are not reclaimed RCU-style: a deleted slot can be reused
  while another thread still holds a pointer to it.
- The program's statistics maps (`stats_buf`, `metrics_buf`) are in the
  target's heap, so the agent does not read them.
- Fragmented events (continuations) are decoded one fragment at a time; the
  test probes never produce them.

## Line probes

dyninst already picks the PC for a line probe: the first `is_stmt` row of
the line in the function (`pickLineInjectionPC`), moved forward past an
unconditional jump when the line starts with one (`followLineJump`). Its
stack-machine programs for that PC read registers and the CFA as they are
there. Patching that PC is therefore enough for the program: unlike entry
probes, there is no prologue to emulate.

### arm64 (built)

`cmd/dnagent -funcs fn@file:line` makes a line probe. The agent gives
every attach point that belongs to a line probe a site at the injection PC
itself (`plan.ARM64At`). Its stub runs the probe first and the displaced
instruction after it, so the program sees SP, FP and every register as they
are at the line.

- **Any instruction but a literal load can be displaced.** A 4-byte `B`
  replaces exactly one instruction, so there is no interior to worry
  about: no other thread, parked goroutine, return address or jump target
  can point into the middle of the patch. The instruction runs from the
  stub with the original registers and stack, after the probe. The stub
  emulates the PC-relative ones (`plan.emulateARM64`):
  - `B` becomes a `B` from the stub to the target.
  - `BL` loads `x30` with the site + 4 from a literal and branches to the
    target, or, when the target is out of the stub's `B` range, loads it
    into `x16` (free at a call: Go never allocates it, and the linker's
    veneers clobber it) and branches with `BR`. The callee returns into
    the function, where the Go runtime unwinds as if the call had run in
    place.
  - `BLR xn` loads `x30` the same way and branches with `BR xn` (`BLR
    x30` is refused).
  - `B.cond`, `CBZ`, `CBNZ`, `TBZ` and `TBNZ` keep their test and branch
    8 bytes ahead, over a `B` to the site + 4, to a `B` to the target.
  - `ADR` and `ADRP` load the address they compute from a literal.
  Literal loads (`LDR` and `LDRSW` literal, `PRFM` literal) are refused:
  Go does not emit them. Between an entry probe's site and its injection
  PC, PC-relative instructions are still refused.
- **Faults in the displaced instruction are reported at the site.** Go
  turns faulting loads into nil-pointer panics only if the faulting PC is
  in Go code with the right metadata; at the stub's address it aborts
  (`fatal error: traceback did not unwind completely`). The runtime
  chains SIGSEGV, SIGBUS and SIGFPE in front of Go's handlers the same way
  it chains SIGURG. The agent publishes, per probe, where the displaced
  instructions are in the stub (`reloc_pc`, `reloc_len`) and where they
  came from (`orig_pc`); they keep their lengths, so on a fault at
  `reloc_pc + n` the runtime changes the PC to `orig_pc + n` and passes
  the signal on. Go's handler then injects `sigpanic` as if the fault had
  happened in the function, and `recover` works. On arm64 the range is the
  one 4-byte instruction.
- **Stack headroom.** The stub uses 64 bytes below SP before switching to
  `g0`. In a function that has a stack check, the check guarantees at
  least `StackGuard - StackSmall` (800 bytes) below SP at every
  instruction. Nosplit functions share that space with their nosplit
  callees, so a probe deep in a nosplit chain has less (not checked).
- **Frameless functions** have no stack check and no frame pointer of
  their own; dyninst describes them (`InjectionPoint.Frameless`), so they
  should work, but the test target's line-probe function has a frame.

The target's `lineTarget` has two line probes: one on a line whose first
instruction is the load `MOVD (R0), R2` (the implicit nil check of `r.ID`),
and one on a line with locals in registers. A goroutine calls it in a
loop, and every 1024 calls calls it with a nil request and checks that
the panic it recovers is a nil dereference. Results on the arm64 VM, with
the two line probes plus the two entry probes, running for 5 seconds:

- 28.4M probe hits, 22,000 snapshots (5,000 per line probe), 0 decode
  errors. The line probes' snapshots have the locals that are live at the
  line (`id` at line 20) and correct stacks.
- 1,929 faults in the displaced load were reported at the site, and every
  nil call recovered a nil-dereference panic.
- With `dnagent -no-fault-remap`, which leaves `reloc_pc` unset, the
  target dies on its first nil call with `fatal error: traceback did not
  unwind completely`.

How often does a line start with an instruction the prototype can
displace? `cmd/linestat` classifies the instruction at every `is_stmt` row
of an arm64 binary (and plans amd64 sites, see below). On `bin/dnagent` (247,478 line-start PCs, most of them
in dyninst's dependencies and the Go runtime):

| Instruction at the line start | Share | Status |
|---|---|---|
| Relocatable (loads, stores, arithmetic, moves) | 72.6% | supported |
| `BL` (the line is a call with its arguments already in place) | 9.6% | emulated |
| `ADRP` | 7.8% | emulated |
| `B` | 4.8% | emulated (most are moved past by `followLineJump`) |
| `CBZ`/`CBNZ`/`TBZ`/`TBNZ` | 4.8% | emulated |
| `RET` | 0.3% | copied (it jumps to a register) |

With the emulation, every line start in the table can take a probe.

The same four probes for 10 seconds, with each way of starting the
runtime, all with 0 decode errors, 0 ring drops and the target's checks
passing:

| Start | Probe hits | Snapshots | Faults reported at the site |
|---|---|---|---|
| `LD_PRELOAD` | 59.2M | 42,000 | 4,984 |
| `dlopen` | 58.9M | 42,000 | 4,735 |
| `goload` (static binary) | 63.7M | 42,000 | 5,992 |

The first handler's toggle test (1ms, `-tight 4`, 15 seconds) also still passes
with SIGURG going through the generalized chaining.

After the remapping went from one PC to a range (protocol version 8), the
same four probes ran again on the arm64 VM, all with 0 decode errors:
19.4M hits, 22,000 snapshots and 433 faults reported at the site in 5s
preloaded; 38.9M hits, 42,000 snapshots and 982 faults in 10s with
`goload`; 38.1M hits, 42,000 snapshots and 951 faults in 10s with
`dlopen`. `run-faults.sh` passed every case (preloaded), and agentless
mode (since removed) with the two line probes took 24,000 snapshots with 960 faults
reported at the site. `testprog`'s line loop now also calls `lineStore`
and `lineMulti` (see below), which lowers its rate. Their amd64 test lines
do not qualify on arm64 (they start with `ADRP` and `BL`).

### amd64 (built)

`plan.AMD64At` plans a line probe at the injection PC dyninst picked. The
probe runs before the instruction there, as on arm64, with no prologue
effects. The site gets one of two patches:

- **A 5-byte `jmp rel32`, where that is safe.** It replaces every
  instruction that starts in its 5 bytes (the region), and those run from
  the stub after the probe. When the region holds more than one
  instruction, it has an interior: the instruction boundaries after the
  first. The first PC may be anything (a loop head, a resume point): a
  thread or goroutine that goes there executes the jmp. The interior must
  be a PC that nothing can be at, return to or jump into:
  - A thread executing in the region: the stop-the-world already checks
    every thread's PC against the region and retries.
  - A goroutine parked by async preemption, which the stop-the-world does
    not see: every interior boundary must be an async-preemption unsafe
    point in the `PCDATA_UnsafePoint` table.
  - A return address: only the last instruction of the region may be a
    `CALL`.
  - A jump: no direct branch of the function may target the interior, and
    a function with an indirect jump (a jump table) gets no jmp region at
    all, because its targets are not read. A recovered panic resumes its
    function at the function's `CALL runtime.deferreturn` (the `_func`'s
    `deferreturn` offset, which `binfo` now reads), which must not be in
    the interior either.
  - Only the last instruction may transfer control (branch, call or
    return), so that the code after it in the region is reached only by
    falling through.
- **A 1-byte `int3` otherwise.** It has no interior, so only the
  instruction at the line is displaced, whatever its length. The runtime
  already chains SIGTRAP for fault isolation; when a SIGTRAP's PC is one
  past a probe's `trap_pc`, it sets the PC to the probe's stub and
  returns. The stub runs as if a jmp had brought the thread there: the
  signal context restored every register and the flags. This costs a
  signal per hit (see below).

`dnagent -line-patch` is `auto` (the default: jmp where it is safe, int3
elsewhere), `jmp` (reject lines without a safe region) or `int3`.

Relocation, in the stub's copy of the displaced instructions:

- **RIP-relative operands** get their `disp32` adjusted. The trampoline is
  allocated within ±2GB of the site, so the referent stays in reach;
  lengths do not change.
- **`CALL rel32` and `CALL reg`** are emulated: `push` of the original
  return address (from a literal in the stub), then `jmp` to the target
  (`JMP reg` is the same encoding with another ModRM opcode). The callee
  returns into the function, and tracebacks and `runtime.Caller` see the
  function as the caller. Indirect calls through memory are rejected.
- **`JMP rel` and `Jcc rel`** are re-encoded with a `rel32`; a `Jcc` is
  followed by the jump back for the fall-through path. `RET` is copied.
- **Everything else is copied.** The stub has popped its scratch
  registers and the flags before the displaced instructions run, so
  instructions that use RSP or the flags see the original values.
  `INT3`, `UD2` and indirect jumps at the line are rejected.

The fault remapping covers the instructions that keep their lengths and
come first, which is all of them except an emulated call or branch at the
end. A fault in an int3 site's displaced load, Go's implicit nil check, is
reported at the line, and `recover` works.

dyninst's choice of PC suits this: it is the first `is_stmt` row of the
line, an instruction boundary, and `followLineJump` only moves it forward
past moves to the target of an unconditional jump of the same line. The
stack machine reads registers and the CFA as they are at that PC, and the
handler reports SP as it was before the stub's 40 bytes of pushes.
The stack headroom argument is the same as on arm64 (the stub uses 40
bytes below SP).

**What can be probed.** `cmd/linestat` takes an amd64 binary too: it runs
`plan.AMD64At` at every `is_stmt` row and reports, for the first row of
each line of each function (the PC dyninst picks, before
`followLineJump`), which patch it gets. The rows of a function's
declaration line (its prologue and morestack path) are left out. On the
amd64 `dnagent` (174,303 lines, most of them in dyninst's dependencies and
the Go runtime):

| Line start | Share | Patch |
|---|---|---|
| One instruction of 5 bytes or more | 41.2% | jmp |
| Several instructions, interior unsafe | 7.8% | jmp |
| A shorter instruction followed by an async-preemption point | 38.1% | int3 |
| A branch or call before the 5th byte | 4.9% | int3 |
| In a function with an indirect jump | 4.3% | int3 |
| Other int3-only (branch into the region, end of the function) | 0.6% | int3 |
| In a function `x86asm` cannot decode (AVX assembly) | 3.0% | none |
| `INT3`, `UD2` or an indirect jump at the line | <0.1% | none |

So about half of the lines get a jmp (49.0%), nearly all the rest an int3
(47.9%), and 3.1% neither. The interior rule is what sends most lines to
the int3: Go code is async-preemptible almost everywhere, and the
multi-instruction regions that do qualify are in runs of unsafe points
such as write-barrier sequences. Reading jump tables would move the 4.3% in their functions to
the jmp side when the region allows, and a decoder with AVX support would
cover the assembly functions.

**Testing.** `testprog` has three line-probe targets on amd64, all called
from the line loop, each with a check of its results:

- `lineTarget`'s lines 18 and 20 (as on arm64) start with 3- and 4-byte
  instructions followed by safe points, so they get int3 sites. Line 18's
  load is the nil check that faults on every 1024th call.
- `lineStore` line 79 starts with `CMPL runtime.writeBarrier(SB), $0`, a
  7-byte RIP-relative instruction (a one-instruction jmp region with an
  adjusted displacement); line 80 is a `CALL` to `lineCaller` with its
  arguments in place (an emulated call; `lineCaller` checks with
  `runtime.Caller` that its caller is `lineStore`).
- `lineMulti` line 102 starts in the middle of a write-barrier-protected
  run of stores: two 4-byte stores, the second an unsafe point, make an
  8-byte region of two instructions.

Results on the EC2 c7i.2xlarge, with those five line probes and the two
entry probes, for 10 seconds each, all with 0 decode errors, 0 ring drops,
0 aborted runs, correct stacks and locals in the snapshots, and the
target's checks passing:

| Start | Probe hits | Snapshots | Faults reported at the site | int3 hits |
|---|---|---|---|---|
| `LD_PRELOAD` | 40.3M | 72,000 | 422 | 865,243 |
| `dlopen` | 39.9M | 72,000 | 456 | 933,475 |
| `goload` (static binary) | 40.2M | 74,000 | 445 | 912,374 |

The int3 hits are about 2% of the hits: the line loop is one goroutine,
and each of its iterations takes two signals.

- With `-line-patch int3`, all five line probes take int3 sites: 20.1M
  hits and 37,000 snapshots in 5s, 0 decode errors.
- With `-line-patch jmp`, the agent refuses `lineTarget`: `no jmp region
  at 0x4ddc53: pc 0x4ddc56 inside the patch region is an async preemption
  point (PCDATA_UnsafePoint -1)`.
- With `-no-fault-remap`, the target dies on the first nil call:
  `unexpected return pc for runtime.sigpanic called from 0x3fd023`, an
  address in the trampoline page.
- `run-crash.sh` with the seven probes: after the agent's SIGKILL the
  runtime restored all seven sites (6-byte entry regions, the 1-byte int3
  sites and the 7-, 5- and 8-byte line regions), the live text matched
  the binary, and the second agent's 30,000 snapshots all decoded.
- Agentless mode (since removed) with the seven probes, 5s: 21.5M hits and 42,000
  snapshots (`dlopen`), 21.7M and 42,000 (`goload`), 22.2M and 42,001
  (`LD_PRELOAD`), 0 decode errors.
- Regressions, also on the EC2 machine: the default entry probes
  (`run-dn.sh`, preloaded and `goload`), `run-faults.sh` (preloaded and
  `goload`, every case passed, with abort counts in line with the table
  in [Fault isolation](#fault-isolation-and-agent-crashes)), and
  the first handler's steady and 1ms toggle runs.

**Cost.** `run-bench.sh` with `FUNCS=main.probed@main.go:34`, a line that
starts with a 5-byte store, measures a line probe's hit, with a jmp site
and with `-line-patch int3` (one goroutine, the same machine, 3.2ns per
call without a probe):

| | Entry probe | Line probe, jmp | Line probe, int3 | eBPF entry probe (above) |
|---|---|---|---|---|
| Throttled (1000 snapshots/s) | 294 ns | 306 ns | 2,155 ns | 4,493 ns |
| Snapshot on every hit | 988 ns | 943 ns | 3,023 ns | 6,763 ns |

A jmp line probe costs what an entry probe does. The int3 adds about
1.85µs, the kernel's signal delivery and `rt_sigreturn`, which is still
half of what a uprobe costs on this machine.

**Not supported on amd64.**

- Jump tables are not read; their functions get int3 sites only.
- `CALL` through memory, indirect `JMP`, `INT3` and `UD2` at the line,
  and functions with instructions `x86asm` cannot decode, are rejected.
- The remapping does not cover an emulated call or branch at the end of a
  region. Of those, only a call's push writes memory, below an SP that
  the stack check has given headroom.
- The interior check uses only the `PCDATA_UnsafePoint` table. Go also
  refuses async preemption in assembly functions, in functions without
  locals pointer maps and at PCs whose innermost inlined function is in
  `runtime`, `internal/runtime` or `reflect`; those would allow more jmp
  regions but are not used.
- A line whose jmp region would cover the place of another probe of the
  same attach (two lines less than 5 bytes apart) gets an int3 instead.
  Patches that still overlap are rejected. Probes at the same PC share one
  site.
- Toggling line probes under load (the first handler's toggle test) was not run;
  each run patches and unpatches every site once, and `run-crash.sh`
  restores them through the lease.

### Return probes

Return-address hijacking (replacing the return address on the stack with
a trampoline's) is not viable: Go's tracebacks, which the garbage collector
runs on every goroutine stack, reject return addresses outside Go code.
Return probes patch each return site instead: dyninst puts a return event's
injection points at the start of each epilogue, and the runtime patches
them like lines (on amd64 the epilogue `ADDQ $n, SP; POPQ BP; RET` gives
the jmp region room; otherwise the site takes an int3).

- **Together.** A probe's entry and return sites go in, and come out, in
  one stop of the world. A call whose entry fired before its return was
  patched would hold one of its goroutine's 8 in-progress call slots;
  enough of those make dyninst stop pairing later calls on that goroutine.
  A call in progress when its probe comes out does hold its slot, until
  the next call of the probe at the same stack depth takes it over
  (dyninst reuses such a slot, as with eBPF, where detaching strands calls
  in progress too).
- **Panics.** dyninst's `runtime.recovery` probe is on, so that a call
  unwound by a recovered panic is reported as such rather than holding its
  slot. Its event is at the function's first instruction, which is patched
  like a line. testprog has a probe target that a recovered panic unwinds on
  every other call, `main.unwound` (`dnagent -funcs main.unwound`).
- **Pairing.** The agent's sink pairs entry and return events and
  assembles the fragments of an event with dyninst's event buffer, as
  system-probe does. It also reads the drop notification ring, which reports
  fragments and returns that did not fit in the output ring.

## Fault isolation and agent crashes

A probe runs inside the target, so a bug in the probe program, a
corrupted map or a bad helper must not take the target down, and neither
must the agent dying with probes installed. The kernel gives eBPF the
first by construction (the verifier) and the second by tearing down
uprobes with the file descriptors that hold them. The runtime gets both
the following way.

### Guarded runs

Each probe run (one run of the dyninst program) executes on its run
context's stack through `dynpoc_guarded_call`, which saves the
callee-saved registers on the `g0` stack and records that stack pointer
in the context as its recovery point. A run ends in one of three ways:

- It returns normally.
- **It faults.** The runtime handles SIGSEGV, SIGBUS, SIGFPE, SIGILL and
  SIGTRAP, chaining to the previous handler for anything not its own. The
  handler masks the interrupted stack pointer down to a run context and
  checks that the context is busy, has a recovery point, and belongs to
  the faulting thread. It then rewrites the signal context: the PC
  becomes `dynpoc_guarded_abort` and the stack pointer the recovery
  point. The kernel restores the thread's signal mask on `sigreturn`,
  so nothing longjmps out of a signal handler.
- **It runs over budget.** The control thread's housekeeping (every 1ms), and
  its waits for Go's stop of the world, look at busy contexts. Runs do not read
  the clock: the watchdog times a run from when it first sees it. Once a run has
  lasted a budget of wall time, the watchdog reads that thread's CPU clock, and
  once the thread has used a budget of CPU since then it sends the runtime's
  stop signal to that thread, again every budget until the run ends. The stop
  handler takes the same abort path when it finds the interrupted SP in that
  run. The budget is in CPU time (20ms by default, `-run-budget`) so that a
  descheduled thread is not mistaken for a hung run.

`dynpoc_guarded_abort` restores the registers and returns 1 instead of 0,
and the caller then undoes what the run left behind:

- **Locks.** Map and ring spinlocks store their owner's context ID, and
  the context records which lock it holds. The cleanup releases it with a
  compare-and-swap. Waiters yield the CPU after a short spin, so that one
  waiting on a descheduled holder does not use up its CPU budget.
- **Ring reservations.** The context records the record it reserved; the
  cleanup marks it discarded (a flag next to the busy bit) and commits
  it, so the consumer skips it instead of stopping at it forever.

Each probe counts its aborted runs. When the count reaches the fault
limit (`-fault-limit`, 1 by default), the runtime disables the probe and
flags it, and the agent unpatches it. The probe's last signal, PC and
fault address are kept for the agent to report.

**Testing.** `dnagent -inject` makes every Nth run misbehave (the
injection points are compiled into the runtime and enabled per probe):

| Case | What the run does |
|---|---|
| `segv` | loads from address 16 |
| `trap` | executes `__builtin_trap` (`ud2` and SIGILL on amd64, `brk` and SIGTRAP on arm64) |
| `lock` | faults while holding a map lock |
| `ring` | faults while holding a ring reservation |
| `ring-committed` | faults right after committing a ring record: the abort must leave the record alone, since the consumer may already have read it and a later record may have taken its space |
| `stack` | recurses into its context's guard page |
| `hang` | spins until stopped |

`badread` instead runs `testprog -bad-pointers`, where one in 64 requests
passed to `main.handle` has `Next` pointing at a `PROT_NONE` page, so the
probe reads a bad address. `bpf_probe_read_user` is `dynpoc_copy_user`, an
assembly copy whose loads may fault: the fault handler resumes a fault
inside it at a fixup that returns an error, the way the kernel's exception
table handles copies from user memory, so the read fails as in BPF and
the run goes on. The case checks that such reads happened (about 1,500 in
5s) and that no run was aborted. The snapshots that hit the bad pointer do
not decode ("root data item marked as a failed read"), with eBPF as well:
that is dyninst's handling of a failed read, not the runtime's.

`run-faults.sh` runs each one for 5s against `testprog` with a fault
limit high enough to keep the probes on (injected every 1000 runs; 5000
for `stack`, 20000 for `hang`, with a 5ms budget), plus `disable` with
the default limit. Each case checks that the target survives with
correct results, that aborted runs were counted (and that none went
over budget except in `hang`), that every snapshot still decodes, and
that the ring's consumer reaches its producer once the probes are off.
Aborted runs per case:

| Case | arm64 VM, preloaded | amd64 EC2, static binary (`goload`) |
|---|---|---|
| `segv` | 16,163 | 21,309 |
| `trap` | 17,266 | 19,925 |
| `lock` | 12 | 12 |
| `ring` | 12 | 12 |
| `stack` | 3,389 | 4,256 |
| `hang` | 630, over budget | 632, over budget |
| `disable` | 2; both probes disabled and unpatched | the same |
| `badread` | 0, with about 1,500 failed reads | the same |

Both architectures also passed with the other start method (amd64
preloaded, arm64 `goload`). `lock` and `ring` abort only a dozen runs
because only the runs that take a snapshot (about 6,000 per probe here)
take a map lock or reserve ring space, and one in 1000 runs is chosen. Two negative controls show that the cleanup matters: without
releasing the lock, `lock` sees 858 runs over budget (every later run on
that map spins) and the probe hit rate drops 25-fold; without discarding
the reservation, the ring consumer stops at the aborted record
("ring consumer stuck at 210152 of 5338288").

### Agent liveness

The agent holds a lease. It bumps `heartbeat` in the shared memory four
times per lease period (`-lease`, 2s by default) and sets the period
there. The runtime's housekeeping measures the time since the counter
last moved, with its own clock. When the period passes, it disables
every probe and restores every patched site from the original bytes it
recorded when it patched it (`OP_PATCH_SET` keeps a site table in the shared
memory), with the same stop-the-world as any patch.

A new agent sends `OP_RESET` when it attaches, which does the same, so
it can take over from one that died without waiting for the lease. It
also skips the records left in the rings, which came from the previous
agent's program.

`run-crash.sh` starts `testprog` and runs an agent that SIGKILLs itself
2s after attaching, with a 500ms lease. Then `dnagent -inspect`
(which takes the runtime from the target's next handoff, without resetting
it, and reads `/proc/<pid>/mem`, so `sudo` where ptrace is restricted) compares each recorded site's live text with the binary,
and a second agent attaches and probes for 4s. On both architectures
the runtime logged that the heartbeat stopped and restored both sites,
the live text matched the binary, and the second agent's snapshots all
decoded.

### What is not covered

- **Wild writes.** A run that writes through a bad pointer into the
  target's memory, rather than faulting, corrupts it silently. The
  program reads the target only through `bpf_probe_read_user`
  (`dynpoc_copy_user`), so only the runtime's own maps and rings are
  written to, but a bug there is not contained. Memory protection keys
  (`pkey_mprotect`, available on the EC2 instance) could keep the
  target's memory read-only while a run executes, on amd64 at least.
- **Faults outside a run.** The trampolines, the register saving before
  the context switch, and the runtime's control thread are not guarded.
  They are small and fixed, not per-probe code. The control thread reads
  the target's memory with `process_vm_readv`, which cannot fault: a
  guarded copy there faulted into a foreign SIGSEGV handler that had been
  installed in front of the runtime's, and that handler crashed the
  target. The control thread still inherits its creating thread's
  thread-local pointer, which a foreign handler may read.
- **Foreign fault handlers.** A guarded read in a run on an application
  thread recovers only if the fault reaches the runtime's handler: a
  handler that the target installs in front of it, and that does not pass
  the fault on, takes it instead. The runtime puts its handler back in
  front before it stops threads with a fault signal, but not before every
  run.
- **A lost lease costs the probes** but nothing else: the runtime cannot
  tell a dead agent from one that is stuck for longer than the period.
  Once a lease expired, the runtime refuses to install probes (`ESTALE`)
  until the agent starts a new lease or resets: a stuck agent that resumes
  could otherwise install probes that no lease would remove. Restoring a
  site stays allowed. The driver reports the refusal as
  `driver.ErrLeaseLost`, and the session can then only be detached:
  detaching skips the sites, which the runtime restored, and only disables
  the probes and collects their records.

## Cost of a probe hit compared to eBPF

`run-bench.sh` measures what a hit costs the probed goroutine, with the
runtime and with eBPF. Both run the same program: dnagent compiles a log
probe on `benchprog`'s `main.probed(worker, seq int, s string, f
float64)` with dyninst, and either loads it into the runtime or, with
`-ebpf`, loads it into the kernel with dyninst's loader and attaches it
with uprobes, as system-probe does. `benchprog` calls `main.probed` in a
loop and prints its call rate. Each mode runs 15s with the agent attached
for 11s, and the median rate over the attached seconds gives the time per
call. The cost of a hit is that time minus the time with no probe (2.4-3.2
ns). "Program" is the CPU time the kernel reports for the eBPF program
itself (`RuntimeStats`), which excludes the uprobe's trap.

Time per hit, one goroutine:

| | arm64 runtime | arm64 eBPF | amd64 runtime | amd64 eBPF |
|---|---|---|---|---|
| Throttled (1000 snapshots/s) | 155 ns | 1,237 ns (program 63 ns) | 284 ns | 4,493 ns (program 69 ns) |
| Snapshot on every hit | 647 ns | 4,346 ns (program 3,244 ns) | 903 ns | 6,763 ns (program 2,161 ns) |

Four goroutines (on 8 vCPUs):

| | arm64 runtime | arm64 eBPF | amd64 runtime | amd64 eBPF |
|---|---|---|---|---|
| Throttled | 837 ns | 1,564 ns (program 94 ns) | 762 ns | 4,992 ns (program 172 ns) |
| Snapshot on every hit | 1,761 ns | 4,280 ns (program 2,773 ns) | 1,642 ns | 6,822 ns (program 1,636 ns) |

arm64 is the Parallels VM on Apple silicon (kernel 6.8, one uprobe per
attach point); amd64 is the EC2 c7i.2xlarge, a Sapphire Rapids VM
(kernel 7.0, `uprobe_multi`). Go 1.27.

- **Throttled hits** are where most hits land in production. The
  uprobe's trap into the kernel and back costs 1.2us on arm64 and 4.4us
  on amd64, against a program that takes under 100ns. The runtime's
  patched branch, register save and stack switch, with the same throttling
  logic, cost 155ns and 284ns: 8 and 16 times cheaper.
- **Snapshots** cost 4.3-6.8us with eBPF, of which the program is
  1.6-3.2us. In the runtime the whole hit costs 0.65-0.9us. Before the
  guarded copy, when each `bpf_probe_read_user` was a `process_vm_readv`
  system call, a snapshot cost 3.1us (arm64) and 3.4us (amd64).
- **Contention.** With four goroutines the runtime's throttled hit costs 5
  (arm64) and 2.7 (amd64) times more than with one, while the eBPF one
  grows much less. Each hit increments counters that every thread shares
  (the probe's hit count, the runtime's statistics) and updates the
  probe's throttling state, so the cache lines bounce between CPUs.
  Per-context counters would likely remove most of it; not done.
- Loading the runtime without a probe costs nothing measurable on arm64.
  On amd64 with four goroutines the call took 3.90ns instead of 3.17ns;
  not investigated.

These are lower bounds: the loop keeps every cache warm, and the snapshot
is small (two ints, a short string and a float, plus the stack). The
arm64 eBPF runs at a snapshot per hit, and at four goroutines also the
throttled one, decoded half of the events they checked with "root data
item marked as a failed read" and delivered more records than hits. That
does not change the timing, but it is a dyninst bug under investigation;
the runtime's events all decoded.

## Compiling and decoding in the program (measured, removed)

An earlier version also ran the agent's work inside the program: `testprog
-agentless` compiled the probes from `/proc/self/exe`, loaded and patched
them, and decoded the snapshots, with `internal/driver`, through the same
shared memory and mailbox. It worked with every start method (16-19M hits
and 12,000 snapshots in 5s, 0 decode errors, on the arm64 VM) and was
removed because Live Debugger probes arrive through Remote Config, which
the agent serves: only the core Agent receives probes, compiles them and
decodes the snapshots. What it measured is the cost of doing that work in
the application, in a quiet process:

- **Compiling** two probes took 275-327ms of wall time and 221-239ms of
  CPU, and allocated 121MB; the heap in use grew by 8-9MB and the RSS by
  11-12MB.
- **Decoding** a snapshot took 17-19µs of CPU: about 2% of a core per
  probe at 1,000 snapshots per second.
- **The binary** grows; see below.

### Binary size

The program now links only the loader and the handoff, 0.31MB over the
tracer ([the agent side](#the-agent-side)); the compiler and decoder are
in the agent. This section measured what compiling and decoding in the
program would cost, which is what moved them out.

Compiling and decoding in the program links dyninst's compiler and decoder
into it. As
dyninst stands, that brings much more: `pkg/dyninst/loader`, needed for its
serialization, also loads programs into the kernel, so it imports
`pkg/ebpf`, the agent's configuration, `cilium/ebpf`, and the agent's
telemetry (Prometheus, protobuf, `net/http`, TLS). The pools in
`pkg/dyninst/htlhash` and `pkg/network/go/binversion` brought the
telemetry in as well, through `pkg/util/sync`. Three changes keep those
out:

- the load-time constant setters move out of `loader.go`, and the
  `dyninst_native` build tag leaves `loader.go` (the kernel loader) out,
  keeping the serialization;
- `htlhash` and `binversion` use `sync.Pool` instead of
  `pkg/util/sync`'s typed pools, which wrap it.

That takes the program from 496 packages to 233. Sizes of `testprog`,
static (`CGO_ENABLED=0`) builds on arm64, with dd-trace-go v2.12.0 linked
and started under the `tracer` tag for comparison:

| Build | Size | Over the plain program |
|---|---|---|
| plain | 3.3MB | |
| compiler and decoder, with the kernel loader (`-tags bpf`) | 17.0MB | +13.7MB |
| compiler and decoder (`-tags bpf,dyninst_native`) | 9.3MB | +6.0MB |
| tracer | 19.9MB | +16.6MB |
| tracer, compiler and decoder, with the kernel loader | 26.8MB | +23.5MB (+6.9MB over the tracer) |
| tracer, compiler and decoder | 23.7MB | +20.4MB (+3.8MB over the tracer) |

A program that already has the tracer pays 3.8MB for the compiler and
decoder,
because the tracer already links much of what dyninst uses (`debug/elf`,
`debug/dwarf`, `encoding/json`, `regexp`, `compress/zlib`, crypto). `libdynpoc.so`
comes on top, as a file (or embedded): 0.6MB as built, 130KB stripped
(88KB of code). What remains is mostly
dyninst itself (irgen, the decoder, the compiler), DWARF and ELF reading,
and both architectures' disassemblers (`golang.org/x/arch`, 460KB of
symbols, which a build for one architecture could halve). The
`.noptrbss` section of 32MB in these builds is the FIPS random generator's
buffer (`crypto/internal/fips140/drbg.memory`, which `crypto/rand` brings
in, here through `pkg/dyninst/object`): it takes no space in the file and no memory until it is
touched.

`cmd/sizeprobe` measures the pieces apart: a small program that links one
set of them (chosen by build tag, `part_runtime`, `part_plan`,
`part_compile`, `part_decoder`, `part_all` or `part_tracerprobes`) and never runs them. Over the
same program with the tracer (static, arm64):

| What the app links | File | Without DWARF |
|---|---|---|
| the runtime client (start, mailbox, ring) | +0.29MB | +0.20MB |
| that and the arm64 patch planner | +0.89MB | +0.67MB |
| everything but the decoder | +3.37MB | +2.62MB |
| everything | +3.95MB | +3.05MB |

The probe compiler (irgen, the stack-machine compiler, and the DWARF,
ELF and type reading they need) is most of it, about 2.5MB. Decoding
on the backend instead, shipping raw events, saves only 0.6MB: the
decoder shares its type and DWARF reading with the compiler. Compiling
on the backend too would leave the runtime client and the planner, under
1MB; the planner has to stay in the app, because it disassembles the
running code and builds stubs at addresses known only at run time. Both
moves have costs:

- Raw events carry memory as read, so redaction (`pkg/dyninst/redaction`,
  which the decoder applies) would happen off the host, unless the
  compiler leaves the redacted fields out of what it reads.
- The backend would need each binary's debug info, to compile probes and
  to decode events against.
- Raw events are smaller than decoded snapshots (about 430 bytes against
  1.3 to 1.8KB here), which saves sending.

Smaller cuts without moving anything: one architecture's disassembler
(about 0.1MB of symbols), keeping `pkg/util/log` and its scrubber out
of dyninst's packages (about 0.1MB), and fewer generic instantiations.
Go doubles what code costs: `.gopclntab` (function tables for stack
unwinding and the GC) is about as large as `.text`, and DWARF adds a
third on disk. Mapped code that never runs costs little memory.

## The agent side

Only the core Agent receives probes and decodes: there is no dyninst
process (no system-probe), and nothing is compiled or decoded in the
program. The tracer's part, `tracerprobes`, uses a dd-trace-go branch,
`andrei/live-probes-poc` (on v2.12.0), that adds one small package,
`ddtrace/tracer/liveprobes`, where a package registers a hook. When one is
registered and Dynamic Instrumentation is on, the tracer starts it with
the service, environment, version, runtime ID and git metadata, and stops
it when the tracer stops. A program opts in by importing `tracerprobes`,
whose hook starts the runtime with `goload`, from the file named by
`DD_LIVE_PROBES_RUNTIME`, and hands it to the agent. The tracer still
subscribes to `LIVE_DEBUGGING` in Remote Config, as it does without the
branch; the hook acknowledges every configuration, and does nothing with
them.

The agent finds the probes the way system-probe does today: through the
Remote Config service's subscription stream (`CreateConfigSubscription`,
`TRACK` by runtime ID), which relays, whenever the tracer polls, the paths
of every configuration that applies to it and the files it did not have.
So the configurations reach the agent through the tracer's own poll, with
no second Remote Config client. `agentprobes.Serve` takes the
connections, tracks each process's runtime ID, and for each process:

- turns the relayed paths and files into probe changes (a file whose
  content changed, a path no longer matched) and the symbol upload
  setting;
- parses the probes with dyninst's `rcjson`, compiles the whole set
  against the executable the process passed (read once, at the first
  install), and replaces the installed program;
- drains the output ring on a goroutine, decodes the snapshots, and
  uploads them to the trace agent's `/debugger/v2/input` with dyninst's
  `uploader`;
- reports RECEIVED, INSTALLED, EMITTING and ERROR statuses to
  `/debugger/v1/diagnostics`, with the probe's issues (a missing
  function, say) in the ERROR status;
- uploads the symbol database to `/symdb/v1/input` when a
  `LIVE_DEBUGGING_SYMBOL_DB` configuration asks for it, from the
  executable's descriptor, once per process;
- when the process disconnects, stops; when the agent stops, removes the
  probes first.

In the core Agent, `Serve` would run in process, with the Remote Config
service's subscription and the trace agent's intake. `cmd/fakeagent` hosts
it the same way: the subscription is dyninst's `MockAgentRCServer` over an
in-process gRPC connection (as dyninst's end-to-end test does), and the
uploads go to its own intake.

dyninst is not its own Go module, so the PoC's `go.mod` replaces
dd-trace-go with the branch's worktree, at `../dd-trace-go-live-probes`
(next to this worktree, where the VM can see it).

`run-tracer.sh` starts `cmd/fakeagent`, built on dyninst's
`MockAgentRCServer`, and then `testprog` with the tracer and
`tracerprobes`. The fake agent serves the probes in phases. A phase
starts once the agent reports every probe of it INSTALLED or ERROR, and
lasts its duration from there, so a slow install does not shorten it. The
fake agent checks that:

- every probe of a phase sends snapshots in it, and no other does;
- every probe reports EMITTING and no ERROR, and the one that must fail
  (`!main.noSuchFunction`) reports ERROR and nothing else;
- the tracer reports each configuration as acknowledged, including the
  probe that must fail;
- no snapshot is malformed.

The results below up to the binary size were measured when the tracer
ran this same code in the program (the applier compiled from
`/proc/self/exe`, decoded and uploaded itself), before it moved to the
agent. The steps are unchanged; in the agent they no longer compete with
the program's goroutines for its scheduler. With the agent, the same
phases (16 workers, static and cgo builds) send the same snapshots, and
an update is reported installed 190-320ms after the fake agent publishes
it on the arm64 VM, and 260-550ms on the amd64 EC2 machine.

**Results** (arm64 VM with 8 CPUs, 16 workers; phases: 2s with none; 4s
with two entry probes and one on a missing function; 4s with an entry
and two line probes; 3s with none). Ten static builds, five on an idle
VM and five with four busy loops on it:

| VM | Runs passed | Snapshots per run | Install time per update | Removal |
|---|---|---|---|---|
| idle | 5 of 5 | 2,500 | 1.1-1.8s | about 100ms |
| 4 busy loops | 5 of 5 | 2,500 | 2.3-3.9s | about 100ms |

Each probe sends 400 snapshots in its 4s phase (its 100/s rate limit),
plus about 100 while the next update is installed, until the old program
is replaced. The cgo build behaves the same. Before phases waited for the
install, a phase was timed from publication, and an install slowed by load
ate into it: the same runs sent between 800 and 1,500 snapshots. These
install times predate the reuse of the target described next.

**Install time.** An update's install steps, from the applier's log, in
`testprog` built with the tracer (26MB):

| Step | 16 workers | 1 worker |
|---|---|---|
| reading the binary (`binfo`: symbols, `runtime.g` offsets, parameters) | 350-490ms | 150-160ms |
| opening its DWARF | 110-150ms | 45-60ms |
| the type and symbol tables, for the decoder | 80-125ms | 20-45ms |
| dyninst's IR generation | 150-280ms | 52-64ms |
| dyninst's compiler and serialization | 1-2ms | 1ms |
| removing the previous program | 50ms | 50ms |
| loading the program into the runtime | 10-40ms | 9-16ms |
| patching | 2-6ms | 1-4ms |

`testprog`'s workers spin, so with 16 of them on 8 CPUs the install
competes for the CPU inside the same Go scheduler, and every step takes
2.5-3 times longer. With one worker the steps take what they take in a
separate process.

The binary does not change for the life of the process, so the applier
reads it once, at its first install (a `driver.Target`), and every later
update only generates, compiles and loads the probes: 120ms of work with
one worker, and the update is applied 180-210ms after the fake agent
publishes it, one Remote Config poll more. The first install still pays
for reading the binary (230ms with one worker, 570ms with 16). It is not
read at startup, so that a process that never gets a probe does not keep
its DWARF decompressed in memory; a process that got one keeps it until
it exits.

With eBPF (`dnagent -ebpf`, as system-probe does it, from another process
and against the same binary, three runs each): dyninst's pipeline takes
the same 240-310ms, then loading the program into the kernel (the
verifier) takes 92-106ms and attaching the uprobes 20-40ms. Loading into
the runtime and patching take 65-85ms. The steps specific to each
mechanism are of the same order, and both are small next to reading the
binary and generating the IR, which system-probe does too. The runtime
does not need the verifier, but the program it runs is the one the
verifier would accept, unchanged.

**Binary size** (`cmd/sizeprobe`, static arm64): with the compiler and
decoder in the agent, importing `tracerprobes` takes a program with the
tracer from 20.5MB to 20.8MB (+0.31MB; without DWARF, 15.5MB to 15.7MB,
+0.21MB): the Go loader, the handoff and the hook. When the tracer ran the
probes itself, the same import cost 4.1MB, most of it
[the compiler and decoder](#binary-size).

What is not done:

- The runtime library comes from a file; a tracer would embed it.
- `agentprobes` runs in `cmd/fakeagent`, not in the core Agent: it would
  need the Agent's Remote Config service in process and the trace agent's
  intake (or the Agent's forwarder) for the uploads.
- The tracer still runs its own `LIVE_DEBUGGING` subscription, which is
  what the agent follows; a tracer that hands its runtime over could stop
  doing anything else with it.
- Every update compiles every probe again and replaces the whole
  program, and the runtime leaks the previous program's maps. Updates for
  every process are applied on the subscription stream's goroutine, one
  at a time.
- A run in flight while a program is replaced could read the new maps
  with the old program. Detaching unpatches every site first, so only a
  run already past the patch can see it; the PoC has not seen it happen.
- One probe that cannot be attached (as opposed to one whose function
  is missing, which is reported and skipped) fails the whole update: the
  set is compiled and installed as one program.
- A configuration that does not parse is only logged: the tracer
  acknowledges it, and no status reports it.
- EMITTING is reported once per probe for the life of the process.
- When the tracer stops, it disconnects, and the agent takes that for an
  exit: the probes stay until the runtime's lease expires.
- No probe budgets beyond the snapshot rate, and capture expressions and
  conditions only as far as dyninst supports them.
- The symbol upload sends no agent version and uses the default HTTP
  client, so it cannot reach an agent over a Unix socket.

### system-tests

These runs predate the move to the agent, when the tracer ran the probes
itself. They have not been repeated since: the system-tests agent is a
stock Agent image, which does not host `agentprobes`, so the weblog's
runtime has no one to hand itself to.

The system-tests repository has end-to-end debugger scenarios. In them, a
real agent proxies Remote Config from a mocked backend to a weblog
container, and the tests check what the agent forwards. `cmd/weblog` is
the Go weblog's debugger endpoints (`debugger.go` is a verbatim copy, so
that the line probes' line numbers match), served by `net/http` with the
tracer and `tracerprobes`. A system-tests branch,
`andrei/liveprobes-poc`, adds:

- a weblog variant, `net-http-liveprobes`, whose Dockerfile copies a
  prebuilt `weblog` and `libdynpoc.so` from `binaries/liveprobes/`;
- for that variant, debugger scenarios that run without system-probe,
  with an unprivileged agent;
- the variant's source file name (`weblog`) for line probes.

The tests run unchanged:

```bash
CGO_ENABLED=0 go build -o bin/weblog ./cmd/weblog
```

```bash
./build.sh golang -w net-http-liveprobes && ./run.sh DEBUGGER_PROBES_SNAPSHOT
```

**Results** (Docker Desktop on arm64, agent 7.84.4):

| Scenario | Passed | Failed | Other |
|---|---|---|---|
| `DEBUGGER_PROBES_SNAPSHOT` | 9 | 2 | 22 skipped, 4 xfailed |
| `DEBUGGER_PROBES_SNAPSHOT_WITH_SCM` | 4 | 0 | |
| `DEBUGGER_EXPRESSION_LANGUAGE` | 6 | 0 | |
| `DEBUGGER_SYMDB` | 3 | 0 | 1 xpassed |
| `DEBUGGER_INPRODUCT_ENABLEMENT` | 4 | 0 | 1 xpassed, 1 xfailed |

The two failures are the method capture expression tests: their
expressions are evaluated at the method's exit, and there are no return
probes. The skipped tests are ones system-tests skips for Go. These fixes
came out of the runs:

- The arm64 prologue emulation handled only small frames. Large frames
  set up the frame through R20 (`SUB $n, RSP, R20; STP (R29, R30),
  -8(R20); MOVD R20, RSP`), and method value wrappers (`-fm`) spill their
  argument registers in the prologue, where DWARF already locates the
  arguments. Both were then replayed by the prologue emulation, which the
  stub's copy of the prologue has since replaced.
- Configurations whose probes cannot be installed were reported as Remote
  Config apply errors; they are now acknowledged, with an ERROR status.
- Snapshots lacked the `git.commit.sha` and `git.repository_url` tags.
- The symbol database upload.

## Running

The runtime needs a C compiler (it builds with `-nostdlib`; libgcc is the
only library it links, statically). The agents build dyninst's packages,
which need the generated settings (`dda inv schema.codegen`, which any
`dda inv` task also runs).

```bash
./run-dn.sh 5
```

```bash
AGENT_FLAGS=-toggle-interval=1ms ./run-dn.sh 30
```

```bash
LIB=libdynpoc-test.so DYNPOC_NO_STW=1 AGENT_FLAGS=-toggle-interval=1ms ./run-dn.sh 20
```

With a cgo target:

```bash
LOAD=cgo ./run-dn.sh 5
```

Fault isolation and agent crashes:

```bash
./run-faults.sh 5
```

```bash
./run-crash.sh
```

```bash
./run-tracer.sh
```

The cost of a hit (the eBPF modes need `sudo` and the event program built
with `bazel build //pkg/dyninst/ebpf:dyninst_event` on Linux):

```bash
BPF_OBJ=bazel-bin/pkg/dyninst/ebpf/dyninst_event.o ./run-bench.sh 1
```

Line probes, next to the default entry probes (arm64; on amd64 they get
int3 sites):

```bash
AGENT_FLAGS="-funcs main.probed,main.handle,main.lineTarget@lines.go:18,main.lineTarget@lines.go:20" ./run-dn.sh 5
```

The amd64 line probes, which also cover jmp regions (`-line-patch int3` or
`jmp` forces one kind of site; the same `-funcs` work with `AGENT_FLAGS`
for `run-crash.sh`):

```bash
AGENT_FLAGS="-funcs main.probed,main.handle,main.lineTarget@lines.go:18,main.lineTarget@lines.go:20,main.lineStore@lines.go:79,main.lineStore@lines.go:80,main.lineMulti@lines.go:102" ./run-dn.sh 10
```

How many lines of a binary can be probed, and the plan for each line start
of some functions:

```bash
go run ./cmd/linestat bin/dnagent
go run ./cmd/linestat -show '^main\.line' bin/testprog
```

The `DYNPOC_NO_STW=1` command is the negative control and is expected to
crash on amd64; on arm64 it passes (see "Negative control" under
[Results](#results)).
