// Unless explicitly stated otherwise all files in this repository are licensed
// under the Apache License Version 2.0.
// This product includes software developed at Datadog (https://www.datadoghq.com/).
// Copyright 2016-present Datadog, Inc.

package sender

import (
	"testing"
	"testing/synctest"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/DataDog/datadog-agent/comp/logs-library/client"
	"github.com/DataDog/datadog-agent/comp/logs-library/client/http"
	"github.com/DataDog/datadog-agent/comp/logs-library/client/mock"
	"github.com/DataDog/datadog-agent/comp/logs-library/client/tcp"
	"github.com/DataDog/datadog-agent/comp/logs-library/metrics"
	"github.com/DataDog/datadog-agent/comp/logs/agent/config"
	configmock "github.com/DataDog/datadog-agent/pkg/config/mock"
	pkgconfigmodel "github.com/DataDog/datadog-agent/pkg/config/model"
	"github.com/DataDog/datadog-agent/pkg/logs/message"
	"github.com/DataDog/datadog-agent/pkg/logs/sources"
	"github.com/DataDog/datadog-agent/pkg/logs/status/statusinterface"
)

type testAuditor struct {
	output chan *message.Payload
}

func (a *testAuditor) Channel() chan *message.Payload {
	return a.output
}
func (a *testAuditor) Start() {
}
func (a *testAuditor) Stop() {
}
func (a *testAuditor) GetOffset(_ string) string      { return "" }
func (a *testAuditor) GetTailingMode(_ string) string { return "" }

func newMessage(content []byte, source *sources.LogSource, status string) *message.Payload {
	return &message.Payload{
		MessageMetas: []*message.MessageMetadata{&message.NewMessageWithSource(content, status, source, 0).MessageMetadata},
		Encoded:      content,
		Encoding:     "identity",
	}
}

func TestSender(t *testing.T) {
	l := mock.NewMockLogsIntake(t)
	defer l.Close()

	source := sources.NewLogSource("", &config.LogsConfig{})

	input := make(chan *message.Payload, 1)
	auditor := &testAuditor{
		output: make(chan *message.Payload, 1),
	}

	destinationsCtx := client.NewDestinationsContext()
	destinationsCtx.Start()

	destination := tcp.AddrToDestination(l.Addr(), destinationsCtx, statusinterface.NewStatusProviderMock())
	destinationFactory := func(_ string) *client.Destinations {
		return client.NewDestinations([]client.Destination{destination}, nil)
	}

	cfg := configmock.New(t)
	worker := newWorker(cfg, input, auditor, destinationFactory, 0, NewMockServerlessMeta(false), metrics.NewNoopPipelineMonitor(""), "test")
	worker.start()

	expectedMessage := newMessage([]byte("fake line"), source, "")

	// Write to the output should relay the message to the output (after sending it on the wire)
	input <- expectedMessage
	message, ok := <-auditor.output

	assert.True(t, ok)
	assert.Equal(t, message, expectedMessage)

	worker.stop()
	destinationsCtx.Stop()
}

func TestSenderSingleDestination(t *testing.T) {
	cfg := configmock.New(t)
	input := make(chan *message.Payload, 1)
	auditor := &testAuditor{
		output: make(chan *message.Payload, 1),
	}

	respondChan := make(chan int)

	server := http.NewTestServerWithOptions(200, 1, true, respondChan, cfg)

	destinationFactory := func(_ string) *client.Destinations {
		return client.NewDestinations([]client.Destination{server.Destination}, nil)
	}

	worker := newWorker(cfg, input, auditor, destinationFactory, 10, NewMockServerlessMeta(false), metrics.NewNoopPipelineMonitor(""), "test")
	worker.start()

	input <- &message.Payload{}
	input <- &message.Payload{}

	<-respondChan
	<-auditor.output

	<-respondChan
	<-auditor.output

	server.Stop()
	worker.stop()
}

