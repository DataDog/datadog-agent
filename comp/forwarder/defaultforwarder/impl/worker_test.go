// Unless explicitly stated otherwise all files in this repository are licensed
// under the Apache License Version 2.0.
// This product includes software developed at Datadog (https://www.datadoghq.com/).
// Copyright 2016-present Datadog, Inc.

//go:build test

package defaultforwarderimpl

import (
	"fmt"
	"net/http"
	"strings"
	"testing"
	"testing/synctest"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.uber.org/atomic"

	"github.com/DataDog/datadog-agent/comp/core/config"
	logmock "github.com/DataDog/datadog-agent/comp/core/log/mock"
	secretsmock "github.com/DataDog/datadog-agent/comp/core/secrets/mock"
	"github.com/DataDog/datadog-agent/comp/forwarder/defaultforwarder/transaction"

	mock "github.com/DataDog/datadog-agent/pkg/config/mock"
)

func TestNewWorker(t *testing.T) {
	highPrio := make(chan transaction.Transaction)
	lowPrio := make(chan transaction.Transaction)
	requeue := make(chan transaction.Transaction)

	mockConfig := mock.New(t)
	log := logmock.New(t)
	secrets := secretsmock.New(t)
	concurrency := newTestConcurrencyDomain(1, 10)
	w := NewWorker(mockConfig, log, secrets, highPrio, lowPrio, requeue, newBlockedEndpoints(mockConfig, log), &PointSuccessfullySentMock{}, NewSharedConnection(log, false, concurrency, mockConfig, nil), concurrency)
	assert.NotNil(t, w)
	assert.Equal(t, w.Client.GetClient().Timeout, mockConfig.GetDuration("forwarder_timeout")*time.Second)
}

func TestNewNoSSLWorker(t *testing.T) {
	highPrio := make(chan transaction.Transaction)
	lowPrio := make(chan transaction.Transaction)
	requeue := make(chan transaction.Transaction)

	mockConfig := mock.New(t)
	mockConfig.SetInTest("skip_ssl_validation", true)
	log := logmock.New(t)
	secrets := secretsmock.New(t)
	concurrency := newTestConcurrencyDomain(1, 10)
	w := NewWorker(mockConfig, log, secrets, highPrio, lowPrio, requeue, newBlockedEndpoints(mockConfig, log), &PointSuccessfullySentMock{}, NewSharedConnection(log, false, concurrency, mockConfig, nil), concurrency)
	assert.True(t, w.Client.GetClient().Transport.(*http.Transport).TLSClientConfig.InsecureSkipVerify)
}

type testWorker struct {
	*Worker
	high     chan transaction.Transaction
	low      chan transaction.Transaction
	requeued chan transaction.Transaction
	sender   *PointSuccessfullySentMock
}

// newTestWorker returns a worker whose requests go to transport and whose
// three channels each buffer queueSize transactions.
func newTestWorker(t *testing.T, cfg config.Component, concurrency concurrencyDomain, queueSize int, transport http.RoundTripper) testWorker {
	high := make(chan transaction.Transaction, queueSize)
	low := make(chan transaction.Transaction, queueSize)
	requeued := make(chan transaction.Transaction, queueSize)
	sender := &PointSuccessfullySentMock{}
	log := logmock.New(t)
	w := NewWorker(cfg, log, secretsmock.New(t), high, low, requeued, newBlockedEndpoints(cfg, log), sender,
		NewSharedConnection(log, false, concurrency, cfg, transport), concurrency)
	return testWorker{Worker: w, high: high, low: low, requeued: requeued, sender: sender}
}

func TestWorkerStart(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		server := newTestServer(nil)
		w := newTestWorker(t, mock.New(t), newTestConcurrencyDomain(1, 10), 1, server.transport())

		w.Start()
		w.high <- newTestHTTPTransaction("http://high", 1)
		synctest.Wait()
		w.low <- newTestHTTPTransaction("http://low", 2)
		synctest.Wait()
		w.Stop(false)

		assert.Equal(t, 1, server.requestCount("high"))
		assert.Equal(t, 1, server.requestCount("low"))
		assert.Equal(t, int64(3), w.sender.count.Load())
	})
}

