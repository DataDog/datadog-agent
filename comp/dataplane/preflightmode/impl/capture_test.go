// Unless explicitly stated otherwise all files in this repository are licensed
// under the Apache License Version 2.0.
// This product includes software developed at Datadog (https://www.datadoghq.com/).
// Copyright 2026-present Datadog, Inc.

//go:build linux || windows || darwin

package preflightmodeimpl

import (
	"encoding/json"
	"fmt"
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	logmock "github.com/DataDog/datadog-agent/comp/core/log/mock"
)

// The fixtures below are verbatim output from agent-data-plane 1.4.0
// (registry.datadoghq.com/agent-data-plane:1.4.0) run with the preflight mode configuration,
// captured rather than invented. Keep them verbatim: they are the contract this scanner is
// written against, and hand-editing them defeats the point.
const (
	realInfoStartup = `{"timestamp":"2026-07-27T17:57:51.703649Z","level":"INFO","message":"Agent Data Plane starting...","version":"1.4.0","git_hash":"f750b4cc42b959a269c10f7465c78821bec17805","target_arch":"aarch64-unknown-linux-gnu","build_time":"2026-07-15T14:26:44Z","process_id":1,"target":"agent_data_plane::cli::run","filename":"bin/agent-data-plane/src/cli/run.rs","line_number":74}`

	realWarnStandalone = `{"timestamp":"2026-07-27T17:57:51.703871Z","level":"WARN","message":"Running in standalone mode. Origin detection/enrichment and other features dependent upon the Datadog Agent will not be available.","target":"agent_data_plane::internal::env","filename":"bin/agent-data-plane/src/internal/env/mod.rs","line_number":59}`

	// A listener that came up cleanly. Note the nested span objects.
	realInfoListener = `{"timestamp":"2026-07-27T17:57:51.708503Z","level":"INFO","message":"DogStatsD listener started.","listen_addr":"unixgram:///adprun/dsd.socket","target":"saluki_components::sources::dogstatsd","filename":"lib/saluki-components/src/sources/dogstatsd/mod.rs","line_number":1290,"span":{"id":"dsd_in","type":"source","name":"component"},"spans":[{"id":"dsd_in","type":"source","name":"component"}]}`

	// The IPC certificate was missing. ADP renders an anyhow chain into message, so the
	// message field carries embedded newlines while the record stays one physical line.
	realErrorCertMissing = `{"timestamp":"2026-07-27T17:56:28.222521Z","level":"ERROR","message":"Failed to create internal supervisor.\n\nCaused by:\n    Failed to read certificate file '/etc/datadog-agent/ipc_cert.pem' after 20 seconds: No such file or directory (os error 2)","target":"agent_data_plane","filename":"bin/agent-data-plane/src/main.rs","line_number":195}`

	// The DogStatsD socket could not be bound. Five-level anyhow chain.
	realErrorDsdBind = `{"timestamp":"2026-07-27T17:57:16.406247Z","level":"ERROR","message":"Child process 'primary' failed to initialize: Process failed to initialize: Failed to build source 'dsd_in'.\n\nCaused by:\n    0: Process failed to initialize: Failed to build source 'dsd_in'.\n    1: Failed to build source 'dsd_in'.\n    2: Failed to create unixgram listener: failed to configure read/write permissions for listener on address unixgram:///adpwork/dsd.socket: Invalid argument (os error 22)\n    3: failed to configure read/write permissions for listener on address unixgram:///adpwork/dsd.socket: Invalid argument (os error 22)\n    4: Invalid argument (os error 22)","target":"agent_data_plane","filename":"bin/agent-data-plane/src/main.rs","line_number":195}`

	// Same failure with extra structured fields attached.
	realErrorSupervisor = `{"timestamp":"2026-07-27T17:57:16.385952Z","level":"ERROR","message":"Child process failed to initialize: Process failed to initialize: Failed to build source 'dsd_in'.","supervisor_id":"adp-root","worker_name":"primary","target":"saluki_core::runtime::supervisor","filename":"lib/saluki-core/src/runtime/supervisor.rs","line_number":938}`

	realInfoShutdown = `{"timestamp":"2026-07-27T18:05:37.479703Z","level":"INFO","message":"Agent Data Plane shut down successfully.","target":"agent_data_plane::cli::run","filename":"bin/agent-data-plane/src/cli/run.rs","line_number":239}`

	// A bad API key. ADP reports this at WARN, not ERROR, which is why warnings need a
	// finding of their own — this is a hard blocker, not noise.
	// Multi-Region Failover enabled with a failover site but no failover API key. Captured from
	// agent-data-plane 1.8.1, not 1.4.0. ADP 1.6.4 and later log this from the same target with
	// the same message, at a line number that changes between releases.
	realWarnMRFMissingAPIKey = `{"timestamp":"2026-11-23T21:51:44.393658Z","level":"WARN","message":"Multi-Region Failover is enabled, but multi_region_failover.api_key and one of multi_region_failover.dd_url or multi_region_failover.site are required for metrics forwarding. The MRF metrics branch will not be wired, and primary forwarding will continue. Restart ADP after configuring the static MRF endpoint settings.","target":"agent_data_plane::cli::run","filename":"bin/agent-data-plane/src/cli/run.rs","line_number":341}`

	realWarnInvalidAPIKey = `{"timestamp":"2026-07-27T19:31:11.910356Z","level":"WARN","message":"Datadog API key is invalid.","endpoint":"https://1-4-0-adp.agent.datadoghq.com/","validation_endpoint":"https://api.datadoghq.com/","target":"saluki_components::common::datadog::validation","filename":"lib/saluki-components/src/common/datadog/validation.rs","line_number":286,"span":{"id":"dd_out","type":"forwarder","name":"component"}}`
)

// The fixtures below are verbatim output from agent-data-plane 1.7.1
// (datadog/agent-data-plane:1.7.1), run with dogstatsd_metrics_stats_enable and heroku_dyno set.
// ADP's configuration compatibility check logs the key of each setting it warns about or
// rejects, and then refuses to start if it rejects any.
const (
	realWarnPartialKey = `{"timestamp":"2026-11-23T21:50:56.733437Z","level":"WARN","message":"Partially supported configuration key. See documentation for details. Proceeding.","key":"dogstatsd_metrics_stats_enable","target":"agent_data_plane_config_system::compatibility","filename":"lib/agent-data-plane-config-system/src/compatibility.rs","line_number":53}`

	realErrorIncompatibleKey = `{"timestamp":"2026-11-23T21:50:56.733914Z","level":"ERROR","message":"Unsupported configuration key with non-default value. ADP cannot run safely with this setting.","key":"heroku_dyno","target":"agent_data_plane_config_system::compatibility","filename":"lib/agent-data-plane-config-system/src/compatibility.rs","line_number":59}`
)

// The standalone-mode warning as later ADP versions log it, captured verbatim from
// registry.datadoghq.com/agent-data-plane:<version> run with the preflight mode configuration.
// The message is unchanged, but ADP 1.8.0 moved the log site into the datadog-agent-runtime
// crate, so the target and source location differ.
const (
	// agent-data-plane 1.7.3, as bundled with Agent 7.85.x.
	realWarnStandalone173 = `{"timestamp":"2026-11-23T21:48:29.455814Z","level":"WARN","message":"Running in standalone mode. Origin detection/enrichment and other features dependent upon the Datadog Agent will not be available.","target":"agent_data_plane::internal::env","filename":"bin/agent-data-plane/src/internal/env/mod.rs","line_number":64}`

	// agent-data-plane 1.8.1, as bundled with Agent 7.86.x.
	realWarnStandalone181 = `{"timestamp":"2026-11-23T21:46:24.149655Z","level":"WARN","message":"Running in standalone mode. Origin detection/enrichment and other features dependent upon the Datadog Agent will not be available.","target":"datadog_agent_runtime::env","filename":"lib/datadog-agent/runtime/src/env/mod.rs","line_number":159}`
)

