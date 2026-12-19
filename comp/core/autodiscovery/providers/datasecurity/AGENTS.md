# Data Security autodiscovery provider

This provider turns `DATA_SECURITY_DB_SCAN_TASKS` Remote Config (RC) tasks into one-off `datasecurity`
check configs. The check lives in `pkg/collector/sharedlibrary/rustchecks/checks/datasecurity/`.

## How it works

- `data_security.go`: `controller`, created by `NewController` and registered in
  `cmd/agent/subcommands/run/command.go` when `configUtils.IsDataSecurityEnabled` is true.
  - It subscribes to the RC product once a DBM integration config for a supported platform
    exists, and re-checks every 10s until then.
  - `update` receives the full set of RC paths on each call. It unschedules every config the
    previous call scheduled, then schedules one config per received path that builds, even when the
    payload is unchanged. A path whose payload fails to decode or build is left unscheduled.
  - `buildCheckInstance` handles each sub task by its `entity.platform`. For a supported platform, it
    resolves the connection from the local DBM integration config whose host matches the entity's
    `database_host_name` (`resolveConnection`). Sub tasks with an unsupported platform or no matching
    host fail. Each supported platform is an entry of `platforms`: its integration name and its
    connection builder (`postgres`, `mysql`). MySQL translates the integration's `ssl` mapping to a
    check ssl mode (`setMySQLSSL`).
  - With `enforceSSL` (`data_security.enforce_ssl`), the resolver requires an encrypted connection.
  - Apply state: `ApplyStateAcknowledged` when every sub task builds; otherwise `ApplyStateError`,
    and the error must name each failed sub task by its `sub_task_id` (`failedSubTasks.Error`).
- `rcconfig.go`: `scanTaskPayload`, the RC payload. It has no connection fields.
- `sharedconfig.go`: `subTask` and `entity`, passed from the payload to the check unchanged.
- `checkconfig.go`: `checkInstance` and `connection`, which mirror the Rust check's config. `toYAML`
  emits the instance as YAML (`min_collection_interval: 0`, so it runs once). Change these types
  together with the check.

## RC scenarios

Each file in `test/new-e2e/tests/data-security/fixtures/postgres/rc/scenarios/` is one scenario: the RC
payload, the expected apply state and the flare checks. `TestDataSecurityPostgresScanRC` runs them
against a `postgres` integration, and `TestDataSecurityMysqlScanRC` runs those in
`fixtures/mysql/rc/scenarios/` against a `mysql` one. Both go through `runRCScenarios` in
`scan_harness.go`.
`delivery: not_received` (default `received`) records a task the agent must never receive: after
three Remote Config polls, its config id must be in the agent's RC service DB (fakeintake serves the
whole repository) and absent from every client's `config_states`.

## Validation

Follow
[Validation](../../../../../pkg/collector/sharedlibrary/rustchecks/checks/datasecurity/AGENTS.md#validation)
in the check's `AGENTS.md`.

## Keeping this file current

This file describes the current code. When a change makes any line here inaccurate, update it in the
same PR, in a single docs commit. Keep it lean.
