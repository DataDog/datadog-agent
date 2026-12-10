# Anomaly Detection Metrics (DogStatsD)

Measures the CPU cost of the anomaly detection observer ingesting DogStatsD
metrics over a Unix datagram socket.

## Workload

- **Transport**: 10 MiB/s DogStatsD over `/tmp/dsd.socket` across 3,000 contexts.
- **Observer config**: `DD_ANOMALY_DETECTION_METRICS_ENABLED=true`,
  `DD_ANOMALY_DETECTION_LOGS_ENABLED=false`, and
  `DD_ANOMALY_DETECTION_BASELINE_ANALYSIS_ENABLED=false`.