func TestWorkerRetry(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		server := newTestServer(func(rw http.ResponseWriter, _ *http.Request) {
			rw.WriteHeader(http.StatusInternalServerError)
		})
		w := newTestWorker(t, mock.New(t), newTestConcurrencyDomain(1, 10), 1, server.transport())
		txn := newTestHTTPTransaction("http://intake", 1)

		w.Start()
		w.high <- txn
		requeued := <-w.requeued
		w.Stop(false)

		assert.Same(t, txn, requeued)
		assert.Equal(t, 1, server.requestCount("intake"))
		assert.True(t, w.blockedList.isBlockForSend(txn.GetTarget(), time.Now()))
	})
}

func TestWorkerRetryBlockedTransaction(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		server := newTestServer(nil)
		w := newTestWorker(t, mock.New(t), newTestConcurrencyDomain(1, 10), 1, server.transport())
		txn := newTestHTTPTransaction("http://intake", 1)
		w.blockedList.close(txn.GetTarget(), time.Now())

		w.Start()
		w.high <- txn
		requeued := <-w.requeued
		w.Stop(false)

		assert.Same(t, txn, requeued)
		assert.Equal(t, 0, server.totalRequests())
		assert.True(t, w.blockedList.isBlockForSend(txn.GetTarget(), time.Now()))
	})
}

func TestWorkerResetConnections(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		before := newTestServer(nil)
		after := newTestServer(nil)
		w := newTestWorker(t, mock.New(t), newTestConcurrencyDomain(1, 10), 1, before.transport())

		w.Start()
		w.high <- newTestHTTPTransaction("http://intake", 1)
		synctest.Wait()

		clientBefore := w.Client.GetClient()
		w.Client.transport = after.transport()
		w.Client.ResetClient()

		w.high <- newTestHTTPTransaction("http://intake", 1)
		synctest.Wait()
		w.Stop(false)

		assert.NotSame(t, clientBefore, w.Client.GetClient())
		assert.Equal(t, 1, before.requestCount("intake"))
		assert.Equal(t, 1, after.requestCount("intake"), "requests after a reset must use the new client")
	})
}

func TestWorkerStopRequeuesCanceledInflightHTTPTransactionOnce(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		server := newTestServer(holdUntilCanceled)
		w := newTestWorker(t, mock.New(t), newTestConcurrencyDomain(1, 1), 2, server.transport())
		txn := newTestHTTPTransaction("http://intake", 1)

		w.Start()
		w.high <- txn
		synctest.Wait()
		require.Equal(t, 1, server.requestCount("intake"), "the request should be in flight")

		// Stop cancels workerCtx and waits for the aborted request, so the
		// transaction is already requeued when Stop returns.
		w.Stop(false)

		require.Len(t, w.requeued, 1, "shutdown cancellation must requeue the transaction exactly once")
		assert.Same(t, txn, <-w.requeued)
		assert.False(t, w.blockedList.isBlockForSend(txn.GetTarget(), time.Now()), "shutdown cancellation is not an endpoint failure")
	})
}

func TestWorkerStopDoesNotRequeueCompletedHTTPTransaction(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		server := newTestServer(nil)
		w := newTestWorker(t, mock.New(t), newTestConcurrencyDomain(1, 1), 1, server.transport())

		w.Start()
		w.high <- newTestHTTPTransaction("http://intake", 3)
		synctest.Wait()
		w.Stop(false)

		assert.Equal(t, int64(3), w.sender.count.Load(), "all points must be reported as successfully sent")
		assert.Empty(t, w.requeued, "successfully completed transaction must not be requeued")
	})
}

// TestWorkerCancelsWaitingTransactions checks the default shutdown path with
// the request semaphore exhausted: three transactions are in flight, a fourth
// waits on the semaphore and a fifth is still queued in HighPrio when
// Stop(true) is called.
func TestWorkerCancelsWaitingTransactions(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		const requests = 3
		server := newTestServer(func(rw http.ResponseWriter, r *http.Request) {
			if strings.HasPrefix(r.URL.Host, "held") {
				holdUntilCanceled(rw, r)
			}
		})
		w := newTestWorker(t, mock.New(t), newTestConcurrencyDomain(requests, requests), 10, server.transport())

		w.Start()
		for i := range requests {
			w.high <- newTestHTTPTransaction(fmt.Sprintf("http://held%d", i), 1)
		}
		w.high <- newTestHTTPTransaction("http://waiting", 1)
		w.high <- newTestHTTPTransaction("http://queued", 1)
		synctest.Wait()
		require.Len(t, w.high, 1, "only the last transaction should still be queued")

		w.Stop(true)

		for i := range requests {
			assert.Equal(t, 1, server.requestCount(fmt.Sprintf("held%d", i)))
		}
		// The semaphore wait is canceled, so the fourth transaction is
		// requeued without being sent.
		assert.Equal(t, 0, server.requestCount("waiting"))
		// purgeHighPrio=true sends what is left in HighPrio.
		assert.Equal(t, 1, server.requestCount("queued"))
		// The three canceled in flight plus the one canceled on the semaphore.
		assert.Len(t, w.requeued, 4)
	})
}

