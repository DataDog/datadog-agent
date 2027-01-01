// Unless explicitly stated otherwise all files in this repository are licensed
// under the Apache License Version 2.0.
// This product includes software developed at Datadog (https://www.datadoghq.com/).
// Copyright 2016-present Datadog, Inc.

//go:build test

package defaultforwarderimpl

import (
	"net/http"
	"slices"
	"testing"
	"testing/synctest"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/DataDog/datadog-agent/comp/core/config"
	log "github.com/DataDog/datadog-agent/comp/core/log/def"
	logmock "github.com/DataDog/datadog-agent/comp/core/log/mock"
	secretsmock "github.com/DataDog/datadog-agent/comp/core/secrets/mock"
	"github.com/DataDog/datadog-agent/comp/forwarder/defaultforwarder/internal/retry"
	"github.com/DataDog/datadog-agent/comp/forwarder/defaultforwarder/transaction"
	mock "github.com/DataDog/datadog-agent/pkg/config/mock"
	pkgconfigmodel "github.com/DataDog/datadog-agent/pkg/config/model"
)

func TestNewDomainForwarder(t *testing.T) {
	mockConfig := mock.New(t)
	log := logmock.New(t)
	forwarder := newDomainForwarderForTest(t, mockConfig, log, 120*time.Second, false)

	assert.NotNil(t, forwarder)
	assert.Equal(t, 1, forwarder.concurrency.numWorkers())
	assert.Equal(t, 120*time.Second, forwarder.connectionResetInterval)
	assert.Equal(t, Stopped, forwarder.State())
	assert.Nil(t, forwarder.highPrio)
	assert.Nil(t, forwarder.lowPrio)
	assert.Nil(t, forwarder.requeuedTransaction)
	assert.Nil(t, forwarder.stopRetry)
	assert.Nil(t, forwarder.stopConnectionReset)
	assert.Len(t, forwarder.workers, 0)
	requireLenForwarderRetryQueue(t, forwarder, 0)
	assert.NotNil(t, forwarder.blockedList, 0)
}

func TestDomainForwarderStart(t *testing.T) {
	mockConfig := mock.New(t)
	log := logmock.New(t)
	forwarder := newDomainForwarderForTest(t, mockConfig, log, 0, false)
	err := forwarder.Start()

	assert.NoError(t, err)
	requireLenForwarderRetryQueue(t, forwarder, 0)
	require.Len(t, forwarder.workers, 1)
	assert.Equal(t, Started, forwarder.State())
	assert.NotNil(t, forwarder.highPrio)
	assert.NotNil(t, forwarder.lowPrio)
	assert.NotNil(t, forwarder.requeuedTransaction)
	assert.NotNil(t, forwarder.stopRetry)
	assert.NotNil(t, forwarder.stopConnectionReset)

	assert.NotNil(t, forwarder.Start())

	forwarder.Stop(false)
}

func TestDomainForwarderSemaphorePerPolicy(t *testing.T) {
	newForwarder := func(t *testing.T, concurrency concurrencyDomain) *domainForwarder {
		mockConfig := mock.New(t)
		log := logmock.New(t)
		retryQueue := retry.NewTransactionRetryQueue(nil, 2, 0, retry.NewTransactionRetryQueueTelemetry("domain"), retry.NewPointCountTelemetryMock())
		return newDomainForwarder(mockConfig, log, secretsmock.New(t), "test", false, false, retryQueue, concurrency, 0, retry.NewPointCountTelemetry("domain"), nil)
	}

	t.Run("static gives each worker its own semaphore", func(t *testing.T) {
		forwarder := newForwarder(t, newTestConcurrencyDomain(3, 1))
		require.NoError(t, forwarder.Start())
		defer forwarder.Stop(false)

		require.Len(t, forwarder.workers, 3)
		distinct := map[weightedSemaphore]struct{}{}
		for _, w := range forwarder.workers {
			distinct[w.maxConcurrentRequests] = struct{}{}
		}
		assert.Len(t, distinct, 3)
		assert.IsType(t, &http.Transport{}, forwarder.Client.GetClient().Transport)
	})

	t.Run("dynamic shares one semaphore between workers", func(t *testing.T) {
		concurrency := newTestDynamicConcurrencyDomain(t, 3, 5)
		forwarder := newForwarder(t, concurrency)
		require.NoError(t, forwarder.Start())
		defer forwarder.Stop(false)

		require.Len(t, forwarder.workers, 3)
		for _, w := range forwarder.workers {
			assert.Same(t, concurrency.sem, w.maxConcurrentRequests)
		}
		assert.IsType(t, &backoffSignalTransport{}, forwarder.Client.GetClient().Transport)
	})
}

