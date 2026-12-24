# cluster-agent-helm-with-load

The Cluster Agent alone on KinD, from the official `datadog` Helm chart, with a simulated cluster of 1,000 Pods.

## What it exercises

The memory that the Cluster Agent uses for the objects of a cluster. The Cluster Agent is the same as in `cluster-agent-helm-idle`. The `kubernetes_state_core` check makes metrics for each object, and Orchestrator Explorer collects the manifests.

## Load

`activity/workload.yaml` has these objects. The Pods do not run containers.

| Object | Count | Pods |
|---|---:|---:|
| Deployment | 50 | 800 |
| StatefulSet | 10 | 100 |
| Job | 10 | 100, all completed |
| Service | 60 | |
| ConfigMap | 70 | |

Each Pod has two containers, unified service tags, environment variables and resource limits.

`generate_workload.py` makes this file. To change the load, edit the constants in the script, run it, and commit both files:

```shell
python3 test/regression/kjob/cluster-agent-helm-with-load/generate_workload.py
```

A change of the load changes the memory, so expect a step in the trend.

## Assertions

Upper bounds on the working-set memory of the Cluster Agent container:

| Check | Value | Upper bound |
|---|---|---:|
| `cluster_agent_memory_peak` | Highest sample of the measurement | 10 GiB |
| `cluster_agent_memory_mean` | Mean of the measurement | 10 GiB |

The bounds are high on purpose, so the checks report values but find no regression. Set them after a calibration run with the images that CI builds, as the [KJob README](../README.md) describes.

## Special Considerations

- The notes of [`cluster-agent-helm-idle`](../cluster-agent-helm-idle/README.md) about the trend, the images, the chart version, the Node Agent and the payloads also apply to this case. Keep `helm/datadog-values.yaml` the same in both cases.
- The measurement starts when all Pods are ready, but the memory is not stable yet. It rises fast at first, and it still rises slowly at the end of the 5 minutes. So the checks give less than the memory of a Cluster Agent that runs for a long time. Compare them only between runs of the same duration.
- The load does not change during the measurement. The case does not measure Pod churn.
- All Pods are on one fake Node and in one Namespace, because KJob supports no more. So the case does not show memory that grows with the number of Nodes or Namespaces.
- The fake Node has no provider ID. So the Cluster Agent logs a warning for each event of a simulated Pod.
