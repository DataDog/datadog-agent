# Deploying Datadog Host Profiler

The Full Host Profiler collects CPU profiles across all processes, regardless of language or runtime. It runs as a DaemonSet directly on your Kubernetes nodes.

The profiler is an OpenTelemetry Collector distribution powered by the [OpenTelemetry eBPF Profiler](https://github.com/open-telemetry/opentelemetry-ebpf-profiler).

Learn more at [Enabling the Full Host Profiler](https://docs.datadoghq.com/profiler/enabling/full_host/).
