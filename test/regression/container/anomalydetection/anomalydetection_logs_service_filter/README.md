# Anomaly-detection container logs with service allowlist

Measures Observer CPU and memory when 10% of container logs match a
multi-service allowlist (`svc-allowed-1`, `svc-allowed-2`) and 90% are
rejected (`svc-rejected`) at 1,000 KiB/s total throughput.