func TestSenderDualReliableDestination(t *testing.T) {
	cfg := configmock.New(t)
	input := make(chan *message.Payload, 1)
	auditor := &testAuditor{
		output: make(chan *message.Payload, 1),
	}

	respondChan1 := make(chan int)
	server1 := http.NewTestServerWithOptions(200, 1, true, respondChan1, cfg)

	respondChan2 := make(chan int)
	server2 := http.NewTestServerWithOptions(200, 1, true, respondChan2, cfg)

	destinationFactory := func(_ string) *client.Destinations {
		return client.NewDestinations([]client.Destination{server1.Destination, server2.Destination}, nil)
	}

	worker := newWorker(cfg, input, auditor, destinationFactory, 10, NewMockServerlessMeta(false), metrics.NewNoopPipelineMonitor(""), "test")
	worker.start()

	input <- &message.Payload{}
	input <- &message.Payload{}

	<-respondChan1
	<-respondChan2
	<-auditor.output
	<-auditor.output

	<-respondChan1
	<-respondChan2
	<-auditor.output
	<-auditor.output

	server1.Stop()
	server2.Stop()
	worker.stop()
}

func TestSenderUnreliableAdditionalDestination(t *testing.T) {
	cfg := configmock.New(t)
	input := make(chan *message.Payload, 1)
	auditor := &testAuditor{
		output: make(chan *message.Payload, 1),
	}

	respondChan1 := make(chan int)
	server1 := http.NewTestServerWithOptions(200, 1, true, respondChan1, cfg)

	respondChan2 := make(chan int)
	server2 := http.NewTestServerWithOptions(200, 1, false, respondChan2, cfg)

	destinationFactory := func(_ string) *client.Destinations {
		return client.NewDestinations([]client.Destination{server1.Destination}, []client.Destination{server2.Destination})
	}

	worker := newWorker(cfg, input, auditor, destinationFactory, 10, NewMockServerlessMeta(false), metrics.NewNoopPipelineMonitor(""), "test")
	worker.start()

	input <- &message.Payload{}
	input <- &message.Payload{}

	<-respondChan1
	<-respondChan2
	<-auditor.output

	<-respondChan1
	<-respondChan2
	<-auditor.output

	server1.Stop()
	server2.Stop()
	worker.stop()
}

func TestSenderUnreliableStopsWhenMainFails(t *testing.T) {
	cfg := configmock.New(t)
	input := make(chan *message.Payload, 1)
	auditor := &testAuditor{
		output: make(chan *message.Payload, 1),
	}

	reliableRespond := make(chan int)
	reliableServer := http.NewTestServerWithOptions(200, 1, true, reliableRespond, cfg)

	unreliableRespond := make(chan int)
	unreliableServer := http.NewTestServerWithOptions(200, 1, false, unreliableRespond, cfg)

	destinationFactory := func(_ string) *client.Destinations {
		return client.NewDestinations([]client.Destination{reliableServer.Destination}, []client.Destination{unreliableServer.Destination})
	}

	worker := newWorker(cfg, input, auditor, destinationFactory, 10, NewMockServerlessMeta(false), metrics.NewNoopPipelineMonitor(""), "test")
	worker.start()

	input <- &message.Payload{}

	<-reliableRespond
	<-unreliableRespond
	<-auditor.output

	reliableServer.ChangeStatus(500)

	input <- &message.Payload{}

	<-reliableRespond   // let it respond 500 once
	<-unreliableRespond // unreliable gets this log line because it hasn't fallen into a retry loop yet.
	<-reliableRespond   // its in a loop now, once we respond 500 a second time we know the sender has marked the endpoint as retrying

	// send another log
	input <- &message.Payload{}

	// reliable still stuck in retry loop - responding 500 over and over again.
	<-reliableRespond

	// unreliable should not be sending since all the reliable endpoints are failing.
	select {
	case <-unreliableRespond:
		assert.Fail(t, "unreliable sender should be waiting for main sender")
	default:
	}

	reliableServer.Stop()
	unreliableServer.Stop()
	worker.stop()
}