func TestDomainForwarderInit(t *testing.T) {
	mockConfig := mock.New(t)
	log := logmock.New(t)
	forwarder := newDomainForwarderForTest(t, mockConfig, log, 0, false)
	forwarder.init()
	assert.Len(t, forwarder.workers, 0)
	requireLenForwarderRetryQueue(t, forwarder, 0)
}

func TestDomainForwarderStop(t *testing.T) {
	mockConfig := mock.New(t)
	log := logmock.New(t)
	forwarder := newDomainForwarderForTest(t, mockConfig, log, 0, false)
	forwarder.Stop(false) // this should be a noop
	forwarder.Start()
	assert.Equal(t, Started, forwarder.State())
	forwarder.Stop(false)
	assert.Len(t, forwarder.workers, 0)
	requireLenForwarderRetryQueue(t, forwarder, 0)
	assert.Equal(t, Stopped, forwarder.State())
}

func TestDomainForwarderStop_WithConnectionReset(t *testing.T) {
	mockConfig := mock.New(t)
	log := logmock.New(t)
	forwarder := newDomainForwarderForTest(t, mockConfig, log, 120*time.Second, false)
	forwarder.Stop(false) // this should be a noop
	forwarder.Start()
	assert.Equal(t, Started, forwarder.State())
	forwarder.Stop(false)
	assert.Len(t, forwarder.workers, 0)
	requireLenForwarderRetryQueue(t, forwarder, 0)
	assert.Equal(t, Stopped, forwarder.State())
}

func TestDomainForwarderSendHTTPTransactions(t *testing.T) {
	mockConfig := mock.New(t)
	log := logmock.New(t)
	forwarder := newDomainForwarderForTest(t, mockConfig, log, 0, false)
	tr := newTestHTTPTransactionWithPayloadSize("http://intake", 1)

	// fw is stopped, we should get an error
	forwarder.sendHTTPTransactions(tr)

	defer forwarder.Stop(false)
	forwarder.Start()
	// Stopping the worker for the TestRequeueTransaction
	forwarder.workers[0].Stop(false)

	forwarder.sendHTTPTransactions(tr)
	transactionToProcess := <-forwarder.highPrio
	assert.Equal(t, tr, transactionToProcess)

	// Reset `forwarder.workers` otherwise `defer forwarder.Stop(false)` will timeout.
	forwarder.workers = nil
}

func TestDomainForwarderHAPreFailover(t *testing.T) {
	synctest.Test(t, syncTestDomainForwarderHAPreFailover)
}

func syncTestDomainForwarderHAPreFailover(t *testing.T) {
	mockConfig := mock.New(t)
	mockConfig.SetInTest("multi_region_failover.enabled", true)
	mockConfig.SetInTest("multi_region_failover.failover_metrics", false)
	mockConfig.SetInTest("multi_region_failover.apikey", "foo")
	mockConfig.SetInTest("multi_region_failover.site", "bar.ddhq.com")

	log := logmock.New(t)
	// HA forwarder
	forwarder := newDomainForwarderForTest(t, mockConfig, log, 0, true)
	trSeries := newTestTransactionWithKind(transaction.Series)
	trMeta := newTestTransactionWithKind(transaction.Metadata)

	// fw is stopped, we should get an error
	forwarder.sendHTTPTransactions(trMeta)
	forwarder.sendHTTPTransactions(trSeries)

	defer forwarder.Stop(false)
	forwarder.Start()

	// Stopping the worker
	forwarder.workers[0].Stop(false)

	forwarder.sendHTTPTransactions(trMeta)
	transactionToProcess := <-forwarder.highPrio
	assert.Equal(t, trMeta, transactionToProcess)

	// haven't failed over, so transaction should be dropped and not queued
	forwarder.sendHTTPTransactions(trSeries)
	timedOut := false
	select {
	case <-forwarder.highPrio:
		// should not happen
	case <-time.After(time.Second):
		timedOut = true
	}
	assert.Equal(t, timedOut, true)

	// Reset `forwarder.workers` otherwise `defer forwarder.Stop(false)` will timeout.
	forwarder.workers = nil
}

