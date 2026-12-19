# cluster-agent-gpu-metadata-fanout

The Cluster Agent on KinD, streaming the GPU scheduling metadata of a cluster (Kueue, KAI Scheduler and autoscalers) to 550 mock Node Agents, while jobs start and finish.

## What it exercises

Each Node Agent opens a gRPC stream, `StreamKubeMetadata`, to the Cluster Agent. Besides the Pod-to-Service mappings, the Cluster Agent streams:

| Metadata | Setting | Sent to | First release |
|---|---|---|---|
| Kueue LocalQueues, ClusterQueues and ResourceFlavors | `cluster_agent.kueue.enabled` | Every Node Agent | 7.82 |
| Kueue Workloads | `cluster_agent.kueue.enabled` | Every Node Agent in 7.86. On main, only the Node Agents of the Nodes of their Pods | 7.82 |
| KAI PodGroups | `cluster_agent.kai_scheduler.enabled` | The Node Agents of the Nodes of their Pods | 7.86 |
| Autoscalers (HPA, VPA, WPA, DPA, KEDA) | `cluster_agent.autoscaler_tags.enabled` | The Node Agents of the Nodes of the Pods of their target | Not released |

The Node Agents tag the Pods of GPU jobs with this metadata. This case measures the cost for the Cluster Agent of hundreds of Node Agents, with the churn of a GPU cluster where jobs start and finish all the time.

## Load

The metadata generator writes all objects in the namespace of the case. The Pods of the jobs and Deployments run on the Node of the generator.

| | Value |
|---|---:|
| Kueue LocalQueues, in 20 ClusterQueues | 100 |
| Pending Kueue Workloads, with no Pod | 300 |
| Running Kueue jobs: an admitted Workload with a GPU flavor, and a Pod | 4 |
| Running KAI jobs: a PodGroup and a Pod | 4 |
| Inference Deployments, with 2 Pods and an HPA each | 10 |
| Mock Node Agents with a fake Node name | 500 |
| Mock Node Agents with the name of the Node of the jobs | 50 |

Changes:

| Every | Change | Goes to |
|---|---|---|
| 10 seconds | A Kueue job and a KAI job finish (Pod and Workload or PodGroup deleted), and new ones start | The 50 streams of the Node of the jobs. In 7.86, the Workloads go to all 550 streams |
| 10 seconds | 5 pending Workloads leave the queues and 5 new ones arrive | All 550 streams in 7.86. No stream on main |
| 30 seconds | An inference Deployment rolls out: its Pods are replaced | The 50 streams of the Node of the jobs, if the autoscalers are streamed |
| 60 seconds | A Deployment and its HPA are replaced, and a LocalQueue is replaced | The new autoscaler to the 50 streams of the Node of the jobs. The LocalQueue to all 550 streams |

- `target/crds.yaml` declares minimal CustomResourceDefinitions of Kueue and KAI. No Kueue or KAI controller runs: the generator writes the objects and the status of the Workloads.
- `target/metadata-generator.yaml` writes the objects, and makes the changes. Its Pod becomes ready when the objects exist. The Pods of the jobs and Deployments run `sleep` in the Node Agent image, on the Node of the generator.
- `target/mock-node-agents.yaml` starts the 500 streams of the fake Nodes, then the 50 streams of the Node of the generator. A mock Node Agent is a curl transfer: a gRPC request over HTTP/2 with the auth token of the Cluster Agent, and the stream written to a file. curl reconnects a stream that fails. Every 30 seconds the container logs how many streams got data.

On a local KinD cluster with Cluster Agent 7.86.1 and an earlier version of the case that ran the Pods on a KWOK Node, all 550 streams got data and reconnected after a restart of the Cluster Agent. A stream with a fake Node name got the LocalQueues and all the Kueue Workloads, also the pending ones. A stream of the Node of the jobs also got the KAI PodGroups of its Pods. With the same load, Cluster Agent 7.85.5 used 0.35 cores on average and 7.86.1 used 0.075 cores, because 7.86 computes each change of the shared metadata once for all streams (#57238).

## Assertions

The bounds are very high, so the checks pass. They report the peak working-set memory, the peak CPU use and the mean CPU use of the `cluster-agent` container. Set real bounds from runs with `smp-run-k8s-experiments-with-build`, as the README of the folder says.

## Special Considerations

- The default Cluster Agent image, 7.86.1, streams Kueue and KAI metadata, and sends all Kueue Workloads to every Node Agent. With `smp-run-k8s-experiments-with-build`, the image of the commit also streams the autoscalers, and sends each Kueue Workload only to the Node Agents of its Pods. So the two labels measure two behaviors.
- KJob admission policies stop Pods of the case from writing resources outside the case (`kjob-controller-ownership`) and from assigning Pods to another Node than the target worker (`kjob-placement`). So the generator writes only in the namespace of the case, and runs the Pods of the jobs and Deployments on its own Node, not on a KWOK Node. 50 mock Node Agents use the name of this Node, to stand for 50 GPU Nodes with the same jobs. A real cluster has different jobs on each Node.
- KJob does not accept Namespace manifests. It accepts the CustomResourceDefinition manifests of `target/crds.yaml`. The case has no ClusterQueue or ResourceFlavor objects, because they are cluster-scoped and the generator cannot write them. The LocalQueues and Workloads name ClusterQueues that do not exist, which the Cluster Agent accepts.
- The generator and the mock Node Agents use the Node Agent image (`mock_agent_image`) for its Python and curl, and the Pods of the jobs and Deployments use it to sleep. CI does not replace this image.
- KJob renders the manifests as templates, so the scripts in the ConfigMaps must not contain double braces.
- The ClusterRoleBindings name the namespace of the case. If you rename the case, change this namespace too.
- Remote Configuration, Orchestrator Explorer and Agent telemetry are off, because the cluster has no internet access.