func TestWorkerPurgeOnStop(t *testing.T) {
	// This test exercises Worker.Stop's purge path in isolation: it never
	// calls Worker.Start, instead pre-closing w.stopped so that Stop's
	// <-w.stopped wait returns immediately. That lets us assert what Stop
	// does with queued transactions without racing the Start goroutine.
	//
	// Stop closes stopChan and so is not idempotent; each subcase constructs
	// a fresh Worker.
	for _, waitForInflight := range []bool{false, true} {
		t.Run(fmt.Sprintf("waitForInflight=%t", waitForInflight), func(t *testing.T) {
			newPreClosedWorker := func(t *testing.T, server *testServer) testWorker {
				cfg := mock.New(t)
				cfg.SetInTest("forwarder_stop_wait_for_inflight", waitForInflight)
				w := newTestWorker(t, cfg, newTestConcurrencyDomain(1, 10), 1, server.transport())
				close(w.stopped)
				w.high <- newTestHTTPTransaction("http://high", 1)
				w.low <- newTestHTTPTransaction("http://low", 1)
				return w
			}

			t.Run("without purge", func(t *testing.T) {
				server := newTestServer(nil)
				newPreClosedWorker(t, server).Stop(false)
				assert.Equal(t, 0, server.totalRequests())
			})

			t.Run("with purge", func(t *testing.T) {
				server := newTestServer(nil)
				w := newPreClosedWorker(t, server)
				w.Stop(true)
				assert.Equal(t, 1, server.requestCount("high"))
				assert.Equal(t, 0, server.requestCount("low"))
				assert.Equal(t, int64(1), w.sender.count.Load(), "the purged transaction must be sent successfully")
			})
		})
	}
}

func TestWorkerRequeueDropsTracksPointsDropped(t *testing.T) {
	w := newTestWorker(t, mock.New(t), newTestConcurrencyDomain(1, 10), 1, nil)

	// Fill the requeue channel so the next requeue call falls into the default branch and drops.
	w.requeued <- newTestHTTPTransaction("http://filler", 1)

	w.requeue(newTestHTTPTransaction("http://dropped", 7))

	assert.Equal(t, int64(7), w.sender.dropped.Load(), "points.dropped must reflect points lost when RequeueChan is full")
	assert.Equal(t, int64(0), w.sender.count.Load(), "no points were successfully sent")
}

type PointSuccessfullySentMock struct {
	count   atomic.Int64
	dropped atomic.Int64
}

// TestWorkerStopWaitsForInFlight pins the shutdown contract when
// forwarder_stop_wait_for_inflight is enabled: Stop waits for an in-flight
// request to complete instead of canceling it, with or without purgeHighPrio
// (DefaultForwarder.Stop passes true).
func TestWorkerStopWaitsForInFlight(t *testing.T) {
	for _, purge := range []bool{false, true} {
		t.Run(fmt.Sprintf("purgeHighPrio=%t", purge), func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				release := make(chan struct{})
				server := newTestServer(func(_ http.ResponseWriter, r *http.Request) {
					select {
					case <-release:
					case <-r.Context().Done():
						panic(http.ErrAbortHandler)
					}
				})
				cfg := mock.New(t)
				cfg.SetInTest("forwarder_stop_wait_for_inflight", true)
				w := newTestWorker(t, cfg, newTestConcurrencyDomain(1, 10), 1, server.transport())

				w.Start()
				w.high <- newTestHTTPTransaction("http://intake", 1)
				synctest.Wait()

				stopReturned := make(chan struct{})
				go func() {
					w.Stop(purge)
					close(stopReturned)
				}()
				synctest.Wait()
				select {
				case <-stopReturned:
					t.Fatal("Stop returned before the in-flight request completed")
				default:
				}

				close(release)
				<-stopReturned

				assert.Equal(t, int64(1), w.sender.count.Load(), "the in-flight request must complete successfully")
				assert.Empty(t, w.requeued, "successfully completed transaction must not be requeued")
			})
		})
	}
}