// The fixtures below are verbatim output from agent-data-plane 1.8.3 and 1.9.5
// (datadog/agent-data-plane:<version>), run with data_plane.stop_timeout set to 1 and dd_url
// pointed at an unroutable address, then sent SIGINT while the forwarder had a request in flight.
// ADP halts each worker that overruns its shutdown timeout, and then each worker that the halted
// one owns. worker_name is the full process name. The endpoint worker's name ends with the dd_url
// host, which is why the capture collapses it.
const (
	realWarnWorkerOverdue183 = `{"timestamp":"2026-12-17T20:19:46.099853Z","level":"WARN","message":"Worker didn't stop within its shutdown timeout; halting it.","worker_id":16,"worker_name":"topology.primary.forwarders.dd_out","target":"saluki_core::runtime::worker_state","filename":"lib/saluki-core/src/runtime/worker_state.rs","line_number":409}`

	realWarnOwnerOverdue183 = `{"timestamp":"2026-12-17T20:19:46.099890Z","level":"WARN","message":"Halting worker: its owner didn't stop within its shutdown timeout.","worker_id":3,"worker_name":"topology.primary.forwarders.dd_out.io_loop","target":"saluki_core::runtime::worker_state","filename":"lib/saluki-core/src/runtime/worker_state.rs","line_number":451}`

	realWarnOwnerOverdueEndpoint183 = `{"timestamp":"2026-12-17T20:19:46.099973Z","level":"WARN","message":"Halting worker: its owner didn't stop within its shutdown timeout.","worker_id":0,"worker_name":"topology.primary.forwarders.dd_out.io_loop.endpoint_io_loop_10_255_255_1","target":"saluki_core::runtime::worker_state","filename":"lib/saluki-core/src/runtime/worker_state.rs","line_number":451}`

	realWarnWorkerOverdue195 = `{"timestamp":"2026-12-17T20:20:23.410462Z","level":"WARN","message":"Worker didn't stop within its shutdown timeout; halting it.","worker_id":15,"worker_name":"topology.primary.encoders.dd_metrics_encode","target":"saluki_core::runtime::worker_state","filename":"lib/saluki-core/src/runtime/worker_state.rs","line_number":409}`

	realWarnOwnerOverdueEndpoint195 = `{"timestamp":"2026-12-17T20:20:23.410851Z","level":"WARN","message":"Halting worker: its owner didn't stop within its shutdown timeout.","worker_id":0,"worker_name":"topology.primary.forwarders.dd_out.io_loop.endpoint_io_loop_10_255_255_1","target":"saluki_core::runtime::worker_state","filename":"lib/saluki-core/src/runtime/worker_state.rs","line_number":451}`
)

// The fixtures below are verbatim output from agent-data-plane 1.8.3, as bundled with Agent
// 7.86.1 (registry.datadoghq.com/agent-data-plane:1.8.3, and :1.8.3-fips for the FIPS record).
// ADP ran with skip_ssl_validation: true, histogram_aggregates and histogram_percentiles with
// entries it does not know, a dogstatsd_mapper_profiles entry with no name, min_tls_version:
// tlsv1.0 and forwarder_low_prio_buffer_size: 200. In each one, ADP handles a customer setting
// the same way as the Agent, or in a way that is safe, so each one is a config_advisory.
const (
	realWarnSkipSSLValidation     = `{"timestamp":"2026-12-17T20:01:39.113020Z","level":"WARN","message":"TLS certificate validation is disabled for Datadog intake forwarding.","config_key":"skip_ssl_validation","target":"saluki_components::common::datadog::io","filename":"lib/saluki-components/src/common/datadog/io.rs","line_number":389}`
	realWarnSkipSSLValidationFIPS = `{"timestamp":"2026-12-17T20:03:06.164953Z","level":"WARN","message":"Disabling TLS certificate validation in a FIPS build means server certificates are no longer verified, even though the underlying TLS cipher suites and key exchange remain FIPS-compliant.","config_key":"skip_ssl_validation","target":"saluki_components::common::datadog::io","filename":"lib/saluki-components/src/common/datadog/io.rs","line_number":383}`

	realWarnInvalidMapperProfile = `{"timestamp":"2026-12-17T20:01:39.112098Z","level":"WARN","message":"Could not create metric mapper: missing profile name 0","target":"saluki_components::transforms::dogstatsd_mapper","filename":"lib/saluki-components/src/transforms/dogstatsd_mapper/mod.rs","line_number":156}`

	realErrorUnknownHistogramAggregate   = `{"timestamp":"2026-12-17T20:01:39.104701Z","level":"ERROR","message":"Configured aggregate 'bogus' in 'histogram_aggregates' is not implemented, skipping.","target":"saluki_components::transforms::aggregate::config","filename":"lib/saluki-components/src/transforms/aggregate/config.rs","line_number":138}`
	realErrorUnparseableHistogramPercent = `{"timestamp":"2026-12-17T20:01:39.104711Z","level":"ERROR","message":"Could not parse 'abc' from 'histogram_percentiles' (skipping): invalid float literal","target":"saluki_components::transforms::aggregate::config","filename":"lib/saluki-components/src/transforms/aggregate/config.rs","line_number":151}`
	realErrorOutOfRangeHistogramPercent  = `{"timestamp":"2026-12-17T20:01:39.104712Z","level":"ERROR","message":"'histogram_percentiles' must be between 0 and 1: skipping '2'.","target":"saluki_components::transforms::aggregate::config","filename":"lib/saluki-components/src/transforms/aggregate/config.rs","line_number":155}`

	realWarnPartialMinTLSVersion = `{"timestamp":"2026-12-17T20:01:39.104619Z","level":"WARN","message":"Partially supported configuration key. See documentation for details. Proceeding.","key":"min_tls_version","target":"agent_data_plane_config_system::compatibility","filename":"lib/agent-data-plane-config-system/src/compatibility.rs","line_number":34}`
	realWarnMinTLSVersionTooLow  = `{"timestamp":"2026-12-17T20:01:39.104645Z","level":"WARN","message":"Configured TLS minimum version is lower than rustls supports; using tlsv1.2.","config_key":"min_tls_version","value":"tlsv1.0","target":"saluki_components::common::datadog::config","filename":"lib/saluki-components/src/common/datadog/config.rs","line_number":29}`

	realWarnUnsupportedLowPrioBufferSize = `{"timestamp":"2026-12-17T20:01:39.104614Z","level":"WARN","message":"Unsupported configuration key. Proceeding.","key":"forwarder_low_prio_buffer_size","target":"agent_data_plane_config_system::compatibility","filename":"lib/agent-data-plane-config-system/src/compatibility.rs","line_number":37}`

	// An unsupported key that is still a finding. The E2E test TestFindingTagsInAgentTelemetry
	// sets it to get a deterministic warnings_in_log finding.
	realWarnUnsupportedListenerID = `{"timestamp":"2026-12-17T20:02:33.521904Z","level":"WARN","message":"Unsupported configuration key. Proceeding.","key":"dogstatsd_telemetry_enabled_listener_id","target":"agent_data_plane_config_system::compatibility","filename":"lib/agent-data-plane-config-system/src/compatibility.rs","line_number":37}`
)

// captureOf feeds whole lines through a capture and returns what it retained. The tests go
// through Write rather than calling parseRecord directly wherever the property under test is
// about the retained set, because ingest is where deduplication and the caps live.
func captureOf(t *testing.T, lines ...string) ([]logRecord, int) {
	t.Helper()
	c := newCapture(logmock.New(t))
	for _, line := range lines {
		_, err := fmt.Fprintln(c, line)
		require.NoError(t, err)
	}
	return c.finish()
}

// notableRecords returns the records preflight mode reports on, as report does.
func notableRecords(records []logRecord) []logRecord {
	var out []logRecord
	for _, rec := range records {
		if rec.notable() {
			out = append(out, rec)
		}
	}
	return out
}

// signatures returns the retained signatures, for tests about line splitting rather than
// parsing.
func signatures(records []logRecord) []string {
	out := make([]string, 0, len(records))
	for _, rec := range records {
		out = append(out, rec.Signature)
	}
	return out
}

// jsonRecord builds an ADP-shaped log record of roughly the requested length. It carries no
// source location, so records built with it retain sourceUnknown for both fields.
func jsonRecord(t *testing.T, level, target string, padTo int) string {
	t.Helper()
	rec, err := json.Marshal(map[string]any{
		"level":   level,
		"target":  target,
		"message": strings.Repeat("x", padTo),
	})
	require.NoError(t, err)
	return string(rec)
}

func TestCaptureSplitsLines(t *testing.T) {
	// Non-JSON lines, so each one is retained as unstructured output with the line itself as
	// its signature — which is what makes the split observable.
	records, dropped := captureOf(t, "one", "two", "three")
	assert.Equal(t, []string{"one", "two", "three"}, signatures(records))
	assert.Zero(t, dropped)
}

func TestCaptureHandlesCRLFAndPartialWrites(t *testing.T) {
	c := newCapture(logmock.New(t))
	// A line delivered across several writes, with Windows line endings.
	fmt.Fprint(c, "hel")
	fmt.Fprint(c, "lo\r\nwor")
	fmt.Fprint(c, "ld\r\n")

	records, dropped := c.snapshot()
	assert.Equal(t, []string{"hello", "world"}, signatures(records))
	assert.Zero(t, dropped)
}

