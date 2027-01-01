// Unless explicitly stated otherwise all files in this repository are licensed
// under the Apache License Version 2.0.
// This product includes software developed at Datadog (https://www.datadoghq.com/).
// Copyright 2016-present Datadog, Inc.

package foldspace

import (
	"context"
	"fmt"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/DataDog/datadog-agent/comp/logs-library/metrics"
	"github.com/DataDog/datadog-agent/comp/logs-library/tagfilter"
	"github.com/DataDog/datadog-agent/comp/logs/agent/config"
	configmock "github.com/DataDog/datadog-agent/pkg/config/mock"
	pkgconfigmodel "github.com/DataDog/datadog-agent/pkg/config/model"
	"github.com/DataDog/datadog-agent/pkg/logs/message"
	"github.com/DataDog/datadog-agent/pkg/logs/sources"
)

type channelSink struct {
	ch chan *message.Payload
}

func newChannelSink() *channelSink {
	return &channelSink{ch: make(chan *message.Payload, 64)}
}

func (s *channelSink) Channel() chan *message.Payload { return s.ch }

func testMessage(body string) *message.Message {
	src := sources.NewLogSource("test", &config.LogsConfig{Service: "svc", Source: "src"})
	origin := message.NewOrigin(src)
	msg := message.NewMessage([]byte(body), origin, "info", time.Now().UnixNano())
	msg.Hostname = "host"
	msg.SetRendered([]byte(body))
	return msg
}

func TestRecordFromMessageAppliesSourceTagFilter(t *testing.T) {
	src := sources.NewLogSource("test", &config.LogsConfig{
		Service: "svc",
		Source:  "src",
		Tags:    []string{"keep:config", "drop:config"},
	})
	f, _ := tagfilter.Compile(nil, []string{"drop:*"})
	src.SetTagFilterIfUnset(tagfilter.NewScoped(f, nil))

	origin := message.NewOrigin(src)
	origin.SetTags([]string{"keep:origin", "drop:origin"})
	msg := message.NewMessage([]byte("body"), origin, "info", time.Now().UnixNano())
	msg.ParsingExtra.Tags = []string{"keep:processing", "drop:processing"}

	r := recordFromMessage(msg, false)
	assert.ElementsMatch(t, []string{"keep:origin", "keep:config"}, r.Tags)
	assert.Equal(t, []string{"keep:processing"}, r.ProcessingTags)

	unfiltered := recordFromMessage(testMessage("body"), false)
	assert.Empty(t, unfiltered.Tags)
	assert.Nil(t, unfiltered.ProcessingTags)
}

func TestRecordFromMessageTimestamp(t *testing.T) {
	ingested := time.Date(2026, 1, 2, 3, 4, 5, 6_000_000, time.UTC)
	container := time.Date(2025, 6, 7, 8, 9, 10, 11_000_000, time.UTC)

	msg := testMessage("body")
	msg.IngestionTimestamp = ingested.UnixNano()
	msg.ParsingExtra.Timestamp = container.Format(time.RFC3339Nano)

	assert.Equal(t, ingested.UnixMilli(), recordFromMessage(msg, false).TimestampMillis)
	assert.Equal(t, container.UnixMilli(), recordFromMessage(msg, true).TimestampMillis)

	msg.IngestionTimestamp = 0
	before := time.Now().UnixMilli()
	got := recordFromMessage(msg, false).TimestampMillis
	assert.GreaterOrEqual(t, got, before, "a log with no ingestion timestamp is sent with the current time")
	assert.LessOrEqual(t, got, time.Now().UnixMilli())
}

func TestDriverReadsUseContainerTimestamp(t *testing.T) {
	for _, enabled := range []bool{false, true} {
		cfg := configmock.New(t)
		cfg.SetInTest("logs_config.use_container_timestamp", enabled)
		d := NewDriver(DriverOptions{
			Core:      NewFakeCore(FakeCoreConfig{Classes: []SenderClass{Reliable}}),
			Transport: NewFakeTransport(1),
			Config:    cfg,
		})
		assert.Equal(t, enabled, d.useContainerTimestamp)
		assert.Equal(t, enabled, d.Tap().useContainerTimestamp)
	}
}

// countingFlushCore counts Flush calls so a test can distinguish a periodic
// seal from the single one Stop performs.
type countingFlushCore struct {
	Core
	flushes atomic.Int64
}

func (c *countingFlushCore) Flush() (Admission, Progress) {
	c.flushes.Add(1)
	return c.Core.Flush()
}

// TestIngestFlushesOnTimer asserts ingest seals whatever the core holds on a
// timer. The core seals on record count and content size only, so without this
// a partial batch left by a lull waits until shutdown.
func TestIngestFlushesOnTimer(t *testing.T) {
	core := &countingFlushCore{Core: NewFakeCore(FakeCoreConfig{Classes: []SenderClass{Reliable}})}
	transport := NewFakeTransport(1)
	sink := newChannelSink()

	d := NewDriver(DriverOptions{
		Core:            core,
		Transport:       transport,
		Sink:            sink,
		PipelineMonitor: metrics.NewNoopPipelineMonitor("test"),
		ShutdownTimeout: 2 * time.Second,
		BatchWait:       20 * time.Millisecond,
	})
	d.Start()
	defer d.Stop()

	// One record, far short of any size threshold, then nothing further: only a
	// timer can move it.
	d.Offer(testMessage("partial"))

	require.Eventually(t, func() bool { return core.flushes.Load() >= 3 }, 2*time.Second, 10*time.Millisecond,
		"ingest must keep sealing on the timer while the driver runs")
}

// TestBatchWaitDefaults asserts the ticker is always armed, since NewTicker
// panics on a non-positive interval.
func TestBatchWaitDefaults(t *testing.T) {
	core := NewFakeCore(FakeCoreConfig{Classes: []SenderClass{Reliable}})
	d := NewDriver(DriverOptions{Core: core, Transport: NewFakeTransport(1)})
	assert.Positive(t, d.batchWait)
}

