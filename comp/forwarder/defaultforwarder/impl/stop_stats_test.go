// Unless explicitly stated otherwise all files in this repository are licensed
// under the Apache License Version 2.0.
// This product includes software developed at Datadog (https://www.datadoghq.com/).
// Copyright 2016-present Datadog, Inc.

//go:build test

package defaultforwarderimpl

import (
	"errors"
	"net/http"
	"os"
	"path/filepath"
	"strconv"
	"sync"
	"testing"
	"testing/synctest"
	"time"

	"github.com/stretchr/testify/assert"
	tmock "github.com/stretchr/testify/mock"
	"github.com/stretchr/testify/require"

	logmock "github.com/DataDog/datadog-agent/comp/core/log/mock"
	secretsmock "github.com/DataDog/datadog-agent/comp/core/secrets/mock"
	"github.com/DataDog/datadog-agent/comp/forwarder/defaultforwarder/internal/retry"
	"github.com/DataDog/datadog-agent/comp/forwarder/defaultforwarder/resolver"
	"github.com/DataDog/datadog-agent/comp/forwarder/defaultforwarder/transaction"
	mock "github.com/DataDog/datadog-agent/pkg/config/mock"
	pkgconfigmodel "github.com/DataDog/datadog-agent/pkg/config/model"
)

func TestWorkerCountsCanceledNonRetryableInflight(t *testing.T) {
	for _, waitForInflight := range []bool{false, true} {
		t.Run("wait_for_inflight="+strconv.FormatBool(waitForInflight), func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				requestEntered := make(chan struct{})
				releaseHandler := make(chan struct{})
				listener := newPipeListener()
				httpServer := &http.Server{Handler: http.HandlerFunc(func(_ http.ResponseWriter, r *http.Request) {
					close(requestEntered)
					select {
					case <-r.Context().Done():
					case <-releaseHandler:
					}
				})}
				go httpServer.Serve(listener) //nolint:errcheck
				defer httpServer.Close()      //nolint:errcheck

				highPrio := make(chan transaction.Transaction, 1)
				lowPrio := make(chan transaction.Transaction, 1)
				requeue := make(chan transaction.Transaction, 1)

				mockConfig := mock.New(t)
				mockConfig.SetInTest("forwarder_stop_wait_for_inflight", waitForInflight)
				concurrency := newTestConcurrencyDomain(1, 1)
				log := logmock.New(t)
				w := NewWorker(mockConfig, log, secretsmock.New(t), highPrio, lowPrio, requeue,
					newBlockedEndpoints(mockConfig, log), &PointSuccessfullySentMock{},
					NewSharedConnection(log, false, concurrency, mockConfig, &http.Transport{DialContext: listener.dial}), concurrency)
				w.stopDrops = newStopDropCounter()

				txn := newTestHTTPTransaction("http://pipe", 1)
				txn.Retryable = false

				w.Start()
				highPrio <- txn
				<-requestEntered

				stopped := make(chan struct{})
				go func() {
					w.Stop(false)
					close(stopped)
				}()
				if waitForInflight {
					close(releaseHandler)
					<-stopped
				} else {
					<-stopped
					close(releaseHandler)
				}

				drops := w.stopDrops.seal()
				if waitForInflight {
					assert.Empty(t, drops)
				} else {
					assert.Equal(t, []stopDrop{{Endpoint: "test-endpoint", Reason: dropReasonCancelledInflight, Count: 1}}, drops)
				}
				assert.Empty(t, requeue, "non-retryable transactions are not requeued")
			})
		})
	}
}

