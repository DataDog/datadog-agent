# KSM hash sharding

This package decides which shard of the `kubernetes_state_core` (KSM) check owns each Kubernetes
object. This README describes the whole feature: how the Cluster Agent splits the check, how a
shard chooses its objects, how it watches the API server, and how to inspect it.

To debug a running deployment, see
[`doc/dev/debug/agent/ksm-sharding.md`](../../../doc/dev/debug/agent/ksm-sharding.md).

## Why shard

A single KSM check watches every object of every enabled resource in the cluster. In large
clusters, that one check becomes a memory and CPU hotspot on one cluster check runner (CLC runner).
Hash sharding splits the check into `shard_count` instances. Each instance owns a disjoint slice of
the objects, and the instances can run on different runners.

There are two KSM sharding strategies, and they are mutually exclusive per instance:

| Strategy | Selected when | Split |
|---|---|---|
| Resource-group sharding (`ksm_sharding.go`) | no `shard_criteria` | fixed: pods / nodes / everything else |
| **Hash sharding** (`ksm_hash_sharding.go`, this package) | `shard_criteria` is set | rendezvous hash over namespace and/or resource |

## Code map

| Path | Role |
|---|---|
| `pkg/clusteragent/clusterchecks/ksm_hash_sharding.go` | Cluster Agent: splits one instance into N shard configs |
| `pkg/kubestatemetrics/sharding/` | Hash keys, rendezvous ownership, colocation, inspection types |
| `pkg/kubestatemetrics/builder/builder.go` | Turns enabled collectors into store factories and watch sources |
| `pkg/kubestatemetrics/store/store_collection.go` | Factory registry, shard config, hash-resource helper |
| `pkg/kubestatemetrics/store/shared_watch.go` | `SharedWatchManager` and fan-out store |
| `pkg/kubestatemetrics/store/shared_shard_stores.go` | One shard's view of the shared watches |
| `pkg/collector/corechecks/cluster/ksm/kubernetes_state.go` | The check: configuration, store lifecycle, `Run()` |
| `cmd/agent/subcommands/ksmsharding/` | `agent ksm-sharding predict` and `stores` |

## End-to-end flow

```mermaid
flowchart TD
  CFG[KSM instance with shard_criteria] --> DCA[Cluster Agent dispatcher]
  DCA --> HS[ksmHashShardingManager]
  HS --> C0[shard 0 config]
  HS --> C1[shard 1 config]
  HS --> CN[shard N-1 config]
  C0 --> R1[CLC runner A]
  C1 --> R1
  CN --> R2[CLC runner B]
```

Several shards can land on the same runner. Every shard is an ordinary KSM check instance that
knows its `shard_id`, `shard_count` and `shard_criteria`.

## 1. Dispatch (Cluster Agent)

Hash sharding is active when `cluster_checks.ksm_sharding_enabled: true` and the KSM config has
`cluster_check: true` and a single shardable instance that sets `shard_criteria`.

```mermaid
flowchart TD
  IN[KSM config] --> CL[classifyKSMInstances]
  CL -->|one shardable instance| PH[parseHashSharding]
  CL -->|cluster_aggregates_only| AG[dispatched unsharded]
  PH -->|valid| SH[N shard configs]
  PH -->|invalid| UN[logged, scheduled unsharded]
```

`parseHashSharding` validates and canonicalizes the instance:

- `shard_count` must be at least 2.
- `shard_criteria` must contain only `namespace` and/or `resource`, with no duplicates. The list
  is sorted, so every shard sees the same order.

`createKSMHashShards` copies the instance once per shard. It sets `shard_id`, `shard_count`,
`shard_criteria` and `skip_leader_election: true`. Every other key, including `colocate_resources`,
is copied unchanged. All shards must agree on the criteria, the count and
the colocation, or they would disagree about which shard owns an object.

A `pod_collection_mode: cluster_aggregates_only` instance does a full pod watch to emit the
`.total` family. It is dispatched as its own unsharded config. Only the first one is kept. A
warning explains that `.total` is still counted twice if the sharded instance also emits it.

## 2. Ownership

Each object maps to a **hash key**, built from its namespace and resource as selected by the
criteria (`NewHashKey`):

| `shard_criteria` | Hash key for a Pod in `default` |
|---|---|
| `[namespace]` | `default` |
| `[resource]` | `\|core/Pod` |
| `[namespace, resource]` | `default\|core/Pod` |

The resource is the version-independent GroupKind (`core/Pod`, `apps/Deployment`). Cluster-scoped
resources use an empty namespace.