func TestCaptureFlushesUnterminatedTrailingLine(t *testing.T) {
	c := newCapture(logmock.New(t))
	fmt.Fprint(c, "terminated\nunterminated")

	records, _ := c.finish()
	assert.Equal(t, []string{"terminated", "unterminated"}, signatures(records))
}

// TestCaptureOversizedRecordIsDroppedWhole is a regression test.
//
// An over-long record used to be truncated silently, without counting it. A truncated record is
// no longer valid JSON, so the scan discarded it (correctly — see parseRecord), and with
// nothing counted the run reported "clean", losing the error entirely. Records are now kept
// whole or dropped whole, and a drop is always counted so run() reports findingOutputDropped.
func TestCaptureOversizedRecordIsDroppedWhole(t *testing.T) {
	oversized := jsonRecord(t, "ERROR", "agent_data_plane", maxLineBytes+1000)

	records, dropped := captureOf(t, oversized)
	assert.Empty(t, records, "an over-long record is dropped, not truncated into garbage")
	assert.Positive(t, dropped, "dropping a record loses information and must be reported")
}

// TestCaptureChunkedLongLineDoesNotFabricateFindings is a regression test.
//
// os/exec copies the child's output in 32 KiB chunks, so one long record arrives across
// several Write calls. The overflow path used to emit a fragment and then discard the rest
// of the pending buffer, so subsequent chunks began mid-record. Those fragments do not start
// with '{', so parseRecord treated them as output that bypassed ADP's logger and manufactured
// an error — from a single oversized INFO record.
func TestCaptureChunkedLongLineDoesNotFabricateFindings(t *testing.T) {
	c := newCapture(logmock.New(t))
	huge := jsonRecord(t, "INFO", "agent_data_plane::cli::run", maxLineBytes*2)

	// Deliver it the way os/exec does.
	const chunk = 32 * 1024
	for i := 0; i < len(huge); i += chunk {
		_, err := fmt.Fprint(c, huge[i:min(i+chunk, len(huge))])
		require.NoError(t, err)
	}
	fmt.Fprint(c, "\n")

	records, dropped := c.finish()
	assert.Positive(t, dropped, "the record was too long to keep, which must be reported")
	assert.False(t, hasUnexpectedErrors(records),
		"a dropped INFO record must not manufacture an error; got %+v", records)
}

// TestCaptureChunkedNormalLinesAreReassembled is the non-pathological version: ordinary
// records split across writes must come back intact, or every long-ish ADP error would be
// mangled into unparseable fragments.
func TestCaptureChunkedNormalLinesAreReassembled(t *testing.T) {
	c := newCapture(logmock.New(t))
	rec := jsonRecord(t, "ERROR", "saluki_core::runtime::supervisor", 100)

	for _, part := range []string{rec[:20], rec[20:60], rec[60:], "\n"} {
		fmt.Fprint(c, part)
	}

	records, dropped := c.snapshot()
	assert.Zero(t, dropped)
	require.Len(t, records, 1)
	assert.Equal(t, levelError, records[0].Level)
	assert.Equal(t, "saluki_core::runtime::supervisor", records[0].Target)
}

// TestCaptureDeduplicatesRecords is what bounds the common pathological case: a process
// looping on one failure costs a single record however many times it logs it.
func TestCaptureDeduplicatesRecords(t *testing.T) {
	// The same failure logged twice, differing only in a retry count.
	first := `{"level":"ERROR","message":"connection refused (attempt 1)","target":"saluki_io::net"}`
	second := `{"level":"ERROR","message":"connection refused (attempt 2)","target":"saluki_io::net"}`
	// Same message, different target: must NOT be deduplicated.
	other := `{"level":"ERROR","message":"connection refused (attempt 3)","target":"saluki_core::topology"}`

	records, dropped := captureOf(t, first, second, other)
	require.Len(t, records, 2)
	assert.Equal(t, "saluki_io::net", records[0].Target)
	assert.Equal(t, "saluki_core::topology", records[1].Target)
	assert.Zero(t, dropped, "a duplicate loses no information, so it is not a drop")
}

func TestCaptureRecordCap(t *testing.T) {
	// Distinct targets, because distinct messages would collapse: the digits are scrubbed.
	lines := make([]string, 0, maxRecords+50)
	for i := 0; i < maxRecords+50; i++ {
		lines = append(lines, fmt.Sprintf(`{"level":"ERROR","message":"boom","target":"t%d"}`, i))
	}

	records, dropped := captureOf(t, lines...)
	assert.Len(t, records, maxRecords)
	assert.Equal(t, 50, dropped)
}

// TestCaptureContextRecordsCannotCrowdOutErrors is the reason the context share is capped
// separately. Records below a warning are retained as the trail leading up to a failure, but a
// chatty stream of them must not consume the buffer before the failure arrives — that would
// turn a real error into nothing but findingOutputDropped.
func TestCaptureContextRecordsCannotCrowdOutErrors(t *testing.T) {
	lines := make([]string, 0, maxContextRecords+51)
	for i := 0; i < maxContextRecords+50; i++ {
		lines = append(lines, fmt.Sprintf(`{"level":"INFO","message":"chatter","target":"t%d"}`, i))
	}
	lines = append(lines, realErrorCertMissing)

	records, dropped := captureOf(t, lines...)
	assert.Positive(t, dropped, "the surplus context records must be reported as dropped")
	assert.True(t, hasUnexpectedErrors(records), "the error must survive a flood of context records")
	assert.Len(t, notableRecords(records), 1)
}

// TestCaptureDeduplicatesBeyondTheBounds pins an emergent property of bounding the fields
// before deduplicating: two records that differ only past the bounds collapse into one. That is
// the behaviour we want — ADP renders whole error chains into a message, and two chains that
// agree for their first maxSignatureLen bytes are the same failure for grouping purposes — but
// it is easy to break by reordering parseRecord, so it is pinned here.
func TestCaptureDeduplicatesBeyondTheBounds(t *testing.T) {
	prefix := strings.Repeat("x", maxSignatureLen)
	records, dropped := captureOf(t,
		`{"level":"ERROR","target":"saluki_io::net","message":"`+prefix+`differs here"}`,
		`{"level":"ERROR","target":"saluki_io::net","message":"`+prefix+`and here"}`,
	)
	assert.Len(t, records, 1)
	assert.Zero(t, dropped)
}

// TestCaptureRetentionIsBounded pins the memory bound, which is the whole point of the caps:
// every retained field is bounded, so the worst case is arithmetic and not a running total.
func TestCaptureRetentionIsBounded(t *testing.T) {
	lines := make([]string, 0, maxRecords*2)
	for i := 0; i < maxRecords*2; i++ {
		// Every field well past its bound. The index leads the target so the records stay
		// distinct once it is truncated — see TestCaptureDeduplicatesBeyondTheBounds.
		rec, err := json.Marshal(map[string]any{
			"level":       "ERROR",
			"target":      fmt.Sprintf("t%d%s", i, strings.Repeat("x", maxTargetLen*4)),
			"message":     strings.Repeat("x", maxSignatureLen*4),
			"filename":    strings.Repeat("x", maxSourceFileLen*4),
			"line_number": strings.Repeat("9", maxSourceLineLen*4),
		})
		require.NoError(t, err)
		lines = append(lines, string(rec))
	}

	records, dropped := captureOf(t, lines...)
	assert.Positive(t, dropped)

	// An overrunning location is rejected rather than truncated, so what is retained for it is
	// the sourceUnknown sentinel — a constant, but one that can be longer than the bound on the
	// value it stands in for.
	maxFileLen := max(maxSourceFileLen, len(sourceUnknown))
	maxLineLen := max(maxSourceLineLen, len(sourceUnknown))

	total := 0
	for _, rec := range records {
		assert.LessOrEqual(t, len(rec.Signature), maxSignatureLen)
		assert.LessOrEqual(t, len(rec.Target), maxTargetLen)
		assert.LessOrEqual(t, len(rec.SourceFile), maxFileLen)
		assert.LessOrEqual(t, len(rec.SourceLine), maxLineLen)
		total += len(rec.Signature) + len(rec.Target) + len(rec.SourceFile) + len(rec.SourceLine)
	}
	assert.LessOrEqual(t, total, maxRecords*(maxSignatureLen+maxTargetLen+maxFileLen+maxLineLen))
}

func TestCaptureBlankLinesAreIgnored(t *testing.T) {
	c := newCapture(logmock.New(t))
	fmt.Fprint(c, "\n\n\nreal\n\n")

	records, dropped := c.snapshot()
	assert.Equal(t, []string{"real"}, signatures(records))
	assert.Zero(t, dropped)
}

