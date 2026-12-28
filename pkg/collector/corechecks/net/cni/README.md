# cni

A long-running core check that reads the CNI plugins of its node and reports
what they report under the same metrics whatever the CNI: the packets they
drop, as events bundling similar drops and as a low-cardinality count
metric. Every series, event and service check carries `cni:<name>`, the CNI
it comes from, so that queries can scope to one CNI and expect its
provider-specific tags.

The check is disabled by default and only runs in the node agent (it is
gated on the `kubelet` build tag). Enable it with:

```yaml
cni:
  enabled: true
```

## Providers

Each CNI is read by a provider (`pkg/util/cni/provider`), which normalizes
what its plugin reports; the check aggregates and emits it, like the
container check does for container runtimes. Providers register themselves,
and the check looks for each one's CNI on the node: a CNI not detected yet is
looked for again at every flush, as it can start after the Agent, and
nothing is reported about a CNI that is not on the node.

| CNI | `cni` tag | provider | detected from |
|---|---|---|---|
| Cilium | `cilium` | `pkg/util/cni/cilium` | the Hubble socket, `cni.cilium.hubble_socket_path` |

What every CNI can say about a drop is a field of the provider's drop and a
tag of the check's (ends, port, reason, deny kind, denying policies). What
only one CNI can say is a provider-specific tag, present only on that CNI's
series and events: see each provider's section.

## Which drops are reported

A drop is attributed to the pod of this node its direction designates, the
source for egress and the destination for ingress, and reported by that node
only: for an ingress denial across nodes, the server's. Providers only report
drops they can attribute that way, and only packets that were lost, not
those their CNI reports as dropped after delivering them.

Counts are of packets: a TCP client retries an unanswered SYN about 6 times
by default. They are lower bounds: see [Accuracy](#accuracy).

## `cni.packet_drops`

A count of the dropped packets, reported every flush
(`flush_interval_seconds`, default 15s), **with the node's host**, and with
only low-cardinality tags.

The host is required, not just informative. Every node reports the drops of
its own pods, so a workload with pods on several nodes has the same tags on
each. Without a host, all those nodes would write to one series, and when
several points arrive for one series in the same interval the backend keeps
one of them rather than adding them up: the drops of a workload spread over
N nodes would be counted as if from one or a few of them.

The tags:

- `cni`, `direction` (`egress`|`ingress`, for the local pod),
- `drop_reason`, the CNI's name for the reason (e.g. `policy_deny`,
  `service_backend_not_found`), and the provider's tags of the reason. Every
  metric and event of the check carries them, alike,
- the provider's tags of the **local** end, the pod of this node the drop is
  attributed to, e.g. its Cilium identity.

  Only the local end is tagged. A `src` x `dst` product would multiply the
  contexts by the square of the workloads, and a remote end can be named
  differently by every node. The remote end is on the events.
- the workload of the **local** end, under the tagger's key for its kind
  (`kube_deployment`, `kube_stateful_set`, `kube_daemon_set`,
  `kube_replica_set`, `kube_job`, `kube_cronjob`; else `workload_kind` and
  `workload_name`), as the CNI names it. It is the key spans and the tagger
  use, so one filter selects a workload's drops and its traces alike. It
  barely adds contexts. Absent when the CNI names no workload for the pod.
- `netpol_deny`, only for a policy verdict: `explicit` when a deny rule
  matched, `implicit` when no rule allows the traffic. Every other reason
  carries no `netpol_deny`, so a reason only adjacent to policy is never
  counted as a deny.
- `netpol_policy_uid`, only for an `explicit` deny: the UID of each
  Kubernetes policy the CNI names as denying the packet. It is the UID of
  the policy's own resource, so drops aggregate per policy exactly, across a
  rename or a delete and recreate.

  It is absent when the CNI names no policy, and for a policy with no
  Kubernetes object behind it. `netpol_deny:explicit` still distinguishes
  those drops from a default deny, so they are not misread as traffic no rule
  allows.

  An `implicit` deny never has one: no policy denied the packet, it was
  denied by the absence of an allow across the policies isolating the pod.

  If several policies deny the same packet, its one series carries a
  `netpol_policy_uid` for each, so every policy's own count is exact. An
  ungrouped query still counts the packet once, but adding up a breakdown by
  `netpol_policy_uid` therefore exceeds the total.

Its contexts multiply by every tag value and by the nodes reporting each of
them, so it carries no remote end or port: the rest is on the events. The
host tags, among which the cluster name and the tags configured for the
Agent, come with the host.

The table of counted drops is capped by `cni.max_keys`; the packets left out
are counted in `cni.drops_overflow`, so the authoritative total is
`sum(cni.packet_drops) + cni.drops_overflow`.

## Events

Drops are bundled by **group**: between the same ends (a pod end is its
namespace, workload and provider tags, any other its entity), on the same
destination port and protocol, in the same direction, for the same reason
and denying policies. Every flush sends one event per group with drops since
the previous flush, then starts over: a pair dropping continuously yields one
event per flush interval. Each node flushes on its own schedule, so nodes do
not send at the same time.

