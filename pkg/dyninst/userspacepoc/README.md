# Userspace entry probes for Go without eBPF (proof of concept)

This directory is a throwaway proof of concept. It shows that the Live
Debugger's probe mechanism can run without a privileged process. No eBPF, no
uprobes and no ptrace are involved. Instead:

- a small runtime library is loaded into the Go program,
- the library patches the program's own text in place,
- each probe hit runs a native handler on the goroutine's `g0` stack and writes
  an event to a ring in shared memory, and
- an ordinary agent process running as the same user tells the library what to
  patch and consumes the events.

It is a standalone Go module, so `GOWORK=off`; it does not use the
repository's build tooling. Nothing in the agent proper depends on it.

## Pieces

| Path | What it is |
|---|---|
| `runtime/` | `libdynpoc.so`, which is C plus a trampoline body per arch (`tramp_amd64.S`, `tramp_arm64.S`). `dynpoc.h` is the shared-memory protocol. |
| `internal/proto` | The Go mirror of `dynpoc.h`: the command mailbox and the event ring consumer. |
| `internal/binfo` | Reads `/proc/<pid>/exe`. ELF symbols locate the function. DWARF gives the `runtime.g`/`runtime.m` field offsets and the function's parameters, which are assigned to ABIInternal registers. |
| `internal/plan` | Picks the patch region for each arch, checks that it is safe, and generates the per-probe stub and the patch bytes. |
| `cmd/target` | The stress program described below. |
| `cmd/agent` | Attaches the probe, toggles it, consumes the events and checks them. |
| `run.sh` | Builds everything and runs one experiment: `./run.sh steady\|toggle [agent secs] [target secs]`. `TARGET_FLAGS` and `AGENT_FLAGS` pass extra flags through. |

## How a probe is installed

1. **Inspect the binary.** The agent reads the binary and
   `/proc/<pid>/maps`. It then plans the patch region from the function's
   bytes in the file.
2. **Set up the runtime.** The agent sends `CONFIG` with the struct offsets,
   then `ALLOC_NEAR`, which maps an RWX page within branch range of the site.
   It generates the per-probe stub for that address and sends `WRITE`. It
   also fills in the probe's argument description (registers, kinds) in
   shared memory.
