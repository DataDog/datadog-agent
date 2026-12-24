// Unless explicitly stated otherwise all files in this repository are licensed
// under the Apache License Version 2.0.
// This product includes software developed at Datadog (https://www.datadoghq.com/).
// Copyright 2016-present Datadog, Inc.

package defaultforwarderimpl

import (
	"context"
	"errors"
	"fmt"
	"net/http/httptrace"
	"sync"
	"time"

	"go.uber.org/atomic"

	"github.com/DataDog/datadog-agent/comp/core/config"
	log "github.com/DataDog/datadog-agent/comp/core/log/def"
	secrets "github.com/DataDog/datadog-agent/comp/core/secrets/def"
	"github.com/DataDog/datadog-agent/comp/forwarder/defaultforwarder/transaction"
)

// Worker consumes Transaction (aka transactions) from the Forwarder and
// processes them. If the transaction fails to be processed the Worker will send
// it back to the Forwarder to be retried later.
type Worker struct {
	config  config.Component
	log     log.Component
	secrets secrets.Component

	// Client the http client used to processed transactions.
	Client *SharedConnection
	// HighPrio is the channel used to receive high priority transaction from the Forwarder.
	HighPrio <-chan transaction.Transaction
	// LowPrio is the channel used to receive low priority transaction from the Forwarder.
	LowPrio <-chan transaction.Transaction
	// RequeueChan is the channel used to send failed transaction back to the Forwarder.
	RequeueChan chan<- transaction.Transaction

	stopped             chan struct{}
	stopChan            chan struct{}
	blockedList         *blockedEndpoints
	pointCountTelemetry PointCountTelemetry
	stopDrops           *stopDropCounter
	// inflight counts the transactions being processed; shared by the workers of a domain.
	inflight *atomic.Int64

	// waitForInflight controls Stop semantics. When true, Stop waits for all
	// in-flight HTTP requests to complete before returning. When false,
	// workerCtx is cancelled immediately on Stop, which aborts any in-flight
	// requests mid-transfer. Sourced from the forwarder_stop_wait_for_inflight
	// config key.
	waitForInflight bool

	// The maximum number of HTTP requests we can have inflight at any one time.
	maxConcurrentRequests weightedSemaphore
	workerCtx             context.Context
	cancel                context.CancelFunc
	requestWg             sync.WaitGroup
}

// PointCountTelemetry tracks the number of points that were either
// successfully delivered or dropped by the forwarder.
type PointCountTelemetry interface {
	OnPointSuccessfullySent(count int)
	OnPointDropped(count int)
}

// NewWorker returns a new worker to consume Transaction from inputChan
// and push back erroneous ones into requeueChan.
func NewWorker(
	config config.Component,
	log log.Component,
	secrets secrets.Component,
	highPrioChan <-chan transaction.Transaction,
	lowPrioChan <-chan transaction.Transaction,
	requeueChan chan<- transaction.Transaction,
	blocked *blockedEndpoints,
	pointCountTelemetry PointCountTelemetry,
	httpClient *SharedConnection,
	concurrency concurrencyDomain,
) *Worker {
	workerCtx, cancel := context.WithCancel(context.Background())

	worker := &Worker{
		config:                config,
		log:                   log,
		secrets:               secrets,
		HighPrio:              highPrioChan,
		LowPrio:               lowPrioChan,
		RequeueChan:           requeueChan,
		stopped:               make(chan struct{}),
		stopChan:              make(chan struct{}),
		Client:                httpClient,
		blockedList:           blocked,
		pointCountTelemetry:   pointCountTelemetry,
		waitForInflight:       config.GetBool("forwarder_stop_wait_for_inflight"),
		maxConcurrentRequests: concurrency.newRequestSemaphore(),
		workerCtx:             workerCtx,
		inflight:              atomic.NewInt64(0),
		cancel:                cancel,
	}
	return worker
}

// Stop stops the worker, dispatching to one of two implementations depending
// on w.waitForInflight (sourced from forwarder_stop_wait_for_inflight).
func (w *Worker) Stop(purgeHighPrio bool) {
	if w.waitForInflight {
		w.stopWaitingForInflight(purgeHighPrio)
	} else {
		w.stopWithoutWaitingForInflight(purgeHighPrio)
	}
}

// stopWithoutWaitingForInflight cancels workerCtx first so any transactions
// blocked on semaphore acquisition receive context.Canceled and are requeued,
// then waits for the Start goroutine to exit. If purgeHighPrio is set, a fresh
// workerCtx is installed so purge transactions can acquire the semaphore.
func (w *Worker) stopWithoutWaitingForInflight(purgeHighPrio bool) {
	w.cancel()
	close(w.stopChan)
	<-w.stopped
	if purgeHighPrio {
		w.drainHighPrioWithFreshContext()
	}
	w.requestWg.Wait()
}

// stopWaitingForInflight signals the Start goroutine via stopChan, allows
// in-flight HTTP requests to complete, and cancels workerCtx last.
// forwarder_stop_timeout (applied by the caller in DefaultForwarder.Stop) is
// the outer bound on this wait; if that deadline fires, the goroutines spawned
// by callProcess continue running with no independent cancellation and finish
// on their own (or via HTTP timeout).
//
// The process is expected to exit shortly after Stop returns, so any in-flight
// goroutines are reaped on exit. This path is only appropriate for that "Stop
// is the last thing before process exit" shape — there is no codepath today
// that calls forwarder.Stop and keeps running, but a future caller that does
// would observe shutdown returning before HTTP requests complete rather than
// cancelling them mid-flight.
func (w *Worker) stopWaitingForInflight(purgeHighPrio bool) {
	close(w.stopChan)

	<-w.stopped

	if purgeHighPrio {
		w.drainHighPrioWithExistingContext()
	}

	w.requestWg.Wait()

	w.cancel()
}

