# Validation report and evidence

Read [the validation guide](../../../../doc/how-to/healthplatform/e2e-validation.md)
for the versioned behavior-contract schema, stdout evidence protocol, task flags,
and output fields. Keep the protocol there as the single source of truth.

## Report to the engineer

Include:

- Result: PASS, FAIL, SETUP_FAILURE, or INCONCLUSIVE, with the reason.
- Identity: issue name/type and captured full ID, resource, and first-seen instance.
- Provenance: classification revision and dirty state, candidate revision, pinned
  artifact, installed version/revision, and selected package/test.
- Contract: fault, negative control, expected payload fields and context,
  detector/egress cadence, config prerequisites, and recovery action.
- Detection: injection boundary and fresh ACTIVE payload collection time.
- Resolution: remediation boundary and fresh RESOLVED collection time for the
  captured instance; no post-remediation intake flush.
- Execution: selected tests run/passed/failed/skipped and runner exit status.
- Cleanup: destroyed or retained stack, owner and teardown action if retained,
  and any cleanup error.
- Artifacts: prepared plan, raw test2json, runner log, structured report, and
  any additional suite diagnostics.

Never infer a PASS from the remediation command, runner exit code, an empty
payload list, or a passing parent suite with a skipped lifecycle test. Missing
evidence is INCONCLUSIVE; contradictory evidence or failed assertions are FAIL;
infrastructure/setup errors, including failed cleanup, are SETUP_FAILURE.

## Suite evidence checklist

The producer must inspect the installed binary before injection and stop if the
revision differs. Read the run ID from `HEALTHPLATFORM_VALIDATION_RUN_ID`, and emit
the `HEALTHPLATFORM_E2E ` JSON records from the current selected test. Do not copy
records from a prior run or supply a fabricated pre-run report.

Use fakeintake collection time for freshness and retain the full detected ID,
resource, and first-seen instance. Verify the report-map key, expected issue type,
stable fields, required Extra, and remediation. Observe a nearby negative case
with successful intake requests and actual payloads. Emit cleanup evidence only
after the existing framework's cleanup has completed.

If an existing suite lacks this evidence, extend its assertions and instrumentation
using the existing E2E framework before claiming validation. Until then, report
INCONCLUSIVE and identify the missing evidence.