func startDriver(t *testing.T, core Core, transport Transport, sink *channelSink, dualShip bool) *Driver {
	t.Helper()
	d := NewDriver(DriverOptions{
		Core:            core,
		Transport:       transport,
		Sink:            sink,
		PipelineMonitor: metrics.NewNoopPipelineMonitor("test"),
		PipelineDepth:   4,
		ShutdownTimeout: 2 * time.Second,
		DualShip:        dualShip,
	})
	d.Start()
	t.Cleanup(d.Stop)
	return d
}

func waitPayloads(t *testing.T, sink *channelSink, n int) []*message.Payload {
	t.Helper()
	var out []*message.Payload
	deadline := time.After(2 * time.Second)
	for len(out) < n {
		select {
		case p := <-sink.ch:
			out = append(out, p)
		case <-deadline:
			t.Fatalf("timed out waiting for %d payloads, got %d", n, len(out))
		}
	}
	return out
}

func TestOfferOrderDurable(t *testing.T) {
	core := NewFakeCore(FakeCoreConfig{Classes: []SenderClass{Reliable}})
	transport := NewFakeTransport(1)
	sink := newChannelSink()
	d := startDriver(t, core, transport, sink, false)

	for _, body := range []string{"one", "two", "three"} {
		d.Offer(testMessage(body))
	}
	payloads := waitPayloads(t, sink, 3)
	got := make([]string, 0, 3)
	for i := range payloads {
		require.Len(t, payloads[i].MessageMetas, 1)
		got = append(got, string(transport.Sent(0)[i]))
	}
	assert.Equal(t, []string{"one", "two", "three"}, got)
}

// openFor takes the dial sender's next poll asks for, reports it open, and
// returns the stream with the effects the open released.
func openFor(t *testing.T, core *FakeCore, sender SenderID) (StreamID, []Effect) {
	t.Helper()
	effects := core.PollSender(sender)
	require.Len(t, effects, 1)
	require.Equal(t, OpenStream, effects[0].Kind)
	assert.Zero(t, effects[0].After, "a sender with work dials at once")
	stream := effects[0].Stream
	core.HandleStreamOpened(sender, stream)
	return stream, core.PollSender(sender)
}

// A stream authenticates only when it opens, so a rotated API key has to reach
// the intake on a new stream. The driver rotates the stream rather than failing
// it, once, and the record offered after the rotation goes out on the new one.
func TestDriverRotatesStreamWhenAPIKeyChanges(t *testing.T) {
	core := NewFakeCore(FakeCoreConfig{Classes: []SenderClass{Reliable}})
	transport := NewFakeTransport(1)
	transport.SetAPIKey("old-key")
	sink := newChannelSink()
	d := startDriver(t, core, transport, sink, false)

	d.Offer(testMessage("before rotation"))
	waitPayloads(t, sink, 1)
	assert.Empty(t, core.Timers(), "a stream whose key is current is left alone")

	transport.SetAPIKey("new-key")
	d.Offer(testMessage("after rotation"))
	waitPayloads(t, sink, 1)

	assert.Equal(t, []TimerCall{{Sender: 0, Stream: 1, Kind: RotateStream}}, core.Timers())
	assert.Equal(t, []string{"old-key", "new-key"}, transport.OpenedKeys())
	sent := transport.Sent(0)
	require.Len(t, sent, 2)
	assert.Equal(t, "after rotation", string(sent[1]))
}

func TestRefuseThenRetry(t *testing.T) {
	core := NewFakeCore(FakeCoreConfig{Classes: []SenderClass{Reliable}, MaxInflight: 1})

	admission, _ := core.PushLog(Record{Body: []byte("first")}, 1, 1, AllSenders(1))
	require.Equal(t, Accepted, admission)
	_, effects := openFor(t, core, 0)
	require.Equal(t, SendBatch, effects[0].Kind)
	batchID := effects[0].BatchID
	effects[0].Batch.Release()

	admission, _ = core.PushLog(Record{Body: []byte("second")}, 2, 2, AllSenders(1))
	require.Equal(t, Refused, admission)

	core.HandleAck(0, effects[0].Stream, batchID, AckOK)
	require.Equal(t, PayloadDurable, pollNotifications(core)[0].Kind)

	admission, progress := core.PushLog(Record{Body: []byte("second")}, 3, 2, AllSenders(1))
	require.Equal(t, Accepted, admission)
	require.Contains(t, progress.Wake, SenderID(0))
}

// A record counts against the unresolved bound until its outcome is drained,
// so the ack that resolves it cannot report the capacity the drain frees.
func TestDrainRestoresUnresolvedCapacity(t *testing.T) {
	core := NewFakeCore(FakeCoreConfig{Classes: []SenderClass{Reliable}, MaxUnresolved: 1})

	admission, _ := core.PushLog(Record{Body: []byte("first")}, 1, 1, AllSenders(1))
	require.Equal(t, Accepted, admission)
	_, effects := openFor(t, core, 0)
	require.Equal(t, SendBatch, effects[0].Kind)
	effects[0].Batch.Release()

	progress := core.HandleAck(0, effects[0].Stream, effects[0].BatchID, AckOK)
	assert.True(t, progress.NotificationsReady)
	assert.False(t, progress.HasCapacity, "the outcome is not drained yet")
	admission, _ = core.PushLog(Record{Body: []byte("second")}, 2, 2, AllSenders(1))
	require.Equal(t, Refused, admission)

	notifications, hasCapacity := core.PollNotifications()
	require.Len(t, notifications, 1)
	assert.True(t, hasCapacity, "draining the outcome frees its record")
	admission, _ = core.PushLog(Record{Body: []byte("second")}, 3, 2, AllSenders(1))
	assert.Equal(t, Accepted, admission)
}

// An offer refused at the unresolved bound has no sender event to wake it:
// the drain that frees the bound has to.
func TestOfferResumesAfterDrainFreesUnresolved(t *testing.T) {
	core := NewFakeCore(FakeCoreConfig{Classes: []SenderClass{Reliable}, MaxUnresolved: 1})
	transport := NewFakeTransport(1)
	sink := newChannelSink()
	d := startDriver(t, core, transport, sink, false)

	bodies := []string{"one", "two", "three", "four"}
	for _, body := range bodies {
		d.Offer(testMessage(body))
	}
	waitPayloads(t, sink, len(bodies))
	sent := make([]string, 0, len(bodies))
	for _, b := range transport.Sent(0) {
		sent = append(sent, string(b))
	}
	assert.Equal(t, bodies, sent)
}