**Rendezvous hashing** (`ShardResponsibleForKey`) scores every shard with
`xxhash(key + "|" + shardID)`. The highest score wins, and ties go to the higher ID. When
`shard_count` changes, only the keys whose winner changed move to another shard.

The diagram follows one object through the steps. The instance uses
`shard_criteria: [namespace, resource]`, `shard_count: 4` and
`colocate_resources: [[deployments, replicasets]]`.

```mermaid
flowchart TD
  O["object<br/>ReplicaSet shop/web-7d9f"] --> NS["namespace<br/>shop"]
  O --> GK["GroupKind<br/>apps/ReplicaSet"]
  GK --> CO{"colocated?<br/>replicasets is in<br/>[deployments, replicasets]"}
  CO -->|yes| CAN["group's first collector<br/>deployments"]
  CO -->|no| GK2["GroupKind unchanged<br/>e.g. core/Pod"]
  NS --> KEY["hash key<br/>shop#124;deployments"]
  CAN --> KEY
  GK2 -.-> KEY
  KEY --> RV["rendezvous hash<br/>score each of shards 0-3"] --> OWNER["owner shard<br/>1"]
```

| Term | Meaning | Example |
|---|---|---|
| object | One Kubernetes object delivered by a watch | ReplicaSet `web-7d9f` in namespace `shop` |
| namespace | The object's namespace; empty for cluster-scoped objects such as Nodes | `shop` |
| GroupKind | API group and kind, without version; the core group is written `core` | `apps/ReplicaSet`, `core/Pod` |
| collector | A KSM collector name; extended variants add a suffix | `replicasets`, `pods_extended` |
| colocation group | A `colocate_resources` entry; members hash as the first collector | `[deployments, replicasets]` → `deployments` |
| hash key | Namespace and/or resource, joined as the criteria select | `shop\|deployments` |
| score | `xxhash64(hash key + "\|" + shard ID)` for one shard | `xxhash64("shop\|deployments\|1")` |
| owner shard | The shard with the highest score | `1` |

The scores for this example (`TestREADMEOwnershipExample` in `sharding_test.go` checks them):

| Shard | Score |
|---|---|
| 0 | `0x41bdc13e9262f4f5` |
| 1 | `0x560dc9696a3d9bc3` (highest, owns the key) |
| 2 | `0x35931f431dc1f1a5` |
| 3 | `0x323d290b7a0da1f6` |

Without the colocation group, the hash key would be `shop|apps/ReplicaSet`, and the ReplicaSet
could land on a different shard from its Deployment.

**Colocation.** `colocate_resources: [[deployments, replicasets]]` replaces each group member's
resource with the group's first collector in the hash key. This keeps related resources on one
shard, which helps label joins between them. Colocation applies only when the criteria include
`resource`. A collector can belong to only one group.

**Extended collectors share an owner.** Variants such as `pods` and `pods_extended` hash on the
same GroupKind, so they always land on the same shard.

## 3. Building stores (CLC runner)

Hash sharding changes how the check builds its stores. A store is the `MetricsStore` that holds
the metrics generated for one collector's objects. Before, each check built a fixed set of stores
up front, and each store ran its own reflector. Now, the check describes how to build each store,
and the stores are attached to watches that the process owns and shares between checks.

### Before: static stores (eager path)

Instances without `shard_criteria` still use this path.

```mermaid
flowchart TD
  CFG[Configure] --> BS[builder.BuildStores]
  BS --> P[pods store]
  BS --> D[deployments store]
  BS --> N[nodes store]
  P --> RP[reflector, owned by the check]
  D --> RD[reflector, owned by the check]
  N --> RN[reflector, owned by the check]
```

- `buildStores` calls KSM's `BuildStores()` once. For each enabled collector it creates a
  `MetricsStore` and starts a reflector for it right away. With the default all-namespaces setting
  that is one store per collector, and with an explicit `namespaces` list it is one per collector
  per listed namespace.
- The result is a fixed `[][]cache.Store` kept for the life of the check. Every reflector is bound
  to the check's context and belongs to that check alone. Two checks watching Pods open two Pod
  watches.
- The set changes only through a full rebuild. When custom-resource discovery reports a change,
  `Run()` builds a new set of stores and reflectors and cancels the old context.

### Now: dynamic stores (hash-sharded path)

