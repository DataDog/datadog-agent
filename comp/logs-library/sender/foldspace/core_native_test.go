// Unless explicitly stated otherwise all files in this repository are licensed
// under the Apache License Version 2.0.
// This product includes software developed at Datadog (https://www.datadoghq.com/).
// Copyright 2016-present Datadog, Inc.

//go:build foldspace

package foldspace

import (
	"context"
	"net"
	"sync"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"google.golang.org/grpc"
	"google.golang.org/grpc/credentials/insecure"

	"github.com/DataDog/datadog-agent/comp/logs/agent/config"
	configmock "github.com/DataDog/datadog-agent/pkg/config/mock"
)

// TestNativeCoreRoundTrip drives one record all the way through the real
// library: admission, sealing, the stream the library asks for, the batch bytes
// it hands back, and the acknowledgement that makes the record durable.
//
// It covers the parts of the bridge that a compile cannot: pinned record
// marshalling, the caller-owned wake array, effect and notification iteration
// with their separate frees, and the copy out of a batch lease.
func TestNativeCoreRoundTrip(t *testing.T) {
	core, err := NewNativeCore(nativeTestConfig())
	require.NoError(t, err)
	t.Cleanup(core.Close)

	require.Equal(t, 1, core.SenderCount())
	require.Equal(t, Reliable, core.SenderClass(0))

	require.Empty(t, core.PollSender(0), "a sender must not dial before it has work")
	require.True(t, core.HasCapacity())

	admission, progress := core.PushLog(Record{
		Body:            []byte("hello from the bridge"),
		TimestampMillis: time.Now().UnixMilli(),
		Service:         "svc",
		Status:          "info",
		Source:          "src",
		Hostname:        "host",
		Tags:            []string{"a:1", "b:2"},
		ProcessingTags:  []string{"c:3"},
	}, uint64(time.Now().UnixNano()), 42, AllSenders(1))
	require.Equal(t, Accepted, admission)
	t.Logf("push: wake=%v hasCapacity=%v notifications=%v", progress.Wake, progress.HasCapacity, progress.NotificationsReady)

	// Flushing seals the batch, which is the only thing that produces effects.
	flushAdmission, _ := core.Flush()
	require.Equal(t, Accepted, flushAdmission)

	// The sealed batch is what makes the sender dial, and the library asks for
	// a stream before it will hand over bytes, so the first poll yields only an
	// OpenStream that waits on nothing.
	opening := core.PollSender(0)
	require.Len(t, opening, 1)
	require.Equal(t, OpenStream, opening[0].Kind)
	require.Zero(t, opening[0].After, "a first dial waits on nothing")
	stream := opening[0].Stream

	// Reporting the stream open is what releases the sealed batch. A payload
	// that references rule state (tags, in this record) can be preceded by a
	// reserved snapshot batch carrying those definitions, so more than one
	// SendBatch effect can appear here. Acks on this library are matched
	// positionally against the outstanding FIFO rather than by batch_id value
	// (a payload needing no rule definitions can even leave that snapshot
	// batch trailing a numerically later payload batch), so every batch this
	// stream sent must be acked in the order PollSender returned it, not
	// filtered down to "the" payload batch.
	core.HandleStreamOpened(0, stream)
	sending := core.PollSender(0)
	require.NotEmpty(t, sending, "an open stream should release the sealed batch")

	var ack Progress
	sawSendBatch := false
	for i := range sending {
		e := sending[i]
		t.Logf("effect kind=%v sender=%d stream=%d batch=%d", e.Kind, e.Sender, e.Stream, e.BatchID)
		if e.Kind != SendBatch {
			continue
		}
		sawSendBatch = true
		require.NotEmpty(t, e.Batch.Bytes(), "a sealed batch carries bytes")
		t.Logf("batch %d carries %d bytes", e.BatchID, len(e.Batch.Bytes()))
		e.Batch.Release()
		ack = core.HandleAck(0, stream, e.BatchID, AckOK)
	}
	require.True(t, sawSendBatch, "the sealed batch should be offered for sending")

	// Acknowledging every batch in order is what makes the record durable,
	// reported as a notification naming the metadata id offered above.
	require.True(t, ack.NotificationsReady, "a durable payload should be announced")
	notifications, hasCapacity := core.PollNotifications()
	require.NotEmpty(t, notifications)
	require.True(t, hasCapacity, "a drain that leaves nothing unresolved reports capacity")
	var durable *Notification
	for i := range notifications {
		t.Logf("notification kind=%v ids=%v", notifications[i].Kind, notifications[i].MetadataIDs)
		if notifications[i].Kind == PayloadDurable {
			durable = &notifications[i]
		}
	}
	require.NotNil(t, durable, "a durable payload should be announced")
	require.Equal(t, []uint64{42}, durable.MetadataIDs)
	sent := core.SenderStats(0)
	require.Equal(t, uint64(1), sent.SentRecords, "the acknowledged record is counted sent")
	require.NotZero(t, sent.SentBytes, "the acknowledged payload's bytes are counted sent")

	// foldspace_core_stats lays out sixteen counters; reading them back checks
	// the struct crosses the ABI at the offsets the header declares. The
	// record's tags are rules the destination was told, and nothing was
	// retired or retracted.
	stats := core.Stats()
	t.Logf("core stats: %+v", stats)
	require.NotZero(t, stats.StoreEntries, "the record's tags are held as rules")
	require.Equal(t, stats.PatternEntries+stats.DictionaryEntries, stats.StoreEntries,
		"the store counts patterns and dictionary entries together")
	require.NotZero(t, stats.SentEntries, "the rules were told to the destination")
	require.LessOrEqual(t, stats.SentEntries, stats.StoreEntries, "one sender is told each rule at most once")
	require.Zero(t, stats.RetiredEntries)
	require.Zero(t, stats.RetiredBytes, "retired bytes are zero when no rule is retired")
	require.Zero(t, stats.Retractions)
}