func TestTooLargeSkipsAuditor(t *testing.T) {
	core := NewFakeCore(FakeCoreConfig{Classes: []SenderClass{Reliable}, MaxPayloadBytes: 4})
	transport := NewFakeTransport(1)
	sink := newChannelSink()
	d := startDriver(t, core, transport, sink, false)

	d.Offer(testMessage("toolarge"))
	payloads := waitPayloads(t, sink, 1)
	assert.Empty(t, transport.Sent(0))
	require.Len(t, payloads[0].MessageMetas, 1)
}

// fixedAdmissionCore answers one marker body with a fixed admission and hands
// every other record to the core it wraps.
type fixedAdmissionCore struct {
	Core
	marker    string
	admission Admission
}

func (c *fixedAdmissionCore) PushLog(record Record, nowNanos uint64, metadataID uint64, route Route) (Admission, Progress) {
	if string(record.Body) == c.marker {
		return c.admission, Progress{HasCapacity: true}
	}
	return c.Core.PushLog(record, nowNanos, metadataID, route)
}

// An admission no retry can change must release the record to the auditor and
// let ingest move on. One the driver does not recognize is treated the same,
// because retrying it would spin the ingest goroutine forever.
func TestUnadmittableRecordsReleaseToAuditor(t *testing.T) {
	for _, admission := range []Admission{TooLarge, Empty, Unroutable, Unrouted, Admission(99)} {
		t.Run(admission.String(), func(t *testing.T) {
			counter := metrics.TlmFoldspaceUnadmitted.WithValues(unadmittedReason(admission))
			before := counter.Get()
			core := &fixedAdmissionCore{
				Core:      NewFakeCore(FakeCoreConfig{Classes: []SenderClass{Reliable}}),
				marker:    "unadmittable",
				admission: admission,
			}
			transport := NewFakeTransport(1)
			sink := newChannelSink()
			d := startDriver(t, core, transport, sink, false)

			d.Offer(testMessage("unadmittable"))
			d.Offer(testMessage("after"))

			for _, p := range waitPayloads(t, sink, 2) {
				require.Len(t, p.MessageMetas, 1)
			}
			assert.Equal(t, [][]byte{[]byte("after")}, transport.Sent(0))
			assert.Equal(t, before+1, counter.Get(), "the drop must be counted under its reason")
		})
	}
}

func TestUnadmittedReasonTags(t *testing.T) {
	assert.Equal(t, "too_large", unadmittedReason(TooLarge))
	assert.Equal(t, "empty", unadmittedReason(Empty))
	assert.Equal(t, "unrouted", unadmittedReason(Unrouted))
	assert.Equal(t, "unroutable", unadmittedReason(Unroutable))
	assert.Equal(t, "unknown", unadmittedReason(Admission(99)))
}

func TestEmptyBodyReleasesToAuditor(t *testing.T) {
	core := NewFakeCore(FakeCoreConfig{Classes: []SenderClass{Reliable}})
	transport := NewFakeTransport(1)
	sink := newChannelSink()
	d := startDriver(t, core, transport, sink, false)

	d.Offer(testMessage(""))
	d.Offer(testMessage("after"))

	waitPayloads(t, sink, 2)
	assert.Equal(t, [][]byte{[]byte("after")}, transport.Sent(0))
}

func TestLeaseReleasedOnce(t *testing.T) {
	core := NewFakeCore(FakeCoreConfig{Classes: []SenderClass{Reliable}})
	transport := NewFakeTransport(1)
	sink := newChannelSink()
	d := startDriver(t, core, transport, sink, false)

	d.Offer(testMessage("lease"))
	waitPayloads(t, sink, 1)
	require.Eventually(t, func() bool { return core.ReleasedLeases() == 1 }, time.Second, 10*time.Millisecond)
}

// leaseProbeTransport records how many leases the core has seen released at
// the moment each Send starts.
type leaseProbeTransport struct {
	*FakeTransport
	core *FakeCore

	mu             sync.Mutex
	releasedAtSend []int64
}

func (t *leaseProbeTransport) OpenStream(ctx context.Context, sender SenderID, stream StreamID, encoding string) (Stream, error) {
	s, err := t.FakeTransport.OpenStream(ctx, sender, stream, encoding)
	if err != nil {
		return nil, err
	}
	return &leaseProbeStream{Stream: s, transport: t}, nil
}

type leaseProbeStream struct {
	Stream
	transport *leaseProbeTransport
}

func (s *leaseProbeStream) Send(ctx context.Context, batchID uint32, data []byte) error {
	s.transport.mu.Lock()
	s.transport.releasedAtSend = append(s.transport.releasedAtSend, s.transport.core.ReleasedLeases())
	s.transport.mu.Unlock()
	return s.Stream.Send(ctx, batchID, data)
}

// The sender hands the lease's own bytes to Send, so the lease must stay held
// until Send returns and be released once it has.
func TestLeaseHeldAcrossSend(t *testing.T) {
	core := NewFakeCore(FakeCoreConfig{Classes: []SenderClass{Reliable}})
	transport := &leaseProbeTransport{FakeTransport: NewFakeTransport(1), core: core}
	sink := newChannelSink()
	d := startDriver(t, core, transport, sink, false)

	d.Offer(testMessage("leased"))
	waitPayloads(t, sink, 1)

	assert.Equal(t, [][]byte{[]byte("leased")}, transport.Sent(0))
	transport.mu.Lock()
	assert.Equal(t, []int64{0}, transport.releasedAtSend, "the lease must be held while Send runs")
	transport.mu.Unlock()
	require.Eventually(t, func() bool { return core.ReleasedLeases() == 1 }, time.Second, 10*time.Millisecond)
}