func TestSenderReliableContinuseWhenOneFails(t *testing.T) {
	cfg := configmock.New(t)
	input := make(chan *message.Payload, 1)
	auditor := &testAuditor{
		output: make(chan *message.Payload, 1),
	}

	reliableRespond1 := make(chan int)
	reliableServer1 := http.NewTestServerWithOptions(200, 1, true, reliableRespond1, cfg)

	reliableRespond2 := make(chan int)
	reliableServer2 := http.NewTestServerWithOptions(200, 1, false, reliableRespond2, cfg)

	destinationFactory := func(_ string) *client.Destinations {
		return client.NewDestinations([]client.Destination{reliableServer1.Destination, reliableServer2.Destination}, nil)
	}

	worker := newWorker(cfg, input, auditor, destinationFactory, 10, NewMockServerlessMeta(false), metrics.NewNoopPipelineMonitor(""), "test")
	worker.start()

	input <- &message.Payload{}

	<-reliableRespond1
	<-reliableRespond2
	<-auditor.output
	<-auditor.output

	reliableServer1.ChangeStatus(500)

	input <- &message.Payload{}

	<-reliableRespond1 // let it respond 500 once
	<-reliableRespond2 // Second endpoint gets the log line
	<-auditor.output
	<-reliableRespond1 // its in a loop now, once we respond 500 a second time we know the sender has marked the endpoint as retrying

	// send another log
	input <- &message.Payload{}

	// reliable still stuck in retry loop - responding 500 over and over again.
	<-reliableRespond1
	<-reliableRespond2 // Second output gets the line again
	<-auditor.output

	reliableServer1.Stop()
	reliableServer2.Stop()
	worker.stop()
}

func TestSenderPendingDelegatedAuthDoesNotAckWhilePrimaryRetries(t *testing.T) {
	cfg := configmock.New(t)
	input := make(chan *message.Payload, 1)
	auditor := &testAuditor{output: make(chan *message.Payload, 10)}

	primary := http.NewTestServerWithOptions(500, 1, true, nil, cfg)
	pending := http.NewDelegatedAuthPendingTestServer(cfg)

	destinationFactory := func(_ string) *client.Destinations {
		return client.NewDestinations([]client.Destination{primary.Destination, pending.Destination}, nil)
	}
	worker := newWorker(cfg, input, auditor, destinationFactory, 10, NewMockServerlessMeta(false), metrics.NewNoopPipelineMonitor(""), "test")
	worker.start()

	input <- &message.Payload{}

	// The primary keeps failing and the other destination has no credential: nothing was sent,
	// so the auditor must not advance.
	select {
	case <-auditor.output:
		t.Fatal("payload acked although no destination sent it")
	case <-time.After(500 * time.Millisecond):
	}

	primary.ChangeStatus(200)
	select {
	case <-auditor.output:
	case <-time.After(10 * time.Second):
		t.Fatal("payload not acked after the primary recovered")
	}

	primary.Stop()
	pending.Stop()
	worker.stop()
}