// TestNativeCoresShareTokenizer builds cores concurrently from the one
// process-wide tokenizer, as the logs pipelines do at startup, and checks that
// a core still extracts patterns once the others built beside it are freed.
func TestNativeCoresShareTokenizer(t *testing.T) {
	const n = 4
	cores := make([]Core, n)
	var wg sync.WaitGroup
	errs := make([]error, n)
	for i := range n {
		wg.Go(func() { cores[i], errs[i] = NewNativeCore(nativeTestConfig()) })
	}
	wg.Wait()
	for _, err := range errs {
		require.NoError(t, err)
	}

	first, err := sharedTokenizer()
	require.NoError(t, err)
	again, err := sharedTokenizer()
	require.NoError(t, err)
	require.Same(t, first, again)

	for _, c := range cores[1:] {
		c.Close()
	}
	survivor := cores[0]
	t.Cleanup(survivor.Close)
	admission, _ := survivor.PushLog(Record{
		Body:            []byte("request 1234 served in 56 ms"),
		TimestampMillis: time.Now().UnixMilli(),
	}, uint64(time.Now().UnixNano()), 1, AllSenders(1))
	require.Equal(t, Accepted, admission)
}

// TestNativeAdmissionCodes checks that the outcomes no retry can change cross
// the ABI as their own codes, which the driver relies on to stop offering.
func TestNativeAdmissionCodes(t *testing.T) {
	core, err := NewNativeCore(nativeTestConfig())
	require.NoError(t, err)
	t.Cleanup(core.Close)

	cases := []struct {
		name   string
		record Record
		route  Route
		want   Admission
	}{
		{"empty body", Record{}, AllSenders(1), Empty},
		{"no sender", Record{Body: []byte("routed nowhere")}, 0, Unrouted},
		{"unknown sender", Record{Body: []byte("routed past the senders")}, Route(1) << 1, Unroutable},
	}
	for i, c := range cases {
		admission, _ := core.PushLog(c.record, uint64(i+1), uint64(i+1), c.route)
		require.Equal(t, c.want, admission, c.name)
	}
}