func TestDomainForwarderHAFailover(t *testing.T) {
	mockConfig := mock.New(t)
	mockConfig.SetInTest("multi_region_failover.enabled", true)
	mockConfig.SetInTest("multi_region_failover.failover_metrics", true)
	mockConfig.SetInTest("multi_region_failover.apikey", "foo")
	mockConfig.SetInTest("multi_region_failover.site", "bar.ddhq.com")

	log := logmock.New(t)
	// HA forwarder
	forwarder := newDomainForwarderForTest(t, mockConfig, log, 0, true)
	trSeries := newTestTransactionWithKind(transaction.Series)
	trMeta := newTestTransactionWithKind(transaction.Metadata)

	// fw is stopped, we should get an error
	forwarder.sendHTTPTransactions(trMeta)
	forwarder.sendHTTPTransactions(trSeries)

	defer forwarder.Stop(false)
	forwarder.Start()

	// Stopping the worker
	forwarder.workers[0].Stop(false)

	forwarder.sendHTTPTransactions(trMeta)
	transactionToProcess := <-forwarder.highPrio
	assert.Equal(t, trMeta, transactionToProcess)

	// haven't failed over, so transaction should be dropped and not queued
	forwarder.sendHTTPTransactions(trSeries)
	timedOut := false
	select {
	case transactionToProcess = <-forwarder.highPrio:
		// should not happen
	case <-time.After(time.Second):
		timedOut = true
	}
	assert.Equal(t, timedOut, false)
	assert.Equal(t, trSeries, transactionToProcess)

	// Reset `forwarder.workers` otherwise `defer forwarder.Stop(false)` will timeout.
	forwarder.workers = nil
}

func TestDomainForwarderMRFServiceChecks(t *testing.T) {
	boolPtr := func(b bool) *bool { return &b }

	tests := []struct {
		name                  string
		mrfEnabled            bool
		failoverMetrics       bool
		failoverServiceChecks *bool
		wantSeries            bool
		wantCheckRuns         bool
		wantServiceChecks     bool
		wantEvents            bool
		wantMetadata          bool
		wantState             uint32
	}{
		{
			name:                  "MRF disabled drops all non-metadata even when flags are true",
			mrfEnabled:            false,
			failoverMetrics:       true,
			failoverServiceChecks: boolPtr(true),
			wantMetadata:          true,
			wantState:             Disabled,
		},
		{
			name:            "metrics false and service checks unset drops check runs",
			mrfEnabled:      true,
			failoverMetrics: false,
			wantMetadata:    true,
			wantState:       Disabled,
		},
		{
			name:              "metrics true and service checks unset preserves existing behavior",
			mrfEnabled:        true,
			failoverMetrics:   true,
			wantSeries:        true,
			wantCheckRuns:     true,
			wantServiceChecks: true,
			wantEvents:        true,
			wantMetadata:      true,
			wantState:         Started,
		},
		{
			name:                  "metrics true and service checks false drops check runs only",
			mrfEnabled:            true,
			failoverMetrics:       true,
			failoverServiceChecks: boolPtr(false),
			wantSeries:            true,
			wantCheckRuns:         false,
			wantServiceChecks:     false,
			wantEvents:            true,
			wantMetadata:          true,
			wantState:             Started,
		},
		{
			name:                  "metrics false and service checks true forwards check runs only",
			mrfEnabled:            true,
			failoverMetrics:       false,
			failoverServiceChecks: boolPtr(true),
			wantSeries:            false,
			wantCheckRuns:         true,
			wantServiceChecks:     true,
			wantEvents:            false,
			wantMetadata:          true,
			wantState:             Started,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			mockConfig := mock.New(t)
			mockConfig.Set("multi_region_failover.enabled", tt.mrfEnabled, pkgconfigmodel.SourceFile)
			mockConfig.Set("multi_region_failover.failover_metrics", tt.failoverMetrics, pkgconfigmodel.SourceFile)
			if tt.failoverServiceChecks != nil {
				mockConfig.Set("multi_region_failover.failover_service_checks", *tt.failoverServiceChecks, pkgconfigmodel.SourceFile)
			}

			log := logmock.New(t)
			forwarder := newDomainForwarderForTest(t, mockConfig, log, 0, true)
			defer forwarder.Stop(false)
			forwarder.Start()
			forwarder.workers[0].Stop(false)
			defer func() { forwarder.workers = nil }()

			assert.Equal(t, tt.wantSeries, forwarder.shouldSendHTTPTransaction(newTestTransactionWithKindDomainForwarder(transaction.Series)))
			assert.Equal(t, tt.wantCheckRuns, forwarder.shouldSendHTTPTransaction(newTestTransactionWithKindDomainForwarder(transaction.CheckRuns)))
			assert.Equal(t, tt.wantServiceChecks, forwarder.shouldSendHTTPTransaction(newTestTransactionWithKindDomainForwarder(transaction.ServiceChecks)))
			assert.Equal(t, tt.wantEvents, forwarder.shouldSendHTTPTransaction(newTestTransactionWithKindDomainForwarder(transaction.Events)))
			assert.Equal(t, tt.wantMetadata, forwarder.shouldSendHTTPTransaction(newTestTransactionWithKindDomainForwarder(transaction.Metadata)))
			assert.Equal(t, tt.wantState, forwarder.State())
		})
	}
}