// TestCaptureSnapshotIsRepeatable guards against snapshot() being destructive. The lifecycle
// tests poll it while ADP is still running, and a snapshot that parsed a partial line would
// split one record into two — the second of which has no '{' prefix and would be reported as
// unstructured output.
func TestCaptureSnapshotIsRepeatable(t *testing.T) {
	c := newCapture(logmock.New(t))
	rec := jsonRecord(t, "ERROR", "saluki_io::net", 50)

	// Mid-record snapshot, exactly what the lifecycle tests do.
	fmt.Fprint(c, rec[:30])
	mid, _ := c.snapshot()
	assert.Empty(t, mid, "an incomplete record must not be parsed")

	fmt.Fprint(c, rec[30:]+"\n")
	final, dropped := c.finish()
	require.Len(t, final, 1, "the record must survive an interleaved snapshot")
	assert.Equal(t, levelError, final[0].Level)
	assert.Zero(t, dropped)

	again, _ := c.snapshot()
	assert.Equal(t, final, again, "snapshot must be repeatable")
}

func TestCaptureWriteReportsFullLength(t *testing.T) {
	// io.Writer must report n == len(p) or os/exec's io.Copy treats it as a short write.
	c := newCapture(logmock.New(t))
	p := []byte(strings.Repeat("z", 8192) + "\n")
	n, err := c.Write(p)
	require.NoError(t, err)
	assert.Equal(t, len(p), n)
}

func TestParseRecordRealRecords(t *testing.T) {
	tests := []struct {
		name       string
		line       string
		wantOK     bool
		wantLevel  string
		wantTarget string
		// wantSigContains is checked as a substring of the signature.
		wantSigContains string
		// wantLocation is the log site the record was emitted from, which is what the finding
		// telemetry is tagged with.
		wantLocation sourceLocation
	}{
		{
			name:            "INFO is kept as context",
			line:            realInfoStartup,
			wantOK:          true,
			wantLevel:       "INFO",
			wantTarget:      "agent_data_plane::cli::run",
			wantSigContains: "Agent Data Plane starting",
			wantLocation:    sourceLocation{file: "bin/agent-data-plane/src/cli/run.rs", line: "74"},
		},
		{
			name:            "INFO with nested spans",
			line:            realInfoListener,
			wantOK:          true,
			wantLevel:       "INFO",
			wantTarget:      "saluki_components::sources::dogstatsd",
			wantSigContains: "DogStatsD listener started",
			wantLocation:    sourceLocation{file: "lib/saluki-components/src/sources/dogstatsd/mod.rs", line: "1290"},
		},
		{
			name:            "INFO shutdown",
			line:            realInfoShutdown,
			wantOK:          true,
			wantLevel:       "INFO",
			wantTarget:      "agent_data_plane::cli::run",
			wantSigContains: "shut down successfully",
			wantLocation:    sourceLocation{file: "bin/agent-data-plane/src/cli/run.rs", line: "239"},
		},
		{
			name:            "WARN standalone mode",
			line:            realWarnStandalone,
			wantOK:          true,
			wantLevel:       levelWarn,
			wantTarget:      "agent_data_plane::internal::env",
			wantSigContains: "Running in standalone mode",
			wantLocation:    sourceLocation{file: "bin/agent-data-plane/src/internal/env/mod.rs", line: "59"},
		},
		{
			name:            "WARN standalone mode (ADP 1.7.3)",
			line:            realWarnStandalone173,
			wantOK:          true,
			wantLevel:       levelWarn,
			wantTarget:      "agent_data_plane::internal::env",
			wantSigContains: "Running in standalone mode",
			wantLocation:    sourceLocation{file: "bin/agent-data-plane/src/internal/env/mod.rs", line: "64"},
		},
		{
			name:            "WARN standalone mode (ADP 1.8.1)",
			line:            realWarnStandalone181,
			wantOK:          true,
			wantLevel:       levelWarn,
			wantTarget:      "datadog_agent_runtime::env",
			wantSigContains: "Running in standalone mode",
			wantLocation:    sourceLocation{file: "lib/datadog-agent/runtime/src/env/mod.rs", line: "159"},
		},
		{
			name:            "ERROR with a multi-line anyhow chain",
			line:            realErrorCertMissing,
			wantOK:          true,
			wantLevel:       levelError,
			wantTarget:      "agent_data_plane",
			wantSigContains: "Failed to create internal supervisor. | | Caused by:",
			wantLocation:    sourceLocation{file: "bin/agent-data-plane/src/main.rs", line: "195"},
		},
		{
			name:            "ERROR with extra structured fields",
			line:            realErrorSupervisor,
			wantOK:          true,
			wantLevel:       levelError,
			wantTarget:      "saluki_core::runtime::supervisor",
			wantSigContains: "Failed to build source 'dsd_in'",
			wantLocation: sourceLocation{
				file:       "lib/saluki-core/src/runtime/supervisor.rs",
				line:       "938",
				workerName: "primary",
			},
		},
		{
			name:            "WARN for a partially supported config key",
			line:            realWarnPartialKey,
			wantOK:          true,
			wantLevel:       levelWarn,
			wantTarget:      "agent_data_plane_config_system::compatibility",
			wantSigContains: "Partially supported configuration key",
			wantLocation: sourceLocation{
				file:      "lib/agent-data-plane-config-system/src/compatibility.rs",
				line:      "53",
				configKey: "dogstatsd_metrics_stats_enable",
			},
		},
		{
			name:            "ERROR for an incompatible config key",
			line:            realErrorIncompatibleKey,
			wantOK:          true,
			wantLevel:       levelError,
			wantTarget:      "agent_data_plane_config_system::compatibility",
			wantSigContains: "Unsupported configuration key",
			wantLocation: sourceLocation{
				file:      "lib/agent-data-plane-config-system/src/compatibility.rs",
				line:      "59",
				configKey: "heroku_dyno",
			},
		},
		{
			name:            "WARN for a worker that overran its shutdown timeout (ADP 1.8.3)",
			line:            realWarnWorkerOverdue183,
			wantOK:          true,
			wantLevel:       levelWarn,
			wantTarget:      "saluki_core::runtime::worker_state",
			wantSigContains: "Worker didn't stop within its shutdown timeout",
			wantLocation: sourceLocation{
				file:       "lib/saluki-core/src/runtime/worker_state.rs",
				line:       "409",
				workerName: "topology.primary.forwarders.dd_out",
			},
		},
		{
			name:            "WARN for a worker whose owner overran its shutdown timeout (ADP 1.8.3)",
			line:            realWarnOwnerOverdue183,
			wantOK:          true,
			wantLevel:       levelWarn,
			wantTarget:      "saluki_core::runtime::worker_state",
			wantSigContains: "its owner didn't stop within its shutdown timeout",
			wantLocation: sourceLocation{
				file:       "lib/saluki-core/src/runtime/worker_state.rs",
				line:       "451",
				workerName: "topology.primary.forwarders.dd_out.io_loop",
			},
		},
		{
			name:            "WARN for an endpoint worker keeps no host (ADP 1.8.3)",
			line:            realWarnOwnerOverdueEndpoint183,
			wantOK:          true,
			wantLevel:       levelWarn,
			wantTarget:      "saluki_core::runtime::worker_state",
			wantSigContains: "its owner didn't stop within its shutdown timeout",
			wantLocation: sourceLocation{
				file:       "lib/saluki-core/src/runtime/worker_state.rs",
				line:       "451",
				workerName: "topology.primary.forwarders.dd_out.io_loop.endpoint_io_loop",
			},
		},
		{
			name:            "WARN for a worker that overran its shutdown timeout (ADP 1.9.5)",
			line:            realWarnWorkerOverdue195,
			wantOK:          true,
			wantLevel:       levelWarn,
			wantTarget:      "saluki_core::runtime::worker_state",
			wantSigContains: "Worker didn't stop within its shutdown timeout",
			wantLocation: sourceLocation{
				file:       "lib/saluki-core/src/runtime/worker_state.rs",
				line:       "409",
				workerName: "topology.primary.encoders.dd_metrics_encode",
			},
		},
		{
			name:            "WARN for an endpoint worker keeps no host (ADP 1.9.5)",
			line:            realWarnOwnerOverdueEndpoint195,
			wantOK:          true,
			wantLevel:       levelWarn,
			wantTarget:      "saluki_core::runtime::worker_state",
			wantSigContains: "its owner didn't stop within its shutdown timeout",
			wantLocation: sourceLocation{
				file:       "lib/saluki-core/src/runtime/worker_state.rs",
				line:       "451",
				workerName: "topology.primary.forwarders.dd_out.io_loop.endpoint_io_loop",
			},
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			got, ok := parseRecord(tt.line)
			require.Equal(t, tt.wantOK, ok)
			if !tt.wantOK {
				return
			}
			assert.Equal(t, tt.wantLevel, got.Level)
			assert.Equal(t, tt.wantTarget, got.Target)
			assert.Contains(t, got.Signature, tt.wantSigContains)
			assert.Equal(t, tt.wantLocation, got.location())
		})
	}
}