// TestNativeAbandonedDialGivesUpTheRecord abandons the dial a sealed record
// asked for, as the driver does for an endpoint with no key coming. The
// library's reliable sender gives the record up rather than keeping it for a
// reconnect, so it is abandoned and nothing stays pinned, and the sender still
// redials on backoff.
func TestNativeAbandonedDialGivesUpTheRecord(t *testing.T) {
	core, err := NewNativeCore(nativeTestConfig())
	require.NoError(t, err)
	t.Cleanup(core.Close)

	admission, _ := core.PushLog(Record{Body: []byte("no key coming"), TimestampMillis: time.Now().UnixMilli()},
		uint64(time.Now().UnixNano()), 7, AllSenders(1))
	require.Equal(t, Accepted, admission)
	flushed, _ := core.Flush()
	require.Equal(t, Accepted, flushed)
	opening := core.PollSender(0)
	require.Len(t, opening, 1)
	require.Equal(t, OpenStream, opening[0].Kind)

	core.HandleStreamAbandoned(0, opening[0].Stream, errNoCredential.Error())
	var redial *Effect
	for _, e := range core.PollSender(0) {
		if e.Kind == OpenStream {
			redial = &e
		}
	}
	require.NotNil(t, redial, "an abandoned dial is replaced")
	require.Positive(t, redial.After, "the redial waits out the backoff")

	var abandoned []uint64
	for _, n := range pollNotifications(core) {
		if n.Kind == PayloadAbandoned {
			abandoned = append(abandoned, n.MetadataIDs...)
		}
	}
	require.Equal(t, []uint64{7}, abandoned)
	require.Equal(t, uint64(1), core.SenderStats(0).DroppedRecords, "the given-up record is counted dropped")
	require.True(t, core.IsDrained(), "the abandoned record must not stay pinned")
}

// TestNativeRotatesStreamOnAPIKeyRotation rotates the API key through the
// config the endpoint was built from, as a secret refresh does, and checks
// that the real library reopens the stream with the new key and that both
// records still go durable.
func TestNativeRotatesStreamOnAPIKeyRotation(t *testing.T) {
	cfg := configmock.New(t)
	cfg.SetInTest("api_key", "old-key")
	endpoints, err := config.BuildHTTPEndpoints(cfg, "test-track", config.AgentJSONIntakeProtocol, config.DefaultIntakeOrigin)
	require.NoError(t, err)
	dest, err := BuildDestinationConfig(cfg, endpoints)
	require.NoError(t, err)
	require.Len(t, dest.Senders, 1)

	intake, lis, _ := startBufIntake(t)
	dialCtx, cancelDial := context.WithTimeout(context.Background(), time.Second)
	defer cancelDial()
	conn, err := grpc.DialContext(dialCtx, "buf", //nolint:staticcheck
		grpc.WithContextDialer(func(context.Context, string) (net.Conn, error) { return lis.Dial() }),
		grpc.WithTransportCredentials(insecure.NewCredentials()),
		grpc.WithBlock(), //nolint:staticcheck
		grpc.WithDefaultCallOptions(grpc.ForceCodec(statefulCodec{})),
	)
	require.NoError(t, err)
	t.Cleanup(func() { _ = conn.Close() })
	transport := &GRPCTransport{
		specs:  dest.Senders,
		conns:  []*grpc.ClientConn{conn},
		state:  1024,
		enc:    "identity",
		method: statefulStreamFullMethod,
	}

	core, err := NewNativeCore(nativeTestConfig())
	require.NoError(t, err)
	sink := newChannelSink()
	d := NewDriver(DriverOptions{
		Core:            core,
		Transport:       transport,
		Sink:            sink,
		BatchWait:       20 * time.Millisecond,
		ShutdownTimeout: 2 * time.Second,
	})
	d.Start()
	t.Cleanup(d.Stop)

	d.Offer(testMessage("before rotation"))
	waitPayloads(t, sink, 1)

	cfg.SetInTest("api_key", "new-key")
	require.Eventually(t, func() bool { return dest.Senders[0].APIKey() == "new-key" }, time.Second, 10*time.Millisecond)
	d.Offer(testMessage("after rotation"))
	waitPayloads(t, sink, 1)

	intake.mu.Lock()
	defer intake.mu.Unlock()
	assert.Equal(t, []string{"old-key", "new-key"}, intake.keys)
}