func TestDomainForwarderStopCountsRetryQueueNotPersisted(t *testing.T) {
	oldFlushInterval := flushInterval
	defer func() { flushInterval = oldFlushInterval }()
	flushInterval = time.Hour

	retryQueue := retry.NewTransactionRetryQueue(nil, 1000, 0,
		retry.NewTransactionRetryQueueTelemetry("domain"), retry.NewPointCountTelemetryMock())
	mockConfig := mock.New(t)
	forwarder := newDomainForwarder(mockConfig, logmock.New(t), secretsmock.New(t), "test", false, false, retryQueue,
		newTestConcurrencyDomain(1, 1), 0, retry.NewPointCountTelemetry("domain"), nil)
	forwarder.stopDrops = newStopDropCounter()
	forwarder.Start()
	forwarder.workers[0].Stop(false)
	forwarder.workers = nil

	forwarder.requeueTransaction(newTestHTTPTransaction("http://test", 1))
	forwarder.requeueTransaction(newTestHTTPTransaction("http://test", 1))

	forwarder.Stop(false)

	assert.Equal(t, []stopDrop{{Endpoint: "test-endpoint", Reason: dropReasonRetryQueueNotPersisted, Count: 2}}, forwarder.stopDrops.seal())
}

func TestDomainForwarderStopCountsRetryQueueEvictions(t *testing.T) {
	oldFlushInterval := flushInterval
	defer func() { flushInterval = oldFlushInterval }()
	flushInterval = time.Hour

	// Room for one test transaction (13 bytes): the second one added evicts the first.
	retryQueue := retry.NewTransactionRetryQueue(nil, 20, 0,
		retry.NewTransactionRetryQueueTelemetry("domain"), retry.NewPointCountTelemetryMock())
	mockConfig := mock.New(t)
	forwarder := newDomainForwarder(mockConfig, logmock.New(t), secretsmock.New(t), "test", false, false, retryQueue,
		newTestConcurrencyDomain(1, 1), 0, retry.NewPointCountTelemetry("domain"), nil)
	forwarder.stopDrops = newStopDropCounter()
	forwarder.Start()
	forwarder.workers[0].Stop(false)
	forwarder.workers = nil

	older := newTestHTTPTransaction("http://test", 1)
	older.Endpoint.Name = "older"
	older.CreatedAt = time.Unix(1, 0)
	newer := newTestHTTPTransaction("http://test", 1)
	newer.Endpoint.Name = "newer"
	newer.CreatedAt = time.Unix(2, 0)
	forwarder.lowPrio <- older
	forwarder.lowPrio <- newer

	forwarder.Stop(false)

	// The older one is evicted while draining lowPrio and tagged with its own
	// endpoint; the newer one is left in memory by the flush.
	assert.ElementsMatch(t, []stopDrop{
		{Endpoint: "older", Reason: dropReasonRetryQueueNotPersisted, Count: 1},
		{Endpoint: "newer", Reason: dropReasonRetryQueueNotPersisted, Count: 1},
	}, forwarder.stopDrops.seal())
}

func TestDomainForwarderStopCountsUndrainedHighPrio(t *testing.T) {
	oldFlushInterval := flushInterval
	defer func() { flushInterval = oldFlushInterval }()
	flushInterval = time.Hour

	storage := &mockDiskStorage{}
	retryQueue := retry.NewTransactionRetryQueue(storage, 1000, 0,
		retry.NewTransactionRetryQueueTelemetry("domain"), retry.NewPointCountTelemetryMock())
	mockConfig := mock.New(t)
	forwarder := newDomainForwarder(mockConfig, logmock.New(t), secretsmock.New(t), "test", false, false, retryQueue,
		newTestConcurrencyDomain(1, 1), 0, retry.NewPointCountTelemetry("domain"), nil)
	forwarder.stopDrops = newStopDropCounter()
	forwarder.Start()
	forwarder.workers[0].Stop(false)
	forwarder.workers = nil

	forwarder.highPrio <- newTestHTTPTransaction("http://test", 1)
	forwarder.highPrio <- newTestHTTPTransaction("http://test", 1)

	forwarder.Stop(false)

	assert.Equal(t, []stopDrop{{Endpoint: "test-endpoint", Reason: dropReasonRetryQueueNotPersisted, Count: 2}}, forwarder.stopDrops.seal())
	assert.Empty(t, storage.allStored, "highPrio transactions are neither sent nor persisted")
}

