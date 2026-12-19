# Config Stream Consumer Component

A shared Go library for remote agents (system-probe, trace-agent, process-agent, etc.) to consume configuration streams from the core Datadog Agent. It provides gRPC connection management, snapshot gating, and ordered config application, writing received settings directly into the agent's `config.Component`.

## Overview

- **Real-time config**: Receive full snapshot then incremental updates from the core agent over gRPC.
- **RAR-gated**: Only registered remote agents can subscribe; the consumer registers with RAR itself and sends the session ID in gRPC metadata.
- **Readiness gating**: the component constructor blocks until the first config snapshot is received, aborting startup if `Params.ReadyTimeout` (default: 60s) is exceeded.
- **Single source of truth**: Streamed config is written into the global config that backs `config.Component`. Callers read config through `config.Component` directly — not through this component.
- **Ordered updates**: Sequential application by sequence ID; stale updates dropped, discontinuities trigger resync.
- **Session lifecycle**: The RAR session is refreshed at the interval the registry recommends, and re-minted whenever the registry rejects it (`PermissionDenied`/`Unauthenticated`), so a dropped stream recovers on its own. The core agent also refreshes the session for as long as it holds the stream, which keeps clients that predate this behaviour alive during a rolling upgrade.
- **Restart safety**: Sequence IDs are per core-agent process and restart at 0, so they are reset at the start of every stream. The server always leads a new subscription with a full snapshot, which is applied regardless of how its sequence ID compares to the previous stream's — a core agent restart no longer strands the sub-process on its boot-time config.
- **Telemetry**: Metrics for time-to-first-snapshot, reconnects, sequence ID, dropped updates, and session churn.

## Architecture

Producer (core agent) and consumer (remote agents) communicate over the same gRPC contract:

```
┌─────────────────────────┐          ┌─────────────────────────┐
│   Core Agent Process    │          │  Remote Agent Process   │
│                         │          │  (e.g. system-probe)    │
│  ┌──────────────────┐   │          │  ┌──────────────────┐   │
│  │  configstream    │   │  gRPC    │  │ configstream-    │   │
│  │  (producer)      │◄──┼──────────┼─►│ consumer         │   │
│  │                  │   │  stream  │  │                  │   │
│  └──────────────────┘   │          │  └──────────────────┘   │
└─────────────────────────┘          └─────────────────────────┘
```

**Flow:**

1. Consumer registers with RAR and obtains `session_id`.
2. Consumer connects to core agent and calls `StreamConfigEvents` with `session_id` in gRPC metadata.
3. Core agent validates the session and sends an initial snapshot, then streams incremental updates.
4. Consumer applies snapshot/updates in order to the global config.

See `../configstream/README.md` for the producer side and the gRPC/protobuf contract.

## Wiring guide