func TestDomainForwarderMRFServiceChecksDynamicToggle(t *testing.T) {
	mockConfig := mock.New(t)
	mockConfig.Set("multi_region_failover.enabled", true, pkgconfigmodel.SourceFile)
	mockConfig.Set("multi_region_failover.failover_metrics", true, pkgconfigmodel.SourceRC)
	mockConfig.Set("multi_region_failover.failover_service_checks", false, pkgconfigmodel.SourceRC)

	log := logmock.New(t)
	forwarder := newDomainForwarderForTest(t, mockConfig, log, 0, true)
	defer forwarder.Stop(false)
	forwarder.Start()
	forwarder.workers[0].Stop(false)
	defer func() { forwarder.workers = nil }()

	trCheckRun := newTestTransactionWithKindDomainForwarder(transaction.CheckRuns)
	trSeries := newTestTransactionWithKindDomainForwarder(transaction.Series)

	// Service checks disabled via RC while metrics are active.
	assert.False(t, forwarder.shouldSendHTTPTransaction(trCheckRun))
	assert.True(t, forwarder.shouldSendHTTPTransaction(trSeries))
	assert.Equal(t, Started, forwarder.State())

	// Unsetting RC override falls back to failover_metrics (true).
	mockConfig.UnsetForSource("multi_region_failover.failover_service_checks", pkgconfigmodel.SourceRC)
	assert.True(t, forwarder.shouldSendHTTPTransaction(trCheckRun))

	// Disabling metrics disables the forwarder; enabling service checks alone re-enables it.
	mockConfig.Set("multi_region_failover.failover_metrics", false, pkgconfigmodel.SourceRC)
	assert.False(t, forwarder.shouldSendHTTPTransaction(trCheckRun))
	assert.Equal(t, Disabled, forwarder.State())

	mockConfig.Set("multi_region_failover.failover_service_checks", true, pkgconfigmodel.SourceRC)
	assert.True(t, forwarder.shouldSendHTTPTransaction(trCheckRun))
	assert.Equal(t, Started, forwarder.State())
	assert.False(t, forwarder.shouldSendHTTPTransaction(trSeries))
	assert.Equal(t, Started, forwarder.State())
}

func TestRequeueTransaction(t *testing.T) {
	mockConfig := mock.New(t)
	log := logmock.New(t)
	forwarder := newDomainForwarderForTest(t, mockConfig, log, 0, false)
	tr := transaction.NewHTTPTransaction()
	requireLenForwarderRetryQueue(t, forwarder, 0)
	forwarder.requeueTransaction(tr)
	requireLenForwarderRetryQueue(t, forwarder, 1)
}

