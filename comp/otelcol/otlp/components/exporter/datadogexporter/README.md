# Datadog Exporter

This package provides the Datadog exporter factory used inside the Datadog
Distribution of OpenTelemetry (DDOT) Collector. It builds on top of the
[`serializerexporter`](../serializerexporter), [`logsagentexporter`](../logsagentexporter),
and the trace agent component to send metrics, logs, and traces (plus APM
stats) to Datadog using the agent's internal pipelines.

## Configuration

This factory does not define its own configuration struct. It uses the `Config`
type from [`datadogconfig`](../../datadogconfig), the Agent's fork of the
upstream Datadog exporter's
[`pkg/datadog/config`](https://github.com/open-telemetry/opentelemetry-collector-contrib/tree/main/pkg/datadog/config)
in [`opentelemetry-collector-contrib`](https://github.com/open-telemetry/opentelemetry-collector-contrib).
It accepts the upstream exporter's options (API, host metadata, metrics,
traces, logs, retry, queue, etc.), plus a DDOT-only `cnm` section that turns
OpenTelemetry eBPF Instrumentation (OBI) network metrics into Cloud Network
Monitoring payloads in standalone DDOT.

The fork's [`config.schema.yaml`](../../datadogconfig/config.schema.yaml) is
the source of truth for every option this exporter accepts, `cnm` included.
