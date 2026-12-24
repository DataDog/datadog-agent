# Kubernetes performance tests (KJob)

These tests run Agent components in a Kubernetes cluster and measure their performance, for example CPU and memory use. They find regressions that show only in Kubernetes, for example with the Operator, the Cluster Agent, or many Pods. The bounds of the current cases check memory use. The tests run when a PR has one of their labels. The Single Machine Performance (SMP) team operates the platform (KJob).

## Run the tests on your PR

Add one of these labels to your PR, then push a commit:

| Label | Images | Use it when |
|---|---|---|
| `smp-run-k8s-experiments` | The default images of each case | You add or change a case, and you want a fast result. The run does not wait for the image builds. |
| `smp-run-k8s-experiments-with-build` | The Node Agent and Cluster Agent images that the pipeline builds for your commit | You want to test the Agent code of your PR. |

If the PR has both labels, only the `smp-run-k8s-experiments-with-build` run happens.

The pipeline reads the labels when it starts. To use a label that you add later, push a commit. Or retry the trigger job of the label in the running pipeline: `single_machine_performance-kjob-trigger` or `single_machine_performance-kjob-with-build-trigger`.

Each case runs 10 times, with 5 minutes of measurement each time. A run takes about 15 minutes. With `smp-run-k8s-experiments-with-build`, the run starts after the image builds. The run never blocks or fails your pipeline.

## Read the results

When the run ends, the PR gets a `K8s Regression Detector Results` comment, and a new run updates the same comment. The comment shows the result of each check, the images that each case used, and links to the logs and metrics of the runs.

A failed check is information for you. It does not block the PR.

The bounds come from the images that CI builds. The default Node Agent image uses about 100 MiB less memory. So with `smp-run-k8s-experiments`, the `node_agent_memory_peak` checks pass with a large margin.

With `smp-run-k8s-experiments-with-build`, know these effects:

- The pipeline builds the Node Agent image only when the PR changes Agent source or build files. Without this image, the run does not start, and the comment tells why.
- The images of a commit stay available for 4 days. After that, push a commit to run the tests again.

## Current cases

| Case | What it deploys | Load |
|---|---|---|
| `operator-helm-idle` | The Operator from its Helm chart, which starts the Node Agent and the Cluster Agent | None |
| `operator-helm-with-load` | The same as `operator-helm-idle` | 1,000 simulated Pods. The Cluster Agent collects Kubernetes tags for all Pods. |
| `cluster-agent-idle` | The Cluster Agent alone, from a minimal manifest | None |
| `cluster-agent-with-load` | The same as `cluster-agent-idle` | 1,000 simulated Pods. The Cluster Agent collects Kubernetes tags for all Pods. |
| `cluster-agent-helm-idle` | The Cluster Agent alone, from the `datadog` Helm chart with its default features | None |
| `cluster-agent-helm-with-load` | The same as `cluster-agent-helm-idle` | 1,000 simulated Pods in 70 workloads, with Services and ConfigMaps |

The README of each case gives the details.

## Add or change a case

```text
test/regression/kjob/
├── README.md
├── report_template.md.j2    # Template of the PR comment. A new case needs no change to it.
└── <case>/                  # One directory per case
    ├── README.md            # What the case tests
    ├── experiment.yaml      # Runner, KWOK, image parameters, Helm charts, readiness, HTTP receivers, and bounds
    ├── target/              # Manifests of the components under test
    ├── activity/            # Optional manifests that add load
    └── helm/                # Optional Helm values files
```

1. Copy a case directory in this folder, and give it a new name. The name is a lowercase DNS label of no more than 40 characters.
2. Put the manifests of the components under test in `target/`. Put the manifests that add load in `activity/`. To install a Helm chart, declare it in `experiment.yaml`, and put its values in `helm/`. If the Operator or a Helm chart makes the workloads under test, list them in `readiness`. For simulated Pods in `activity/`, set `runtime_config.kwok: true`.
3. Declare the images as parameters in `experiment.yaml`, and use them in the manifests. Then the `smp-run-k8s-experiments-with-build` label can replace them. CI replaces only `node_agent_image` and `cluster_agent_image`, and the pair `cluster_agent_repository` and `cluster_agent_tag`:

   ```yaml
   # experiment.yaml
   parameters:
     cluster_agent_image:
       type: image
       default: "registry.datadoghq.com/cluster-agent:7.84.6"

   # A manifest in target/. In a DatadogAgent, put it in spec.override.clusterAgent.image.name.
   image: "{{overrides.cluster_agent_image}}"
   ```

   Use the pair, with `type: string`, for a Helm chart that takes the repository and the tag as separate values. The `cluster-agent-helm-*` cases show it.

   KJob makes a metric tag from each label of the Pods under test. To compare runs over time, declare the `run_source` parameter, and put it and the image tag in Pod labels, as the `cluster-agent-helm-*` cases do. CI sets `run_source` to `main` or `pr`.

4. The clusters have no internet access. Send the payloads to the HTTP receivers that `experiment.yaml` declares, for example with `{{blackhole.intake}}`. Turn off the features that call Datadog, as the current cases do.
5. Add `checks` with a high bound first, for example `10 GiB`. Then the comment shows the highest value of each check. Run the tests with `smp-run-k8s-experiments-with-build`. Set each bound from the `max` value in the comment, plus 10% and rounded to the nearest MiB. The bounds of the current cases come from 100 runs of 5 minutes with the images that CI builds.

   ```yaml
   checks:
     - name: cluster_agent_memory_peak
       description: Limit peak working-set memory of the Cluster Agent container.
       bounds:
         series: "target.memory.working_set_bytes{container:cluster-agent}"
         upper_bound: "10 GiB"
   ```

6. Write a `README.md` that says what the case tests, its load, its bounds, and what is special about it.

### Check a case on your machine

To check all cases, run this command. It needs the SMP CLI version of CI (`SMP_VERSION` in `.gitlab/childs/smp-kjob-child-pipeline.yml`) and a stable Helm 4.3.x. It needs no AWS access. The dry run renders the manifests and the Helm charts, and checks the cases. It does not run them.

```shell
smp kjob submit test/regression/kjob --dry-run
```

See the [KJob user guide](https://github.com/ddoghq/single-machine-performance/blob/paul.reinlein/krjo-poc/docs/kjob/user-guide.md) for the full case format.
  - *Note: This will be updated later to an actual public confluence d