func TestRetryTransactions(t *testing.T) {
	mockConfig := mock.New(t)
	log := logmock.New(t)
	forwarder := newDomainForwarderForTest(t, mockConfig, log, 0, false)
	forwarder.init()

	// Default value should be 0
	assert.Equal(t, int64(0), transaction.TransactionsDropped.Value())

	payload := transaction.NewBytesPayloadWithoutMetaData([]byte{1})
	t1 := transaction.NewHTTPTransaction()
	t1.Domain = "domain/"
	t1.Endpoint.Name = "test1"
	t1.Endpoint.Route = "test1"
	t1.Payload = payload
	t2 := transaction.NewHTTPTransaction()
	t2.Domain = "domain/"
	t2.Endpoint.Name = "test2"
	t2.Endpoint.Route = "test2"
	t2.Payload = payload

	// Create blocks
	forwarder.blockedList.recover(t1.GetTarget(), time.Now())
	forwarder.blockedList.recover(t2.GetTarget(), time.Now())

	forwarder.blockedList.errorPerEndpoint[t1.GetTarget()].until = time.Now().Add(-1 * time.Hour)
	forwarder.blockedList.errorPerEndpoint[t2.GetTarget()].until = time.Now().Add(1 * time.Hour)
	forwarder.blockedList.errorPerEndpoint[t2.GetTarget()].state = blocked

	forwarder.requeueTransaction(t2)
	forwarder.requeueTransaction(t2) // this second one should be dropped
	forwarder.requeueTransaction(t1) // the queue should be sorted
	forwarder.retryTransactions(time.Now())
	requireLenForwarderRetryQueue(t, forwarder, 1)
	assert.Len(t, forwarder.lowPrio, 1)
	assert.Equal(t, int64(1), transaction.TransactionsDropped.Value())
}

func TestForwarderRetry(t *testing.T) {
	mockConfig := mock.New(t)
	log := logmock.New(t)
	forwarder := newDomainForwarderForTest(t, mockConfig, log, 0, false)
	// init without Start: no worker drains lowPrio or re-checks the block list.
	forwarder.init()

	ready := newTestHTTPTransactionWithPayloadSize("http://ready", 1)
	notReady := newTestHTTPTransactionWithPayloadSize("http://blocked", 1)

	forwarder.blockedList.close(notReady.GetTarget(), time.Now())
	forwarder.blockedList.errorPerEndpoint[notReady.GetTarget()].until = time.Now().Add(1 * time.Hour)
	forwarder.blockedList.errorPerEndpoint[notReady.GetTarget()].state = blocked

	forwarder.requeueTransaction(ready)
	forwarder.requeueTransaction(notReady)
	requireLenForwarderRetryQueue(t, forwarder, 2)

	forwarder.retryTransactions(time.Now())

	require.Len(t, forwarder.lowPrio, 1, "only the transaction for the unblocked endpoint is retried")
	assert.Same(t, ready, <-forwarder.lowPrio)
	trs, err := forwarder.retryQueue.ExtractTransactions()
	require.NoError(t, err)
	require.Len(t, trs, 1)
	assert.Same(t, notReady, trs[0])
}

func TestForwarderRetryLifo(t *testing.T) {
	mockConfig := mock.New(t)
	log := logmock.New(t)
	forwarder := newDomainForwarderForTest(t, mockConfig, log, 0, false)
	forwarder.init()

	transaction1 := newTestHTTPTransactionWithPayloadSize("http://intake", 1)
	transaction1.CreatedAt = time.Now()
	transaction2 := newTestHTTPTransactionWithPayloadSize("http://intake", 1)
	transaction2.CreatedAt = time.Now().Add(1 * time.Minute)

	forwarder.requeueTransaction(transaction1)
	forwarder.requeueTransaction(transaction2)

	forwarder.retryTransactions(time.Now())

	firstOut := <-forwarder.lowPrio
	assert.Same(t, transaction2, firstOut)

	secondOut := <-forwarder.lowPrio
	assert.Same(t, transaction1, secondOut)

	requireLenForwarderRetryQueue(t, forwarder, 0)
}

