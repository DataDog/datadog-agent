# Anomaly-detection DogStatsD metrics

Runs for PRs involving `agent-anomaly-detection`, through `selection.yaml`.

Uses the DogStatsD UDS 10 MiB/s, 3,000-context workload from
`dsd_uds_10mb_3k_timestamped_contexts_cpu` with Observer metric ingestion enabled
(`DD_ANOMALY_DETECTION_METRICS_ENABLED: "true"`).

Logs, baseline muting, and unused detectors are disabled; BOCPD and ScanMW
analyze signals from ingested metrics. CPU is the optimization goal.
