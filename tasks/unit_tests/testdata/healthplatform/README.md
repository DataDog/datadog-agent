# Recorded test2json output

`test-output.txt` contains Go verbose test output with synthetic lifecycle and
cleanup evidence. `test2json.jsonl` is the real converter output, recorded with
Go 1.26.11 using an explicitly built standard-library `cmd/test2json`:

```bash
GOTOOLCHAIN=go1.26.11 go build -o /tmp/healthplatform-test2json cmd/test2json
/tmp/healthplatform-test2json \
  -p github.com/DataDog/datadog-agent/test/new-e2e/tests/agent-health \
  < tasks/unit_tests/testdata/healthplatform/test-output.txt \
  > tasks/unit_tests/testdata/healthplatform/test2json.jsonl
```

The lifecycle marker spans 1024-byte output fragments. The unit test reads the
recorded events without requiring Go or a preinstalled `go tool test2json`.
The fixed run ID binds both evidence markers to the test's prepared plan.
This fixture exercises output parsing; it is not evidence of a live Agent run.
