# cluster-agent-metadata-fanout

The Cluster Agent on KinD, streaming the Kubernetes metadata of a large cluster to 500 mock Node Agents.

## What it exercises

Each Node Agent opens a gRPC stream, `StreamKubeMetadata`, to the Cluster Agent (`kubernetes_metadata_streaming`, on by default since 7.78). The Cluster Agent sends each Node Agent:

- the Services of the Pods on its Node, from the EndpointSlices of the cluster
- the labels and annotations of all Namespaces, to every Node Agent
- then the changes to both.

`cmd/cluster-agent/api/v1/kubernetes_metadata_stream.go` is the server. This case measures its cost with hundreds of Node Agents: a full state per Node Agent when they all connect at once, as after a Cluster Agent restart, then the changes of the Pods of rolled-out Services sent to their Nodes, and a change of a Namespace sent to every stream.

## Load

| | Value |
|---|---:|
| Mock Node Agents, each with its own stream and TLS connection | 500 |
| Pods per Node | 30 |
| Pods, in EndpointSlices only | 15,000 |
| Services (1,500, and a headless Service for every 4th one) | 1,875 |
| Namespace names of the Pods (names only, no Namespace objects) | 200 |
| Services rolled out every 10 seconds, all their Pods replaced | 30 |
| Annotation changes of the namespace of the case | 1 every 30 seconds |

- `target/metadata-generator.yaml` writes the Services and EndpointSlices with the Kubernetes API, in the namespace of the case, before the measurement starts. Its Pod becomes ready when they exist. Then it makes the changes. Each EndpointSlice endpoint names a Pod and a Node, so the Cluster Agent maps the Pods of every fake Node to Services, with no Pod, Node or Namespace object and no KWOK.
- `activity/mock-node-agents.yaml` starts the 500 streams within about 10 seconds. A mock Node Agent is a curl transfer: a gRPC request over HTTP/2 with the auth token of the Cluster Agent, and the stream written to a file. 5 curl processes open 100 streams each. Every 30 seconds the container logs how many streams got data.

The metadata generator and the mock Node Agents must use the same `NODES` value.

On a local KinD cluster with Cluster Agent 7.84.6 and an earlier version of the case that also had 200 Namespaces with 10 labels and 5 annotations each, every stream got 36 Pod names of its Node (its 30 Pods and the replacements of rollouts) and all 200 Namespaces. The working set of the Cluster Agent was about 295 MB with the metadata and no stream, and about 356 to 380 MB with the 500 streams. Without these Namespaces, expect less.

## Assertions

The bounds are very high, so the checks pass. They report the peak working-set memory, the peak CPU use and the mean CPU use of the `cluster-agent` container. Set real bounds from runs with `smp-run-k8s-experiments-with-build`, as the README of the folder says.

## Special Considerations

- The mock Node Agents only read their streams. They do not call the HTTP API of the Cluster Agent (Node labels, cluster checks, language detection), so these costs are not part of the case.
- The Cluster Agent collects Namespace metadata because `DD_KUBERNETES_RESOURCES_LABELS_AS_TAGS` maps a Namespace label to a tag. APM Single Step Instrumentation also makes it collect Namespaces. Without either, the streams carry no Namespace metadata.
- KAI and Kueue metadata, and autoscaler tags (`cluster_agent.autoscaler_tags.enabled`), are off.
- The metadata generator and the mock Node Agents use the Node Agent image (`mock_agent_image`) for its Python and curl. CI does not replace this image.
- KJob renders the manifests as templates, so the scripts in the ConfigMaps must not contain double braces.
- The case does not model many Namespaces. The Cluster Agent sends all Namespaces, with all their labels and annotations, to every Node Agent, so this cost grows with Nodes × Namespaces. But KJob does not accept Namespace manifests, and its admission policy, `kjob-controller-ownership`, stops Pods of the case from writing resources that the case does not own. So the streams carry only the few Namespaces of the KinD cluster, and the metadata generator writes only in the namespace of the case. If the policy also denies the annotation changes of the namespace of the case, the generator logs it once and keeps only the Service rollouts.
- The ClusterRoleBindings name the namespace of the case. If you rename the case, change this namespace too.
- Remote Configuration, Orchestrator Explorer and Agent telemetry are off, because the cluster has no internet access.
