# datasecurity Rust check

Rust shared-library check, loaded as `libdatadog-agent-datasecurity.so`. For each sub task in its
instance config, it runs one database query, scans the returned values with `dd_sds`, and sends
one `SdsResultPayload` protobuf on the `sds-result` event platform track.

## How the check works

`lib.rs` exports the check through `generate_ffi!` from `shlib_core` (`../../core`), which wraps
the Agent callbacks in `AgentCheck`. One run goes through these files:

| File | Role |
|---|---|
| `src/check.rs` | Entry point. Parses the config, builds the scanner, runs each sub task in order. A failed query or scan is sent as a payload with `status=ERROR` and the next sub task runs; a failed event submission stops the run |
| `src/config.rs` | Instance config: `task_id`, `scanning_rules`, `scan_data` (one sub task each: connection, entity, `query`, `timeout_seconds`) |
| `src/backend/mod.rs` | `ScanEngine` trait and the list of compiled engines (`engines()`); picks the engine from `entity.platform` |
| `src/backend/<db>.rs` | One engine per database, behind an `engine-<db>` feature. It connects, runs the sub task's query and returns columns and rows. Postgres (`postgres.rs`) is the current engine |
| `src/backend/mock.rs` | Test-only engine returning fixed rows |
| `src/scanning/` | Builds the `dd_sds` scanner from the rules and maps matches back to columns |
| `src/result.rs` | Builds the `SdsResultPayload` for one sub task |
| `src/proto.rs` | Proto types and `encode`; from `build.rs` under cargo, from `//pkg/proto/datadog/sds:sds_rust_proto` under Bazel (`--cfg=bazel`) |
| `src/constants.rs` | `SDS_RESULT_EVENT_TYPE`, must equal Go `EventTypeSDSResult` |

`src/backend/` is where database integrations live. To support another database (for example
MySQL), add `src/backend/<db>.rs` implementing `ScanEngine`, declare an `engine-<db>` feature in
`[features]` of `Cargo.toml`, and register the engine in `engines()` behind that feature. The
section below says when the feature goes into `default` and `_FEATURES`.

### New database engine and its feature flag

`_FEATURES` in `BUILD.bazel` sets the engines in the shipped package (and in `datasecurity_test`);
`default` in `Cargo.toml` does the same for cargo builds. Keep both lists equal.

- While a new engine is under development, `engine-<db>` stays out of both lists, so it adds
  nothing to the Agent's binary size.
- In a development PR, add the feature to both lists and push so `new-e2e-data-security` passes on
  that head. Then push one separate commit that only removes it again. It stays off until release.
- Turn the feature on in main in its own release PR. Once it is on in main, never turn it off again.
- In the PR validation line, give the run with the feature on and its commit (the one before the
  disable commit).

Config comes from a static `datasecurity.d` file, or from the Remote Config provider in
`comp/core/autodiscovery/providers/datasecurity/`. The Agent loads shared-library checks when
`shared_library_check.enabled` is true. The provider and the `sds-result` pipeline also need
`data_security.enabled`.

## Build and test

Linux only.

- `bazel build //pkg/collector/sharedlibrary/rustchecks/checks/datasecurity:datasecurity`
- `bazel test //pkg/collector/sharedlibrary/rustchecks/checks/datasecurity:datasecurity_test`
- Keep `BUILD.bazel` and `Cargo.toml` in sync when changing sources, deps or features.
- To add a crate dependency, follow
  [Adding Dependencies to an Existing Component](../../../../../../doc/guidelines/languages/RUST.md#adding-dependencies-to-an-existing-component).
- `datasecurity_package` (from `dd_rust_check` in `../../rust_check.bzl`) installs the library into
  `checks.d`; it ships because it is listed in `ENABLED_CHECKS` in `../../BUILD.bazel`.

## Validation

These rules cover this check and the autodiscovery provider in
`comp/core/autodiscovery/providers/datasecurity/`.

- **Job:** `new-e2e-data-security` (`.gitlab/test/e2e/e2e_data_security.yml`). It runs
  automatically when a path in `.on_data_security_or_e2e_changes` changes; both directories are in
  that list.
- **Where a change's test belongs**, in this order (the Postgres tests are the current examples):
  1. A Remote Config scenario in `test/new-e2e/tests/data-security/fixtures/rc/scenarios/`, run by
     `TestDataSecurityPostgresScanRC` (see
     `comp/core/autodiscovery/providers/datasecurity/AGENTS.md`). This is the default.
  2. If Remote Config can't reach the behavior, a scenario in
     `test/new-e2e/tests/data-security/fixtures/scenarios/`, run by `TestDataSecurityPostgresScan`.
  3. If no scenario can exercise the path, unit tests. Say why in the PR.
- **No local e2e runs.**
- **Job did not run on the PR head:**
  - no data-security path changed: the job doesn't apply, so there is nothing to report;
  - data-security code outside the trigger list: the first commit adds the path to
    `.on_data_security_or_e2e_changes`;
  - PR not based on main (for example, a stacked PR): the PR pipeline has no e2e jobs. Run
    `new-e2e-data-security` manually on the PR head;
  - otherwise, run `new-e2e-data-security` manually on the PR head. It is `allow_failure`, so read
    the job result, not the pipeline status.
- **Result states:** `passed` (green on the head commit and the covering test ran), `failed` (ran
  on the head commit and a test failed), `blocked` (failed in setup or infra, or didn't start),
  `inconclusive` (ran only on an older commit).
- **Commit order:**
  1. If no test covers the behavior, the first commit adds one that asserts current behavior.
  2. The behavior change and its test update are in the same commit.
  3. CI checks only the head, so write each earlier commit to pass on its own; don't wait for CI
     on each commit.
- **PR description:**
  - **"What does this PR do?"**: after the summary, list the PR's commits, oldest first, each as a
    linked short SHA with one line on what it does. Bold the link of the commit that changes
    behavior.
  - **"Describe how you validated your changes"**: name and link the test that proves the change
    (`file#L` or the test name), then one line: ``- [`new-e2e-data-security`](<job URL>) passed.``
  - Optional **"Lab evidence"** under it: whenever possible, run an Agent built from the PR branch
    on a real setup and show that its behavior matches what the PR does. State what it tests and
    what it doesn't. Put the config and the outputs in `<details>` blocks, each showing the exact
    command that produced it, with excerpts trimmed to the lines that prove the behavior.

## Keeping this file current

This file describes the current code. When a change makes any line here inaccurate, update it in
the same PR, in a single docs commit. Keep it lean.