// TestParseRecordMultiLineMessageStaysOneRecord is the property that justifies forcing
// JSON: ADP renders a whole error chain into a single message field, and with JSON there is
// never any ambiguity about where one log event ends.
func TestParseRecordMultiLineMessageStaysOneRecord(t *testing.T) {
	got, ok := parseRecord(realErrorDsdBind)
	require.True(t, ok)
	assert.Equal(t, levelError, got.Level)
	assert.NotContains(t, got.Signature, "\n", "the signature must stay on one line")
	// The chain is preserved, because it is the diagnostic part.
	assert.Contains(t, got.Signature, "Failed to create unixgram listener")
	assert.Contains(t, got.Signature, "Invalid argument (os error <n>)")
}

func TestParseRecordLevels(t *testing.T) {
	for _, tc := range []struct {
		level     string
		wantOK    bool
		wantLevel string
	}{
		{"ERROR", true, levelError},
		{"error", true, levelError},
		{"FATAL", true, levelError},
		{"CRITICAL", true, levelError},
		{"WARN", true, levelWarn},
		{"WARNING", true, levelWarn},
		{"warn", true, levelWarn},
		{"INFO", true, "INFO"},
		{"info", true, "INFO"},
		{"DEBUG", true, "DEBUG"},
		{"TRACE", true, "TRACE"},
		// Not a level the tracing crate emits, so the line did not come from ADP's logger.
		{"NOTICE", false, ""},
		{"", false, ""},
	} {
		t.Run("level "+tc.level, func(t *testing.T) {
			line := `{"level":"` + tc.level + `","message":"x","target":"t"}`
			got, ok := parseRecord(line)
			require.Equal(t, tc.wantOK, ok)
			if tc.wantOK {
				assert.Equal(t, tc.wantLevel, got.Level)
			}
		})
	}
}

// TestParseRecordUnstructuredOutputIsAnError covers output that bypassed ADP's logger.
// Preflight mode forces JSON, so a non-JSON line means something wrote straight to the fd — a
// Rust panic, a dynamic linker failure, an allocator abort. All of those are serious.
func TestParseRecordUnstructuredOutputIsAnError(t *testing.T) {
	for _, line := range []string{
		`thread 'main' panicked at bin/agent-data-plane/src/main.rs:42:5:`,
		`note: run with RUST_BACKTRACE=1 environment variable to display a backtrace`,
		`agent-data-plane: error while loading shared libraries: libssl.so.3: cannot open shared object file`,
		`memory allocation of 8589934592 bytes failed`,
	} {
		t.Run(line[:min(30, len(line))], func(t *testing.T) {
			got, ok := parseRecord(line)
			require.True(t, ok, "unstructured output must be reported")
			assert.Equal(t, levelError, got.Level)
			assert.Equal(t, targetUnstructured, got.Target)
			// Output that bypassed ADP's logger carries no location, and the pre-flight must not
			// invent one for it.
			assert.Equal(t, sourceLocation{file: sourceUnknown, line: sourceUnknown}, got.location())
		})
	}
}

// TestParseRecordPartialRecordIsDropped guards against a false positive: half a JSON record is
// not evidence that ADP misbehaved, and the loss is already reported through
// findingOutputDropped.
func TestParseRecordPartialRecordIsDropped(t *testing.T) {
	_, ok := parseRecord(realErrorDsdBind[:200])
	assert.False(t, ok, "a partial JSON record must not be blamed on ADP")
}

func TestParseRecordBlank(t *testing.T) {
	for _, line := range []string{"", "   ", "\t"} {
		_, ok := parseRecord(line)
		assert.False(t, ok)
	}
}

func TestParseRecordEmptyMessage(t *testing.T) {
	got, ok := parseRecord(`{"level":"ERROR","message":"","target":"saluki_core"}`)
	require.True(t, ok)
	assert.Equal(t, "(no message)", got.Signature)
}

func TestParseRecordMissingTarget(t *testing.T) {
	got, ok := parseRecord(`{"level":"ERROR","message":"boom"}`)
	require.True(t, ok)
	assert.Equal(t, "<unknown>", got.Target)
}

// TestParseRecordSourceLocation covers what the log findings are tagged with. The values come
// out of ADP's output, so a record that does not carry a location that can be reported must fall
// back to the sentinel rather than have one invented for it.
func TestParseRecordSourceLocation(t *testing.T) {
	tests := []struct {
		name         string
		fields       string
		wantLocation sourceLocation
	}{
		{
			name:         "a real location is kept as-is",
			fields:       `"filename":"lib/saluki-core/src/runtime/supervisor.rs","line_number":938`,
			wantLocation: sourceLocation{file: "lib/saluki-core/src/runtime/supervisor.rs", line: "938"},
		},
		{
			name:         "a missing location is unknown",
			fields:       `"target":"agent_data_plane"`,
			wantLocation: sourceLocation{file: sourceUnknown, line: sourceUnknown},
		},
		{
			// The field is only a tag, so a quoted line number must not cost us the record.
			name:         "a quoted line number is still a line number",
			fields:       `"filename":"bin/agent-data-plane/src/main.rs","line_number":"195"`,
			wantLocation: sourceLocation{file: "bin/agent-data-plane/src/main.rs", line: "195"},
		},
		{
			name:         "a line number that is not a number is rejected",
			fields:       `"filename":"bin/agent-data-plane/src/main.rs","line_number":{"a":1}`,
			wantLocation: sourceLocation{file: "bin/agent-data-plane/src/main.rs", line: sourceUnknown},
		},
		{
			name:         "a null line number is rejected",
			fields:       `"filename":"bin/agent-data-plane/src/main.rs","line_number":null`,
			wantLocation: sourceLocation{file: "bin/agent-data-plane/src/main.rs", line: sourceUnknown},
		},
		{
			// A value carrying tag punctuation would not survive being turned into a tag, and a
			// source path never looks like this in the first place.
			name:         "a filename that is not a path is rejected",
			fields:       `"filename":"not a path, with: punctuation","line_number":1`,
			wantLocation: sourceLocation{file: sourceUnknown, line: "1"},
		},
		{
			// file!() reports the path form of the machine ADP was built on, so a Windows ADP
			// build logs backslashes. The log site is the same one either way and has to report
			// as a single tag value, or a mixed fleet counts it twice.
			name:         "a Windows path is folded to forward slashes",
			fields:       `"filename":"bin\\agent-data-plane\\src\\main.rs","line_number":195`,
			wantLocation: sourceLocation{file: "bin/agent-data-plane/src/main.rs", line: "195"},
		},
		{
			// Folding the separators still leaves the drive letter's colon, which the character
			// set rejects on purpose. Only reachable from a dependency crate's log site, since
			// ADP's own paths are workspace-relative.
			name:         "a Windows absolute path is rejected on its drive letter",
			fields:       `"filename":"C:\\cargo\\registry\\src\\hyper-1.0\\src\\lib.rs","line_number":1`,
			wantLocation: sourceLocation{file: sourceUnknown, line: "1"},
		},
		{
			// Rejected rather than truncated: half a path still looks like a real one.
			name:         "an overlong filename is rejected",
			fields:       `"filename":"` + strings.Repeat("x", maxSourceFileLen+1) + `","line_number":1`,
			wantLocation: sourceLocation{file: sourceUnknown, line: "1"},
		},
		{
			name:         "an overlong line number is rejected",
			fields:       `"filename":"bin/agent-data-plane/src/main.rs","line_number":` + strings.Repeat("9", maxSourceLineLen+1),
			wantLocation: sourceLocation{file: "bin/agent-data-plane/src/main.rs", line: sourceUnknown},
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			got, ok := parseRecord(`{"level":"ERROR","message":"boom",` + tt.fields + `}`)
			require.True(t, ok, "a record must never be lost over its location")
			assert.Equal(t, tt.wantLocation, got.location())
		})
	}
}

