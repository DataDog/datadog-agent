// Unless explicitly stated otherwise all files in this repository are licensed
// under the Apache License Version 2.0.
// This product includes software developed at Datadog (https://www.datadoghq.com/).
// Copyright 2016-present Datadog, Inc.

package defaultforwarderimpl

import (
	"context"
	"crypto/tls"
	"errors"
	"fmt"
	"net"
	"net/http"
	"sync"
	"time"

	"go.uber.org/atomic"

	"github.com/DataDog/datadog-agent/comp/core/config"
	log "github.com/DataDog/datadog-agent/comp/core/log/def"
	secrets "github.com/DataDog/datadog-agent/comp/core/secrets/def"
	"github.com/DataDog/datadog-agent/comp/forwarder/defaultforwarder/internal/retry"
	"github.com/DataDog/datadog-agent/comp/forwarder/defaultforwarder/transaction"
	httputils "github.com/DataDog/datadog-agent/pkg/util/http"
)

var (
	flushInterval = 5 * time.Second
)

// domainForwarder is in charge of sending Transactions to Datadog backend over
// HTTP and retrying them if needed. One domainForwarder is created per HTTP
// backend.
type domainForwarder struct {
	config                  config.Component
	log                     log.Component
	secrets                 secrets.Component
	isRetrying              *atomic.Bool
	domain                  string
	isMRF                   bool
	isLocal                 bool
	concurrency             concurrencyDomain
	highPrio                chan transaction.Transaction // use to receive new transactions
	lowPrio                 chan transaction.Transaction // use to retry transactions
	requeuedTransaction     chan transaction.Transaction
	stopRetry               chan bool
	stopConnectionReset     chan bool
	Client                  *SharedConnection
	workers                 []*Worker
	retryQueue              *retry.TransactionRetryQueue
	connectionResetInterval time.Duration
	internalState           uint32
	m                       sync.Mutex // To control Start/Stop races
	blockedList             *blockedEndpoints
	pointCountTelemetry     *retry.PointCountTelemetry
	stopDrops               *stopDropCounter
	inflight                *atomic.Int64 // transactions being processed by the workers
	retryBatchPending       *atomic.Int64 // transactions of the retry batch not yet dispatched
}

func newDomainForwarder(
	config config.Component,
	log log.Component,
	secrets secrets.Component,
	domain string,
	mrf bool,
	isLocal bool,
	retryQueue *retry.TransactionRetryQueue,
	concurrency concurrencyDomain,
	connectionResetInterval time.Duration,
	pointCountTelemetry *retry.PointCountTelemetry,
	transport http.RoundTripper) *domainForwarder {
	return &domainForwarder{
		config:                  config,
		log:                     log,
		secrets:                 secrets,
		isRetrying:              atomic.NewBool(false),
		isMRF:                   mrf,
		isLocal:                 isLocal,
		domain:                  domain,
		concurrency:             concurrency,
		retryQueue:              retryQueue,
		connectionResetInterval: connectionResetInterval,
		internalState:           Stopped,
		blockedList:             newBlockedEndpoints(config, log),
		pointCountTelemetry:     pointCountTelemetry,
		inflight:                atomic.NewInt64(0),
		retryBatchPending:       atomic.NewInt64(0),
		Client:                  NewSharedConnection(log, isLocal, concurrency, config, transport),
	}
}