An event, `Cilium dropped TCP/8080 from demo/a to demo/c (policy_deny)`, has:

- in its text: the direction, packet count and window, the policies
  responsible, and up to 5 sampled pods and IPs of each end (`(and more)`
  beyond);
- the tags `cni`, `direction`, `drop_reason` and the provider's tags of the
  reason, `dst_port`, `protocol`, and `netpol_deny` as on the metric. The
  packet count is not one of them: it would be a tag value per distinct
  count, and the metric is what aggregates drops. The events carry it in
  their text, for a reader of one;
- for each end, `src_` or `dst_`: `<p>kube_namespace`, the workload under the
  tagger's key for its kind and the provider's tags of the end under the same
  prefix for a pod, or `<p>entity` (e.g. `world`, `host`), and the sampled
  `<p>pod_name` and `<p>ip`;
- the dropping pod's low-cardinality tagger tags among `kube_service`,
  `env`, `service`, `version`, `kube_app_name`, `kube_app_instance`,
  `kube_app_component` and `kube_app_part_of`, under the prefix of its side
  and, repeated, under a stable `local_` prefix, so that the drops of a pod
  can be selected without knowing which side of them it is on;
- `netpol_policy_uid`, as on the metric. The event and the series counting
  the same deny carry the same tag, so they join on it directly, with no
  policy name to normalize. The policies are named, as `<kind>/<ns>/<name>`,
  in the event's text, which is where a reader needs them.

Events are sent with the node's hostname, source and event type `cni`, and
an aggregation key stable per CNI and group.

## Accuracy

What a CNI reports of its drops can be a lossy copy of what its datapath
does, so the drops the check reports are lower bounds. See each provider's
section for where it loses them.

Two optional metrics measure that loss, for the CNIs whose provider can
report them. A CNI whose provider does not report them has no such series.

### `cni.drop_notifications`

A count of every drop the CNI notifies, reported every flush **with the
node's host**: those `cni.packet_drops` counts, and those it leaves out
(drops not attributable to a pod of this node, reasons that delivered the
packet, ...). It is made to be compared with the CNI's own count of drops,
per node. Its tags:

- `cni`,
- `direction`: `ingress`, `egress` or `unknown`,
- `drop_reason` and the provider's tags of the reason, as on
  `cni.packet_drops`.

### `cni.lost_events`

A count of the events the CNI reports it lost on their way to the check,
reported every flush with the node's host and tagged `cni` and
`lost_event_source`, where they were lost. The sources are the provider's.

## Bounds and health

- `cni.max_events_per_flush` (default 100): events sent per flush and CNI,
  oldest first; the rest are deferred to the next flushes.
- `cni.max_keys` (default 10000): groups and metric series tracked at once
  per CNI, separately; drops of new ones beyond it are counted in
  `cni.drop_events_overflow` and `cni.drops_overflow`, so a full group table
  does not lose metric counts.
- `cni.up`: service check, per node and detected CNI, reporting whether its
  provider is reading it.

## Instance configuration

| option | default | range | meaning |
|---|---|---|---|
| `flush_interval_seconds` | 15 | 1–300 | how often the metric is reported and closed groups are sent |

Out-of-range values are clamped; `0` or unset means the default.

## Cilium

The Cilium provider reads the local Hubble gRPC API (unix socket, default
`/var/run/cilium/hubble.sock`), following the DROPPED drop notifications
(`event_type` 1) and policy verdict notifications (`event_type` 5). A packet
dropped by policy (`policy_deny`, `policy_denied`, `auth_required`) yields
both, and is counted from its verdict, which names the deny rules that
matched; any other drop only yields a drop notification. Policy drops are
therefore only reported while Cilium's `bpf-events-policy-verdict-enabled`
option stays set (its default).

Replies, flows of unknown direction, flows other than TCP and UDP, and drops
not attributable to a pod of this node (host, node-to-node) are skipped. So
are the reasons Cilium maps to a drop code although it delivered the packet
(`nat_not_needed`, `igmp_handled`, `igmp_subscribed`, `multicast_handled`,
`drop_punt_proxy`): Hubble reports a `DROPPED` verdict for every drop
notification whatever its reason, and `mcast.h` notifies
`DROP_MULTICAST_HANDLED` after delivering the packet.

Its provider-specific tags:

- `cilium_identity` on each pod end: its Cilium security identity, which
  Cilium network policies select pods by. On the metric it is the local
  end's, the key that joins a drop to the policies selecting the pod, and to
  the pods, which carry the same `cilium_identity`
  (`comp/core/workloadmeta/collectors/internal/cilium`). A non-pod end's
  identity is not reported: a CIDR or FQDN identity is allocated per node.
- `reason` on the reason: the name Cilium gives it on its drop counter (e.g.
  `Policy denied by denylist`), so that the drops join with
  `cilium_drop_count_total`. Absent for a reason the provider does not know
  the name of.