func TestStaleStreamIDDiscarded(t *testing.T) {
	core := NewFakeCore(FakeCoreConfig{Classes: []SenderClass{Reliable}})

	_, progress := core.PushLog(Record{Body: []byte("x")}, 1, 7, AllSenders(1))
	require.Contains(t, progress.Wake, SenderID(0))
	live, effects := openFor(t, core, 0)
	require.Equal(t, SendBatch, effects[0].Kind)
	effects[0].Batch.Release()

	// Stale generation is ignored.
	core.HandleAck(0, live+99, effects[0].BatchID, AckOK)
	assert.Empty(t, pollNotifications(core))

	core.HandleAck(0, live, effects[0].BatchID, AckOK)
	notes := pollNotifications(core)
	require.Len(t, notes, 1)
	assert.Equal(t, PayloadDurable, notes[0].Kind)
	assert.Equal(t, []uint64{7}, notes[0].MetadataIDs)
}

func TestShutdownAbandonResolvesOnce(t *testing.T) {
	core := NewFakeCore(FakeCoreConfig{Classes: []SenderClass{Reliable}, MaxInflight: 8})
	transport := NewFakeTransport(1)
	transport.blockRecv = true
	sink := newChannelSink()
	d := NewDriver(DriverOptions{
		Core:            core,
		Transport:       transport,
		Sink:            sink,
		PipelineMonitor: metrics.NewNoopPipelineMonitor("test"),
		ShutdownTimeout: 50 * time.Millisecond,
	})
	d.Start()
	d.Offer(testMessage("held"))
	require.Eventually(t, func() bool { return len(transport.Sent(0)) == 1 }, time.Second, 10*time.Millisecond)
	d.Stop()

	select {
	case <-sink.ch:
		t.Fatal("abandoned records must not be acked to the auditor")
	default:
	}
	assert.True(t, core.IsDrained())
}

func TestConcurrentIngestPanics(t *testing.T) {
	core := NewFakeCore(FakeCoreConfig{Classes: []SenderClass{Reliable}})
	var panicked atomicBool
	core.WithIngestHeld(func() {
		defer func() {
			if recover() != nil {
				panicked.set()
			}
		}()
		core.HasCapacity()
	})
	assert.True(t, panicked.get())
}

type atomicBool struct {
	mu sync.Mutex
	v  bool
}

func (b *atomicBool) set() {
	b.mu.Lock()
	b.v = true
	b.mu.Unlock()
}
func (b *atomicBool) get() bool {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.v
}

func TestOnePayloadWakesEverySender(t *testing.T) {
	core := NewFakeCore(FakeCoreConfig{Classes: []SenderClass{Reliable, Unreliable}})
	_, progress := core.PushLog(Record{Body: []byte("fan")}, 1, 1, AllSenders(2))
	assert.ElementsMatch(t, []SenderID{0, 1}, progress.Wake)
}

func TestReliableAckResolvesUnreliableDropDoesNot(t *testing.T) {
	core := NewFakeCore(FakeCoreConfig{Classes: []SenderClass{Reliable, Unreliable}})
	_, _ = core.PushLog(Record{Body: []byte("shared")}, 1, 9, AllSenders(2))
	var streams [2]StreamID
	var reliableBatch uint32
	for i := 0; i < 2; i++ {
		var effects []Effect
		streams[i], effects = openFor(t, core, SenderID(i))
		require.Equal(t, SendBatch, effects[0].Kind)
		if i == 0 {
			reliableBatch = effects[0].BatchID
		}
		effects[0].Batch.Release()
	}

	core.Drop(1, streams[1], false)
	assert.Empty(t, pollNotifications(core), "a drop counts, and resolves nothing")
	assert.Equal(t, SenderCounts{DroppedRecords: 1, DroppedBytes: 6}, core.SenderStats(1))

	core.HandleAck(0, streams[0], reliableBatch, AckOK)
	notes := pollNotifications(core)
	require.Len(t, notes, 1)
	assert.Equal(t, PayloadDurable, notes[0].Kind)
	assert.Equal(t, []uint64{9}, notes[0].MetadataIDs)
	assert.Equal(t, SenderCounts{SentRecords: 1, SentBytes: 6}, core.SenderStats(0))
}

// The reliable senders form one set, as the library's reliable-set members do:
// the first one's ack makes the payload durable, and the other still carries it.
func TestReliableSetFirstAckMakesDurable(t *testing.T) {
	core := NewFakeCore(FakeCoreConfig{Classes: []SenderClass{Reliable, Reliable}})
	_, _ = core.PushLog(Record{Body: []byte("set")}, 1, 4, AllSenders(2))

	first, effects := openFor(t, core, 0)
	require.Len(t, effects, 1)
	effects[0].Batch.Release()
	core.HandleAck(0, first, effects[0].BatchID, AckOK)
	notes := pollNotifications(core)
	require.Len(t, notes, 1)
	assert.Equal(t, PayloadDurable, notes[0].Kind)
	assert.Equal(t, []uint64{4}, notes[0].MetadataIDs)

	late, effects := openFor(t, core, 1)
	require.Len(t, effects, 1, "a durable payload is still owed to the member that has not tried it")
	require.Equal(t, SendBatch, effects[0].Kind)
	effects[0].Batch.Release()
	core.HandleAck(1, late, effects[0].BatchID, AckOK)
	assert.Empty(t, pollNotifications(core), "a payload resolves once")
	assert.Equal(t, SenderCounts{SentRecords: 1, SentBytes: 3}, core.SenderStats(1))
}

// One member giving a payload up leaves it to the rest of the set: it is
// abandoned only once every reliable sender on its route has given it up.
func TestReliableSetAbandonsOnlyWhenEveryMemberGivesUp(t *testing.T) {
	t.Run("a healthy member still delivers", func(t *testing.T) {
		core := NewFakeCore(FakeCoreConfig{Classes: []SenderClass{Reliable, Reliable}})
		_, _ = core.PushLog(Record{Body: []byte("kept")}, 1, 5, AllSenders(2))
		dial := core.PollSender(0)
		require.Len(t, dial, 1)
		core.HandleStreamAbandoned(0, dial[0].Stream, errNoCredential.Error())
		assert.Empty(t, pollNotifications(core), "the other member still owes it")
		assert.Equal(t, uint64(1), core.SenderStats(0).DroppedRecords)

		stream, effects := openFor(t, core, 1)
		require.Len(t, effects, 1)
		effects[0].Batch.Release()
		core.HandleAck(1, stream, effects[0].BatchID, AckOK)
		notes := pollNotifications(core)
		require.Len(t, notes, 1)
		assert.Equal(t, PayloadDurable, notes[0].Kind)
		assert.Equal(t, []uint64{5}, notes[0].MetadataIDs)
	})

	t.Run("every member gives up", func(t *testing.T) {
		core := NewFakeCore(FakeCoreConfig{Classes: []SenderClass{Reliable, Reliable}})
		_, _ = core.PushLog(Record{Body: []byte("lost")}, 1, 6, AllSenders(2))
		for sender := SenderID(0); sender < 2; sender++ {
			dial := core.PollSender(sender)
			require.Len(t, dial, 1)
			core.HandleStreamAbandoned(sender, dial[0].Stream, errNoCredential.Error())
		}
		notes := pollNotifications(core)
		require.Len(t, notes, 1)
		assert.Equal(t, PayloadAbandoned, notes[0].Kind)
		assert.Equal(t, []uint64{6}, notes[0].MetadataIDs)
		assert.True(t, core.IsDrained())
	})
}

