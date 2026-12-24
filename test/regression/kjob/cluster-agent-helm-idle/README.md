# cluster-agent-helm-idle

The Cluster Agent alone on KinD, from the official `datadog` Helm chart, with no added load.

## What it exercises

The fixed memory footprint of a Cluster Agent with the features and the RBAC that the chart enables by default. These features include:

- The `kubernetes_state_core` and `kubernetes_apiserver` checks, with event collection
- Orchestrator Explorer, with manifest collection
- Cluster checks
- The Admission Controller

`cluster-agent-helm-with-load` is the same case with load. The difference between the two cases is the memory that the objects of the cluster use.

## Load

None. The Cluster Agent sees only the objects of KinD, of KJob and of the chart.

## Assertions

Upper bounds on the working-set memory of the Cluster Agent container:

| Check | Value | Upper bound |
|---|---|---:|
| `cluster_agent_memory_peak` | Highest sample of the measurement | 10 GiB |
| `cluster_agent_memory_mean` | Mean of the measurement | 10 GiB |

The bounds are high on purpose, so the checks report values but find no regression. Set them after a calibration run with the images that CI builds, as the [KJob README](../README.md) describes.

## Trend

KJob publishes the samples of each run to Datadog. Two Pod labels in `helm/datadog-values.yaml` become tags of these metrics:

| Tag | Value |
|---|---|
| `cluster_agent_tag` | The image tag: a release such as `7.86.3`, or `<commit>-amd64` for an image that CI builds |
| `run_source` | `main` or `pr` for a CI run, `manual` for a run that somebody submits by hand |

For example, this query shows the mean memory of each image on `main`:

```text
avg:single_machine_performance.regression_detector.capture.target.memory.working_set_bytes{container:cluster-agent,experiment:cluster-agent-helm-idle,run_source:main} by {cluster_agent_tag}
```

CI runs KJob only for PRs today, so there are no `run_source:main` points yet.

## Special Considerations

- The default image is `registry.datadoghq.com/cluster-agent:7.86.3`. With the `smp-run-k8s-experiments-with-build` label, CI uses the Cluster Agent image of the commit.
- The chart joins the image repository and the tag. So the case declares `cluster_agent_repository` and `cluster_agent_tag`, not `cluster_agent_image`.
- The chart version is fixed. A new chart version can change the default features, and so the memory. Change the version in both `cluster-agent-helm-*` cases in the same commit, and expect a step in the trend.
- The memory still rises slowly at the end of the 5 minutes. So the checks give less than the memory of a Cluster Agent that runs for a long time. Compare them only between runs of the same duration.
- No Node Agent runs. So the Cluster Agent serves no metadata to Node Agents and dispatches no cluster checks. The `operator-helm-*` cases run a Node Agent.
- The payloads go to the HTTP receiver in `experiment.yaml`. Remote Configuration and Agent telemetry are off, because the cluster has no internet access.