func TestForwarderRetryLimitQueue(t *testing.T) {
	mockConfig := mock.New(t)
	log := logmock.New(t)
	forwarder := newDomainForwarderForTest(t, mockConfig, log, 0, false)
	forwarder.init()

	var transactions []*transaction.HTTPTransaction
	for _, v := range []time.Time{time.Now(), time.Now().Add(1 * time.Minute), time.Now().Add(2 * time.Minute)} {
		tr := newTestHTTPTransactionWithPayloadSize("http://blocked", 1)
		tr.CreatedAt = v
		forwarder.requeueTransaction(tr)
		transactions = append(transactions, tr)
	}
	forwarder.blockedList.close(transactions[0].GetTarget(), time.Now())
	forwarder.blockedList.errorPerEndpoint[transactions[0].GetTarget()].until = time.Now().Add(1 * time.Minute)

	forwarder.retryTransactions(time.Now())

	require.Len(t, forwarder.highPrio, 0)
	require.Len(t, forwarder.lowPrio, 0)
	trs, err := forwarder.retryQueue.ExtractTransactions()
	require.NoError(t, err)
	require.Len(t, trs, 2)

	// assert that the oldest transaction was dropped (transactions[0] has time=Now)
	assert.Same(t, transactions[2], trs[0])
	assert.Same(t, transactions[1], trs[1])
}

func TestDomainForwarderRetryQueueAllPayloadsMaxSize(t *testing.T) {
	oldFlushInterval := flushInterval
	defer func() { flushInterval = oldFlushInterval }()
	flushInterval = 1 * time.Minute

	telemetry := retry.NewTransactionRetryQueueTelemetry("domain")
	transactionRetryQueue := retry.NewTransactionRetryQueue(
		nil,
		1+2,
		0,
		telemetry,
		retry.NewPointCountTelemetryMock())
	mockConfig := mock.New(t)
	log := logmock.New(t)
	secrets := secretsmock.New(t)
	forwarder := newDomainForwarder(mockConfig, log, secrets, "test", false, false, transactionRetryQueue, newTestConcurrencyDomain(0, 1), 10, retry.NewPointCountTelemetry("domain"), nil)
	defer forwarder.Stop(true)
	forwarder.Start()

	var target string
	for _, payloadSize := range []int{4, 3, 2, 1} {
		tr := newTestHTTPTransactionWithPayloadSize("http://blocked", payloadSize)
		tr.CreatedAt = time.Now().Add(time.Duration(-payloadSize) * time.Second)
		target = tr.GetTarget()
		transactionRetryQueue.Add(tr)
	}
	forwarder.blockedList.close(target, time.Now())
	forwarder.blockedList.errorPerEndpoint[target].until = time.Now().Add(1 * time.Minute)

	forwarder.retryTransactions(time.Now())

	trs, err := transactionRetryQueue.ExtractTransactions()
	require.NoError(t, err)
	require.Len(t, trs, 2)
	require.Equal(t, 1, trs[0].GetPayloadSize())
	require.Equal(t, 2, trs[1].GetPayloadSize())
}

func TestDomainForwarderInitConfigs(t *testing.T) {
	// Test default values
	mockConfig := mock.New(t)
	log := logmock.New(t)
	forwarder := newDomainForwarderForTest(t, mockConfig, log, 0, false)
	forwarder.init()
	assert.Equal(t, 100, cap(forwarder.highPrio))
	assert.Equal(t, 100, cap(forwarder.lowPrio))
	assert.Equal(t, 100, cap(forwarder.requeuedTransaction))

	// Test custom values
	datadogYaml := `
forwarder_high_prio_buffer_size: 1100
forwarder_low_prio_buffer_size: 1200
forwarder_requeue_buffer_size: 1300
`
	mockConfig = mock.NewFromYAML(t, datadogYaml)

	forwarder = newDomainForwarderForTest(t, mockConfig, log, 0, false)
	forwarder.init()
	assert.Equal(t, 1100, cap(forwarder.highPrio))
	assert.Equal(t, 1200, cap(forwarder.lowPrio))
	assert.Equal(t, 1300, cap(forwarder.requeuedTransaction))
}

// mockDiskStorage is a TransactionDiskStorage implementation used in tests that
// captures every transaction passed to Store without performing any I/O.
type mockDiskStorage struct {
	allStored []transaction.Transaction
}

func (m *mockDiskStorage) Store(ts []transaction.Transaction) error {
	m.allStored = append(m.allStored, ts...)
	return nil
}

func (m *mockDiskStorage) ExtractLast() ([]transaction.Transaction, error) { return nil, nil }

func (m *mockDiskStorage) GetDiskSpaceUsed() int64 { return 0 }