func TestSenderReliableWhenOneFailsAndRecovers(t *testing.T) {
	cfg := configmock.New(t)
	input := make(chan *message.Payload, 1)
	auditor := &testAuditor{
		output: make(chan *message.Payload, 1),
	}

	reliableRespond1 := make(chan int)
	reliableServer1 := http.NewTestServerWithOptions(200, 1, true, reliableRespond1, cfg)

	reliableRespond2 := make(chan int)
	reliableServer2 := http.NewTestServerWithOptions(200, 1, false, reliableRespond2, cfg)

	destinationFactory := func(_ string) *client.Destinations {
		return client.NewDestinations([]client.Destination{reliableServer1.Destination, reliableServer2.Destination}, nil)
	}

	worker := newWorker(cfg, input, auditor, destinationFactory, 10, NewMockServerlessMeta(false), metrics.NewNoopPipelineMonitor(""), "test")
	worker.start()

	input <- &message.Payload{}

	<-reliableRespond1
	<-reliableRespond2
	<-auditor.output
	<-auditor.output

	reliableServer1.ChangeStatus(500)

	input <- &message.Payload{}

	<-reliableRespond1 // let it respond 500 once
	<-reliableRespond2 // Second endpoint gets the log line
	<-auditor.output
	<-reliableRespond1 // its in a loop now, once we respond 500 a second time we know the sender has marked the endpoint as retrying

	// send another log
	input <- &message.Payload{}

	// reliable still stuck in retry loop - responding 500 over and over again.
	<-reliableRespond1
	<-reliableRespond2 // Second output gets the line again
	<-auditor.output

	// Recover the first server
	reliableServer1.ChangeStatus(200)

	// Drain any retries
	for {
		if (<-reliableRespond1) == 200 {
			break
		}
	}

	<-auditor.output // get the buffered log line that was stuck

	// Make sure everything is unblocked
	input <- &message.Payload{}

	<-reliableRespond1
	<-reliableRespond2
	<-auditor.output
	<-auditor.output

	reliableServer1.Stop()
	reliableServer2.Stop()
	worker.stop()
}

func TestMRFPayloads(t *testing.T) {
	cfg := configmock.New(t)
	input := make(chan *message.Payload, 1)
	auditor := &testAuditor{
		output: make(chan *message.Payload, 1),
	}

	reliableRespond1 := make(chan int)
	reliableServer1 := http.NewTestServerWithOptions(200, 1, true, reliableRespond1, cfg)

	destinationFactory := func(_ string) *client.Destinations {
		return client.NewDestinations([]client.Destination{reliableServer1.Destination}, nil)
	}

	worker := newWorker(cfg, input, auditor, destinationFactory, 10, NewMockServerlessMeta(false), metrics.NewNoopPipelineMonitor(""), "test")
	worker.start()

	input <- &message.Payload{}
}

// mrfWorkerHarness runs a worker with a main and an MRF reliable destination whose
// input buffers hold a single payload. It must be created inside a synctest bubble.
type mrfWorkerHarness struct {
	input    chan *message.Payload
	mainDest *mockDestination
	mrfDest  *mockDestination
}

func newMRFWorkerHarness(t *testing.T, cfg pkgconfigmodel.Reader) *mrfWorkerHarness {
	h := &mrfWorkerHarness{
		input:    make(chan *message.Payload, 10),
		mainDest: &mockDestination{},
		mrfDest:  &mockDestination{isMRF: true},
	}
	destinationFactory := func(_ string) *client.Destinations {
		return client.NewDestinations([]client.Destination{h.mainDest, h.mrfDest}, nil)
	}
	auditor := &testAuditor{output: make(chan *message.Payload, 10)}
	worker := newWorker(cfg, h.input, auditor, destinationFactory, 1, NewMockServerlessMeta(false), metrics.NewNoopPipelineMonitor(""), "test")
	worker.start()
	synctest.Wait()

	t.Cleanup(func() {
		// Let main recover and drain both destinations so the worker can leave its
		// send loop, then stop it. The mock never closes stopChan itself.
		h.mainDest.isRetrying <- false
		for _, d := range []*mockDestination{h.mainDest, h.mrfDest} {
			go func(in chan *message.Payload) {
				// Drain until DestinationSender.Stop closes the channel.
				for p := range in {
					_ = p
				}
			}(d.input)
			close(d.stopChan)
		}
		worker.stop()
	})
	return h
}

// fillMainAndFailIt sends one main-only payload, which fills main's input buffer,
// then makes main report that it is retrying (e.g. 5xx responses or timeouts).
func (h *mrfWorkerHarness) fillMainAndFailIt(t *testing.T) {
	h.input <- &message.Payload{}
	synctest.Wait()
	require.Len(t, h.mainDest.input, 1, "first payload never filled the main destination buffer")
	h.mainDest.isRetrying <- true
	synctest.Wait()
}

