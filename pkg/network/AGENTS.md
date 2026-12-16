# pkg/network

Before testing a change here or claiming it works, read `pkg/ebpf/AGENTS.md` (testing system-probe and
eBPF changes).

- **Classification tests can pass on the wrong connection.** `waitForConnectionsWithProtocol` matches
  any connection between the given addresses, so cases that share a server port can pass on an earlier
  case's connection. Give each case its own port, and show a new test fails against a deliberately
  broken implementation before trusting it.

## Direct BTF loads vs probe-read helpers

- **Direct loads (`sk->sk_family`) are valid only on BTF-typed pointers:** arguments and return values
  of fentry/fexit, `tp_btf`, LSM and iterator programs, and pointers loaded directly from them (such as
  `skb->sk`), plus BTF pointers that helpers return (`bpf_skc_to_tcp_sock`). They're still
  CO-RE-relocated through `vmlinux.h`, and the verifier makes them `BPF_PROBE_MEM` loads, so a fault
  reads as 0. Program-context fields (`__sk_buff`, `bpf_sock_ops`, `bpf_sock`) are also read directly;
  the verifier rewrites those accesses, and probe reads there are wrong or not allowed.
- **Use the probe-read helpers** (`BPF_CORE_READ_INTO`, `bpf_probe_read_kernel`) for everything else:
  kprobe and `raw_tracepoint` arguments; pointers from a map, a probe read or `PT_REGS`; `void *`;
  non-struct memory such as packet bytes behind `skb->head`; and fields past the end of the
  verifier-tracked type, such as `inet_sock` or `tcp_sock` fields through a `struct sock *`. For
  `tcp_sock`, use `tcp_sk_btf()` (`bpf_skc_to_tcp_sock`); it returns NULL below 5.9 or when `sk` isn't
  a full TCP socket, and the `handle_*_btf` callers then fall back to probe reads.
- **Data already on the BPF stack** needs no helper: assign it, or use `copy_in6_addr_from_stack`.
- **Follow the existing pattern.** Shared bodies take a compile-time `const bool btf` and read through
  `BTF_OR_PROBE_READ(btf, fn, ...)`, which names `fn##_btf` in every CO-RE build and only `fn`
  otherwise (see `__read_conn_tuple_partial`, `__sk_buff_to_tuple`, `__handle_retransmit`,
  `__get_tcp_failure`). So the `*_btf` readers in `sock.h`, `netns.h`, `skb.h` and `tracer/stats.h`
  must exist in every CO-RE object, gated by `COMPILE_CORE` only. `tcp_sk_btf()` and the
  `handle_*_btf` wrappers in `tracer/stats.h` are also gated by `SOCK_PTR_IS_BTF`, which only
  `co-re/tracer-fentry.c` defines. Choose the variant per call site, not per object: the kprobe and
  `raw_tracepoint` programs in `tracer-fentry.c` keep probe reads, while the kprobe CO-RE tracer's
  `tp_btf/net_dev_queue` in `tracer.c` uses the `*_btf` readers.
- **A wrong direct load fails at load time, not build time,** sometimes quietly:
  - Kprobe CO-RE tracer (`tracer.c`): a verifier error is fatal, with no runtime-compiled or prebuilt
    fallback, so the network tracer doesn't start, including when it's the fentry tracer's fallback.
  - Fentry tracer: falls back to the kprobe tracer (`allow_kprobe_fallback`, on by default), losing
    only performance; with the fallback off, the network tracer doesn't start.
  - `tp_btf/net_dev_queue` (fentry or kprobe CO-RE tracer): reloaded as a raw tracepoint whatever the
    fallback setting, leaving only a `verifier rejected ... retrying with the raw tracepoint` warning.
  - SK tracer (`ebpf/c/sk/`, direct loads without `BTF_OR_PROBE_READ`): no fallback; the network
    tracer doesn't start.
- **Load the changed tracer on a real kernel.** The kprobe tracer loads by default; for the fentry or
  SK tracer, set `network_config.enable_fentry` or `network_config.enable_sk_tracer` to `true`, then
  look for `fentry tracer loaded successfully` or `sk tracer loaded successfully` in the log. Neither
  the kprobe nor the fentry tracer loads `net_dev_queue` while it shares the eBPF conntracker's NAT
  map (the default), so when it can reach your change (a shared `*_btf` reader), also set
  `network_config.share_conntrack_nat_map: false`. Check that `bpftool prog show` lists a `tracing`
  program named `tp_btf__net__ne` (names are cut to 15 characters) and that the log has no `verifier
  rejected` warning; without tp_btf support or protocol classification, the raw tracepoint loads
  instead, with no warning.
- **Prove the objects you didn't mean to change didn't.** Disassemble (`llvm-objdump -d`) the prebuilt
  and CO-RE kprobe tracers, the SK tracer and USM before and after, and diff the runtime tracer's
  flattened `pkg/ebpf/bytecode/build/runtime/tracer.c`. A `tracer-fentry.c`-only change leaves all of
  them identical; a change to a shared `*_btf` reader changes at most the kprobe CO-RE tracer's
  `tp_btf/net_dev_queue`. Neutral-looking refactors can still shuffle clang's stack slots and branch
  order.

## Performance claims

The general rules are in `pkg/ebpf/AGENTS.md`. For network probes, also:

- **Normalize by work done.** On a saturated node, lower overhead shows up as more throughput, not less
  CPU; check that the achieved load matches between variants.
- **Loopback and cross-container traffic are valid modes.** Measure them as their own scenario, not as
  a stand-in for cross-host traffic.

A fuller guide to load-testing CNM probes (probe layers, the traffic that drives each one, and the
surrounding kernel's concurrency) is future work.

## Keeping these instructions current

When you work out something non-obvious that cost real effort and isn't written down here or in
`pkg/ebpf/AGENTS.md`, propose adding it: a test or build command, a kernel- or build-mode-specific
failure and its fix, or a debugging step. Also flag anything you found wrong or stale.

- **Verify it first.** Check the command, flag, or behavior against the code or tooling. If you
  can't verify it, don't add it; tell the user what's unconfirmed.
- **Keep it short and imperative,** in the style of the surrounding section. No narrative, dates,
  or issue numbers.
- **Keep it generic.** This is a public repository: no internal URLs, hostnames, chat channels,
  internal repository names, or customer names. Personal setup (accounts, machine paths, local
  workarounds) goes in your local, uncommitted instructions instead.
- **Ship it as its own pull request.** Don't fold it into the change you're working on. Tell the
  user what you'd add and where, and suggest a small separate pull request so it's reviewed on its
  own.