func (f *domainForwarder) retryTransactions(_ time.Time) {
	// In case it takes more that flushInterval to sort and retry
	// transactions we skip a retry.
	if !f.isRetrying.CompareAndSwap(false, true) {
		f.log.Errorf("The forwarder is still retrying Transaction: this should never happens, you might want to lower the 'forwarder_retry_queue_payloads_max_size'")
		return
	}
	defer f.isRetrying.Store(false)

	droppedRetryQueueFull := 0
	droppedWorkerBusy := 0

	var transactions []transaction.Transaction
	var err error

	transactions, err = f.retryQueue.ExtractTransactions()
	if err != nil {
		f.log.Errorf("Error when getting transactions from the retry queue: %v", err)
	}
	f.retryBatchPending.Store(int64(len(transactions)))
	defer f.retryBatchPending.Store(0)

	transaction.SortByCreatedTimeAndPriority(transactions)

	blockedList := f.blockedList.startRetry()

	for _, t := range transactions {
		transactionEndpointName := t.GetEndpointName()

		if !blockedList.isBlockForRetry(t.GetTarget(), time.Now()) {
			select {
			case f.lowPrio <- t:
				transactionsRetriedByEndpoint.Add(transactionEndpointName, 1)
				transactionsRetried.Add(1)
				tlmTxRetried.Inc(f.domain, transactionEndpointName)
			default:
				dropCount := f.addToTransactionRetryQueue(t)
				tlmTxRequeued.Inc(f.domain, transactionEndpointName)
				droppedWorkerBusy += dropCount
			}
		} else {
			dropCount := f.addToTransactionRetryQueue(t)
			transactionsRequeued.Add(1)
			tlmTxRequeued.Inc(f.domain, transactionEndpointName)
			droppedRetryQueueFull += dropCount
		}
		f.retryBatchPending.Dec()
	}

	transactionCount := f.retryQueue.GetTransactionCount()
	transactionsRetryQueueSize.Set(int64(transactionCount))
	tlmTxRetryQueueSize.Set(float64(transactionCount), f.domain)

	if droppedRetryQueueFull+droppedWorkerBusy > 0 {
		f.log.Errorf("Dropped %d transactions in this retry attempt:%d for exceeding the retry queue payloads size limit of %d, %d because the workers are too busy",
			droppedRetryQueueFull+droppedWorkerBusy, droppedRetryQueueFull, f.retryQueue.GetMaxMemSizeInBytes(), droppedWorkerBusy)
	}
}

// addToRetryQueue adds t to the retry queue and returns the transactions lost, by endpoint name.
func (f *domainForwarder) addToRetryQueue(t transaction.Transaction) map[string]int {
	lost, err := f.retryQueue.Add(t)
	if err != nil {
		f.log.Errorf("Error when adding a transaction to the retry queue: %v", err)
	}
	return lost
}

// addToTransactionRetryQueue adds t to the retry queue and returns how many
// transactions were lost. Losses while stopping are counted as stop drops.
func (f *domainForwarder) addToTransactionRetryQueue(t transaction.Transaction) int {
	lost := f.addToRetryQueue(t)
	if f.stopDrops.isStopping() {
		f.stopDrops.addAll(dropReasonRetryQueueNotPersisted, lost)
	}
	return sumCounts(lost)
}

// requeueTransaction adds t to the retry queue and returns the transactions it
// lost, by endpoint name.
func (f *domainForwarder) requeueTransaction(t transaction.Transaction) map[string]int {
	lost := f.addToRetryQueue(t)
	retryQueueSize := f.retryQueue.GetTransactionCount()
	transactionsRequeuedByEndpoint.Add(t.GetEndpointName(), 1)
	transactionsRequeued.Add(1)
	transactionsRetryQueueSize.Set(int64(retryQueueSize))
	tlmTxRetryQueueSize.Set(float64(retryQueueSize), f.domain)
	return lost
}

func (f *domainForwarder) handleFailedTransactions() {
	ticker := time.NewTicker(flushInterval)
	for {
		select {
		case tickTime := <-ticker.C:
			f.retryTransactions(tickTime)
		case t := <-f.requeuedTransaction:
			f.requeueTransaction(t)
		case <-f.stopRetry:
			ticker.Stop()
			return
		}
	}
}

// scheduleConnectionResets signals the workers to recreate their connections to DD
// at the configured interval
func (f *domainForwarder) scheduleConnectionResets() {
	ticker := time.NewTicker(f.connectionResetInterval)
	for {
		select {
		case <-ticker.C:
			f.log.Debugf("Scheduling reset of connections used for domain: %q", f.domain)
			f.resetConnections()
		case <-f.stopConnectionReset:
			ticker.Stop()
			return
		}
	}
}

func (f *domainForwarder) init() {
	highPrioBuffSize := f.config.GetInt("forwarder_high_prio_buffer_size")
	lowPrioBuffSize := f.config.GetInt("forwarder_low_prio_buffer_size")
	requeuedTransactionBuffSize := f.config.GetInt("forwarder_requeue_buffer_size")

	f.highPrio = make(chan transaction.Transaction, highPrioBuffSize)
	f.lowPrio = make(chan transaction.Transaction, lowPrioBuffSize)
	f.requeuedTransaction = make(chan transaction.Transaction, requeuedTransactionBuffSize)
	f.stopRetry = make(chan bool)
	f.stopConnectionReset = make(chan bool)
	f.workers = []*Worker{}
}