3. **Patch.** The agent sends `PATCH` with the new bytes and the region
   bounds. The runtime's control thread stops every other thread:
   - It reads `/proc/self/task` with `getdents64` into a static buffer. No
     malloc is allowed while threads are stopped.
   - It sends each thread `SIGRTMIN+8` with `tgkill`, and repeats both steps
     until a pass finds no new threads.
   - Each signal handler records its interrupted PC and SP. It notes whether
     the SP lies on the thread's alternate signal stack, which means the signal
     interrupted another signal handler (Go's). It then acknowledges and sleeps
     on a futex.
   - If any thread's PC is strictly inside the region, or any thread is in
     such a nested handler, the control thread releases everyone and retries.
     A nested handler's own saved context may point inside the region.
   - Otherwise it `mprotect`s the text page RWX, writes the bytes, restores
     RX and flushes the instruction cache.
   - Finally it releases the threads. Each runs `cpuid` (x86) or `isb`
     (arm64) before going back to the program.
4. **Remove.** Removal is the same `PATCH` with the original bytes.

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
  site unless every PC strictly inside the region is unsafe (or
  restart-at-entry). On arm64 the patched instruction is itself a safe point,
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
   the goroutine stack: 32 bytes on amd64, 48 on arm64. The check guarantees
   far more headroom than that.
3. It jumps to the **shared body** in `libdynpoc.so`.

The shared body:

1. Walks `g → m → g0` and switches `SP` to `g0.sched.sp`, or to
   `g0.stack.hi` if that is zero. This is the technique dd-trace-c's
   `libdd_go_hook` uses.
2. Saves state:
   - amd64: the integer registers, plus `fxsave` for the x87/SSE state.
   - arm64: x0-x30, NZCV, FPSR, FPCR and q0-q31.
3. Calls the C handler.
4. Restores state and switches back to the goroutine stack.
5. Returns to the stub, which pops its scratch registers, runs the displaced
   instruction (arm64 only) and jumps back into the function.

No C code ever runs on the goroutine stack, which is the problem that rules out
Frida's interceptor (about 800 bytes of context spilled before any C runs) and
therefore bpftime.

The **handler** works like this:

- It reads the goroutine ID through `g`.
- It captures integer and string arguments from the saved registers. String
  bytes are read with `process_vm_readv`, so a bad pointer fails instead of
  faulting. This is the analogue of `bpf_probe_read_user`.
- It publishes an event to a lock-free bounded MPSC ring (Vyukov) in
  `/dev/shm/dynpoc.<pid>`.

## The stress target

`cmd/target` calls `main.probed(worker, seq int, s string)` with
`s == fmt.Sprintf("w%d-%d", worker, seq)` under the following conditions:

- 16 workers on 8 CPUs.
- Recursion depth 0 to 48 with 512-byte frames, so stacks keep growing and
  being copied.
- Every 16th call is made in a new short-lived goroutine.
- Every 64th call goes through a cgo call.
- `runtime.GC()` runs every 20ms.
- The CPU profiler runs at 1kHz, so SIGPROF arrives constantly.
- Ordinary async preemption (SIGURG).

The target checks every result, so a clobbered register or a corrupted stack
makes it panic. With `-tight N`, N more goroutines call `probed` in a tight
loop as workers 1000+, which keeps threads near the patch site.

The agent checks every event:

- **Order.** Each worker's sequence numbers must strictly increase. In steady
  mode, gaps are also errors unless the ring dropped events.
- **Values.** The captured string must equal the expected one, and the
  goroutine ID must look sane.

## Results

Each run is one `run.sh` invocation. Every run below passed: the target
reported `target OK`, and the agent found no duplicates, no gaps in steady
mode, and no bad strings or goroutine IDs.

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

**Cost per hit.** This was measured with one goroutine calling `probed` in a
tight loop, comparing calls/s with no agent against events/s while the probe
was installed (about 4s). The handler captures two ints and one string.

| Arch | Unprobed call | Probe hit |
|---|---|---|
| amd64, c7i.2xlarge | 6.9ns | ~510ns |
| arm64, VM | 2.1ns | ~260ns |

These numbers cover the whole path:

- the trampoline,
- the switch to g0,
- the `fxsave` or q-register save,
- the ring claim,
- `clock_gettime`, and
- one `process_vm_readv` syscall for the string.

The syscall is likely the largest part. A kernel uprobe is a trap into the
kernel on every hit; this PoC did not measure one for comparison.

**Negative control.** With `DYNPOC_NO_STW=1`, the runtime writes the patch
bytes with no stop-the-world. In 3 out of 3 x86 toggle runs, the target
crashed within 20s, jumping to a partially written `jmp` target (for example
`pc=0x765d7fe0`). The synchronization is necessary.

**Why "PC inside" retries are 0 for the real region on x86.** The region
check never fired on amd64, even with tight loops. The likely reason is that
Intel and AMD cores macro-fuse `CMP` + `Jcc` into one micro-op, so an
interrupt cannot be taken between them. The interrupted PC is then never the
`JLS`. The check is still required for correctness: a CPU that does not fuse
the pair, or a non-fusable pair, would expose the gap. `-check-whole-func`
widens the checked range to the whole function, which shows that the
retry-until-clear loop works under load.

## Shortcuts and cases not covered

**What can be probed**

- **Entry probes only.** There are no return probes, line probes or
  mid-function sites. Mid-function sites need extra work:
  - Relocation of arbitrary instructions: RIP-relative operands, `CALL`s that
    leave return addresses pointing at the trampoline, and so on.
  - Choosing sites from the PCDATA unsafe-point table. The table reader
    exists (it verifies the entry site); mid-function sites would need
    regions that are entirely unsafe or a single instruction.
  - Jump-table target analysis.
  - Saving flags. amd64 clobbers RFLAGS before it saves them, which is fine
    only because the flags are dead after the prologue's `JLS`.
- **Supported prologues.**
  - amd64: small and medium frames, meaning `CMPQ SP|R12, 16(R14); JLS`.
  - arm64: `ldr x16, [x28,#16]` with a `B.LS` within the first six
    instructions, followed by a non-PC-relative instruction.
  - Rejected: nosplit and frameless leaf functions (no stack check) and huge
    frames (more than 4KB, a different sequence). Those would need another
    site choice or the int3 fallback.
- **pclntab layout.** The unsafe-point reader handles the Go 1.20+ 64-bit
  `.gopclntab` layout only, and takes the text start from `runtime.text` when
  the header field is left for a relocation (external linking).
- **Branch-target analysis covers direct branches only.** On amd64, decoding
  stops at the first decode error, which rejects the probe.
- **Arguments.** Only integer-class register arguments are captured: integers,
  bools, pointers and strings. Floats, structs other than string, and
  stack-passed arguments are rejected. The register assignment re-derives
  ABIInternal for these simple cases instead of using DWARF location lists.
- **One probe per agent run.** The protocol has 64 slots.

**What the handler does**

- **No dyninst integration.** The handler is a fixed C capture function. It
  is not dyninst's `event.c` stack-machine interpreter compiled natively
  against a BPF-helper shim, which is phase 2. So there are no stack traces,
  conditions, rate limiting, snapshot encoding or symdb.
- **Saved register state is incomplete.**
  - amd64: `fxsave` saves x87/SSE only, not the upper YMM/ZMM halves or the
    AVX-512 mask registers. That is fine at function entry, because
    ABIInternal passes floats in the low 128 bits of X0-X14, but not
    mid-function in AVX code.
  - arm64: SVE state is not saved.

**Process requirements**

- **Dynamically linked cgo/glibc binaries started with `LD_PRELOAD`.** Static
  binaries and already-running processes are not supported. Supporting them
  would mean one of these:
  - SSI-style injection at exec (dd-trace-c's static launcher work).
  - A one-time ptrace attach to load the runtime.
- **The handler relies on libc TLS.** It uses errno and an initial-exec
  `__thread` tid cache, and both depend on cgo mode. Non-cgo Go programs
  point `fs` at Go's own TLS and have 16KB g0 stacks.
- **Memory protections.** The runtime uses an RWX trampoline pool and makes
  text temporarily RWX. That breaks under SELinux `execmem`/`execmod` denial
  or any W^X policy; there is no `memfd` or double-mapping fallback.
- **Trampolines are never freed.** One page is leaked per probed site. The
  toggle test reuses the same page.
- **The stop-the-world signal is `SIGRTMIN+8`.** The handler is installed
  lazily, well after Go's `initsig`. If the program calls `signal.Notify` on
  that signal, Go reinstalls its own handler and the stops time out.
- **Threads that block the signal.** Threads that block the signal for a
  long time, or threads that never ack within 200ms, make the round retry.
  That case was never observed.
- **Unhandled thread states.**
  - vfork children (Go's `os/exec`) share the address space but are not in
    `/proc/self/task`. They run only `syscall` package code before `exec`.
  - `fork()` in the target is not handled. The child has no control thread
    and keeps the parent's shm pid.
- **Nested signal frames.** The retry path for these was never observed.

**Deployment model**

- **Same host and same user as the target.** The shared memory is
  `/dev/shm/dynpoc.<pid>`, created 0600 by the target. Anyone who can write it
  can make the target execute arbitrary code, which is ptrace-equivalent
  power. A production version needs a deliberate permission model, such as
  the target opting in, or a socket owned by the agent's user with credential
  checks.
- **No recovery.** A fault in the handler kills the target, as a broken
  native library would.
- **DWARF is required.** It supplies the struct offsets and the parameters.
  Stripped binaries would need offsets per Go version and pclntab-based
  lookup.

## Running

The target needs a C compiler and Go 1.26+, because `golang.org/x/arch`
v0.34.0 requires it.

```bash
GOWORK=off ./run.sh steady 5
```

```bash
GOWORK=off AGENT_FLAGS=-toggle-interval=1ms ./run.sh toggle 30
```

```bash
GOWORK=off TARGET_FLAGS="-workers 4 -tight 6" AGENT_FLAGS="-toggle-interval=1ms -check-whole-func" ./run.sh toggle 30
```

```bash
DYNPOC_NO_STW=1 GOWORK=off ./run.sh toggle 20
```

The last command is the negative control and is expected to crash.