// TestCaptureKeepsOneRecordPerLogSite pins the other half of including the location in the
// retained record: two otherwise identical records from different sites are two findings to
// report, while the same site logging twice is still one.
func TestCaptureKeepsOneRecordPerLogSite(t *testing.T) {
	const at195 = `{"level":"ERROR","message":"boom","target":"agent_data_plane","filename":"bin/agent-data-plane/src/main.rs","line_number":195}`
	const at212 = `{"level":"ERROR","message":"boom","target":"agent_data_plane","filename":"bin/agent-data-plane/src/main.rs","line_number":212}`

	records, dropped := captureOf(t, at195, at212, at195)
	assert.Zero(t, dropped, "a duplicate loses no information, so it is not a drop")
	assert.Equal(t, []sourceLocation{
		{file: "bin/agent-data-plane/src/main.rs", line: "195"},
		{file: "bin/agent-data-plane/src/main.rs", line: "212"},
	}, locationsOf(records, isUnexpectedError))
}

// TestParseRecordSubject covers the config key and worker name the log findings are tagged with.
// Both are read out of ADP's output, so they are only kept from the log sites known to fill them
// from a closed set, and only when the value looks like one.
func TestParseRecordSubject(t *testing.T) {
	const (
		compat      = `"target":"agent_data_plane_config_system::compatibility"`
		supervisor  = `"target":"saluki_core::runtime::supervisor"`
		workerState = `"target":"saluki_core::runtime::worker_state"`
	)
	tests := []struct {
		name           string
		fields         string
		wantConfigKey  subjectField
		wantWorkerName subjectField
	}{
		{
			name:          "a config key from the compatibility check is kept",
			fields:        compat + `,"key":"otlp_config.receiver.protocols.http.tls.cert_pem"`,
			wantConfigKey: "otlp_config.receiver.protocols.http.tls.cert_pem",
		},
		{
			// Before ADP 1.7 the compatibility check lived in the run command.
			name:          "a config key from the pre-1.7 compatibility check is kept",
			fields:        `"target":"agent_data_plane::cli::run","key":"heroku_dyno"`,
			wantConfigKey: "heroku_dyno",
		},
		{
			// "key" is a generic field name. Another log site could fill it with anything.
			name:   "a key from any other target is dropped",
			fields: `"target":"saluki_components::sources::dogstatsd","key":"heroku_dyno"`,
		},
		{
			name:           "a nested worker name from the supervisor is kept",
			fields:         supervisor + `,"worker_name":"ctrl-pln/privileged-api"`,
			wantWorkerName: "ctrl-pln/privileged-api",
		},
		{
			name:           "a process name from the worker state is kept",
			fields:         workerState + `,"worker_name":"topology.primary.forwarders.dd_out"`,
			wantWorkerName: "topology.primary.forwarders.dd_out",
		},
		{
			// worker_id is a runtime counter, not a name, so it is never reported.
			name:   "a worker id is not a worker name",
			fields: workerState + `,"worker_id":16`,
		},
		{
			name:   "a worker name from any other target is dropped",
			fields: `"target":"saluki_core::runtime::scope","worker_name":"primary"`,
		},
		{
			// The host comes from dd_url or additional_endpoints, so it must never be shipped.
			name:           "the host in an endpoint worker name is dropped",
			fields:         workerState + `,"worker_name":"topology.primary.forwarders.dd_out.io_loop.endpoint_io_loop_intake_corp_example_net"`,
			wantWorkerName: "topology.primary.forwarders.dd_out.io_loop.endpoint_io_loop",
		},
		{
			name:           "an endpoint worker name with no parent is collapsed",
			fields:         workerState + `,"worker_name":"endpoint_io_loop_app_datadoghq_com"`,
			wantWorkerName: "endpoint_io_loop",
		},
		{
			// Not that ADP nests anything under it today, but a child must not carry the host.
			name:           "an endpoint segment in the middle of a name is collapsed",
			fields:         workerState + `,"worker_name":"dd_out.io_loop.endpoint_io_loop_10_0_0_1.child"`,
			wantWorkerName: "dd_out.io_loop.endpoint_io_loop.child",
		},
		{
			name:           "an endpoint segment in a supervisor child name is collapsed",
			fields:         supervisor + `,"worker_name":"io_loop/endpoint_io_loop_10_0_0_1"`,
			wantWorkerName: "io_loop/endpoint_io_loop",
		},
		{
			name:           "surrounding whitespace does not keep the host",
			fields:         workerState + `,"worker_name":"  endpoint_io_loop_10_0_0_1  "`,
			wantWorkerName: "endpoint_io_loop",
		},
		{
			// ADP keeps any Unicode letter or digit in the host, which the character set rejects.
			// The host is dropped before that check, so the worker is still named.
			name:           "an endpoint host that is not ASCII is still collapsed",
			fields:         workerState + `,"worker_name":"dd_out.io_loop.endpoint_io_loop_bücher_example"`,
			wantWorkerName: "dd_out.io_loop.endpoint_io_loop",
		},
		{
			name:           "an overlong endpoint host is still collapsed",
			fields:         workerState + `,"worker_name":"dd_out.io_loop.endpoint_io_loop_` + strings.Repeat("x", maxSubjectLen) + `"`,
			wantWorkerName: "dd_out.io_loop.endpoint_io_loop",
		},
		{
			// Only a segment that starts with the prefix is the endpoint worker.
			name:           "a segment that only contains the prefix is kept",
			fields:         workerState + `,"worker_name":"dd_out.my_endpoint_io_loop_x"`,
			wantWorkerName: "dd_out.my_endpoint_io_loop_x",
		},
		{
			name:   "a worker name is not a config key",
			fields: compat + `,"worker_name":"primary"`,
		},
		{
			// The field is only a tag, so a value of the wrong type must not cost us the record.
			name:   "a subject that is not a string is dropped",
			fields: compat + `,"key":{"nested":1}`,
		},
		{
			name:          "a subject carrying tag punctuation is reported as unknown",
			fields:        compat + `,"key":"not a key, with: punctuation"`,
			wantConfigKey: sourceUnknown,
		},
		{
			// Rejected rather than truncated: half a name still looks like a real one.
			name:           "an overlong subject is reported as unknown",
			fields:         supervisor + `,"worker_name":"` + strings.Repeat("x", maxSubjectLen+1) + `"`,
			wantWorkerName: sourceUnknown,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			got, ok := parseRecord(`{"level":"ERROR","message":"boom",` + tt.fields + `}`)
			require.True(t, ok, "a record must never be lost over its subject")
			assert.Equal(t, tt.wantConfigKey, got.ConfigKey)
			assert.Equal(t, tt.wantWorkerName, got.WorkerName)
		})
	}
}

// TestCaptureKeepsOneRecordPerSubject pins why the subject is part of the location: ADP logs
// every incompatible key from the same site, and each key is a separate problem to report.
func TestCaptureKeepsOneRecordPerSubject(t *testing.T) {
	other := strings.Replace(realErrorIncompatibleKey, `"key":"heroku_dyno"`, `"key":"use_dogstatsd"`, 1)

	records, dropped := captureOf(t, realErrorIncompatibleKey, other, realErrorIncompatibleKey)
	assert.Zero(t, dropped, "a duplicate loses no information, so it is not a drop")
	withKey := func(key string) sourceLocation {
		return sourceLocation{
			file:      "lib/agent-data-plane-config-system/src/compatibility.rs",
			line:      "59",
			configKey: key,
		}
	}
	assert.Equal(t, []sourceLocation{withKey("heroku_dyno"), withKey("use_dogstatsd")},
		locationsOf(records, isUnexpectedError))
}

// TestCaptureSlowStopNamesTheWorkers pins what a slow stop reports now that the Agent no longer
// kills ADP the moment data_plane.stop_timeout expires: an unexpected warning per halted worker,
// tagged with the worker's name and never with the endpoint host.
func TestCaptureSlowStopNamesTheWorkers(t *testing.T) {
	// The same endpoint worker behind a different dd_url. With the host collapsed it is the same
	// location, so a fleet of distinct hosts does not add distinct tag values.
	otherHost := strings.Replace(realWarnOwnerOverdueEndpoint183,
		"endpoint_io_loop_10_255_255_1", "endpoint_io_loop_intake_corp_example_net", 1)

	records, dropped := captureOf(t, realWarnStandalone181, realWarnWorkerOverdue183, realWarnOwnerOverdue183,
		realWarnOwnerOverdueEndpoint183, otherHost)
	assert.Zero(t, dropped)
	require.True(t, hasUnexpectedWarnings(records), "a halted worker must report warnings_in_log")

	at := func(line, worker string) sourceLocation {
		return sourceLocation{file: "lib/saluki-core/src/runtime/worker_state.rs", line: line, workerName: worker}
	}
	assert.Equal(t, []sourceLocation{
		at("409", "topology.primary.forwarders.dd_out"),
		at("451", "topology.primary.forwarders.dd_out.io_loop"),
		at("451", "topology.primary.forwarders.dd_out.io_loop.endpoint_io_loop"),
	}, locationsOf(records, isUnexpectedWarning))
}

