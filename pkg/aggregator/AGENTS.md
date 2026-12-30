# Aggregator tests

Demultiplexer fixtures register liveness channels with the process-wide
`pkg/status/health` catalog. Its ping goroutine may already be running outside
the current test. Do not put these fixtures in a `testing/synctest` bubble unless
all health registrations and the catalog goroutine are isolated to that bubble:
an outside ping to a bubble-owned channel terminates the entire test binary.
Stopping fixtures before the bubble exits does not prevent that send while the
test is running. Keep these tests on wall time when that isolation is unavailable.
