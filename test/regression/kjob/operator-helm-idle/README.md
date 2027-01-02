# operator-helm-idle

The Operator, the Node Agent and the Cluster Agent on KinD, with no added load.

## What it exercises

The Operator, installed from its Helm chart, starts the Node Agent and the Cluster Agent with their default configuration. The case changes only the settings that keep the traffic in the cluster. This case gives the memory baseline of an idle deployment.

## Load

None. The case adds no Pods and no traffic.

## Assertions

Upper bounds on the peak working-set memory of each container:

| Container | Upper bound |
|---|---:|
| `agent` (Node Agent) | 299 MiB |
| `cluster-agent` (Cluster Agent) | 129 MiB |

Each bound comes from 100 replicates of 5 minutes with the Node Agent and Cluster Agent images that CI builds. It is the highest value, plus 10% and rounded to the nearest MiB.

## Special Considerations

- The Helm chart `datadog-operator` `2.29.0` installs Operator `1.31.0`. The default Agent images are the images that this Operator selects: `agent:7.84.1` and `cluster-agent:7.84.1`. With the `smp-run-k8s-experiments-with-build` label, CI uses the Node Agent and Cluster Agent images of the commit.
- The same case with load is `operator-helm-with-load`.
- The Agents send their payloads to the HTTP receivers in `experiment.yaml`. Remote Configuration, Agent telemetry, the NTP check and the Operator metrics forwarder are off, because the cluster has no internet access. APM sends nothing, because the case sends no traces. Orchestrator Explorer is inactive, because the case sets no cluster name.