Add the module unconditionally. It reads `DD_REMOTE_AGENT_CONFIGSTREAM_CONSUMER_ENABLED` or `remote_agent.configstream.consumer.enabled` from `datadog.yaml` itself, because it runs before the config component loads. When disabled, `IsActive()` is false and the local config loads as usual, but [shadow mode](#shadow-mode) still subscribes in the background; the module is a no-op only when shadow mode is disabled too.

```go
fx.Supply(configstreamconsumer.NewParams("my-agent", cliParams.ConfPath)),
configstreamconsumerfx.Module(),
```

When the consumer is active, `config.Component` skips loading `datadog.yaml` from disk and uses the streamed snapshot already in the global config. Don't gate on `GetBool("remote_agent.configstream.consumer.enabled")`: the module's own bootstrap read is authoritative.

## Shadow mode

When the consumer is disabled, `remote_agent.configstream.consumer.shadow.enabled` (default `true`, env `DD_REMOTE_AGENT_CONFIGSTREAM_CONSUMER_SHADOW_ENABLED`) still subscribes to the stream, but only compares it with the local config. It changes nothing: startup isn't blocked, `IsActive()` stays false, and nothing is written to the config. Once the local config is loaded, and on every update, it reports each setting this process sets to another value than the core Agent's, from any non-default local source except `agent-runtime`, which the process overrides anyway, and `additional-config-file` (the security-agent's `security-agent.yaml`), which it merges on top of the stream. It logs one warning naming each setting with its local source (never values), and sets `configstream_consumer.shadow_config_diffs`. It reuses the RAR session of the process's `remoteagent` component instead of registering its own, so the agent keeps a single RAR entry; without that component it does nothing. Connection errors are logged at debug level only.

## Runtime changes

Streaming writes each update to the config, so a setting takes effect in a remote agent only if the code that uses it follows the config. Runtime settings do, the way `log_level` does: the setting writes the config, and the component that owns the behavior listens to it (the logger, the dogstatsd debug component, each process's profiler through `settings.FollowProfilingConfig`), so a change applies whoever writes it, whether the CLI, remote config or the stream. A setting a process only reads at startup keeps its startup value until that process restarts. Restarting the core agent restarts the remote agents too: their systemd units are bound to `datadog-agent.service`, and on Kubernetes a config change rolls the whole pod.

## Requirements

- **Core agent**: configstream component (always on) and RAR enabled (`remote_agent.registry.enabled: true`, the default).
- **Consumer opt-in**: `remote_agent.configstream.consumer.enabled: true` on the remote agent (default `false`).
- **IPC**: mTLS for gRPC (same as other core-agent IPC). The consumer waits up to 60s for the core agent to write the IPC certificate.
- **Sources**: Streamed settings are written using the source the core agent assigned (e.g. `SourceDefault`, `SourceFile`, `SourceEnvVar`), preserving the original priority semantics on the remote process. The remote agent's own env var layer is dropped.

## Telemetry

| Metric | Type | Description |
|--------|------|-------------|
| `configstream_consumer.time_to_first_snapshot_seconds` | Gauge | Time to receive first snapshot |
| `configstream_consumer.reconnect_count` | Counter | Stream reconnections |
| `configstream_consumer.last_sequence_id` | Gauge | Last received config sequence ID |
| `configstream_consumer.dropped_stale_updates` | Counter | Stale updates dropped |
| `configstream_consumer.session_registrations` | Counter | RAR registrations, including re-registrations after a lost session |
| `configstream_consumer.session_refresh_failures` | Counter | Failed RAR session refreshes |
| `configstream_consumer.ignored_env_vars` | Gauge | Per `setting`, `install_method` and `install_method_version`: set by a `DD_*` env var on this process, which config streaming ignores |
| `configstream_consumer.shadow_config_diffs` | Gauge | Per `setting`, `local_source`, `install_method` and `install_method_version`: a setting this process sets to another value than the core Agent's (shadow mode) |

The last two are forwarded to the core Agent through the remote agent's telemetry provider and reported by agent telemetry (`configstream` profile). Agent telemetry adds the Agent version, and the registry the `emitter` process and replaces `install_method` and `install_method_version` with the core Agent's, which Helm only mounts in the agent container. No tag carries a setting's value.

## Testing

### Manual testing with system-probe

1. Start the core agent with RAR and config stream enabled.
2. Set `cmd_host` / `cmd_port` in the config used by system-probe.
3. Start system-probe. You should see:
   - `Waiting for initial configuration from core agent...`
   - After snapshot: `Initial configuration received from core agent. Starting system-probe.`
4. If the core agent is down or the stream never sends a snapshot, system-probe exits with: `waiting for initial config snapshot: context deadline exceeded`.

## Troubleshooting

- **Startup timeout (no snapshot received within `ReadyTimeout`)**
  Core agent must be running, config stream enabled, and RAR returning a valid session. Check core agent logs for config stream and RAR errors.

- **Repeated `session_id '<uuid>' not found` / `dropping session` in logs**
  The RAR session was reaped or the core agent restarted. The consumer re-registers on its own; a steadily climbing `configstream_consumer.session_registrations` alongside `session_refresh_failures` points at connectivity to the core agent rather than at the session itself.

- **`Ignoring stale snapshot` in logs**
  A snapshot arrived out of order within a single stream. This is not the core-agent-restart case, which is handled by resetting the sequence ID on each new stream.

## Related documentation

- **Producer**: `../configstream/README.md` — core agent config streaming service and gRPC contract.
- **Test client**: `cmd/config-stream-client/README.md` — standalone client for end-to-end testing.

**Team**: fleet-automation
