# RFC: Per-connection TCP congestion context in NPM (draft)

Status: draft, not implemented. Author: CNM. Date: 2026-12-02.

## Why

Retransmit counts alone cannot tell whether a connection is *hurt* by loss or
merely noisy. To rank problematic connections and estimate retransmission
impact, the backend needs to know how the sender behaves under loss. Today it
assumes Reno math and a 1448-byte MSS (dd-go `networks/tcpimpact`), which is
wrong for CUBIC/BBR and for non-Ethernet MTUs. We want the Agent to report the
facts instead of the backend guessing. Collect only what changes a decision:

1. **Congestion-control algorithm ("flavor")**: Reno / CUBIC / BBR / other /
   unknown. Per socket, not the OS default: it can be set with
   `setsockopt(TCP_CONGESTION)`, per route, or by BPF.
2. **MSS** (`tcp_sock.mss_cache`): replaces the assumed 1448.
3. **cwnd and ssthresh** (`snd_cwnd`, `snd_ssthresh`): whether the sender is
   throttled by loss recovery vs. capped elsewhere.
4. **Receive-window limits** (`rcv_wnd` as seen from the sender via
   `snd_wnd`; later optionally `tcp_info` rwnd-limited time): separates
   "slow because of loss" from "slow because the receiver is slow".

Out of scope: pacing rate, per-packet data, sorting/filtering (backend/UI, later).

## What is already collected (no change needed)

rtt, rtt_var, retransmits, RTO count vs. fast-recovery count, reord_seen,
rcv_ooopack, delivered_ce, ECN negotiated, zero-window probes, bytes/packets.
Source: `pkg/network/ebpf/c/tracer/{tracer.h,stats.h}`, serialized in
`pkg/network/encoding/marshal/format.go`.

## When to read: earlier than close

Close-time reads (`finalize_congestion_stats`) are too late for cwnd/rwnd (they
describe a dead socket) and miss long-lived connections. The tracer already
reads `tcp_sock` on every send/receive in `handle_congestion_stats` (called
from the tcp sendmsg/recvmsg update path, plus a BTF variant), so the data is
available mid-connection at no extra probe:

| Field | When read | Why |
|---|---|---|
| CC algorithm | once, first update after tcp_stats entry creation (byte 0 of enum still "unset"); re-read only if `icsk_ca_ops` pointer changed | Almost constant; costs one pointer chase + string compare per connection |
| MSS | same update, take last | Changes only with PMTU |
| cwnd, ssthresh, snd_wnd | every update, keep **min cwnd** and **last** within the collection interval | Low cwnd under loss is the signal; last value alone is noisy |
| RTO/recovery counters | unchanged | Already present |

Algorithm identification: compare the first bytes of `icsk_ca_ops->name`
(16-byte `char[]`) to `"reno"`, `"cubic"`, `"bbr"`, `"bbr2"/"bbr3"` -> enum; any
other -> `other` (never ship the raw string: bounded cardinality, no custom
module names leaking).

## Payload / compatibility

- eBPF: add to `tcp_stats_t` (keep 8-byte multiple; there is explicit padding
  to consume: `_pad[3]`, `_pad2`) e.g. `__u8 ca_flavor; __u16 mss; __u32 min_cwnd,
  last_cwnd, ssthresh, snd_wnd`. May need a size bump; verify x86_64 vs ARM64 layout.
- Go model: `network.ConnectionStats` -> `marshal/format.go` -> new **optional**
  proto fields on `Connection` (`tcp_ca_flavor` enum, `tcp_mss`, `tcp_min_cwnd`,
  ...). Older backends ignore unknown fields; older Agents leave them 0/unset =
  `unknown`. **Zero must mean unknown, never "not congested".**
- Backend (dd-go network-logger) decodes and replaces the assumed MSS and picks
  the throughput model by flavor (Reno ceiling only for Reno/CUBIC-approx; no
  ceiling for BBR).

## Support and unknowns

- CO-RE / runtime compilation only (prebuilt lacks tcp_sock offsets) —
  same as the existing congestion fields. Kernel >= 4.19; `rcv_ooopack` >= 5.4.
  Fields via `bpf_core_field_exists` so older kernels report unknown.
- Not measured: BBR internal state, per-flow application demand. cwnd is
  in packets; sampled only on send/receive events, so idle connections report stale values.
- Windows/macOS: no change; fields stay unknown.

## Cost

A few extra CO-RE reads per send/recv on already-hot path (same cache line of
`tcp_sock` as the existing reads). Map value grows by ~16–24 bytes per
connection. Must be measured on the existing tracer benchmark before merge;
if too costly, sample cwnd only every Nth update or only when retransmits > 0.