// nativeTestConfig is complete, because the library validates the config and
// refuses a zero reconnect backoff, drain timeout, or stream lifetime.
func nativeTestConfig() Config {
	return Config{
		Endpoints:              []Endpoint{{Address: "127.0.0.1:1", Class: Reliable}},
		MaxInflightPayloads:    16,
		BatchCapacity:          10,
		MaxPayloadBytes:        1024,
		ReconnectBackoffBase:   time.Second,
		ReconnectBackoffFactor: 2,
		ReconnectBackoffCap:    30 * time.Second,
		DrainTimeout:           5 * time.Second,
		StreamLifetime:         time.Minute,
	}
}

// TestNativeOpenBuffersCountAgainstTheInflightBound checks that MaxOpenBuffers
// reaches the library, which requires MaxInflightPayloads above it because
// every open buffer counts against that bound.
func TestNativeOpenBuffersCountAgainstTheInflightBound(t *testing.T) {
	cfg := nativeTestConfig()
	cfg.MaxInflightPayloads = 4
	cfg.MaxOpenBuffers = 3
	core, err := NewNativeCore(cfg)
	require.NoError(t, err, "a bound above the open-buffer pool is accepted")
	core.Close()

	cfg.MaxOpenBuffers = 4
	_, err = NewNativeCore(cfg)
	require.ErrorContains(t, err, "max_inflight_payloads was not above max_open_buffers")
}

// TestNativeRefusesZeroDurations checks that a config the library refuses
// surfaces as a construction error, naming the field it rejected, rather than
// a core that never sends.
func TestNativeRefusesZeroDurations(t *testing.T) {
	for want, zero := range map[string]func(*Config){
		"drain_timeout was zero":   func(c *Config) { c.DrainTimeout = 0 },
		"stream_lifetime was zero": func(c *Config) { c.StreamLifetime = 0 },
	} {
		t.Run(want, func(t *testing.T) {
			cfg := nativeTestConfig()
			zero(&cfg)
			_, err := NewNativeCore(cfg)
			require.ErrorContains(t, err, want)
		})
	}
}

// TestNativeProtocolBatchCap checks that the cap BuildDestinationConfig holds
// batch_max_content_size to is the one the library enforces.
func TestNativeProtocolBatchCap(t *testing.T) {
	cfg := nativeTestConfig()
	cfg.MaxPayloadBytes = maxProtocolBatchBytes
	core, err := NewNativeCore(cfg)
	require.NoError(t, err)
	core.Close()

	cfg.MaxPayloadBytes = maxProtocolBatchBytes + 1
	_, err = NewNativeCore(cfg)
	require.ErrorContains(t, err, "above the protocol's batch cap")
}

// TestNativeConfigKeepsLibraryBudgets checks that a Config with no budgets
// leaves both tables bounded at the library's own defaults, and that those are
// the defaults StateBudgets reports for it.
func TestNativeConfigKeepsLibraryBudgets(t *testing.T) {
	native := nativeConfig(nativeTestConfig())
	assert.EqualValues(t, 1, native.dictionary_eviction.enabled)
	assert.EqualValues(t, libraryDictionaryBudget, native.dictionary_eviction.max_memory_bytes)
	assert.EqualValues(t, 1, native.pattern_eviction.enabled)
	assert.EqualValues(t, libraryPatternBudget, native.pattern_eviction.max_memory_bytes)
}