```mermaid
flowchart TD
  CFG[Configure] --> REG[BuildStoreFactoryRegistry]
  REG --> SRC[recipe per collector:<br/>NewStore, Start, Fingerprint]
  SRC --> OWN{could this shard<br/>own its objects?}
  OWN -->|no| SKIP[no store]
  OWN -->|yes| SUB[NewStore, then Subscribe]
  SUB --> MGR[SharedWatchManager<br/>owned by the process]
  MGR --> RF[shared reflector<br/>started, restarted, stopped as needed]
```

Building now happens in two phases:

1. **Registration.** `BuildStoreFactoryRegistry` runs KSM's builder with the store-generation
   hooks replaced. Instead of creating stores and starting reflectors, each collector registers a
   recipe (`SharedWatchSource`). Nothing is watched yet.
2. **Subscription.** `NewSharedShardStores` uses the shard's ownership rules to decide which
   collectors need a store, creates those stores, and subscribes each one to the matching shared
   watch.

What makes the stores dynamic:

| | Before (static) | Now (dynamic) |
|---|---|---|
| When stores exist | All built in `Configure`, one per enabled collector | Only for collectors this shard could own |
| Who owns the reflector | The check, one per store | The process (`SharedWatchManager`), shared by every check |
| Reflector lifetime | Same as the check | Independent: starts with the first subscriber, restarts when a shard joins, stops about 30 s after the last one leaves |
| What a store holds | Every object of its collector | Only objects this shard owns, filtered per object |
| Collector variants | `pods` and `pods_extended` each watch Pods | One watch feeds both stores |
| Replacing the set | Whole rebuild, assigned without a lock | Swapped under a lock; the old set unsubscribes and the reflector keeps running for other shards |

Because watches outlive the checks that use them, the store set is guarded by a lock
(`storeState`), and `Run()`, `Cancel()` and the inspection endpoint read it through that lock.

**Why the stores are dynamic.** Several shards are expected to run on the same runner. Sharing one
watch per resource between them means the runner decodes each object, and holds each relist,
once instead of once per shard. Shards start and stop at different times, so a shared watch needs
the lifecycle above: reference counting, a restart when a shard joins late, and an idle timeout.
Static stores, with one cluster-wide watch per shard plus an ownership filter, would be simpler.
They would cost one extra full stream per additional shard on a runner.

**Why filter on arrival, not at `Run()`.** The fan-out store filters objects before any metrics are
generated, so each shard's store holds only its own metrics. Another design would keep one store per
resource holding every object's metrics and let each shard emit only its own at `Run()`. That would
need no restarts, but every runner would generate and hold metrics for the whole cluster, the same
as unsharded KSM. Long check runs come from `Run()` copying every metric in the shard's stores twice:
once for label joins and once to process and send them. Filtering on arrival keeps that copy, along
with generation CPU and memory, to the shard's own objects.

An earlier version of this branch went further and created stores as namespaces appeared and
disappeared, with one reflector per namespace. It was removed because its watch count still grew
with the number of namespaces.

### Watch sources

Each collector registers a `SharedWatchSource`:

- `NewStore` returns a `MetricsStore` that generates this check's metrics. Allow and deny lists,
  `labels_as_tags` and event callbacks stay per check.
- `Start(ctx, sink, namespace)` runs a reflector that feeds `sink`.
- `Fingerprint` identifies the data being watched: GroupKind, API resource, decoded Go type,
  client type, field selector, API-server cache setting and resync period. **The collector name
  is not part of it**, so a collector and its extended variant share one reflector.

ConfigMaps are listed through the metadata-only API (`meta.k8s.io`), as on the eager path, because
KSM's ConfigMap metrics only read metadata. If the metadata client cannot be created, the full
ConfigMap watch is used instead.

Typed extended collectors watch through the informer client. That is the same client the standard
collectors use, so the two can share a reflector.

The check then subscribes to watches that every shard in the process shares.

### Shared cluster-wide watches

```mermaid
flowchart TD
  API[(API server)] --> RF[one cluster-wide reflector per fingerprint]
  RF --> F[fanoutStore: filter, never waits]
  F -->|owned by shard 0| P0[pending map + worker 0]
  F -->|owned by shard 2| P2[pending map + worker 2]
  F -->|no local owner| X[dropped]
  P0 --> S0[shard 0 stores]
  P2 --> S2[shard 2 stores]
```

- `SharedWatchManager` is a process singleton created in `ksm.Factory`. It runs one
  all-namespaces reflector per fingerprint. Its reference count is the number of subscribed shard
  stores.