## Tests

- Unit: marshal/encoding round-trip with new fields; unset = unknown.
- Proto compat: old reader on new payload, new reader on old payload.
- eBPF e2e (pattern `test/new-e2e/tests/npm/ec2_1host_tcp_congestion_test.go`):
  set `TCP_CONGESTION` to reno/cubic/bbr on test sockets, assert flavor; induce
  loss (tc netem) and assert min cwnd < last cwnd.
- Layout test x86_64 vs ARM64 for `tcp_stats_t`.

## Decisions (Augustin, 2026-12-02)

1. `snd_wnd` is **in** the first increment (cheap, same read; separates
   receiver-limited from loss-limited).
2. Unknown algorithm -> `unknown` enum value (never the raw string). The Agent
   logs the first occurrence per distinct name at debug/info with a rate limit
   (name seen from the kernel only in userspace-visible form via a bounded
   side channel: see "Unknown-name logging").
3. No cwnd histogram/sketch, no time-per-state: count segments per congestion state (see below).

## Segments per congestion state (replaces histogram and time; Augustin, 2026-12-02)

Count segments, not time: it is load-weighted (an idle connection in Open does
not dilute the signal) and maps directly to "what fraction of traffic was sent
while the connection was in loss recovery".

- Per-socket counters in `tcp_stats_t`: `segs_out_by_state[5]` (Open, Disorder,
  CWR, Recovery, Loss; u32 each) and optionally `retrans_by_state[5]`.
- Source: `tcp_sock.segs_out` (>= 4.2) and `total_retrans`; state is
  `icsk_ca_state`.
- Attribution: store `last_ca_state`, `last_segs_out`. On every state change
  (`tcp_set_ca_state` kprobe/fentry or `tcp:tcp_cong_state_set` tracepoint if
  available; rare events) add `segs_out - last_segs_out` to the OLD state's
  counter and update the marks. At each existing send/recv sample and at
  flush/close, attribute the remaining delta to the current state. Without the
  hook, attribution at samples only is coarser: segments sent between two samples
  are all charged to the state seen at the later sample.
- Receive-side segments (`segs_in`) are not state-attributed: `icsk_ca_state`
  is a sender-side state.
- Export per-interval deltas (5 x u32). Signal: share of segments sent outside
  Open, and Recovery/Loss share. Backend sums and ranks. All zero = unknown.
- Receiver/sndbuf-limited signal, if wanted, comes separately from
  `chrono_stat` (>= 4.10); not in the first increment unless requested.
- Cost: 5-10 x u32 + 2 marks per connection; hook only on state changes.
  Measure before merge. Min kernel for the hook to be verified before coding.

## Interpretation

`icsk_ca_state` belongs to the kernel TCP stack and is the same for every
congestion-control algorithm, so segment attribution is uniform. What a state
*means* is not: the backend should read the per-state shares together with the
reported TCP flavor and adjust the interpretation accordingly (for example, loss
states mean a cwnd cut for loss-based algorithms, but not necessarily for
model-based ones). The first backend version may use one generic reading and
refine it per flavor later.

## Increments and gating (Augustin, 2026-12-02)

- **Increment 1:** congestion algorithm enum, MSS/cwnd/ssthresh (last),
  segments and retransmits per `icsk_ca_state`.
- **Increment 2:** `chrono_stat` limited-by times (busy/rwnd/sndbuf).
- **Everything is off by default** behind a system-probe config option under
  `network_config` (name TBD, e.g. `network_config.collect_tcp_congestion_context`),
  one switch (or one per increment). When off: no `tcp_sock` reads, no
  state-change hook attached, no map-entry growth beyond layout, fields unknown.
- **Remote Config:** to be investigated. Initial check shows the existing
  congestion fields are not config-gated and I found no NPM remote-config
  plumbing in `pkg/network/config`; system-probe has some remote-config use in
  `cmd/system-probe/subcommands/run`. Runtime toggling of an eBPF hook/constant
  may require tracer reload (constants are set at load). Start with a static
  config option; RC only if a live toggle is feasible.

## Implementation findings (2026-12-02, code read, nothing built)

- **Existing hooks:** kprobes on `tcp_enter_loss` and `tcp_enter_recovery`
  (tracer.c, co-re/tracer-fentry.c) already count RTO/recovery entries into
  `tcp_event_stats_t`. They do not fire on returns to Open/Disorder/CWR.