// diskBatchStorage returns batch from the first ExtractLast; Store calls
// onStore and returns its error.
type diskBatchStorage struct {
	batch   []transaction.Transaction
	onStore func() error
}

func (d *diskBatchStorage) Store([]transaction.Transaction) error { return d.onStore() }
func (d *diskBatchStorage) ExtractLast() ([]transaction.Transaction, error) {
	b := d.batch
	d.batch = nil
	return b, nil
}
func (d *diskBatchStorage) GetDiskSpaceUsed() int64 { return 0 }

// newRetryTestForwarder returns a domain forwarder with no workers and an
// unbuffered lowPrio, so retryTransactions puts every transaction back in a
// 20 bytes retry queue (room for one test transaction).
func newRetryTestForwarder(t *testing.T, storage retry.TransactionDiskStorage) *domainForwarder {
	retryQueue := retry.NewTransactionRetryQueue(storage, 20, 0.5,
		retry.NewTransactionRetryQueueTelemetry("domain"), retry.NewPointCountTelemetryMock())
	mockConfig := mock.New(t)
	mockConfig.SetInTest("forwarder_low_prio_buffer_size", 0)
	f := newDomainForwarder(mockConfig, logmock.New(t), secretsmock.New(t), "test", false, false, retryQueue,
		newTestConcurrencyDomain(1, 1), 0, retry.NewPointCountTelemetry("domain"), nil)
	f.init()
	f.stopDrops = newStopDropCounter()
	return f
}

func namedTestTransaction(name string, created int64) *transaction.HTTPTransaction {
	tr := newTestHTTPTransaction("http://test", 1)
	tr.Endpoint.Name = name
	tr.CreatedAt = time.Unix(created, 0)
	return tr
}

func TestRetryTransactionsCountsLossesWhileStopping(t *testing.T) {
	storage := &diskBatchStorage{
		batch:   []transaction.Transaction{namedTestTransaction("older", 1), namedTestTransaction("newer", 2)},
		onStore: func() error { return errors.New("disk full") },
	}
	f := newRetryTestForwarder(t, storage)
	f.stopDrops.start()

	// Putting both back overflows the queue. The newer one is put back first, so
	// it is the one flushed to make room, and the flush fails.
	f.retryTransactions(time.Now())

	assert.Equal(t, []stopDrop{{Endpoint: "newer", Reason: dropReasonRetryQueueNotPersisted, Count: 1}}, f.stopDrops.seal())
	assert.Equal(t, 1, f.retryQueue.GetTransactionCount())
}

func TestPendingCountIncludesRetryBatch(t *testing.T) {
	entered := make(chan struct{})
	release := make(chan struct{})
	var once sync.Once
	storage := &diskBatchStorage{
		batch: []transaction.Transaction{namedTestTransaction("a", 1), namedTestTransaction("b", 2), namedTestTransaction("c", 3)},
		onStore: func() error {
			once.Do(func() { close(entered) })
			<-release
			return nil
		},
	}
	f := newRetryTestForwarder(t, storage)

	done := make(chan struct{})
	go func() {
		f.retryTransactions(time.Now())
		close(done)
	}()
	// The second transaction put back flushes the first one to disk, which blocks.
	<-entered
	assert.Equal(t, 2, f.pendingCount(), "the second and third transactions of the batch are not dispatched yet")
	close(release)
	<-done
	assert.Equal(t, int64(0), f.retryBatchPending.Load())
}

func newStopStatsTestForwarder(t *testing.T, mockConfig pkgconfigmodel.Config, persist bool) *DefaultForwarder {
	r, err := resolver.NewSingleDomainResolvers(monoKeysDomains)
	require.NoError(t, err)
	options := NewOptionsWithResolvers(mockConfig, logmock.New(t), r)
	options.Secrets = secretsmock.New(t)
	options.DisableAPIKeyChecking = true // no API calls, so synctest bubbles can advance time
	options.PersistStopStats = persist
	return NewDefaultForwarder(mockConfig, logmock.New(t), options)
}