// A route with no reliable sender carries no promise, so the library makes its
// payload durable at seal.
func TestUnreliableOnlyRouteIsDurableAtSeal(t *testing.T) {
	core := NewFakeCore(FakeCoreConfig{Classes: []SenderClass{Reliable, Unreliable}})
	_, _ = core.PushLog(Record{Body: []byte("extra")}, 1, 7, Route(0).WithSender(1))
	notes := pollNotifications(core)
	require.Len(t, notes, 1)
	assert.Equal(t, PayloadDurable, notes[0].Kind)
	assert.Equal(t, []uint64{7}, notes[0].MetadataIDs)
}

// Dual-ship names sink ownership: the primary destination owns the auditor, so
// this driver must not write it even once its records are durable.
func TestDualShipDoesNotWriteTheSink(t *testing.T) {
	core := NewFakeCore(FakeCoreConfig{Classes: []SenderClass{Reliable}})
	transport := NewFakeTransport(1)
	sink := newChannelSink()
	d := startDriver(t, core, transport, sink, true)

	for _, body := range []string{"one", "two", "three"} {
		d.Offer(testMessage(body))
	}

	// The records reaching the transport is what makes the silent sink meaningful:
	// nothing was written because ownership says so, not because nothing shipped.
	deadline := time.After(2 * time.Second)
	for len(transport.Sent(0)) < 3 {
		select {
		case p := <-sink.ch:
			t.Fatalf("dual-ship must not write the auditor, got %d metas", len(p.MessageMetas))
		case <-deadline:
			t.Fatalf("only %d of 3 records shipped", len(transport.Sent(0)))
		case <-time.After(5 * time.Millisecond):
		}
	}
}

// A full ingest buffer back-pressures the caller. Shedding there would trade a
// delay for a lost log, so there is no configuration in which it is preferable.
func TestOfferWaitsForCapacity(t *testing.T) {
	d := NewDriver(DriverOptions{
		Core:            NewFakeCore(FakeCoreConfig{Classes: []SenderClass{Reliable}, MaxInflight: 1}),
		Transport:       NewFakeTransport(1),
		Sink:            newChannelSink(),
		PipelineMonitor: metrics.NewNoopPipelineMonitor("test"),
		InputSize:       1,
		PipelineDepth:   4,
		ShutdownTimeout: 2 * time.Second,
		DualShip:        true,
	})

	// Ingest is not running, so the buffer is the whole capacity.
	d.Offer(testMessage("first"))

	offered := make(chan struct{})
	go func() {
		d.Offer(testMessage("second"))
		close(offered)
	}()

	select {
	case <-offered:
		t.Fatal("offer must wait for capacity, not discard the record")
	case <-time.After(50 * time.Millisecond):
	}

	<-d.input
	select {
	case <-offered:
	case <-time.After(time.Second):
		t.Fatal("blocked offer did not proceed after capacity freed")
	}
}

// The tap runs before the primary encoder rewrites the message in place, so the
// snapshot must keep the rendered body independently of the message.
func TestTapSnapshotsRenderedBody(t *testing.T) {
	input := make(chan ingestItem, 1)
	tap := &DriverTap{input: input}
	msg := testMessage("body")

	tap.Tap(msg)
	item := <-input

	inner := recordingEncoder{}
	require.NoError(t, inner.Encode(msg, "host"))

	assert.Equal(t, []byte("body"), item.record.Body, "the snapshot must survive the primary encoder")
	assert.Equal(t, []byte("encoded"), msg.GetContent())

	// Dual-ship leaves the metadata behind: the primary destination owns the
	// auditor sink, so there is nothing for this driver to release.
	assert.Nil(t, item.meta)
}

// A full tap buffer means the pipeline is outrunning foldspace. Waiting there
// back-pressures the processor; the alternative would be to lose the log.
func TestTapWaitsForCapacity(t *testing.T) {
	input := make(chan ingestItem, 1)
	tap := &DriverTap{input: input}

	tap.Tap(testMessage("first"))

	tapped := make(chan struct{})
	go func() {
		tap.Tap(testMessage("second"))
		close(tapped)
	}()

	select {
	case <-tapped:
		t.Fatal("the tap must wait for capacity rather than shed")
	case <-time.After(50 * time.Millisecond):
	}

	<-input // free a slot; the blocked Tap now completes
	select {
	case <-tapped:
	case <-time.After(time.Second):
		t.Fatal("blocked Tap did not proceed after capacity freed")
	}
}

type recordingEncoder struct{}

func (recordingEncoder) Encode(msg *message.Message, _ string) error {
	msg.SetEncoded([]byte("encoded"))
	return nil
}