func mrfPayload() *message.Payload {
	return &message.Payload{MessageMetas: []*message.MessageMetadata{{ParsingExtra: message.ParsingExtra{IsMRFAllow: true}}}}
}

// TestSenderBlocksWhenMainRetriesWithInactiveMRFFailover guards against a regression
// where, with multi_region_failover.enabled but no active failover, the worker
// counted the skipped MRF destination as having sent non-MRF payloads. Instead of
// blocking the pipeline while main was retrying, as it does with no MRF destination
// configured, it pushed payloads into main's full buffer and dropped them.
func TestSenderBlocksWhenMainRetriesWithInactiveMRFFailover(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		cfg := configmock.New(t)
		cfg.SetInTest("multi_region_failover.enabled", true)
		cfg.SetInTest("multi_region_failover.failover_logs", false)
		h := newMRFWorkerHarness(t, cfg)
		h.fillMainAndFailIt(t)

		// More non-MRF payloads arrive while main is unhealthy.
		for i := 0; i < 4; i++ {
			h.input <- &message.Payload{}
		}

		// The worker must keep waiting for main and stop consuming its input.
		time.Sleep(time.Second)
		synctest.Wait()
		require.Len(t, h.input, 3, "worker did not block on the main destination while it was retrying")

		// Main recovers: every payload must be delivered, none dropped.
		h.mainDest.isRetrying <- false
		for delivered := 0; delivered < 5; delivered++ {
			select {
			case <-h.mainDest.input:
			case <-time.After(5 * time.Second):
				t.Fatalf("payloads were dropped: only %d of 5 reached the main destination", delivered)
			}
		}

		// Non-MRF payloads must never be forwarded to the MRF destination.
		require.Empty(t, h.mrfDest.input)
	})
}

// TestSenderFailsOverWhileMainIsDownWithMainOnlyPayloadAhead covers an active
// failover with logs_service_allowlist: main-only and MRF payloads share the worker,
// and a main-only payload must not hold the MRF payloads behind it while main is down.
func TestSenderFailsOverWhileMainIsDownWithMainOnlyPayloadAhead(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		cfg := configmock.New(t)
		cfg.SetInTest("multi_region_failover.enabled", true)
		cfg.SetInTest("multi_region_failover.failover_logs", true)
		h := newMRFWorkerHarness(t, cfg)
		h.fillMainAndFailIt(t)

		h.input <- &message.Payload{}
		h.input <- mrfPayload()

		select {
		case p := <-h.mrfDest.input:
			require.True(t, p.IsMRF())
		case <-time.After(5 * time.Second):
			t.Fatal("MRF payload never reached the failover destination while main was down")
		}
	})
}

// TestSenderFailsOverWhenFailoverIsEnabledDuringMainOutage covers Remote Config
// turning failover on while the worker is already waiting for main with a
// main-only payload: the worker must release it and start failing over.
func TestSenderFailsOverWhenFailoverIsEnabledDuringMainOutage(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		cfg := configmock.New(t)
		cfg.SetInTest("multi_region_failover.enabled", true)
		cfg.SetInTest("multi_region_failover.failover_logs", false)
		h := newMRFWorkerHarness(t, cfg)
		h.fillMainAndFailIt(t)

		h.input <- &message.Payload{}
		h.input <- mrfPayload()
		time.Sleep(time.Second)
		synctest.Wait()
		require.Len(t, h.input, 1, "worker should wait for main while failover is off")

		cfg.SetInTest("multi_region_failover.failover_logs", true)

		select {
		case p := <-h.mrfDest.input:
			require.True(t, p.IsMRF())
		case <-time.After(5 * time.Second):
			t.Fatal("MRF payload never reached the failover destination after failover was enabled")
		}
	})
}
