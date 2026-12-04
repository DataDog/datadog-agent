# Oracle procedure collection test

`TestProcedureActivityAgainstOracle` runs the real Go Oracle driver, check,
metadata lookup, obfuscation, and event serialization against a local database.
It tests both direct collection and the shipped `sys.dd_session` view.

1. Start a disposable Oracle 19c or newer multitenant database and configure a
   monitoring account using the existing integration setup scripts, including
   `sys.dd_session`. Additional procedure/source grants are not required.
2. Connect to an application schema in a PDB and run `procedure-workload.sql`.
   The application schema needs CREATE TABLE and CREATE PROCEDURE; the
   monitoring account does not. Use a fresh schema for each fixture installation.
3. Set `ORACLE_PROCEDURE_TEST_DSN` to the monitoring account's go-ora URL and
   `ORACLE_PROCEDURE_TEST_APP_DSN` to the application account's go-ora URL. These
   are `oracle://user:password@host:port/service` URLs; percent-encode `#` in
   common user names.
4. From the repository root run:

   ```sh
   dda inv test --targets=./pkg/collector/corechecks/oracle \
     --test-args='-test.v -test.run=^TestProcedure' \
     --bazel-args='--test_output=all --nocache_test_results --test_env=ORACLE_PROCEDURE_TEST_DSN --test_env=ORACLE_PROCEDURE_TEST_APP_DSN'
   ```

The test observes two SQL statements beneath a package routine and nested procedures while a parent holds
a mutex row lock. It includes idle sessions only to make the fixture's pauses
deterministic; normal collection continues to exclude idle waits. It passes with
numeric identities when the monitoring account cannot resolve PDB object names.
To exercise named attribution as well, use a monitoring account that already has
dictionary access in the application PDB. No AWR/ASH or Tuning Pack is used.

For the optional source assertion, set `ORACLE_PROCEDURE_TEST_EXPECT_SOURCE=true`
and add `--test_env=ORACLE_PROCEDURE_TEST_EXPECT_SOURCE` to the Bazel arguments.
Use this only when that disposable monitoring account already has read-only
DBA_OBJECTS, DBA_PROCEDURES and DBA_SOURCE access in the application PDB.

Clean up the fixture by dropping package `DBM_PACKAGE`, procedures `DBM_PARENT`
and `DBM_CHILD`, function `DBM_PAUSE`, and
`DBM_PROCEDURE_MUTEX` from the disposable application schema.


## Query metrics and recorded cursor origin

Oracle query counters now include optional `sql_program_name`, `sql_program_signature`, and `sql_program_id` dimensions. These identify the code origin Oracle records on a cursor, not the currently executing entry procedure. Oracle may keep the first procedure's PROGRAM_ID when another procedure or an ad hoc caller reuses the cursor. These tags must not be described as exclusive per-procedure costs, a complete call graph, or per-call counts/durations. Package cursors identify the package body; no package member is guessed from the line number.

The check retains its V$SQLSTATS totals and reads a bounded V$SQL snapshot using existing grants. Only nonnegative cursor deltas that fit those totals receive origin dimensions. New/reloaded/evicted cursors, snapshot errors/overflow, and unmatched counters remain unattributed. Aggregate-only counters and gauges stay on that remainder. Summing all origins and the remainder preserves the original totals; the same totals are never duplicated for each observed caller. Friendly names/source remain optional under the existing dictionary visibility rules.

`query_metrics.collect_procedure_context` defaults to true. Set it to false to disable the extra cursor snapshot; existing untagged query metrics continue. Snapshot size uses `query_metrics.db_rows_limit`, capped at 10,000 rows and a two-second timeout; excess rows disable attribution for that interval. A snapshot following a gap establishes a fresh baseline.

`TestProcedureMetricsAgainstOracle` creates disposable `DBM_METRIC_ROWS`, `DBM_METRIC_FAST`, and `DBM_METRIC_FAST_B` objects in the application fixture schema, then verifies 100 fast SQL executions between metric snapshots without any activity sampling. It uses the same monitoring/application DSNs documented above.