// The sender goroutine performs the sends and is also the only consumer of acks,
// so it must never wait mid-send for an ack: that would be waiting on itself, and
// the records queued behind it would never ship. Nothing in the sender may bound
// outstanding sends below max_inflight_payloads, which is why this sweeps
// pipeline_depth across values both under and over the window rather than
// checking the one that happened to be shipped.
func TestSenderNeverWaitsOnAnAckItOwes(t *testing.T) {
	const inflight = 16
	for _, depth := range []int{1, 2, 4, 8, 16, 32} {
		t.Run(fmt.Sprintf("pipeline_depth=%d", depth), func(t *testing.T) {
			core := NewFakeCore(FakeCoreConfig{Classes: []SenderClass{Reliable}, MaxInflight: inflight})
			transport := NewFakeTransport(1)
			transport.blockRecv = true // no ack ever arrives, so every send stays outstanding
			d := NewDriver(DriverOptions{
				Core:            core,
				Transport:       transport,
				Sink:            newChannelSink(),
				PipelineMonitor: metrics.NewNoopPipelineMonitor("test"),
				InputSize:       inflight * 2,
				PipelineDepth:   depth,
				ShutdownTimeout: 200 * time.Millisecond,
			})
			d.Start()
			t.Cleanup(d.Stop)

			// FakeCore seals one payload per record, so a full window is one offer each.
			for i := 0; i < inflight; i++ {
				d.Offer(testMessage(fmt.Sprintf("record-%d", i)))
			}

			deadline := time.After(3 * time.Second)
			for len(transport.Sent(0)) < inflight {
				select {
				case <-deadline:
					t.Fatalf("only %d of %d payloads reached the transport", len(transport.Sent(0)), inflight)
				case <-time.After(5 * time.Millisecond):
				}
			}
		})
	}
}

// Steady state exercises the interleaving the window test cannot: acks arriving
// while further batches seal. The sender must keep draining effects across many
// windows rather than wedging once the first one fills.
func TestSenderSustainsManyWindows(t *testing.T) {
	const payloads = 64 // four times the default window
	core := NewFakeCore(FakeCoreConfig{Classes: []SenderClass{Reliable}, MaxInflight: 16})
	transport := NewFakeTransport(1)
	d := startDriver(t, core, transport, newChannelSink(), false)

	for i := 0; i < payloads; i++ {
		d.Offer(testMessage(fmt.Sprintf("record-%d", i)))
	}

	deadline := time.After(5 * time.Second)
	for len(transport.Sent(0)) < payloads {
		select {
		case <-deadline:
			t.Fatalf("only %d of %d payloads reached the transport", len(transport.Sent(0)), payloads)
		case <-time.After(5 * time.Millisecond):
		}
	}
}

// A wedged sender loses its queued sends when Stop releases it, and that loss is
// silent: an abandoning drop increments no counter. Stop must therefore deliver
// everything the core accepted.
func TestStopDeliversEverythingAccepted(t *testing.T) {
	const payloads = 32
	core := NewFakeCore(FakeCoreConfig{Classes: []SenderClass{Reliable}, MaxInflight: 16})
	transport := NewFakeTransport(1)
	d := NewDriver(DriverOptions{
		Core:            core,
		Transport:       transport,
		Sink:            newChannelSink(),
		PipelineMonitor: metrics.NewNoopPipelineMonitor("test"),
		InputSize:       payloads,
		PipelineDepth:   4, // below the window, where a self-imposed bound would bind
		ShutdownTimeout: 5 * time.Second,
	})
	d.Start()

	for i := 0; i < payloads; i++ {
		d.Offer(testMessage(fmt.Sprintf("record-%d", i)))
	}
	d.Stop()

	assert.Len(t, transport.Sent(0), payloads, "Stop must not discard accepted records")
}

// An intake that stops granting flow-control window blocks Send, and with it
// the only goroutine that sends for and takes acks for that sender. The send
// deadline must fail the stream so the core opens a fresh one and the sender
// keeps delivering.
func TestSendDeadlineFailsStalledStream(t *testing.T) {
	core := NewFakeCore(FakeCoreConfig{Classes: []SenderClass{Reliable}})
	transport := NewFakeTransport(1)
	transport.stallStreams = 1
	sink := newChannelSink()
	d := NewDriver(DriverOptions{
		Core:            core,
		Transport:       transport,
		Sink:            sink,
		PipelineMonitor: metrics.NewNoopPipelineMonitor("test"),
		SendTimeout:     50 * time.Millisecond,
		ShutdownTimeout: 200 * time.Millisecond,
	})
	d.Start()
	t.Cleanup(d.Stop)

	d.Offer(testMessage("stalled"))
	require.Eventually(t, func() bool { return transport.Opens() >= 2 }, 2*time.Second, 5*time.Millisecond,
		"a send past its deadline must fail the stream")

	d.Offer(testMessage("after"))
	waitPayloads(t, sink, 1)
	assert.Equal(t, [][]byte{[]byte("after")}, transport.Sent(0))
}

// An intake whose transport stays healthy but which never acks fills the
// window, after which nothing more is sent, so neither the send deadline nor
// keepalive has anything to catch. The ack watchdog must fail the stream so
// the core opens a fresh one and the sender keeps delivering.
func TestAckTimeoutFailsMuteStream(t *testing.T) {
	core := NewFakeCore(FakeCoreConfig{Classes: []SenderClass{Reliable}})
	transport := NewFakeTransport(1)
	transport.muteStreams = 1
	sink := newChannelSink()
	d := NewDriver(DriverOptions{
		Core:            core,
		Transport:       transport,
		Sink:            sink,
		PipelineMonitor: metrics.NewNoopPipelineMonitor("test"),
		AckTimeout:      50 * time.Millisecond,
		ShutdownTimeout: 200 * time.Millisecond,
	})
	d.Start()
	t.Cleanup(d.Stop)

	d.Offer(testMessage("unacked"))
	require.Eventually(t, func() bool { return transport.Opens() >= 2 }, 2*time.Second, 5*time.Millisecond,
		"a stream holding an unacked batch past its ack timeout must fail")

	d.Offer(testMessage("after"))
	waitPayloads(t, sink, 1)
	assert.Equal(t, [][]byte{[]byte("unacked"), []byte("after")}, transport.Sent(0))
}