- Each shard creates a `SharedShardStores`. It holds one store for each collector the shard might
  own, each with an `AcceptFunc(namespace)` that applies the namespace allowlist and the ownership
  rule. When ownership does not depend on the namespace (cluster-scoped resources, or
  `[resource]`-only criteria), only the owning shard subscribes.
- The `fanoutStore` reads each object's namespace and records the object as pending for every
  subscriber that accepts it. On `Replace`, every subscriber receives its subset, even an empty one, so stale
  objects are cleared.
- **Metric generation runs in parallel.** The reflector goroutine only filters and records pending
  events; it never waits for a shard. Each subscription has its own worker goroutine that applies
  pending events to its store, which is where KSM generates the metrics, so colocated shards build
  metrics concurrently.
- **Pending events are merged per object.** Each subscription keeps a map from object UID to its
  latest event, so three updates to a pod that arrive while the worker is busy produce one metric
  generation. A list (`Replace`) supersedes everything pending and is applied before any event that
  arrives after it. Memory is bounded by the objects the shard owns, plus at most one pending list,
  whatever the event rate. A slow shard skips intermediate states instead of slowing other shards;
  metrics only report the latest state anyway. Deletes are kept, so the rollout tracker's delete
  callbacks still fire. A subscription is marked synced once its worker has applied a full list.