`drop_reason` is Hubble's name for the reason, every one of Cilium's by name.
`netpol_deny` is `explicit` for `policy_deny` and `implicit` for
`policy_denied` only: `auth_required` is a pending mutual authentication
rather than a deny, and `no_configuration_available_to_perform_policy_decision`
and `drop_ep_not_ready` report a broken enforcement path, not a verdict.
`netpol_policy_uid` is taken from the `io.cilium.k8s.policy.uid` label of the
policies the verdict names, which Hubble only names with policy correlation
enabled.

### Accuracy

Hubble's events are a lossy copy of what the datapath does. Events are lost:

- in the BPF perf ring buffer, when the Cilium agent does not keep up with
  the datapath, and in Hubble's events queue, when Hubble does not keep up
  with the agent;
- in Hubble's ring buffer (`hubble.eventBufferCapacity` in Cilium's chart,
  4095 events by default), when the check does not keep up with Hubble;
- while the stream is down. A new stream resumes where the previous one
  stopped: from just after the latest flow it delivered, so that Hubble
  replays from its ring buffer the drops of the gap. The ring buffer holds
  every event Hubble records, not only drops, so on a busy node it may only
  reach back a few seconds; Hubble replays what it still holds and says
  nothing of the rest. Nothing is replayed across a restart of the check, as
  it does not know what a previous one reported, nor across a restart of the
  Cilium agent, whose ring buffer starts empty;
- before they are sent, when Cilium's BPF events rate limit
  (`bpf-events-default-rate-limit`, off by default) is set. Nothing reports
  these.

Cilium's own drop counter, `cilium_drop_count_total{reason, direction}`, is
exact: the datapath bumps it in the same function that sends the drop
notification. The check does not collect it: the `cilium` integration does,
from the Cilium agent's Prometheus endpoint, which Cilium only serves with
`prometheus.enabled` set in its chart. What the check reports is made to be
compared with it.

The Cilium provider reports both optional metrics:

- `cni.drop_notifications` counts every drop notification Hubble delivers. A
  policy verdict is not counted: Cilium counts its packet once, with its drop
  notification. `reason` is what joins it with Cilium's counter, on `host`,
  `reason` and `direction`. But for the events lost on the way, it matches
  Cilium's counter. The rest of the gap is the drops Cilium counts without
  notifying them: packets too big for a nodeport backend's path, answered
  with an ICMP "fragmentation needed", and denied packets answered with an
  ICMP rejection when Cilium is configured to. With Cilium's
  `bpf-events-drop-enabled` option unset (it is set by default), no drop is
  notified at all.
- `cni.lost_events` counts the events Hubble reports it lost, by
  `lost_event_source`: `perf_event_ring_buffer`, `observer_events_queue`,
  `hubble_ring_buffer` (the check's own lag) or `unknown`. Hubble counts
  events of every type, most of them traces of forwarded packets, so lost
  events say where events were lost and bound the drops missed, but do not
  count them. Hubble stores the notices of events lost before it, which it
  delivers again to every stream reading over them, a resumed one included:
  the provider counts each once, by its time, and not those from before it
  started.

### Measuring the gap

With `<cilium drops>` the name `cilium_drop_count_total` is collected under
(e.g. `cilium.drop_count.count` with the `cilium` integration):

- the share of the node's drops that Hubble delivered, per reason:
  `cni.drop_notifications{cni:cilium} / <cilium drops>` by `host`, `reason`,
  `direction`. Below 1, events were lost; `cni.lost_events{cni:cilium}` by
  `lost_event_source` says where.
- the share of the delivered drops attributed to pods:
  `cni.packet_drops{cni:cilium} / cni.drop_notifications{cni:cilium}` by
  `host`, `reason` and `direction`.

The node's drop rate itself comes from Cilium's counters alone:
`cilium_drop_count_total / (cilium_drop_count_total +
cilium_forward_count_total)` by `host` and `direction`. Both count packets at
the hook that handled them, so a rate per direction is the share of the
packets a node's hooks saw in that direction that they dropped.

### Proto stubs

The gRPC types live in `pkg/util/cilium/hubble`: a trimmed, single-file copy
(`hubble.proto`) of Cilium's public `flow.proto` / `observer.proto`
(Apache-2.0) with field numbers preserved verbatim for wire compatibility,
pinned at Cilium `v1.17.4`. Regenerate the checked-in Go stubs with
`bazel run //pkg/util/cilium/hubble:write_pb_go` (not a local `protoc`, whose
output would differ from what Bazel compiles).

### Deployment

The agent container must be able to reach the Hubble socket: mount the host's
`/var/run/cilium` (or the directory of `cni.cilium.hubble_socket_path`)
read-only into the node agent pod. The same directory holds the Cilium agent
API socket (`cni.cilium.api_socket_path`) the pods' `cilium_identity` is read
from.