// The watchdog measures whether acks are arriving, not how long any one batch
// takes. An intake that acks slowly but steadily keeps batches outstanding for
// longer than the ack timeout, and its stream must not be failed.
func TestAckTimeoutSparesSlowIntake(t *testing.T) {
	const payloads = 32
	core := NewFakeCore(FakeCoreConfig{Classes: []SenderClass{Reliable}, MaxInflight: payloads})
	transport := NewFakeTransport(1)
	transport.ackDelay = 15 * time.Millisecond // 32 acks span about three ack timeouts
	sink := newChannelSink()
	d := NewDriver(DriverOptions{
		Core:            core,
		Transport:       transport,
		Sink:            sink,
		PipelineMonitor: metrics.NewNoopPipelineMonitor("test"),
		InputSize:       payloads,
		AckTimeout:      150 * time.Millisecond,
		ShutdownTimeout: 2 * time.Second,
	})
	d.Start()
	t.Cleanup(d.Stop)

	for i := 0; i < payloads; i++ {
		d.Offer(testMessage(fmt.Sprintf("record-%d", i)))
	}
	waitPayloads(t, sink, payloads)
	assert.Equal(t, 1, transport.Opens(), "a stream that keeps acking must not be failed")
}

// A dial to an intake that never answers runs until ConnectTimeout, and the
// sender goroutine making it is one Stop waits on. Stop must end the dial
// rather than wait it out.
func TestStopDoesNotWaitOutAnOpen(t *testing.T) {
	core := NewFakeCore(FakeCoreConfig{Classes: []SenderClass{Reliable}})
	transport := NewFakeTransport(1)
	transport.blockOpen = true
	d := NewDriver(DriverOptions{
		Core:            core,
		Transport:       transport,
		Sink:            newChannelSink(),
		PipelineMonitor: metrics.NewNoopPipelineMonitor("test"),
		ConnectTimeout:  time.Minute,
		ShutdownTimeout: 200 * time.Millisecond,
	})
	d.Start()
	d.Offer(testMessage("dials"))
	require.Eventually(t, func() bool { return transport.Dials() == 1 }, time.Second, 5*time.Millisecond,
		"a record must make its sender dial")

	stopped := make(chan struct{})
	go func() {
		d.Stop()
		close(stopped)
	}()
	select {
	case <-stopped:
	case <-time.After(5 * time.Second):
		t.Fatal("Stop waited on an open bounded only by ConnectTimeout")
	}
}

// MRF routing follows destination_sender.go's canSend() gate for the primary
// HTTP path: an MRF sender is reached only when the record is itself
// MRF-allowed and multi_region_failover.enabled/failover_logs are both true.
// Sender 1 is the MRF sender in every case below; sender 0 is not.
func TestMRFRoutingGatedByFailover(t *testing.T) {
	newMRFDriver := func(t *testing.T, cfg pkgconfigmodel.Reader) (*FakeTransport, *Driver) {
		t.Helper()
		core := NewFakeCore(FakeCoreConfig{Classes: []SenderClass{Reliable, Reliable}})
		transport := NewFakeTransport(2)
		d := NewDriver(DriverOptions{
			Core:            core,
			Transport:       transport,
			Sink:            newChannelSink(),
			PipelineMonitor: metrics.NewNoopPipelineMonitor("test"),
			ShutdownTimeout: 2 * time.Second,
			Config:          cfg,
			MRFRoute:        Route(0).WithSender(1),
		})
		d.Start()
		t.Cleanup(d.Stop)
		return transport, d
	}

	t.Run("reaches the MRF sender once failover is active and the record allows it", func(t *testing.T) {
		cfg := configmock.New(t)
		cfg.SetInTest("multi_region_failover.enabled", true)
		cfg.SetInTest("multi_region_failover.failover_logs", true)
		transport, d := newMRFDriver(t, cfg)

		msg := testMessage("mrf")
		msg.ParsingExtra.IsMRFAllow = true
		d.Offer(msg)

		require.Eventually(t, func() bool { return len(transport.Sent(1)) == 1 }, time.Second, 10*time.Millisecond,
			"an MRF-allowed record must reach the MRF sender once failover is active")
	})

	t.Run("does not reach the MRF sender while failover is inactive", func(t *testing.T) {
		cfg := configmock.New(t)
		transport, d := newMRFDriver(t, cfg)

		msg := testMessage("mrf")
		msg.ParsingExtra.IsMRFAllow = true
		d.Offer(msg)

		require.Eventually(t, func() bool { return len(transport.Sent(0)) == 1 }, time.Second, 10*time.Millisecond,
			"the non-MRF sender must still receive the record")
		assert.Empty(t, transport.Sent(1), "the MRF sender must not receive a record while failover is inactive")
	})

	t.Run("does not reach the MRF sender when the record disallows it", func(t *testing.T) {
		cfg := configmock.New(t)
		cfg.SetInTest("multi_region_failover.enabled", true)
		cfg.SetInTest("multi_region_failover.failover_logs", true)
		transport, d := newMRFDriver(t, cfg)

		d.Offer(testMessage("not-mrf-allowed"))

		require.Eventually(t, func() bool { return len(transport.Sent(0)) == 1 }, time.Second, 10*time.Millisecond,
			"the non-MRF sender must still receive the record")
		assert.Empty(t, transport.Sent(1), "the MRF sender must not receive a record the message did not mark MRF-allowed")
	})
}

// A sender holds no stream until it has work, and a record dials only the
// senders it is routed to.
func TestSenderDialsOnlyWithWork(t *testing.T) {
	core := NewFakeCore(FakeCoreConfig{Classes: []SenderClass{Reliable, Reliable}})
	assert.Empty(t, core.PollSender(0), "a sender with no work must not dial")
	assert.Empty(t, core.PollSender(1), "a sender with no work must not dial")

	_, progress := core.PushLog(Record{Body: []byte("one")}, 1, 1, Route(0).WithSender(1))
	assert.Equal(t, []SenderID{1}, progress.Wake)
	assert.Empty(t, core.PollSender(0), "a record must not dial a sender it is not routed to")
	_, effects := openFor(t, core, 1)
	require.Len(t, effects, 1)
	assert.Equal(t, SendBatch, effects[0].Kind)
	effects[0].Batch.Release()
}

