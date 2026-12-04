# Anomaly-detection metrics service allowlist (90% rejected)

Runs for PRs involving `agent-anomaly-detection`, through `selection.yaml`.

Two DogStatsD `unix_datagram` generators emit 20 MiB/s total to `/tmp/dsd.socket`:

- `allowed-service-metrics`: 2 MiB/s (10%) tagged with `service:allowed-svc`.
- `rejected-service-metrics`: 18 MiB/s (90%) tagged with `service:svc-1`..`svc-9`.

Observer runs with `DD_ANOMALY_DETECTION_METRICS_ENABLED=true` and
`DD_ANOMALY_DETECTION_LOGS_ENABLED=false`. Both
`DD_ANOMALY_DETECTION_ALLOWED_SERVICES` and
`DD_ANOMALY_DETECTION_METRICS_PROCESSING_RULES` are set in `experiment.yaml` so
baseline images without `allowed_services` filter via `processing_rules`, while
comparison images with `allowed_services` reject 90% of metrics at the
`serviceDecisionCache` before `metricsCh` and `processing_rules`.
