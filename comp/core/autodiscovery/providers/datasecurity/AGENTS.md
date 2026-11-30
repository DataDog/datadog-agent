# Data Security autodiscovery provider

This provider turns `DATA_SECURITY_DB_SCAN_TASKS` Remote Config (RC) tasks into one-off `datasecurity`
check configs. The check lives in `pkg/collector/sharedlibrary/rustchecks/checks/datasecurity/`.

## How it works

- `data_security.go`: `controller`, created by `NewController` and registered in
  `cmd/agent/subcommands/run/command.go` when `configUtils.IsDataSecurityEnabled` is true.
  - It subscribes to the RC product once a DBM integration config for a supported platform
    exists, and re-checks every 10s until then.
  - `update` receives the full set of RC paths on each call. It unschedules paths that are gone. For
    every received path that builds, it unschedules the path's previous config, if any, and schedules
    the new one, even when the payload is unchanged.
  - `buildCheckInstance` handles each sub task by its `entity.platform`. For a supported platform, it
    resolves the connection from the local DBM integration config whose host matches the entity's
    `database_host_name`. Sub tasks with an unsupported platform or no matching host fail. Postgres
    is the only supported platform today (`resolvePostgresConnection`). Another database is added
    here, with its own platform and resolver.
  - With `enforceSSL` (`data_security.enforce_ssl`), the resolver requires an encrypted connection.
  - Apply state: `ApplyStateAcknowledged` when every sub task builds; otherwise `ApplyStateError`,
    and the error must name each failed sub task by its `sub_task_id` (`failedSubTasks.Error`).
- `rcconfig.go`: `scanTaskPayload`, the RC payload. It has no connection fields.
- `sharedconfig.go`: `subTask` and `entity`, passed from the payload to the check unchanged.
- `checkconfig.go`: `checkInstance` and `connection`, which mirror the Rust check's config. `toYAML`
  emits the instance as YAML (`min_collection_interval: 0`, so it runs once). Change these types
  together with the check.

## Validation evidence

- **Job:** `new-e2e-data-security` (`.gitlab/test/e2e/e2e_data_security.yml`). Only its CI result on
  the PR head commit counts. Local runs don't count.
- **Coverage**, in this order:
  1. An RC scenario in `test/new-e2e/tests/data-security/fixtures/rc/scenarios/`
     (`TestDataSecurityPostgresScanRC`). This is the default.
  2. If RC can't reach the behavior, a scenario in `fixtures/scenarios/`
     (`TestDataSecurityPostgresScan`).
  3. If no scenario can exercise the path, unit tests, and say why in the PR.

  These Postgres tests are the current examples. Other database integrations get their own test and
  scenario files, following the same pattern.
- **Trigger:** the job runs automatically for paths in `.on_data_security_or_e2e_changes`. If you
  change data-security code outside that list, add the path to the list in the first commit. Only if
  the job didn't run automatically on the head commit, play the manual job on the PR pipeline. It is
  `allow_failure: true`, so read the job's own result. PR not based on main (for example, a stacked
  PR): the PR pipeline has no e2e jobs. Run `new-e2e-data-security` manually on the PR head and
  record it as `triggered manually`.
- **Commit order:**
  1. If no test covers the behavior, the first commit adds one that asserts the current behavior.
  2. The commit that changes the behavior also updates the test.
  3. No commit may be red.
- **In the PR's "Describe how you validated your changes":** give the job URL, the head commit, the
  covering test, the trigger (`automatic` or `triggered manually`) and the result. If no
  data-security path was touched, write `N/A (no data-security path touched)`.

## Keeping this file current

This file describes the current code. When a change makes any line here inaccurate, update it in the
same PR, in a single docs commit. Keep it lean.
