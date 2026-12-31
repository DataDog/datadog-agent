// Unless explicitly stated otherwise all files in this repository are licensed
// under the Apache License Version 2.0.
// This product includes software developed at Datadog (https://www.datadoghq.com/).
// Copyright 2026-present Datadog, Inc.

//go:build test

package aggregator

import (
	"errors"
	"expvar"
	"fmt"
	"sync"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/DataDog/datadog-agent/comp/core"
	"github.com/DataDog/datadog-agent/comp/core/hostname/hostnameimpl"
	filterlistfx "github.com/DataDog/datadog-agent/comp/filterlist/fx-mock"
	eventplatform "github.com/DataDog/datadog-agent/comp/forwarder/eventplatform/def"
	"github.com/DataDog/datadog-agent/pkg/aggregator/sender"
	"github.com/DataDog/datadog-agent/pkg/logs/message"
	"github.com/DataDog/datadog-agent/pkg/util/fxutil"
	"github.com/DataDog/datadog-agent/pkg/util/option"
)

// fakeForwarder accepts up to capacity messages, then reports ErrPipelineFull, like a real pipeline
// whose consumer is slower than the producer. err, when set, is returned instead.
type fakeForwarder struct {
	mu       sync.Mutex
	capacity int
	accepted []*message.Message
	calls    int
	blocking int
	err      error
}

func (f *fakeForwarder) SendEventPlatformEvent(m *message.Message, _ string) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.calls++
	if f.err != nil {
		return f.err
	}
	if len(f.accepted) >= f.capacity {
		return fmt.Errorf("%w: capacity %d", eventplatform.ErrPipelineFull, f.capacity)
	}
	f.accepted = append(f.accepted, m)
	return nil
}

func (f *fakeForwarder) SendEventPlatformEventBlocking(*message.Message, string) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.blocking++
	return nil
}

// drain simulates the intake consuming everything queued so far.
func (f *fakeForwarder) drain() []*message.Message {
	f.mu.Lock()
	defer f.mu.Unlock()
	out := f.accepted
	f.accepted = nil
	return out
}

func (f *fakeForwarder) Purge() map[string][]*message.Message { return nil }

func initSenderWithForwarder(fwd eventplatform.Forwarder) senderWithChans {
	s := initSender(checkID1, "")
	s.sender.eventPlatformForwarder = option.NewPtr[eventplatform.Forwarder](fwd)
	return s
}

func expvarMapValue(m *expvar.Map, key string) int64 {
	if v, ok := m.Get(key).(*expvar.Int); ok {
		return v.Value()
	}
	return 0
}

// The cgo callback finds the try path by type assertion, so checkSender must keep implementing it.
var _ sender.EventPlatformEventTrySender = (*checkSender)(nil)

func TestTryGenResourcesAcceptedGoesToForwarder(t *testing.T) {
	fwd := &fakeForwarder{capacity: 10}
	s := initSenderWithForwarder(fwd)
	events := expvarMapValue(&aggregatorEventPlatformEvents, eventplatform.EventTypeGenResources)

	err := s.sender.TryEventPlatformEvent([]byte("resource"), eventplatform.EventTypeGenResources)

	require.NoError(t, err)
	got := fwd.drain()
	require.Len(t, got, 1)
	assert.Equal(t, []byte("resource"), got[0].GetContent())
	assert.Empty(t, s.eventPlatformEventChan, "genresources must not go through the aggregator loop")
	assert.Zero(t, fwd.blocking, "the try path must never block")
	assert.Equal(t, events+1, expvarMapValue(&aggregatorEventPlatformEvents, eventplatform.EventTypeGenResources))
	s.sender.cyclemetricStats()
	assert.Equal(t, int64(1), s.sender.GetSenderStats().EventPlatformEvents[eventplatform.EventTypeGenResources])
}

func TestTryGenResourcesFullIsReportedNotCountedAsSentOrError(t *testing.T) {
	fwd := &fakeForwarder{capacity: 0}
	s := initSenderWithForwarder(fwd)
	events := expvarMapValue(&aggregatorEventPlatformEvents, eventplatform.EventTypeGenResources)
	errs := expvarMapValue(&aggregatorEventPlatformEventsErrors, eventplatform.EventTypeGenResources)
	full := expvarMapValue(&aggregatorEventPlatformEventsFull, eventplatform.EventTypeGenResources)

	err := s.sender.TryEventPlatformEvent([]byte("resource"), eventplatform.EventTypeGenResources)

	assert.ErrorIs(t, err, eventplatform.ErrPipelineFull)
	assert.Equal(t, events, expvarMapValue(&aggregatorEventPlatformEvents, eventplatform.EventTypeGenResources))
	assert.Equal(t, errs, expvarMapValue(&aggregatorEventPlatformEventsErrors, eventplatform.EventTypeGenResources))
	assert.Equal(t, full+1, expvarMapValue(&aggregatorEventPlatformEventsFull, eventplatform.EventTypeGenResources))
	assert.Empty(t, s.eventPlatformEventChan)
	s.sender.cyclemetricStats()
	assert.Zero(t, s.sender.GetSenderStats().EventPlatformEvents[eventplatform.EventTypeGenResources])
}

