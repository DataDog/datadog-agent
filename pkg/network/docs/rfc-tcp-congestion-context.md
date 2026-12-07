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
3. No cwnd histogram/sketch: collect time per congestion state instead (see below).

## Time spent per state (replaces the cwnd histogram; Augustin, 2026-12-02)

We want durations, not cwnd samples. Two kernel sources, both cumulative per socket:

1. **Congestion state time** (`icsk_ca_state`: Open, Disorder, CWR, Recovery,
   Loss): the kernel does not keep durations. We account on transitions: store
   `last_ca_state` + `last_ts` in tcp_stats and, on each change, add elapsed
   time to the previous state's counter (5 x u32 microseconds/ms; verify
   overflow window). Transition hook: `tcp_set_ca_state` (kprobe/fentry) or the
   `tcp:tcp_cong_state_set` tracepoint if present on target kernels (verify
   minimum version). Transitions are rare, so this is cheaper than per-packet
   sampling. Final open interval is accrued at each flush/close.
   Fallback with no new hook: sample `icsk_ca_state` at the existing send/recv
   reads and attribute the gap since last sample (coarser, activity-biased).
2. **Limiting-factor time** (`tcp_sock.chrono_stat[]` / `chrono_type`, as in
   `TCP_INFO` busy/rwnd-limited/sndbuf-limited times): the kernel already keeps
   these (>= 4.10) for sender-side TCP. Read as three deltas per interval.
   This answers "receiver-limited vs send-buffer-limited vs busy", so
   `snd_wnd` becomes a nice-to-have, not the primary signal.

Exported per interval as deltas: ms in Open/Disorder/CWR/Recovery/Loss and ms
busy/rwnd-limited/sndbuf-limited. Zero total => unknown. Backend sums them;
"fraction of time not in Open" is the throttling score. cwnd/ssthresh/MSS stay
as last-value gauges (no min/histogram). Cost: 8 x u32 + 2 small fields per
connection, plus one hook on rare transitions; measure before merge.

## Unknown-name logging

Kernel can only hand userspace a bounded fixed-size record. Option: on first
sight of a non-matching `icsk_ca_ops->name`, write the 16-byte name to a small
LRU map keyed by name hash; userspace logs each new name once (bounded to e.g.
32 distinct names) and exports a telemetry counter `unknown_ca_flavor`.
