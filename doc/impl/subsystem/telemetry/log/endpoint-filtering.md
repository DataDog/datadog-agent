# Experimental Logs endpoint filtering

An HTTP Logs endpoint can select records with an OTTL condition. The Agent applies common drops and masks first. A filtered endpoint matches only when its condition returns `true`. An error skips that endpoint and increments `LogsEndpointSelectorFailures`.

Keep the existing URL, credentials, and reliability settings. Set `force_use_http: true` when you add endpoints. Without it, the Agent can select TCP, which does not support selectors.

```yaml
logs_config:
  force_use_http: true
  additional_endpoints:
    - host: agent-http-intake.logs.us5.datadoghq.com
      api_key: ENC[us5_logs_api_key]
      is_reliable: false
      experimental:
        include_if:
          ottl: 'attributes["severity"] == "notice"'
```

This example assumes the producer writes a JSON field named `severity`. The primary still receives every record that survives common processing. To filter the primary, add the same selector under `logs_config.primary_endpoint`:

```yaml
logs_config:
  primary_endpoint:
    experimental:
      include_if:
        ottl: 'agent["service"] == "audit"'
```

Use `body` for processed text and `attributes["field"]` for processed JSON. Use `agent["source"]` and `agent["service"]` for source and service. `agent["tags"]["env:prod"]` tests for the exact local tag, even if tag filters remove it from the payload. Selectors cannot change records.

Only a matching reliable endpoint can make a record wait for delivery. If no reliable endpoint matches, best-effort copies do not delay completion. The checkpoint does not pass an earlier record that still needs reliable delivery.

This feature needs an OTTL-enabled Agent build and normal HTTP Logs delivery. It does not support Multi-Region Failover, Observability Pipelines, TCP, or serverless Logs. Invalid selectors stop Logs startup. Restart the Agent after editing selectors. With no selectors, the Agent uses its existing Logs pipeline.
