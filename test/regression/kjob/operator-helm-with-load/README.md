# operator-helm-with-load

The Operator, the Node Agent and the Cluster Agent on KinD, with 1,000 simulated Pods in the cluster.

## What it exercises

The Cluster Agent with many Pods. The Cluster Agent collects Kubernetes tags for all Pods (`DD_CLUSTER_AGENT_COLLECT_KUBERNETES_TAGS=true`). The Kubernetes API also gets more load.

## Load

A `Deployment` of 1,000 Pods in `activity/workload.yaml`. The Pods do not run containers, so they put little load on the Node Agent.

## Assertions

Upper bounds on the peak working-set memory of each container:

| Container | Upper bound |
|---|---:|
| `agent` (Node Agent) | 295 MiB |
| `cluster-agent` (Cluster Agent) | 209 MiB |

Each bound comes from 100 replicates of 5 minutes with the Node Agent and Cluster Agent images that CI builds. It is the highest value, plus 10% and rounded to the nearest MiB.

## Special Considerations

- The Helm chart `datadog-operator` `2.29.0` installs Operator `1.31.0`. The default Agent images are the images that this Operator selects: `agent:7.84.1` and `cluster-agent:7.84.1`. With the `smp-run-k8s-experiments-with-build` label, CI uses the Node Agent and Cluster Agent images of the commit.
- The same case without load is `operator-helm-idle`.
- The Agents send their payloads to the HTTP receivers in `experiment.yaml`. Remote Configuration, Agent telemetry, the NTP check and the Operator metrics forwarder are off, because the cluster has no internet access. APM sends nothing, because the case sends no traces. Orchestrator Explorer is inactive, because the case sets no cluster name.