// TestNativeConfigAppliesBudgets checks that a budget replaces only its table's
// max_memory_bytes, leaving the rest of the library's policy, and that the
// library accepts budgets up to the most BuildDestinationConfig allows.
func TestNativeConfigAppliesBudgets(t *testing.T) {
	defaults := nativeConfig(nativeTestConfig())

	cfg := nativeTestConfig()
	cfg.DictionaryBudgetBytes = 3 << 20
	cfg.PatternBudgetBytes = 7 << 20
	native := nativeConfig(cfg)

	wantDictionary := defaults.dictionary_eviction
	wantDictionary.max_memory_bytes = 3 << 20
	assert.Equal(t, wantDictionary, native.dictionary_eviction)
	wantPattern := defaults.pattern_eviction
	wantPattern.max_memory_bytes = 7 << 20
	assert.Equal(t, wantPattern, native.pattern_eviction)

	core, err := NewNativeCore(cfg)
	require.NoError(t, err)
	core.Close()

	cfg.DictionaryBudgetBytes = maxTableBudget
	cfg.PatternBudgetBytes = maxTableBudget
	core, err = NewNativeCore(cfg)
	require.NoError(t, err)
	core.Close()
}

// sendFirstRecord offers one record to a fresh core built from cfg, opens the
// stream it dials, acks every batch, and returns the size of each batch in
// send order once the record is durable.
func sendFirstRecord(t *testing.T, cfg Config, body string) []int {
	t.Helper()
	core, err := NewNativeCore(cfg)
	require.NoError(t, err)
	t.Cleanup(core.Close)

	admission, _ := core.PushLog(Record{Body: []byte(body), TimestampMillis: time.Now().UnixMilli()},
		uint64(time.Now().UnixNano()), 1, AllSenders(1))
	require.Equal(t, Accepted, admission)
	flushed, _ := core.Flush()
	require.Equal(t, Accepted, flushed)
	opening := core.PollSender(0)
	require.Len(t, opening, 1)
	require.Equal(t, OpenStream, opening[0].Kind)
	core.HandleStreamOpened(0, opening[0].Stream)

	var sizes []int
	for _, e := range core.PollSender(0) {
		if e.Kind != SendBatch {
			continue
		}
		sizes = append(sizes, len(e.Batch.Bytes()))
		e.Batch.Release()
		core.HandleAck(0, opening[0].Stream, e.BatchID, AckOK)
	}
	var durable bool
	for _, n := range pollNotifications(core) {
		durable = durable || n.Kind == PayloadDurable
	}
	require.True(t, durable, "the record should be durable once every batch is acked")
	return sizes
}

// TestNativePatternSightingsBeforeAdmission checks that the gate count crosses
// the ABI: at zero the first record of a shape defines its pattern, so the
// rule batch ahead of the payload carries the define and the payload refers to
// it, and at one the record is sent in its stateless form.
func TestNativePatternSightingsBeforeAdmission(t *testing.T) {
	const body = "request 1234 served in 56 ms"

	cfg := nativeTestConfig()
	cfg.PatternSightingsBeforeAdmission = 0
	everyShape := sendFirstRecord(t, cfg, body)

	cfg.PatternSightingsBeforeAdmission = 1
	repeatedOnly := sendFirstRecord(t, cfg, body)

	require.Len(t, everyShape, 2)
	require.Len(t, repeatedOnly, 2)
	require.Greater(t, everyShape[0], repeatedOnly[0], "with no gate the rule batch carries the new pattern's define")
	require.Less(t, everyShape[1], repeatedOnly[1], "with no gate the payload references the pattern rather than carrying the body")
}

// TestNativeJSplitRoundTrip checks that a core encoding the JSON split seals a
// batch and makes the record durable once it is acked.
func TestNativeJSplitRoundTrip(t *testing.T) {
	cfg := nativeTestConfig()
	cfg.Compression = JSplit
	for _, size := range sendFirstRecord(t, cfg, "request 1234 served in 56 ms") {
		require.Positive(t, size)
	}
}