- **`tcp_set_ca_state` is a `static inline` in `include/net/tcp.h`**, so a
  kprobe on it is not reliable. The `tcp:tcp_cong_state_set` tracepoint is the
  clean option but its minimum kernel is unverified (tracefs not readable on
  the dev host, 6.8). Decision needed, in order of preference:
  A. tracepoint where available (exact), sample-based fallback elsewhere;
  B. reuse the existing `tcp_enter_loss`/`tcp_enter_recovery` hooks to charge
     segments to the old state, plus charge at samples to the state observed
     then (approximate for exits, no new hook);
  C. samples only.
- **Payload:** `model.ConnectionBuilder` comes from the external module
  `github.com/DataDog/agent-payload/v5` (v5.0.217 in go.mod). New fields need a
  change and release in that repo, then a go.mod bump here. Marshal/encoding
  cannot be completed locally until then. Agent-side eBPF + `network.ConnectionStats`
  work can proceed independently.
- `tcp_stats_t` has `_pad[3]`/`_pad2` slack but the new counters (2 x 5 x u32
  + mss/cwnd/ssthresh/flavor) exceed it: layout grows, keep it a multiple of 8.

## Hook options (verified 2026-12-02)

- `tcp:tcp_cong_state_set` tracepoint: added in Linux **5.19** (commit
  15fcdf6ae116 "tcp: Add tracepoint for tcp_set_ca_state"; family field fixed in
  8a70ed9520c5). Fires on every `tcp_set_ca_state()` call, so it covers every
  transition (old state = `icsk_ca_state` still unset, new state = argument).
  Attachable with `tp_btf`/raw tracepoint, so it also works in the fentry/CO-RE
  tracer. Web-sourced; backport to older distro kernels unverified.
- It could replace the `tcp_enter_loss`/`tcp_enter_recovery` kprobes for state
  accounting on >= 5.19, but those must stay for older kernels and for the
  existing rto/recovery counters (semantics: they count entries; the tracepoint
  also fires for same-state re-sets).
- Kprobes on the missing transitions are fragile: Open/Disorder are set from
  static functions (`tcp_try_to_open`, `tcp_end_cwnd_reduction`,
  `tcp_try_undo_*`) that may be inlined or renamed (`.isra`/`.constprop`);
  `tcp_enter_cwr` is non-static and could be hooked for CWR. fentry needs the
  function in BTF; the repo already notes the loss/recovery functions are not.
- Plan: tracepoint (>= 5.19) for exact accounting, existing kprobes + sample
  attribution on older kernels (approximate).

## Unknown-name logging

Kernel can only hand userspace a bounded fixed-size record. Option: on first
sight of a non-matching `icsk_ca_ops->name`, write the 16-byte name to a small
LRU map keyed by name hash; userspace logs each new name once (bounded to e.g.
32 distinct names) and exports a telemetry counter `unknown_ca_flavor`.

## Increment 1 status (2026-12-03, local, nothing pushed)

Done: config `network_config.collect_tcp_congestion_context` (default false;
load constant for CO-RE, `-DFEATURE_TCP_CONGESTION_CONTEXT` for runtime); `tcp_stats_t`
grows 48 -> 112 bytes (`conn_t` 0xa0 -> 0xe0); CO-RE read of algorithm enum
(unrecognized -> other), mss, cwnd, ssthresh and sample-based per-state segment and
retransmit counters (index 0 = unknown); `ConnectionStats`/`StatCounters` fields with
Add/Max/Sub; unit tests; CO-RE tracer objects compile (arm64).

Deviations / not done:
- **Runtime-compiled and prebuilt tracers report unknown**: `icsk_ca_state` is a
  bitfield and needs CO-RE relocation.
- **`snd_wnd` omitted**: the payload (agent-payload PR 546) has no field for it.
- **Tracepoint**: a `tp_btf/tcp_cong_state_set` program (kernel >= 5.19, CO-RE
  kprobe and fentry tracers) charges the segments since the last attribution to
  the state being left (the tracepoint fires before `icsk_ca_state` changes).
  It is attached only when the option is on and a trial load passes; if the
  verifier rejects the full program the tracer reloads without it. Older
  kernels, runtime-compiled and prebuilt tracers: sample-based only, so segments
  between two samples are charged to the later state. The counters and marks
  live in the zero-PID `tcp_event_stats` map because the tracepoint has no
  reliable PID (the pid-keyed `tcp_stats` entry cannot be found from it).
- **Marshal (`format.go`) not done**: waits for the agent-payload release + go.mod bump.
- Not loaded into a kernel (no root here): verifier acceptance and the per-event
  cost measurement are unverified. Counter marks are updated without atomics
  across CPUs, so concurrent samples can rarely double count a delta.
- `StatCounters` grows 48 bytes x 2 per connection even when off; consider a
  pointer-to-struct if memory matters.
