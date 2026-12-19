# cohort-c1-metrics-logs-p50

The Operator, the Node Agent and the Cluster Agent on KinD, with a workload that matches the median Node of customer cohort C1, "Metrics + Logs".

## What it exercises

Cohort C1 is the largest group of Kubernetes Node Agents among paying customers: about 22% of US1 Nodes. Its Nodes collect core check metrics and the logs of all containers. They do not use APM traces, process collection, network monitoring or security products. Most of them also have Orchestrator Explorer on. This case measures the footprint of the Agents on a Node with the median container density and log rate of the cohort.

| Cohort C1 measure (US1, 2026-12-03) | p50 | p90 | This case |
|---|---:|---:|---:|
| Non-Datadog containers per Node | 10 | 31 | 10 |
| Log lines per second per Node | 3.4 | 28 | 3.4 |
| Logs from all containers (`container_collect_all`) | 73% of Nodes | | on |
| Orchestrator Explorer | 58% of Nodes | | on |

The figures exclude Frontier AI customers and data-restricted orgs, and count each org for at most 50 Nodes, so that no single fleet sets them.

## Load

`activity/workload.yaml` runs 8 containers in 5 Pods on the Node:

- `checkout`: 3 Pods, each with an `app` container that writes 0.8 JSON lines per second and a `proxy` sidecar that writes 0.1 access-log lines per second.
- `worker`: 2 Pods with one container that writes 0.35 plain-text lines per second.

With `kube-proxy` and `kindnet`, the Node runs 10 non-Datadog containers. The Pods have unified service tags and log annotations, as many customers set.

## Assertions

The bounds are very high, so the checks pass. They report, for each container:

| Container | Memory | CPU |
|---|---|---|
| `agent` | peak and mean working set | peak and mean |
| `trace-agent` | peak working set (idle: the case sends no traces) | |
| `cluster-agent` | peak and mean working set | peak and mean |

A peak is the highest one-second sample. A mean is the mean of one series over the measurement, and the comment shows the highest mean of all replicates. The KJob metrics notebook has the other containers.

## Special Considerations

- KinD runs the control plane on the only Node. A worker Node of a customer cluster does not run these containers, so `DD_CONTAINER_EXCLUDE` hides `etcd`, `kube-apiserver`, `kube-controller-manager`, `kube-scheduler`, `coredns` and `local-path-provisioner` from the Agents.
- The workload containers use the Node Agent image (`{{overrides.node_agent_image}}`) as a plain shell image, because that image is already on the Node.
- KJob does not wait for activity Pods without KWOK. The workload image is already on the Node, so its Pods start within seconds of measurement.
- The case does not model DogStatsD traffic or integrations beyond the default Kubernetes checks, because the cohort data has no per-Node figures for them.
- The same cohort at the 90th percentile is `cohort-c1-metrics-logs-p90`.