// drainHighPrioWithExistingContext synchronously processes every transaction
// currently buffered in HighPrio using the worker's current workerCtx.
func (w *Worker) drainHighPrioWithExistingContext() {
	w.drainHighPrio()
}

// drainHighPrioWithFreshContext replaces workerCtx with a fresh background
// context, then drains HighPrio. Used when the caller has already cancelled
// workerCtx and the drained transactions need a live context to acquire the
// semaphore.
func (w *Worker) drainHighPrioWithFreshContext() {
	w.workerCtx, w.cancel = context.WithCancel(context.Background())
	w.drainHighPrio()
}

// drainHighPrio synchronously processes every transaction currently buffered
// in HighPrio. Returns once HighPrio is empty; transactions submitted
// concurrently after the drain is invoked are not guaranteed to be picked up.
// Callers should invoke one of the drainHighPrioWith* wrappers rather than
// this method directly.
func (w *Worker) drainHighPrio() {
	for {
		select {
		case t := <-w.HighPrio:
			w.log.Debugf("Flushing one new transaction before stopping Worker")
			w.callProcess(t) //nolint:errcheck
		default:
			return
		}
	}
}

// Start starts a Worker.
func (w *Worker) Start() {
	go func() {
		// notify that the worker did stop
		defer close(w.stopped)

		for {
			// handling high priority transactions first
			select {
			case t := <-w.HighPrio:
				if w.callProcess(t) == nil {
					continue
				}
				return
			case <-w.stopChan:
				return
			default:
			}

			select {
			case t := <-w.HighPrio:
				if w.callProcess(t) != nil {
					return
				}
			case t := <-w.LowPrio:
				if w.callProcess(t) != nil {
					return
				}
			case <-w.stopChan:
				return
			}
		}
	}()
}

// acquireRequestSemaphore attempts to acquire a semaphore, which will block
// if we are already sending too many requests.
func (w *Worker) acquireRequestSemaphore(ctx context.Context) error {
	err := w.maxConcurrentRequests.Acquire(ctx, 1)
	if err != nil {
		return fmt.Errorf("unable to acquire request semaphore: %v", err)
	}

	return nil
}

func (w *Worker) releaseRequestSemaphore() {
	w.maxConcurrentRequests.Release(1)
}

// callProcess will process a transaction and cancel it if we need to stop the
// worker.
func (w *Worker) callProcess(t transaction.Transaction) error {
	ctx := httptrace.WithClientTrace(w.workerCtx, transaction.GetClientTrace(w.log))

	// Count t as in flight while it waits for the semaphore too.
	w.inflight.Inc()
	// Block here if we are already sending too many requests
	err := w.acquireRequestSemaphore(ctx)
	if err != nil {
		w.requeue(t)
		w.inflight.Dec()
		return err
	}

	w.requestWg.Add(1)
	go func() {
		defer func() {
			w.inflight.Dec()
			w.requestWg.Done()
			w.releaseRequestSemaphore()
		}()
		w.process(ctx, t)
	}()

	return nil
}

func (w *Worker) process(ctx context.Context, t transaction.Transaction) {
	// Run the endpoint through our blockedEndpoints circuit breaker
	target := t.GetTarget()
	if w.blockedList.isBlockForSend(target, time.Now()) {
		w.requeue(t)
		w.log.Warnf("Too many errors for endpoint '%s': retrying later", target)
		return
	}
	if err := t.Process(ctx, w.config, w.log, w.secrets, w.Client.GetClient(), w.pointCountTelemetry); err != nil {
		// A non-retryable transaction cancelled mid-send is dropped. Only Stop
		// cancels the worker context, and with forwarder_stop_wait_for_inflight it
		// does so after in-flight requests finish, so this never happens then.
		if errors.Is(err, transaction.ErrCancelledNotRetried) {
			w.stopDrops.add(t.GetEndpointName(), dropReasonCancelledInflight, 1)
			return
		}
		// Context cancellation during shutdown means the Agent stopped waiting for a
		// response, not that the endpoint is unhealthy. Requeue the transaction so it
		// can be retried or persisted, but do not set the endpoint block list.
		if errors.Is(err, context.Canceled) {
			w.log.Debugf("Transaction processing was canceled; requeued for retry: %v", err)
		} else {
			w.blockedList.close(target, time.Now())
			w.log.Errorf("Error while processing transaction: %v", err)
		}
		w.requeue(t)
	} else {
		w.blockedList.recover(target, time.Now())
	}
}

// requeue sends t back to the domain forwarder, dropping it if the requeue
// channel is full. A drop while the forwarder is stopping is lost retry work.
func (w *Worker) requeue(t transaction.Transaction) {
	select {
	case w.RequeueChan <- t:
	default:
		if w.stopDrops.isStopping() {
			w.stopDrops.add(t.GetEndpointName(), dropReasonRetryQueueNotPersisted, 1)
		}
		w.pointCountTelemetry.OnPointDropped(t.GetPointCount())
		w.log.Errorf("dropping transaction because the retry goroutine is too busy to handle another one")
	}
}