func readStopStatsFile(t *testing.T, path string) stopStats {
	data, err := os.ReadFile(path)
	require.NoError(t, err)
	s, err := decodeStopStats(data)
	require.NoError(t, err)
	return s
}

func TestDefaultForwarderStopTimeoutRecordsSingleSnapshot(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		runPath := t.TempDir()
		mockConfig := mock.New(t)
		mockConfig.SetInTest("run_path", runPath)
		mockConfig.SetInTest("forwarder_stop_timeout", 1)
		mockConfig.SetInTest("forwarder_stop_wait_for_inflight", true)

		f := newStopStatsTestForwarder(t, mockConfig, true)
		require.NoError(t, f.Start())
		require.Len(t, f.domainForwarders, 1)
		var df *domainForwarder
		for _, d := range f.domainForwarders {
			df = d
		}

		// An in-flight transaction keeps the domain forwarder stopping past the timeout.
		entered := make(chan struct{})
		blocking := newTestTransactionWithoutClientAssert()
		blocking.release = make(chan struct{})
		blocking.On("GetTarget").Return("")
		blocking.On("Process").Run(func(_ tmock.Arguments) { close(entered) }).Return(nil)
		df.highPrio <- blocking
		<-entered

		for range 3 {
			_, err := df.retryQueue.Add(newTestHTTPTransaction("http://test", 1))
			require.NoError(t, err)
		}

		f.Stop()

		// The in-flight transaction plus the 3 queued ones are pending, not dropped.
		want := stopStats{TimedOut: true, TimeoutPending: 4}
		path := filepath.Join(runPath, stopStatsFileName)
		got := readStopStatsFile(t, path)
		assert.Equal(t, 1.0, got.DurationSeconds, "stops at the timeout")
		got.DurationSeconds = 0
		assert.Equal(t, want, got)

		// The domain forwarder now finishes and drops its retry queue: it must not
		// be counted again.
		close(blocking.release)
		synctest.Wait()
		require.Equal(t, Stopped, df.State())
		assert.Empty(t, f.stopDrops.seal())
	})
}

// blockingDiskStorage blocks Store until release is closed.
type blockingDiskStorage struct {
	mockDiskStorage
	entered chan struct{}
	release chan struct{}
}

func (b *blockingDiskStorage) Store(ts []transaction.Transaction) error {
	close(b.entered)
	<-b.release
	return b.mockDiskStorage.Store(ts)
}

func TestDefaultForwarderStopTimeoutDuringSlowFlush(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		runPath := t.TempDir()
		mockConfig := mock.New(t)
		mockConfig.SetInTest("run_path", runPath)
		mockConfig.SetInTest("forwarder_stop_timeout", 1)

		f := newStopStatsTestForwarder(t, mockConfig, true)
		require.Len(t, f.domainForwarders, 1)
		var df *domainForwarder
		for _, d := range f.domainForwarders {
			df = d
		}
		storage := &blockingDiskStorage{entered: make(chan struct{}), release: make(chan struct{})}
		df.retryQueue = retry.NewTransactionRetryQueue(storage, 1000, 0,
			retry.NewTransactionRetryQueueTelemetry("domain"), retry.NewPointCountTelemetryMock())
		require.NoError(t, f.Start())
		for range 3 {
			_, err := df.retryQueue.Add(newTestHTTPTransaction("http://test", 1))
			require.NoError(t, err)
		}

		start := time.Now()
		f.Stop()
		elapsed := time.Since(start)
		<-storage.entered

		// Stop returns at the timeout although the flush still holds the retry queue lock.
		assert.Equal(t, time.Second, elapsed)
		got := readStopStatsFile(t, filepath.Join(runPath, stopStatsFileName))
		assert.True(t, got.TimedOut)
		assert.Equal(t, 3, got.TimeoutPending, "includes the domain being flushed")
		assert.Empty(t, got.Dropped)

		close(storage.release)
		synctest.Wait()
		require.Equal(t, Stopped, df.State())
		assert.Empty(t, f.stopDrops.seal())
	})
}

