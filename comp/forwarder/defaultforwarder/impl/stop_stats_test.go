// Unless explicitly stated otherwise all files in this repository are licensed
// under the Apache License Version 2.0.
// This product includes software developed at Datadog (https://www.datadoghq.com/).
// Copyright 2016-present Datadog, Inc.

//go:build test

package defaultforwarderimpl

import (
	"encoding/json"
	"net/http"
	"os"
	"path/filepath"
	"strconv"
	"testing"
	"testing/synctest"
	"time"

	"github.com/stretchr/testify/assert"
	tmock "github.com/stretchr/testify/mock"
	"github.com/stretchr/testify/require"

	logmock "github.com/DataDog/datadog-agent/comp/core/log/mock"
	secretsmock "github.com/DataDog/datadog-agent/comp/core/secrets/mock"
	defaultforwarderdef "github.com/DataDog/datadog-agent/comp/forwarder/defaultforwarder/def"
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
				w.stopDrops = &stopDropCounter{}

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

	for name, storage := range map[string]retry.TransactionDiskStorage{"storage off": nil, "storage on": &mockDiskStorage{}} {
		t.Run(name, func(t *testing.T) {
			retryQueue := retry.NewTransactionRetryQueue(storage, 1000, 0,
				retry.NewTransactionRetryQueueTelemetry("domain"), retry.NewPointCountTelemetryMock())
			mockConfig := mock.New(t)
			forwarder := newDomainForwarder(mockConfig, logmock.New(t), secretsmock.New(t), "test", false, false, retryQueue,
				newTestConcurrencyDomain(1, 1), 0, retry.NewPointCountTelemetry("domain"), nil)
			forwarder.stopDrops = &stopDropCounter{}
			forwarder.Start()
			forwarder.workers[0].Stop(false)
			forwarder.workers = nil

			notStorable := newTestHTTPTransaction("http://test", 1)
			notStorable.StorableOnDisk = false
			forwarder.requeueTransaction(newTestHTTPTransaction("http://test", 1))
			forwarder.requeueTransaction(newTestHTTPTransaction("http://test", 1))
			forwarder.requeueTransaction(notStorable)

			forwarder.Stop(false)

			expected := 1
			if storage == nil {
				expected = 3
			}
			assert.Equal(t, []stopDrop{{Endpoint: "test-endpoint", Reason: dropReasonRetryQueueNotPersisted, Count: expected}}, forwarder.stopDrops.seal())
		})
	}
}

func newStopStatsTestForwarder(t *testing.T, mockConfig pkgconfigmodel.Config, persist bool) *DefaultForwarder {
	r, err := resolver.NewSingleDomainResolvers(monoKeysDomains)
	require.NoError(t, err)
	options := NewOptionsWithResolvers(mockConfig, logmock.New(t), r)
	options.Secrets = secretsmock.New(t)
	options.PersistStopStats = persist
	return NewDefaultForwarder(mockConfig, logmock.New(t), options)
}

func readStopStatsFile(t *testing.T, path string) stopStats {
	data, err := os.ReadFile(path)
	require.NoError(t, err)
	var s stopStats
	require.NoError(t, json.Unmarshal(data, &s))
	return s
}

func TestDefaultForwarderStopTimeoutRecordsSingleSnapshot(t *testing.T) {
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

	want := stopStats{TimedOut: true, Dropped: []stopDrop{{Endpoint: "unknown", Reason: dropReasonStopTimeout, Count: 3}}}
	path := filepath.Join(runPath, stopStatsFileName)
	got := readStopStatsFile(t, path)
	assert.GreaterOrEqual(t, got.DurationSeconds, 1.0)
	got.DurationSeconds = 0
	assert.Equal(t, want, got)

	// The domain forwarder now finishes and drops its retry queue: it must not
	// be counted again.
	close(blocking.release)
	require.Eventually(t, func() bool { return df.State() == Stopped }, 10*time.Second, 10*time.Millisecond)
	assert.Equal(t, want.Dropped, f.stopDrops.seal())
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

	saved := stopStats{DurationSeconds: 2.5, TimedOut: true, Dropped: []stopDrop{{Endpoint: "series_v2", Reason: dropReasonStopTimeout, Count: 4}}}
	require.NoError(t, writeStopStats(path, saved))
	before := tlmTxDroppedOnStop.WithValues("series_v2", dropReasonStopTimeout).Get()

	newStopStatsTestForwarder(t, mockConfig, true)

	assert.Equal(t, before+4, tlmTxDroppedOnStop.WithValues("series_v2", dropReasonStopTimeout).Get())
	assert.Equal(t, 2.5, tlmStopDuration.WithValues("true").Get())
	assert.NoFileExists(t, path)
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

func TestCreateOptionsPersistStopStats(t *testing.T) {
	mockConfig := mock.New(t)
	mockConfig.SetInTest("api_key", "test_key")

	opts, err := createOptions(defaultforwarderdef.NewParams(), mockConfig, logmock.New(t), secretsmock.New(t))
	require.NoError(t, err)
	assert.False(t, opts.PersistStopStats)

	opts, err = createOptions(defaultforwarderdef.NewParams(defaultforwarderdef.WithPersistStopStats()), mockConfig, logmock.New(t), secretsmock.New(t))
	require.NoError(t, err)
	assert.True(t, opts.PersistStopStats)
}