// TestDomainForwarderStopFlushesRetryQueueAndChannelsToDisk verifies that at
// shutdown, transactions held in the in-memory retry queue and in the highPrio
// and lowPrio channels are all written to disk via FlushToDisk.
func TestDomainForwarderStopFlushesRetryQueueAndChannelsToDisk(t *testing.T) {
	oldFlushInterval := flushInterval
	defer func() { flushInterval = oldFlushInterval }()
	flushInterval = time.Hour

	storage := &mockDiskStorage{}
	telemetry := retry.NewTransactionRetryQueueTelemetry("domain")
	retryQueue := retry.NewTransactionRetryQueue(
		storage,
		100,
		0,
		telemetry,
		retry.NewPointCountTelemetryMock())

	mockConfig := mock.New(t)
	log := logmock.New(t)
	secrets := secretsmock.New(t)
	forwarder := newDomainForwarder(mockConfig, log, secrets, "test", false, false, retryQueue, newTestConcurrencyDomain(1, 1), 0, retry.NewPointCountTelemetry("domain"), nil)
	forwarder.Start()

	forwarder.workers[0].Stop(false)
	forwarder.workers = nil

	tr1 := newTestHTTPTransactionWithPayloadSize("http://intake", 1)
	forwarder.requeueTransaction(tr1)

	tr2 := newTestHTTPTransactionWithPayloadSize("http://intake", 1)
	forwarder.lowPrio <- tr2

	tr3 := newTestHTTPTransactionWithPayloadSize("http://intake", 1)
	forwarder.highPrio <- tr3

	forwarder.Stop(false)

	hasTx := func(target transaction.Transaction) bool {
		return slices.Contains(storage.allStored, target)
	}
	require.Len(t, storage.allStored, 3)
	assert.True(t, hasTx(tr1), "transaction from retry queue should be flushed to disk")
	assert.True(t, hasTx(tr2), "transaction from lowPrio should be flushed to disk")
	assert.True(t, hasTx(tr3), "transaction from highPrio should be flushed to disk")
}

func TestDomainForwarderStopFlushesCanceledInflightTransactionToDisk(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		oldFlushInterval := flushInterval
		defer func() { flushInterval = oldFlushInterval }()
		flushInterval = time.Hour

		server := newTestServer(holdUntilCanceled)
		storage := &mockDiskStorage{}
		retryQueue := retry.NewTransactionRetryQueue(
			storage,
			100,
			0,
			retry.NewTransactionRetryQueueTelemetry("domain"),
			retry.NewPointCountTelemetryMock())

		mockConfig := mock.New(t)
		log := logmock.New(t)
		secrets := secretsmock.New(t)
		forwarder := newDomainForwarder(mockConfig, log, secrets, "test", false, false, retryQueue, newTestConcurrencyDomain(1, 1), 0, retry.NewPointCountTelemetry("domain"), server.transport())
		forwarder.Start()

		txn := newTestHTTPTransaction("http://intake", 1)
		forwarder.sendHTTPTransactions(txn)
		synctest.Wait()
		require.Equal(t, 1, server.requestCount("intake"))

		forwarder.Stop(false)

		require.Len(t, storage.allStored, 1, "canceled in-flight transaction must reach retry queue before shutdown FlushToDisk")
		assert.Same(t, txn, storage.allStored[0])
		assert.Equal(t, 0, forwarder.retryQueue.GetTransactionCount(), "FlushToDisk should empty the in-memory retry queue")
	})
}

func newDomainForwarderForTest(t *testing.T, config config.Component, log log.Component, connectionResetInterval time.Duration, ha bool) *domainForwarder {
	telemetry := retry.NewTransactionRetryQueueTelemetry("domain")
	transactionRetryQueue := retry.NewTransactionRetryQueue(
		nil,
		2,
		0,
		telemetry,
		retry.NewPointCountTelemetryMock())

	secrets := secretsmock.New(t)
	return newDomainForwarder(config, log, secrets, "test", ha, false, transactionRetryQueue, newTestConcurrencyDomain(1, 1), connectionResetInterval, retry.NewPointCountTelemetry("domain"), nil)
}

func requireLenForwarderRetryQueue(t *testing.T, forwarder *domainForwarder, expectedValue int) {
	require.Equal(t, expectedValue, forwarder.retryQueue.GetTransactionCount())
}

func newTestTransactionWithKind(kind transaction.Kind) *transaction.HTTPTransaction {
	tr := newTestHTTPTransactionWithPayloadSize("http://foo.ddhq.com", 1)
	tr.Kind = kind
	return tr
}