// TestLocationsOfIsFirstSeenOrder matters because the cap on how many locations a finding is
// reported with keeps a prefix of this, and the earliest log sites are the explanatory ones.
func TestLocationsOfIsFirstSeenOrder(t *testing.T) {
	records, _ := captureOf(t, realWarnStandalone, realErrorSupervisor, realErrorDsdBind, realWarnInvalidAPIKey)

	assert.Equal(t, []sourceLocation{
		{file: "lib/saluki-core/src/runtime/supervisor.rs", line: "938", workerName: "primary"},
		{file: "bin/agent-data-plane/src/main.rs", line: "195"},
	}, locationsOf(records, isUnexpectedError))
	// The standalone-mode warning is provoked by preflight mode itself, so it is not reported.
	assert.Equal(t, []sourceLocation{
		{file: "lib/saluki-components/src/common/datadog/validation.rs", line: "286"},
	}, locationsOf(records, isUnexpectedWarning))
}

func TestNormalizeSignature(t *testing.T) {
	tests := []struct {
		name    string
		message string
		want    string
	}{
		{
			name:    "listener URIs are collapsed",
			message: "Failed to create unixgram listener on unixgram:///opt/datadog-agent/run/adp-preflight/dsd.socket",
			want:    "Failed to create unixgram listener on unixgram:<path>",
		},
		{
			name:    "windows paths are collapsed",
			message: `could not open C:\ProgramData\Datadog\run\adp-preflight\dsd.socket`,
			want:    `could not open <path>`,
		},
		{
			name:    "os error numbers are collapsed",
			message: "No such file or directory (os error 2)",
			want:    "No such file or directory (os error <n>)",
		},
		{
			name:    "uuids are collapsed",
			message: "session 3f2504e0-4f89-11d3-9a0c-0305e82c3301 failed",
			want:    "session <uuid> failed",
		},
		{
			name:    "hex addresses are collapsed",
			message: "segfault at 0xdeadBEEF12",
			want:    "segfault at <addr>",
		},
		{
			name:    "embedded newlines are folded",
			message: "outer\n\nCaused by:\n    inner",
			want:    "outer | | Caused by: | inner",
		},
		{
			name:    "whitespace is normalized",
			message: "  too    many   spaces  ",
			want:    "too many spaces",
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			assert.Equal(t, tt.want, signature(tt.message))
		})
	}
}

// TestNormalizeSignatureGroupsAcrossHosts is the property that actually matters: the same
// failure on two hosts, differing only in volatile detail, must produce one signature.
func TestNormalizeSignatureGroupsAcrossHosts(t *testing.T) {
	a := "Failed to read certificate file '/opt/datadog-agent/etc/ipc_cert.pem' after 20 seconds: No such file or directory (os error 2)"
	b := "Failed to read certificate file '/custom/root/etc/ipc_cert.pem' after 30 seconds: No such file or directory (os error 2)"
	assert.Equal(t, signature(a), signature(b))
}

func TestNormalizeSignatureIsBounded(t *testing.T) {
	assert.Len(t, signature(strings.Repeat("abcdefghij", 500)), maxSignatureLen)
}

func TestCaptureRealCleanRun(t *testing.T) {
	// The full log of a healthy preflight mode run: only the standalone-mode warning is
	// notable, and there are no errors.
	records, dropped := captureOf(t, realInfoStartup, realWarnStandalone, realInfoListener, realInfoShutdown)
	assert.Zero(t, dropped)
	assert.False(t, hasUnexpectedErrors(records), "the standalone-mode warning must not count as an error")
	assert.False(t, hasUnexpectedWarnings(records),
		"preflight mode sets standalone_mode itself, so its warning must not be a finding on every run")

	require.Len(t, notableRecords(records), 1)
	assert.Equal(t, levelWarn, notableRecords(records)[0].Level)
	// The INFO records are kept too, so a reader has the whole run and not just its problems.
	assert.Len(t, records, 4)
}

// TestCaptureCleanRunAcrossADPVersions covers the standalone-mode warning as each ADP version an
// Agent may bundle logs it. ADP 1.8.0 moved the log site to a different module, which changed
// the target, so an allowlist written against one version stopped matching the next.
func TestCaptureCleanRunAcrossADPVersions(t *testing.T) {
	for name, warn := range map[string]string{
		"1.4.0": realWarnStandalone,
		"1.7.3": realWarnStandalone173,
		"1.8.1": realWarnStandalone181,
	} {
		t.Run(name, func(t *testing.T) {
			records, _ := captureOf(t, realInfoStartup, warn, realInfoListener, realInfoShutdown)
			assert.False(t, hasUnexpectedWarnings(records),
				"preflight mode sets standalone_mode itself, so its warning must not be a finding on any ADP version")
			assert.Empty(t, locationsOf(records, isUnexpectedWarning))
		})
	}
}

// TestCaptureInvalidAPIKey is the case that motivated warnings_in_log. ADP reports a
// rejected API key at WARN, so before this the single most likely day-one problem produced
// no finding at all.
//
// Behaviour confirmed against agent-data-plane 1.4.0: a malformed key (abc123) and a
// well-formed but fake key (deadbeef...) both produce this record. A key that is one
// character repeated 32 times does not — ADP treats that as a placeholder and skips
// validation, which is worth knowing when choosing a test value.
func TestCaptureInvalidAPIKey(t *testing.T) {
	records, _ := captureOf(t, realInfoStartup, realWarnStandalone, realWarnInvalidAPIKey, realInfoListener)

	assert.False(t, hasUnexpectedErrors(records), "ADP reports a bad API key at WARN, not ERROR")
	assert.True(t, hasUnexpectedWarnings(records), "a rejected API key must produce a finding")

	var found bool
	for _, rec := range records {
		if strings.Contains(rec.Signature, "Datadog API key is invalid") {
			found = true
			assert.Equal(t, "saluki_components::common::datadog::validation", rec.Target)
		}
	}
	assert.True(t, found, "the invalid-key record must be retained")
}

func TestCaptureRealFailedRun(t *testing.T) {
	records, _ := captureOf(t, realInfoStartup, realWarnStandalone, realErrorSupervisor, realErrorDsdBind, realInfoShutdown)
	assert.True(t, hasUnexpectedErrors(records))
	// One warning plus two distinct errors: they share a root cause but come from
	// different targets with different messages, so both are worth reporting.
	require.Len(t, notableRecords(records), 3)
}

func TestIsExpectedWarning(t *testing.T) {
	t.Run("the standalone-mode warning is expected", func(t *testing.T) {
		rec, ok := parseRecord(realWarnStandalone)
		require.True(t, ok)
		assert.True(t, isExpectedWarning(rec))
	})

	t.Run("the standalone-mode warning from ADP 1.7.3 is expected", func(t *testing.T) {
		rec, ok := parseRecord(realWarnStandalone173)
		require.True(t, ok)
		assert.True(t, isExpectedWarning(rec))
	})

	t.Run("the standalone-mode warning from ADP 1.8.1 is expected", func(t *testing.T) {
		rec, ok := parseRecord(realWarnStandalone181)
		require.True(t, ok)
		assert.True(t, isExpectedWarning(rec))
	})

	t.Run("another warning from an allowlisted target is not expected", func(t *testing.T) {
		// Guards against the allowlist being matched on target alone, which would hide every
		// warning the runtime crate logs.
		rec, ok := parseRecord(`{"level":"WARN","message":"Failed to register with the Datadog Agent.","target":"datadog_agent_runtime::env"}`)
		require.True(t, ok)
		assert.False(t, isExpectedWarning(rec))
	})

	t.Run("an invalid API key is not expected", func(t *testing.T) {
		rec, ok := parseRecord(realWarnInvalidAPIKey)
		require.True(t, ok)
		assert.False(t, isExpectedWarning(rec))
	})

	t.Run("the same message from a different target is not expected", func(t *testing.T) {
		// Guards against the allowlist being matched on message alone, which would let an
		// unrelated component suppress a real warning.
		rec, ok := parseRecord(`{"level":"WARN","message":"Running in standalone mode.","target":"saluki_core::topology"}`)
		require.True(t, ok)
		assert.False(t, isExpectedWarning(rec))
	})
}

// retarget returns the record with its target replaced.
func retarget(line, from, to string) string {
	return strings.Replace(line, `"target":"`+from+`"`, `"target":"`+to+`"`, 1)
}