// Start starts a domainForwarder.
func (f *domainForwarder) Start() error {
	// Lock so we can't stop a Forwarder while is starting
	f.m.Lock()
	defer f.m.Unlock()

	if f.internalState == Started {
		return errors.New("the forwarder is already started")
	}

	// reset internal state to purge transactions from past starts
	f.init()

	f.concurrency.start()
	for i := 0; i < f.concurrency.numWorkers(); i++ {
		w := NewWorker(f.config, f.log, f.secrets, f.highPrio, f.lowPrio, f.requeuedTransaction, f.blockedList, f.pointCountTelemetry, f.Client, f.concurrency)
		w.stopDrops = f.stopDrops
		w.inflight = f.inflight
		w.Start()
		f.workers = append(f.workers, w)
	}
	go f.handleFailedTransactions()
	if f.connectionResetInterval != 0 {
		go f.scheduleConnectionResets()
	}

	f.internalState = Started
	return nil
}

// resetConnections resets the connections by replacing the HTTP client used by
// the worker, in order to create new connections when the next transactions are processed.
// It must not be called while a transaction is being processed.
func (f *domainForwarder) resetConnections() {
	f.Client.ResetClient()
}

func newBearerAuthHTTPClient(maxConns int) *http.Client {
	return &http.Client{
		Transport: &http.Transport{
			Proxy: http.ProxyFromEnvironment,
			DialContext: (&net.Dialer{
				Timeout:   1 * time.Second,
				KeepAlive: 20 * time.Second,
			}).DialContext,
			ForceAttemptHTTP2:     false,
			TLSClientConfig:       &tls.Config{InsecureSkipVerify: true},
			TLSHandshakeTimeout:   5 * time.Second,
			MaxConnsPerHost:       maxConns,
			MaxIdleConnsPerHost:   1,
			IdleConnTimeout:       60 * time.Second,
			ExpectContinueTimeout: 1 * time.Second,
			ResponseHeaderTimeout: 3 * time.Second,
		},
		Timeout: 10 * time.Second,
	}
}

// NewHTTPClient creates a new http.Client
func NewHTTPClient(config config.Component, numberOfWorkers int, log log.Component) *http.Client {
	transport := NewHTTPTransport(config, numberOfWorkers, log)
	return &http.Client{
		Timeout:   config.GetDuration("forwarder_timeout") * time.Second,
		Transport: transport,
	}
}

// NewHTTPTransport creates a new http.Transport
func NewHTTPTransport(config config.Component, numberOfWorkers int, log log.Component) *http.Transport {
	var transport *http.Transport

	transportConfig := config.Get("forwarder_http_protocol")

	switch transportConfig {
	case "http1":
		transport = httputils.CreateHTTPTransport(config, httputils.MaxConnsPerHost(numberOfWorkers))
	case "auto":
		transport = httputils.CreateHTTPTransport(config, httputils.WithHTTP2(), httputils.MaxConnsPerHost(numberOfWorkers))
	default:
		log.Warnf("Invalid http_protocol '%v', falling back to 'auto'", transportConfig)
		transport = httputils.CreateHTTPTransport(config, httputils.WithHTTP2(), httputils.MaxConnsPerHost(numberOfWorkers))
	}

	return transport
}

// Stop stops a domainForwarder and persists retryable queued transactions when
// disk storage is enabled.
func (f *domainForwarder) Stop(purgeHighPrio bool) {
	// Lock so we can't start a Forwarder while is stopping
	f.m.Lock()
	defer f.m.Unlock()

	if f.internalState == Stopped {
		f.log.Warnf("the forwarder is already stopped")
		return
	}

	if f.connectionResetInterval != 0 {
		f.stopConnectionReset <- true
	}
	f.stopRetry <- true
	for _, w := range f.workers {
		w.Stop(purgeHighPrio)
	}
	f.concurrency.stop()
	f.workers = []*Worker{}
	close(f.highPrio)
	close(f.lowPrio)
	close(f.requeuedTransaction)

	// Nothing sends highPrio transactions left after the workers stopped.
	for t := range f.highPrio {
		f.stopDrops.add(t.GetEndpointName(), dropReasonRetryQueueNotPersisted, 1)
	}
	for t := range f.requeuedTransaction {
		f.stopDrops.addAll(dropReasonRetryQueueNotPersisted, f.requeueTransaction(t))
	}
	for t := range f.highPrio {
		f.requeueTransaction(t)
	}
	for t := range f.lowPrio {
		f.stopDrops.addAll(dropReasonRetryQueueNotPersisted, f.requeueTransaction(t))
	}
	f.stopDrops.domainFlushing(f.domain, f.retryQueue.GetTransactionCount())
	notPersisted, err := f.retryQueue.FlushToDisk()
	if err != nil {
		f.log.Errorf("Error when flushing the retry queue to disk: %v", err)
	}
	f.stopDrops.domainStopped(f.domain, notPersisted)

	f.log.Info("domainForwarder stopped")
	f.internalState = Stopped
}