func TestWorkerRequeueDropCountedWhileStopping(t *testing.T) {
	requeue := make(chan transaction.Transaction, 1)
	requeue <- newTestTransaction()
	mockConfig := mock.New(t)
	log := logmock.New(t)
	concurrency := newTestConcurrencyDomain(1, 1)
	w := NewWorker(mockConfig, log, secretsmock.New(t), nil, nil, requeue,
		newBlockedEndpoints(mockConfig, log), &PointSuccessfullySentMock{},
		NewSharedConnection(log, false, concurrency, mockConfig, nil), concurrency)
	w.stopDrops = newStopDropCounter()

	w.requeue(newTestHTTPTransaction("http://test", 1)) // not stopping: not counted
	w.stopDrops.start()
	w.requeue(newTestHTTPTransaction("http://test", 1))

	assert.Equal(t, []stopDrop{{Endpoint: "test-endpoint", Reason: dropReasonRetryQueueNotPersisted, Count: 1}}, w.stopDrops.seal())
}

func TestDefaultForwarderStopStatsRoundTrip(t *testing.T) {
	runPath := t.TempDir()
	mockConfig := mock.New(t)
	mockConfig.SetInTest("run_path", runPath)
	path := filepath.Join(runPath, stopStatsFileName)

	f := newStopStatsTestForwarder(t, mockConfig, true)
	require.NoError(t, f.Start())
	f.Stop()
	s := readStopStatsFile(t, path)
	assert.False(t, s.TimedOut)
	assert.Empty(t, s.Dropped)

	saved := stopStats{DurationSeconds: 2.5, TimedOut: true, TimeoutPending: 7, Dropped: []stopDrop{{Endpoint: "series_v2", Reason: dropReasonRetryQueueNotPersisted, Count: 4}}}
	require.NoError(t, writeStopStats(path, saved))
	before := tlmTxDroppedOnStop.WithValues("series_v2", dropReasonRetryQueueNotPersisted).Get()

	newStopStatsTestForwarder(t, mockConfig, true)

	assert.Equal(t, before+4, tlmTxDroppedOnStop.WithValues("series_v2", dropReasonRetryQueueNotPersisted).Get())
	assert.Equal(t, 2.5, tlmStopDuration.WithValues("true").Get())
	assert.Equal(t, 7.0, tlmStopTimeoutPending.WithValues().Get())
	assert.NoFileExists(t, path)
}

func TestDefaultForwarderStopStatsCarriedOverOnQuickRestart(t *testing.T) {
	saved := stopStats{DurationSeconds: 2.5, TimedOut: true, TimeoutPending: 7, Dropped: []stopDrop{{Endpoint: "series_v2", Reason: dropReasonRetryQueueNotPersisted, Count: 4}}}
	for _, tc := range []struct {
		ranFor time.Duration
		carry  bool
	}{{10 * time.Second, true}, {time.Minute, false}} {
		t.Run(tc.ranFor.String(), func(t *testing.T) {
			runPath := t.TempDir()
			mockConfig := mock.New(t)
			mockConfig.SetInTest("run_path", runPath)
			path := filepath.Join(runPath, stopStatsFileName)
			require.NoError(t, writeStopStats(path, saved))

			f := newStopStatsTestForwarder(t, mockConfig, true)
			f.now = func() time.Time { return f.loadedAt.Add(tc.ranFor) }
			require.NoError(t, f.Start())
			f.Stop()

			got := readStopStatsFile(t, path)
			if tc.carry {
				assert.True(t, got.TimedOut)
				assert.Equal(t, 2.5, got.DurationSeconds)
				assert.Equal(t, 7, got.TimeoutPending)
				assert.Equal(t, saved.Dropped, got.Dropped)
			} else {
				assert.False(t, got.TimedOut)
				assert.Zero(t, got.TimeoutPending)
				assert.Empty(t, got.Dropped)
			}
		})
	}
}