// TestWorkerStopWaitsForSemaphoreBlockedTransactions exercises the semaphore-contention
// case during shutdown when forwarder_stop_wait_for_inflight is enabled. With
// a limit of 3 concurrent requests and 5 queued transactions, the first three are
// in flight, the fourth is blocked acquiring the semaphore, and the fifth remains
// in HighPrio when Stop(true) is called.
//
// Stop must:
//  1. Wait for all three in-flight requests to return (no cancellation).
//  2. Once the first three release the semaphore, the fourth (semaphore-blocked)
//     transaction acquires it and completes.
//  3. The fifth is sent, by either the Start loop or the purge loop.
//
// All five complete successfully; nothing is requeued.
func TestWorkerStopWaitsForSemaphoreBlockedTransactions(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		const requests = 3
		release := make(chan struct{})
		server := newTestServer(func(_ http.ResponseWriter, r *http.Request) {
			if strings.HasPrefix(r.URL.Host, "held") {
				<-release
			}
		})
		cfg := mock.New(t)
		cfg.SetInTest("forwarder_stop_wait_for_inflight", true)
		w := newTestWorker(t, cfg, newTestConcurrencyDomain(requests, requests), 10, server.transport())

		hosts := []string{"held0", "held1", "held2", "waiting", "queued"}
		w.Start()
		for _, host := range hosts {
			w.high <- newTestHTTPTransaction("http://"+host, 1)
		}
		synctest.Wait()
		require.Len(t, w.high, 1, "only the last transaction should still be queued")

		stopReturned := make(chan struct{})
		go func() {
			w.Stop(true)
			close(stopReturned)
		}()
		synctest.Wait()
		select {
		case <-stopReturned:
			t.Fatal("Stop returned before the in-flight requests completed")
		default:
		}

		close(release)
		<-stopReturned

		for _, host := range hosts {
			assert.Equal(t, 1, server.requestCount(host), host)
		}
		assert.Equal(t, int64(len(hosts)), w.sender.count.Load())
		assert.Empty(t, w.requeued, "no transactions should requeue under graceful shutdown")
	})
}

// TestWorkerStopCancelsContextRequeuesSemaphoreBlocked verifies the default shutdown path
// (forwarder_stop_wait_for_inflight=false). With a limit of 1 concurrent request and one
// transaction in flight, a second transaction is blocked in acquireRequestSemaphore. Stop
// cancels workerCtx immediately; the blocked transaction receives a context.Canceled error
// from semaphore.Acquire and is requeued without being sent. The test server answers the
// in-flight request only after the cancellation, and the test requires that transaction to
// count as sent, not be requeued.
func TestWorkerStopCancelsContextRequeuesSemaphoreBlocked(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		release := make(chan struct{})
		server := newTestServer(func(_ http.ResponseWriter, r *http.Request) {
			if r.URL.Host == "inflight" {
				<-release
			}
		})
		w := newTestWorker(t, mock.New(t), newTestConcurrencyDomain(1, 1), 2, server.transport())

		w.Start()
		w.high <- newTestHTTPTransaction("http://inflight", 1)
		synctest.Wait()
		waiting := newTestHTTPTransaction("http://waiting", 1)
		w.high <- waiting
		synctest.Wait()
		require.Empty(t, w.high, "the second transaction should be waiting on the semaphore")

		stopReturned := make(chan struct{})
		go func() {
			w.Stop(false)
			close(stopReturned)
		}()
		// Stop has canceled workerCtx and is waiting for the in-flight request.
		synctest.Wait()
		require.Error(t, w.workerCtx.Err())

		close(release)
		<-stopReturned

		assert.Equal(t, 1, server.requestCount("inflight"))
		assert.Equal(t, 0, server.requestCount("waiting"), "semaphore-blocked transaction must not be sent")
		assert.Equal(t, int64(1), w.sender.count.Load(), "the answered request must count as sent")
		require.Len(t, w.requeued, 1, "only the semaphore-blocked transaction must be requeued")
		assert.Same(t, waiting, <-w.requeued)
	})
}

func (m *PointSuccessfullySentMock) OnPointSuccessfullySent(count int) {
	m.count.Add(int64(count))
}

func (m *PointSuccessfullySentMock) OnPointDropped(count int) {
	m.dropped.Add(int64(count))
}