// pendingCount returns the number of transactions in flight or queued and not
// yet sent or persisted. It does not block, so it is safe to call while Stop runs.
func (f *domainForwarder) pendingCount() int {
	// Read the retry queue first: a transaction moving from a channel to the
	// retry queue is then missed rather than counted twice.
	count := f.retryQueue.GetTransactionCountNonBlocking()
	return count + int(f.retryBatchPending.Load()) + len(f.highPrio) + len(f.lowPrio) + len(f.requeuedTransaction) + int(f.inflight.Load())
}

func (f *domainForwarder) State() uint32 {
	// Lock so we can't start/stop a Forwarder while getting its state
	f.m.Lock()
	defer f.m.Unlock()

	return f.internalState
}

func (f *domainForwarder) sendHTTPTransactions(t transaction.Transaction) {
	if !f.shouldSendHTTPTransaction(t) {
		return
	}

	// We don't want to block the collector if the highPrio queue is full
	select {
	case f.highPrio <- t:
	default:
		f.addToTransactionRetryQueue(t)
		highPriorityQueueFull.Add(1)
		tlmTxHighPriorityQueueFull.Inc(f.domain, t.GetEndpointName())
		f.log.Debugf("Adding the transaction to the retry queue because the forwarder input queue for %s is full; consider increasing forwarder_num_workers", f.domain)
	}
}

func (f *domainForwarder) sendHTTPTransactionDirect(ctx context.Context, t *transaction.HTTPTransaction) error {
	if !f.shouldSendHTTPTransaction(t) {
		return nil
	}

	target := t.GetTarget()
	if f.blockedList.isBlockForSend(target, time.Now()) {
		return fmt.Errorf("too many errors for endpoint %q", target)
	}

	var completionErr error
	completionHandler := t.CompletionHandler
	t.CompletionHandler = func(txn *transaction.HTTPTransaction, statusCode int, body []byte, err error) {
		completionErr = err
		if completionHandler != nil {
			completionHandler(txn, statusCode, body, err)
		}
	}

	// completionErr reports the cancellation of a non-retryable transaction.
	if err := t.Process(ctx, f.config, f.log, f.secrets, f.Client.GetClient(), f.pointCountTelemetry); err != nil && !errors.Is(err, transaction.ErrCancelledNotRetried) {
		f.blockedList.close(target, time.Now())
		return err
	}
	if completionErr != nil {
		f.blockedList.close(target, time.Now())
		return completionErr
	}

	f.blockedList.recover(target, time.Now())
	return nil
}

func (f *domainForwarder) shouldSendHTTPTransaction(t transaction.Transaction) bool {
	// Metadata types should always be submitted in dual-shipping fashion - no special considerations for
	// Metadata transactions.
	if f.isMRF && t.GetKind() != transaction.Metadata {
		if f.State() == Disabled {
			if f.config.GetBool("multi_region_failover.enabled") && f.config.GetBool("multi_region_failover.failover_metrics") {
				f.m.Lock()
				f.internalState = Started
				f.m.Unlock()
				f.log.Debugf("Forwarder for domain %v has been failed over to, enabling it for HA.", t.GetTarget())
			} else {
				f.log.Debugf("Forwarder for domain %v is disabled; dropping transaction for this domain.", t.GetTarget())
				return false
			}
		} else {
			if (!f.config.GetBool("multi_region_failover.enabled") || !f.config.GetBool("multi_region_failover.failover_metrics")) && f.State() != Disabled {
				f.m.Lock()
				f.internalState = Disabled
				f.m.Unlock()
				f.log.Infof("Forwarder for domain %v was disabled; transactions will be dropped for this domain.", t.GetTarget())
				return false
			}
		}
	}

	return true
}