- Cost: about *runners × resources* watches across the cluster, whatever the namespace count.
- **Namespace exclusions.** Each watch asks the API server to leave out the namespaces that no
  local shard owns. It adds one `metadata.namespace!=<ns>` term per namespace to its field
  selector; the terms are ANDed, so they express set exclusion. A runner then receives and decodes
  roughly its own share of each namespaced resource. Namespaces outside the `namespaces` option
  are excluded the same way.
  - The namespaces are learned from the watch's own lists and events. The first list is
    unfiltered, and the watch restarts once with the exclusions applied.
  - Later changes restart the watch at most once every 5 minutes, because each restart relists.
    A namespace created in the meantime still arrives and is dropped by the fan-out store, so
    exclusions never hide objects a shard owns.
  - At most 100 namespaces are excluded per watch: the API server checks each term for every
    event and watcher, so a longer selector costs it more CPU than it saves. Beyond the cap, the
    busiest namespaces are excluded and the rest are dropped client side. Busyness comes from the
    cluster-wide namespace load when available; see [Namespace load](#namespace-load).
  - Cluster-scoped resources are never filtered.

#### Namespace load

A runner cannot rank namespaces well on its own: it stops seeing a namespace once it excludes it,
and object counts from lists say nothing about churn. So each runner shares what it measures
through the cluster checks status it already posts, and ranks with the merged view.

- **Measure.** Per watch and namespace: the object count (from lists, adjusted by add and delete
  events) and an exponentially decayed count of add, update and delete events (half-life 5
  minutes). Score = objects + decayed events. Excluded namespaces keep frozen counts and are not
  reported. A namespace with no object and a decayed count under 0.5 is dropped.
- **Report.** `types.NodeStatus.NamespaceLoad` (`"namespace_load"`, optional): per kind
  (`core/Pod`), the 200 busiest namespaces, as `{ns, objects, events}`. Sent at most once a minute,
  only by `IsUpToDate` and only when a hash-sharded KSM watch exists, so other runners post the
  same payload as before. Kinds are capped at 64.
- **Merge (Cluster Agent).** Per kind and namespace, each field takes the max across runners. Every
  runner that watches a namespace sees the same cluster-wide stream, so the reports repeat one
  measurement and a sum would grow with the runner count; the max also picks the runner that owns,
  and still sees, a namespace that others exclude. A runner's report is dropped after 5 minutes
  without a new one, and when the runner expires. The reply
  (`types.StatusResponse.NamespaceLoad`) carries the merged top 200 of the kinds that runner
  reported, and only when it reported.
- **Rank.** With a cluster-wide load less than 10 minutes old for the kind, an observed namespace
  scores the higher of its local and cluster score, and an excluded one its cluster score (0 when
  nobody reports it, so a deleted namespace loses its slot and the next list forgets it). Otherwise
  the local scores rank, as before. Namespaces already excluded count double, so a near tie does
  not cause a relist. Each reply asks every watch to re-rank, still at most once per 5 minutes.
- **Compatibility.** Both fields are `omitempty`. An older Cluster Agent ignores the report and
  returns none, and the runner falls back to local load. An older runner sends none and gets the
  old reply.
- **Limitation.** Load is keyed by kind, not by KSM configuration: instances watching the same kind
  with different field selectors share one view.

```mermaid
sequenceDiagram
  participant S as new shard
  participant M as SharedWatchManager
  participant R as reflector
  S->>M: Subscribe(fingerprint)
  alt no reflector yet
    M->>R: start generation 1
  else reflector running
    M->>M: wait ~2s for other joiners
    M->>R: cancel, start generation N+1
  end
  R->>M: Replace(full list)
  M->>S: Replace(owned subset), synced
```

A reflector keeps no object cache, so a shard that joins a running watch is served by
**restarting** the reflector. The delay of about 2 seconds lets shards scheduled together share one
relist. Events from a superseded generation are dropped. When the last subscriber leaves, the
reflector stops after about 30 seconds.

## 4. Check lifecycle

```mermaid
sequenceDiagram
  participant AD as scheduler
  participant K as KSMCheck
  participant ST as store set
  AD->>K: Configure
  K->>K: validate colocation
  K->>ST: buildStores (SharedShardStores)
  K->>K: replaceStores: swap in, release old
  loop every check interval
    AD->>K: Run
    K->>ST: Snapshot
    K->>K: processMetrics and send
  end
  AD->>K: Cancel
  K->>ST: release, cancel reflectors
```

- `replaceStores` swaps the new store set in under a lock. It then releases the old one, which
  unsubscribes it from the shared watches, and cancels its context. If the check was cancelled
  during the build, the new set is released immediately.
- `Run()` reads `Snapshot()` once per run, so a store set replaced during a run does not affect it.

## 5. Inspection

```sh
# Offline: which shard owns a namespace/resource pair?
agent ksm-sharding predict --shard-count 4 --shard-criteria namespace,resource \
  --namespace default --resource core/Pod

# Live: the stores of every KSM check in this process
agent ksm-sharding stores [--check-id <id>] [--json]
```

`stores` calls the local Agent API (`/agent/ksm-sharding`). Each check that implements
`Inspector` returns a `CheckSnapshot` with:

- its state: `initializing`, `active`, `cancelled`, or `eager` for checks that are not hash-sharded
- its shard ID, count and criteria
- one `StoreInfo` per store

A namespaced store is reported once with namespace `*` (shown as
`<owned namespaces>`), and `Synced` reports whether its first full list has arrived.

With `--json`, `namespace_load` lists, per shared watch of the check, the namespaces it excludes,
whether it ranked them with the `cluster` or `local` load, the load it measures and reports
(`local`) and the merged load from the Cluster Agent (`cluster`). On the Cluster Agent, the merged
load of every runner is the `namespace_load` field of the cluster checks state
(`datadog-cluster-agent clusterchecks --json`).

## Configuration reference

| Key | Where | Meaning |
|---|---|---|
| `cluster_checks.ksm_sharding_enabled` | Cluster Agent | Enables KSM sharding (both strategies) |
| `shard_criteria` | KSM instance | `[namespace]`, `[resource]` or both; enables hash sharding |
| `shard_count` | KSM instance | Number of shards, at least 2 |
| `colocate_resources` | KSM instance | Groups of collectors that hash together; ignored unless the criteria include `resource` |
| `shard_id` | set by the Cluster Agent | This instance's shard, from 0 to `shard_count` - 1 |

## Limitations

- **Cross-shard label joins.** Label joins and node-derived pod tags (`kube_zone`,
  `kubelet_version`, and so on) need the joined resources on the same shard. Use
  `colocate_resources` where possible. Check-level `labels_as_tags` is not supported with
  sharding. Use the global `kubernetes_resources_labels_as_tags` instead.
- **`.total` double counting.** If a `cluster_aggregates_only` instance runs next to the shards,
  each shard also contributes to `.total`.
- **Pod sources.** Hash shards watch pods through the API server. In `cluster_unassigned` mode the
  Pod watch (including `pods_extended`) only covers unscheduled pods (`spec.nodeName=`), because
  node Agents collect scheduled pods from their kubelet. The workloadmeta pod source used by
  `node_kubelet` does not apply to cluster check runners.
- **Cost of shared watches.** The first list of each watch is cluster-wide, and so is the stream
  from namespaces beyond the 100-namespace exclusion cap. In both cases a runner decodes objects
  that its shards do not own.
- **Upstream coupling.** `expectedTypeToGroupKind` infers a collector's GroupKind from its Go
  type, because KSM's builder does not pass the collector identity. A KSM change that passes it
  through, or that lets several generators share one reflector, would simplify this package.