func TestStopStatsMerge(t *testing.T) {
	cur := stopStats{DurationSeconds: 1, Dropped: []stopDrop{{Endpoint: "a", Reason: dropReasonCancelledInflight, Count: 1}}}
	prev := stopStats{DurationSeconds: 3, TimedOut: true, TimeoutPending: 2, Dropped: []stopDrop{
		{Endpoint: "a", Reason: dropReasonCancelledInflight, Count: 2},
		{Endpoint: "b", Reason: dropReasonRetryQueueNotPersisted, Count: 5},
	}}
	got := cur.merge(prev)
	assert.Equal(t, 3.0, got.DurationSeconds)
	assert.True(t, got.TimedOut)
	assert.Equal(t, 2, got.TimeoutPending)
	assert.ElementsMatch(t, []stopDrop{
		{Endpoint: "a", Reason: dropReasonCancelledInflight, Count: 3},
		{Endpoint: "b", Reason: dropReasonRetryQueueNotPersisted, Count: 5},
	}, got.Dropped)

	// The longer stop did not time out: a shorter timed-out stop does not set timed_out.
	got = stopStats{DurationSeconds: 4}.merge(prev)
	assert.Equal(t, 4.0, got.DurationSeconds)
	assert.False(t, got.TimedOut)
}

func TestWorkerCountsSemaphoreBlockedAsInflight(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		highPrio := make(chan transaction.Transaction, 2)
		requeue := make(chan transaction.Transaction, 2)
		mockConfig := mock.New(t)
		log := logmock.New(t)
		concurrency := newTestConcurrencyDomain(1, 1)
		w := NewWorker(mockConfig, log, secretsmock.New(t), highPrio, make(chan transaction.Transaction), requeue,
			newBlockedEndpoints(mockConfig, log), &PointSuccessfullySentMock{},
			NewSharedConnection(log, false, concurrency, mockConfig, nil), concurrency)

		first := newTestTransactionWithoutClientAssert()
		first.release = make(chan struct{})
		first.On("GetTarget").Return("")
		first.On("Process").Return(nil)
		second := newTestTransactionWithoutClientAssert()

		w.Start()
		highPrio <- first
		highPrio <- second
		synctest.Wait()
		// first holds the only semaphore slot; second waits for it.
		assert.Equal(t, int64(2), w.inflight.Load())

		stopped := make(chan struct{})
		go func() {
			w.Stop(false)
			close(stopped)
		}()
		synctest.Wait()
		assert.Equal(t, int64(1), w.inflight.Load(), "second is requeued when Stop cancels its semaphore wait")
		close(first.release)
		<-stopped
		assert.Equal(t, int64(0), w.inflight.Load())
		assert.Equal(t, second, <-requeue)
	})
}

func TestDefaultForwarderStopStatsCorruptFile(t *testing.T) {
	runPath := t.TempDir()
	mockConfig := mock.New(t)
	mockConfig.SetInTest("run_path", runPath)
	path := filepath.Join(runPath, stopStatsFileName)
	require.NoError(t, os.WriteFile(path, []byte("not json"), 0o600))

	f := newStopStatsTestForwarder(t, mockConfig, true)

	assert.NoFileExists(t, path)
	assert.Equal(t, path, f.stopStatsPath, "a corrupt file does not disable saving at the next stop")
}

func TestDefaultForwarderWithoutPersistenceWritesNoFile(t *testing.T) {
	runPath := t.TempDir()
	mockConfig := mock.New(t)
	mockConfig.SetInTest("run_path", runPath)

	f := newStopStatsTestForwarder(t, mockConfig, false)
	require.NoError(t, f.Start())
	f.Stop()

	entries, err := os.ReadDir(runPath)
	require.NoError(t, err)
	assert.Empty(t, entries)
}