// TestConfigAdvisories covers the records ADP logs when it handles a deliberate customer setting
// the same way as the Agent, or in a way that is safe. Each one is an advisory, not a warning or
// error finding, and the ones ADP logs at ERROR do not make errors_in_log.
func TestConfigAdvisories(t *testing.T) {
	const (
		aggregateConfig = "saluki_components::transforms::aggregate::config"
		histogramKernel = "saluki_transform_kernels::histogram"
	)
	expected := map[string]string{
		"skip_ssl_validation":                          realWarnSkipSSLValidation,
		"skip_ssl_validation in a FIPS build":          realWarnSkipSSLValidationFIPS,
		"an invalid dogstatsd_mapper_profiles":         realWarnInvalidMapperProfile,
		"an unknown histogram_aggregates entry":        realErrorUnknownHistogramAggregate,
		"an unparseable histogram_percentiles entry":   realErrorUnparseableHistogramPercent,
		"an out-of-range histogram_percentiles entry":  realErrorOutOfRangeHistogramPercent,
		"min_tls_version from the compatibility check": realWarnPartialMinTLSVersion,
		"min_tls_version lower than rustls supports":   realWarnMinTLSVersionTooLow,
		"forwarder_low_prio_buffer_size":               realWarnUnsupportedLowPrioBufferSize,
		// After ADP 1.9, the histogram log site is in the saluki-transform-kernels crate.
		"an unknown histogram_aggregates entry after the crate move":       retarget(realErrorUnknownHistogramAggregate, aggregateConfig, histogramKernel),
		"an unparseable histogram_percentiles entry after the crate move":  retarget(realErrorUnparseableHistogramPercent, aggregateConfig, histogramKernel),
		"an out-of-range histogram_percentiles entry after the crate move": retarget(realErrorOutOfRangeHistogramPercent, aggregateConfig, histogramKernel),
	}
	for name, line := range expected {
		t.Run(name, func(t *testing.T) {
			rec, ok := parseRecord(line)
			require.True(t, ok)
			assert.True(t, isAdvisory(rec))
		})
	}

	t.Run("a run that logs all of them has only advisories", func(t *testing.T) {
		lines := []string{realInfoStartup, realWarnStandalone181}
		for _, line := range expected {
			lines = append(lines, line)
		}
		records, _ := captureOf(t, append(lines, realInfoShutdown)...)
		assert.False(t, hasUnexpectedErrors(records), "the histogram records are expected errors")
		assert.False(t, hasUnexpectedWarnings(records))
		assert.Empty(t, locationsOf(records, isUnexpectedError))
		assert.Empty(t, locationsOf(records, isUnexpectedWarning))
		assert.True(t, hasAdvisories(records), "the settings must stay visible as advisories")
	})

	t.Run("an unexpected error next to them is still reported alone", func(t *testing.T) {
		records, _ := captureOf(t, realErrorUnknownHistogramAggregate, realErrorDsdBind, realWarnSkipSSLValidation)
		assert.True(t, hasUnexpectedErrors(records))
		assert.Equal(t, []sourceLocation{{file: "bin/agent-data-plane/src/main.rs", line: "195"}},
			locationsOf(records, isUnexpectedError))
		assert.False(t, hasUnexpectedWarnings(records))
	})
}

// TestConfigAdvisoriesAreNarrow guards each entry against matching more than the one record it is
// for.
func TestConfigAdvisoriesAreNarrow(t *testing.T) {
	const compatibility = "agent_data_plane_config_system::compatibility"
	tests := map[string]string{
		// Guards against matching on the message alone.
		"skip_ssl_validation from another target": retarget(realWarnSkipSSLValidation,
			"saluki_components::common::datadog::io", "saluki_components::sources::dogstatsd"),
		"the mapper message from another target": retarget(realWarnInvalidMapperProfile,
			"saluki_components::transforms::dogstatsd_mapper", "saluki_components::transforms::aggregate::config"),
		"a histogram error from another target": retarget(realErrorUnknownHistogramAggregate,
			"saluki_components::transforms::aggregate::config", "agent_data_plane"),
		"min_tls_version lower than rustls supports from another target": retarget(realWarnMinTLSVersionTooLow,
			"saluki_components::common::datadog::config", "saluki_io::net::client::http"),
		// The compatibility check is the only target the key is kept from, so the same message and
		// key from another target is not the record either.
		"min_tls_version partially supported from another target": retarget(realWarnPartialMinTLSVersion,
			compatibility, "saluki_components::common::datadog::config"),

		// Guards against matching regardless of level: an entry is for one level.
		"a histogram message at WARN": strings.Replace(realErrorUnknownHistogramAggregate, `"level":"ERROR"`, `"level":"WARN"`, 1),
		"the mapper message at ERROR": strings.Replace(realWarnInvalidMapperProfile, `"level":"WARN"`, `"level":"ERROR"`, 1),

		// Guards against matching every key the compatibility check warns about. It logs them all
		// from one site with one message, so only the key tells them apart.
		"a partially supported key other than min_tls_version":         realWarnPartialKey,
		"an unsupported key other than forwarder_low_prio_buffer_size": realWarnUnsupportedListenerID,
		"min_tls_version with the unsupported message": strings.Replace(realWarnUnsupportedLowPrioBufferSize,
			`"key":"forwarder_low_prio_buffer_size"`, `"key":"min_tls_version"`, 1),
		"forwarder_low_prio_buffer_size with the partially supported message": strings.Replace(realWarnPartialMinTLSVersion,
			`"key":"min_tls_version"`, `"key":"forwarder_low_prio_buffer_size"`, 1),
	}
	for name, line := range tests {
		t.Run(name, func(t *testing.T) {
			rec, ok := parseRecord(line)
			require.True(t, ok)
			assert.False(t, isAdvisory(rec))
			records, _ := captureOf(t, line)
			assert.True(t, hasUnexpectedErrors(records) || hasUnexpectedWarnings(records),
				"the record must still be a finding")
			assert.False(t, hasAdvisories(records))
		})
	}
}

// TestCaptureMRFAdvisory covers Multi-Region Failover enabled without a failover API key. The
// Core Agent has the same problem, so the warning is an advisory and not a warning finding.
func TestCaptureMRFAdvisory(t *testing.T) {
	records, _ := captureOf(t, realInfoStartup, realWarnStandalone, realWarnMRFMissingAPIKey, realInfoListener)

	assert.False(t, hasUnexpectedErrors(records))
	assert.False(t, hasUnexpectedWarnings(records), "an advisory must not count toward warnings_in_log")
	assert.True(t, hasAdvisories(records), "the MRF warning must stay visible as an advisory")
}

func TestIsAdvisory(t *testing.T) {
	t.Run("the MRF warning is an advisory", func(t *testing.T) {
		rec, ok := parseRecord(realWarnMRFMissingAPIKey)
		require.True(t, ok)
		assert.True(t, isAdvisory(rec))
		assert.False(t, isUnexpectedWarning(rec))
		// agent_data_plane::cli::run is a config_key subject target, but this record names no key.
		assert.Equal(t, sourceLocation{file: "bin/agent-data-plane/src/cli/run.rs", line: "341"}, rec.location())
	})

	t.Run("an invalid API key is not an advisory", func(t *testing.T) {
		rec, ok := parseRecord(realWarnInvalidAPIKey)
		require.True(t, ok)
		assert.False(t, isAdvisory(rec))
	})

	t.Run("the same message from a different target is not an advisory", func(t *testing.T) {
		rec, ok := parseRecord(`{"level":"WARN","message":"Multi-Region Failover is enabled, but something else.","target":"saluki_core::topology"}`)
		require.True(t, ok)
		assert.False(t, isAdvisory(rec))
		assert.True(t, isUnexpectedWarning(rec))
	})

	t.Run("a different MRF warning from the same target is not an advisory", func(t *testing.T) {
		// Guards against the fragment matching only the shared prefix, which would hide an
		// MRF problem that is specific to ADP.
		rec, ok := parseRecord(`{"level":"WARN","message":"Multi-Region Failover is enabled, but the MRF forwarder failed to start.","target":"agent_data_plane::cli::run"}`)
		require.True(t, ok)
		assert.False(t, isAdvisory(rec))
		assert.True(t, isUnexpectedWarning(rec))
	})

	t.Run("an error with the same message is not an advisory", func(t *testing.T) {
		rec, ok := parseRecord(`{"level":"ERROR","message":"Multi-Region Failover is enabled, but multi_region_failover.api_key and one of multi_region_failover.dd_url or multi_region_failover.site are required for metrics forwarding.","target":"agent_data_plane::cli::run"}`)
		require.True(t, ok)
		assert.False(t, isAdvisory(rec))
		assert.True(t, isUnexpectedError(rec))
	})
}
