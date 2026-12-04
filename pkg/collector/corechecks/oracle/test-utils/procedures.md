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