// A stream that ends with nothing to carry closes without a failure or a
// redial, and the sender dials at once when it next has work. One that ends
// holding an unacked batch is a failure, redialed after a backoff.
func TestStreamEndClosesIdleAndFailsBusy(t *testing.T) {
	core := NewFakeCore(FakeCoreConfig{Classes: []SenderClass{Reliable}})
	_, _ = core.PushLog(Record{Body: []byte("acked")}, 1, 1, AllSenders(1))
	stream, effects := openFor(t, core, 0)
	effects[0].Batch.Release()
	core.HandleAck(0, stream, effects[0].BatchID, AckOK)

	progress := core.HandleStreamError(0, stream, "reset by proxy")
	assert.Empty(t, progress.Wake)
	assert.Empty(t, core.PollSender(0), "an idle stream that ends must close without a redial")

	_, _ = core.PushLog(Record{Body: []byte("unacked")}, 2, 2, AllSenders(1))
	stream, effects = openFor(t, core, 0)
	effects[0].Batch.Release()

	progress = core.HandleStreamError(0, stream, "reset")
	assert.Equal(t, []SenderID{0}, progress.Wake)
	effects = core.PollSender(0)
	require.Len(t, effects, 2)
	assert.Equal(t, ReportError, effects[0].Kind)
	assert.Equal(t, StreamFailed, effects[0].Err.Kind)
	assert.Equal(t, OpenStream, effects[1].Kind)
	assert.Positive(t, effects[1].After, "a failed stream redials after a backoff")
}

// An intake or proxy that closes an idle stream must not stop the sender: the
// next record dials a new stream and is delivered on it.
func TestDriverRedialsAfterIdleClose(t *testing.T) {
	core := NewFakeCore(FakeCoreConfig{Classes: []SenderClass{Reliable}})
	transport := NewFakeTransport(1)
	sink := newChannelSink()
	d := startDriver(t, core, transport, sink, false)

	d.Offer(testMessage("first"))
	waitPayloads(t, sink, 1)
	transport.EndStreams()
	assert.Never(t, func() bool { return transport.Dials() > 1 }, 100*time.Millisecond, 5*time.Millisecond,
		"an idle stream that ends must not be redialed until there is work")

	d.Offer(testMessage("second"))
	waitPayloads(t, sink, 1)
	assert.Equal(t, [][]byte{[]byte("first"), []byte("second")}, transport.Sent(0))
	assert.Equal(t, 2, transport.Opens())
}

// gatedTransport reports a settable credential state for every sender.
type gatedTransport struct {
	*FakeTransport
	mu              sync.Mutex
	ready, awaiting bool
}

func (g *gatedTransport) CredentialState(SenderID) (bool, bool) {
	g.mu.Lock()
	defer g.mu.Unlock()
	return g.ready, g.awaiting
}

func (g *gatedTransport) set(ready, awaiting bool) {
	g.mu.Lock()
	defer g.mu.Unlock()
	g.ready, g.awaiting = ready, awaiting
}

// streamErrorCore counts the stream errors and abandonments the driver reports.
type streamErrorCore struct {
	Core
	errors    atomic.Int64
	abandoned atomic.Int64
}

func (c *streamErrorCore) HandleStreamError(sender SenderID, stream StreamID, message string) Progress {
	c.errors.Add(1)
	return c.Core.HandleStreamError(sender, stream, message)
}

func (c *streamErrorCore) HandleStreamAbandoned(sender SenderID, stream StreamID, message string) Progress {
	c.abandoned.Add(1)
	return c.Core.HandleStreamAbandoned(sender, stream, message)
}

func shortenCredentialWait(t *testing.T) {
	prev := credentialWaitInterval
	credentialWaitInterval = 5 * time.Millisecond
	t.Cleanup(func() { credentialWaitInterval = prev })
}

// A sender whose delegated-auth key is on its way holds its work without
// dialing or failing, and delivers it once the key arrives.
func TestDialWaitsForDelegatedAuthKey(t *testing.T) {
	shortenCredentialWait(t)
	core := &streamErrorCore{Core: NewFakeCore(FakeCoreConfig{Classes: []SenderClass{Reliable}})}
	transport := &gatedTransport{FakeTransport: NewFakeTransport(1), awaiting: true}
	sink := newChannelSink()
	d := startDriver(t, core, transport, sink, false)

	d.Offer(testMessage("held"))
	assert.Never(t, func() bool { return transport.Dials() > 0 || len(sink.ch) > 0 }, 100*time.Millisecond, 5*time.Millisecond,
		"a sender must not dial before its key is ready")
	assert.Zero(t, core.errors.Load(), "waiting for a key is not a stream failure")
	assert.Zero(t, core.abandoned.Load())

	transport.set(true, false)
	waitPayloads(t, sink, 1)
	assert.Equal(t, [][]byte{[]byte("held")}, transport.Sent(0))
	assert.Zero(t, core.errors.Load())
}

// A sender whose key will never arrive abandons the dial without opening a
// stream: like the HTTP destination, it drops its copies without acknowledging
// them, so nothing reaches the auditor and nothing stays pinned.
func TestDialAbandonsWithoutDelegatedAuthKey(t *testing.T) {
	shortenCredentialWait(t)
	prevStats := senderStatsInterval
	senderStatsInterval = 5 * time.Millisecond
	t.Cleanup(func() { senderStatsInterval = prevStats })
	dropped := metrics.TlmFoldspaceDropped.WithValues()
	before := dropped.Get()
	fake := NewFakeCore(FakeCoreConfig{Classes: []SenderClass{Reliable}})
	core := &streamErrorCore{Core: fake}
	transport := &gatedTransport{FakeTransport: NewFakeTransport(1)}
	sink := newChannelSink()
	d := startDriver(t, core, transport, sink, false)

	d.Offer(testMessage("refused"))
	require.Eventually(t, func() bool { return core.abandoned.Load() > 0 }, 2*time.Second, 5*time.Millisecond)
	require.Eventually(t, fake.IsDrained, 2*time.Second, 5*time.Millisecond,
		"the abandoned record must be released, not held for a dial that cannot succeed")
	assert.Zero(t, core.errors.Load(), "no key coming abandons the dial rather than failing it")
	assert.Zero(t, transport.Dials(), "a sender with no key coming must not dial")
	assert.Empty(t, sink.ch)
	require.Eventually(t, func() bool { return dropped.Get() == before+1 }, 2*time.Second, 5*time.Millisecond,
		"the given-up record is counted dropped")
}

// pollNotifications drains core's notifications, discarding the capacity level.
func pollNotifications(core Core) []Notification {
	notifications, _ := core.PollNotifications()
	return notifications
}