func TestTryGenResourcesOtherErrorIsCountedAsError(t *testing.T) {
	fwd := &fakeForwarder{capacity: 10, err: errors.New("unknown eventType=genresources")}
	s := initSenderWithForwarder(fwd)
	errs := expvarMapValue(&aggregatorEventPlatformEventsErrors, eventplatform.EventTypeGenResources)

	err := s.sender.TryEventPlatformEvent([]byte("resource"), eventplatform.EventTypeGenResources)

	require.Error(t, err)
	assert.NotErrorIs(t, err, eventplatform.ErrPipelineFull)
	assert.Equal(t, errs+1, expvarMapValue(&aggregatorEventPlatformEventsErrors, eventplatform.EventTypeGenResources))
}

func TestTryGenResourcesForwarderNotInitialized(t *testing.T) {
	s := initSender(checkID1, "")
	s.sender.eventPlatformForwarder = option.NonePtr[eventplatform.Forwarder]()

	err := s.sender.TryEventPlatformEvent([]byte("resource"), eventplatform.EventTypeGenResources)

	require.Error(t, err)
	assert.NotErrorIs(t, err, eventplatform.ErrPipelineFull, "retrying cannot help without a forwarder")
	assert.Empty(t, s.eventPlatformEventChan)
}

func TestTryOtherEventTypesKeepAggregatorPath(t *testing.T) {
	fwd := &fakeForwarder{capacity: 0}
	s := initSenderWithForwarder(fwd)

	for _, eventType := range []string{"dbm-samples", eventplatform.EventTypeNetworkDevicesMetadata, "genresources-x", "GENRESOURCES", ""} {
		require.NoError(t, s.sender.TryEventPlatformEvent([]byte("raw"), eventType))
		got := <-s.eventPlatformEventChan
		assert.Equal(t, eventType, got.eventType)
	}
	assert.Zero(t, fwd.calls)
}

func TestTryGenResourcesWithoutForwarderKeepsAggregatorPath(t *testing.T) {
	s := initSender(checkID1, "")

	require.NoError(t, s.sender.TryEventPlatformEvent([]byte("resource"), eventplatform.EventTypeGenResources))

	got := <-s.eventPlatformEventChan
	assert.Equal(t, eventplatform.EventTypeGenResources, got.eventType)
}

// EventPlatformEvent (Go checks, old Python base) is unchanged: genresources still go through the aggregator loop.
func TestEventPlatformEventUnchangedForGenResources(t *testing.T) {
	fwd := &fakeForwarder{capacity: 10}
	s := initSenderWithForwarder(fwd)

	s.sender.EventPlatformEvent([]byte("resource"), eventplatform.EventTypeGenResources)

	got := <-s.eventPlatformEventChan
	assert.Equal(t, eventplatform.EventTypeGenResources, got.eventType)
	assert.Zero(t, fwd.calls)
}

// User story: a check sends a snapshot much larger than the pipeline while the intake drains slowly.
// Retrying on ErrPipelineFull delivers every record, in order, with nothing dropped.
func TestTryGenResourcesRetryLoopDeliversWholeSnapshot(t *testing.T) {
	const records, capacity = 5000, 100
	fwd := &fakeForwarder{capacity: capacity}
	s := initSenderWithForwarder(fwd)

	var delivered []*message.Message
	fullResponses := 0
	for i := 0; i < records; i++ {
		payload := []byte(fmt.Sprintf("record-%d", i))
		for {
			err := s.sender.TryEventPlatformEvent(payload, eventplatform.EventTypeGenResources)
			if err == nil {
				break
			}
			require.ErrorIs(t, err, eventplatform.ErrPipelineFull)
			fullResponses++
			delivered = append(delivered, fwd.drain()...) // the "sleep" in the check: the intake catches up
		}
	}
	delivered = append(delivered, fwd.drain()...)

	require.Len(t, delivered, records)
	for i, m := range delivered {
		require.Equal(t, fmt.Sprintf("record-%d", i), string(m.GetContent()))
	}
	assert.Equal(t, records/capacity-1, fullResponses)
}

// Senders made by the demultiplexer get the forwarder, so the try path reaches it.
func TestDemuxSendersTryGenResourcesReachForwarder(t *testing.T) {
	deps := fxutil.Test[SenderTestDeps](t, core.MockBundle(), hostnameimpl.MockModule(), filterlistfx.MockModule())
	demux := testDemux(deps.Log, deps.Hostname, deps.FilterList)

	checkSender, err := demux.GetSender(checkID1)
	require.NoError(t, err)
	defaultSender, err := demux.GetDefaultSender()
	require.NoError(t, err)

	require.NoError(t, checkSender.(sender.EventPlatformEventTrySender).TryEventPlatformEvent([]byte("a"), eventplatform.EventTypeGenResources))
	require.NoError(t, defaultSender.(sender.EventPlatformEventTrySender).TryEventPlatformEvent([]byte("b"), eventplatform.EventTypeGenResources))

	// No aggregator loop is running, so the records must already be in the forwarder.
	got := demux.aggregator.GetEventPlatformEvents()[eventplatform.EventTypeGenResources]
	require.Len(t, got, 2)
	assert.Equal(t, []byte("a"), got[0].GetContent())
	assert.Equal(t, []byte("b"), got[1].GetContent())
}
