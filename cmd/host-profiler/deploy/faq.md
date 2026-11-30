# Host Profiler FAQ

## Questions

- [How does the Host Profiler name services?](#how-does-the-host-profiler-name-services)
- [Can I deploy the Host Profiler without the Datadog Agent or DDOT?](#can-i-deploy-the-host-profiler-without-the-datadog-agent-or-ddot)
- [Why isn't host profiling included directly in DDOT?](#why-isnt-host-profiling-included-directly-in-ddot)
- [What overhead should I expect?](#what-overhead-should-i-expect)
- [How do I configure resource requests and limits?](#how-do-i-configure-resource-requests-and-limits)
- [Do I need debug symbols?](#do-i-need-debug-symbols)
- [What security privileges does the Host Profiler require?](#what-security-privileges-does-the-host-profiler-require)

## How does the Host Profiler name services?

The Host Profiler determines each process's service name from the `DD_SERVICE` environment variable, then from the OpenTelemetry resource. That resource is the process context published by the OpenTelemetry SDK or, when there is none, the `OTEL_SERVICE_NAME` and `OTEL_RESOURCE_ATTRIBUTES` environment variables.

If neither variable is set, the profiler infers the service name from the binary name. For interpreted languages, this is the interpreter name, such as `java` or `python`. If multiple services share the same interpreter and do not set a service name, their profiles are grouped under the same inferred name.

Set `OTEL_SERVICE_NAME` or `DD_SERVICE` on each workload to identify services separately:

```yaml
env:
  - name: OTEL_SERVICE_NAME
    value: my-service
```

Set `DD_ENV` and `DD_VERSION`, or `deployment.environment.name` and `service.version` in `OTEL_RESOURCE_ATTRIBUTES`, on your workloads for richer filtering in the Datadog Profiler UI.

## Can I deploy the Host Profiler without the Datadog Agent or DDOT?

Yes. The OpenTelemetry Helm chart and OpenTelemetry Operator guides deploy the Host Profiler as its own OpenTelemetry Collector DaemonSet. They do not require a pre-existing Datadog Agent, DDOT Collector, or other Agent-side Datadog component on the host.

You can run this Host Profiler DaemonSet alongside other Collector distributions. If the Datadog Agent is already installed, including deployments that also run the Datadog Distribution of OpenTelemetry (DDOT), use one of the Datadog Agent deployment paths so the Agent can enrich profiles with infrastructure metadata.

## Why isn't host profiling included directly in DDOT?

Host-wide eBPF profiling requires elevated host access, such as `hostPID: true`, host kernel mounts, and eBPF-related Linux capabilities. Keeping the Host Profiler in a profiling-focused distribution avoids granting that access to a larger general-purpose Collector distribution and reduces the amount of code running with host-level privileges.

This follows the upstream OpenTelemetry approach: the eBPF profiler is packaged as a dedicated distribution rather than being included directly in `otelcol-contrib`.

## What overhead should I expect?

The Host Profiler is designed to run continuously on every supported node.

In Datadog's internal deployments, the Host Profiler runs on thousands of hosts in densely packed Kubernetes clusters. In that environment, average usage per Host Profiler container is:

- **CPU**: about `15m` (15 millicores)
- **Memory**: about `350 MB`

Actual usage depends on node density, process churn, and debug symbol processing.

The provided manifests set limits of `500m` CPU and `1Gi` memory to cap usage while leaving room for temporary spikes. If you observe sustained usage considerably above these averages, contact Datadog Support so we can help review your workload characteristics and tune the deployment.

## How do I configure resource requests and limits?

The provided manifests set Host Profiler container requests to `0` and limits to `500m` CPU and `1Gi` memory. This caps profiler usage without reserving CPU or memory on every node.

Tune these values when needed:

- **Resource requests**: set nonzero requests if your cluster requires them, or if you want the scheduler to reserve capacity for the profiler.
- **Dense nodes**: increase limits on nodes with many running processes.
- **Large debug symbols**: set the memory limit above the size of the largest debug symbol file, with headroom. During upload, the profiler copies and prepares symbol data before sending it to Datadog.
- **Guaranteed QoS**: set requests equal to limits for every container in the pod, including init containers. In bundled Agent deployments, Agent containers also affect pod QoS.

## Do I need debug symbols?

For compiled languages such as C, C++, Rust, and Go, debug symbols are required for function names to appear in profiles.

The Host Profiler uploads debug symbols to Datadog when they are available. If your production binaries are stripped, upload symbols from your build artifacts separately:

1. Install the [datadog-ci CLI](https://github.com/DataDog/datadog-ci).
2. Set your API key and site:

```shell
export DD_API_KEY=<DATADOG_API_KEY>
export DD_SITE=<DATADOG_SITE>
```

3. Upload symbols:

```shell
DD_BETA_COMMANDS_ENABLED=1 datadog-ci elf-symbols upload /path/to/build/symbols/
```

## What security privileges does the Host Profiler require?

The Host Profiler needs access to processes on the node. It runs in a non-privileged container with a read-only root filesystem.

Kubernetes gives the profiler visibility into node processes through `hostPID: true`.
The container drops all default Linux capabilities and adds back only those it needs for eBPF profiling:
- reading process memory and mapped files
- reading the kernel log
- managing profiling resource limits

It does not use `SYS_ADMIN`.

The deployment guides describe the following safeguards:

- **System calls:** The documented deployment paths install a seccomp profile on each node and apply it by default. The profile allows only the system calls the profiler and its symbol extraction tool need. For example, the profiler can check whether a process is running without sending it a signal. A logging variant records denied calls for troubleshooting.
- **Non-root user:** Running the Host Profiler as UID `100` removes the write access it would get as the owner of root-owned host files. It can still read process memory and host files it can reach using its Linux capabilities.
- **SELinux compatibility:** The deployment configurations use the `spc_t` type to permit the required host and process access. This setting does not provide additional SELinux confinement.
- **Network access:** By default, the profiler's listening endpoints are reachable only from within the pod. When network policies are configured and enforced, the profiler's egress is also restricted.

The [provided optional AppArmor profile](apparmor-profile) allows to further restrict capabilities like child process execution.

For deployment-specific settings, see the [Datadog Helm](bundled/helm.md), [Datadog Operator](bundled/operator.md), [OpenTelemetry Helm](standalone/helm.md), or [OpenTelemetry Operator](standalone/operator.md) guide.
