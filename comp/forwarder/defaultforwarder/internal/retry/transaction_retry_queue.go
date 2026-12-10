// Unless explicitly stated otherwise all files in this repository are licensed
// under the Apache License Version 2.0.
// This product includes software developed at Datadog (https://www.datadoghq.com/).
// Copyright 2016-present Datadog, Inc.

package retry

import (
	"errors"
	"fmt"
	"sync"
	"sync/atomic"

	log "github.com/DataDog/datadog-agent/comp/core/log/def"
	"github.com/DataDog/datadog-agent/comp/forwarder/defaultforwarder/resolver"
	"github.com/DataDog/datadog-agent/comp/forwarder/defaultforwarder/transaction"
)

// TransactionDiskStorage is an interface to store and load transactions from disk
type TransactionDiskStorage interface {
	Store([]transaction.Transaction) error
	ExtractLast() ([]transaction.Transaction, error)
	GetDiskSpaceUsed() int64
}

// TransactionRetryQueue stores transactions in memory and flush them to disk when the memory
// limit is exceeded.
type TransactionRetryQueue struct {
	transactions          []transaction.Transaction
	currentMemSizeInBytes int
	maxMemSizeInBytes     int
	flushToStorageRatio   float64
	optionalStorage       TransactionDiskStorage
	telemetry             TransactionRetryQueueTelemetry
	pointCountTelemetry   *PointCountTelemetry
	mutex                 sync.RWMutex
	// inMemoryCount mirrors len(transactions) so it can be read without the lock.
	inMemoryCount atomic.Int64
}

// BuildTransactionRetryQueue builds a new instance of TransactionRetryQueue
func BuildTransactionRetryQueue(
	log log.Component,
	maxMemSizeInBytes int,
	flushToStorageRatio float64,
	optionalDomainFolderPath string,
	optionalDiskUsageLimit *DiskUsageLimit,
	resolver resolver.DomainResolver,
	pointCountTelemetry *PointCountTelemetry) *TransactionRetryQueue {
	var storage TransactionDiskStorage
	var err error
	domain := resolver.GetBaseDomain()

	if optionalDomainFolderPath != "" && optionalDiskUsageLimit != nil {
		serializer := NewHTTPTransactionsSerializer(log, resolver)
		storage, err = newOnDiskRetryQueue(log, serializer, optionalDomainFolderPath, optionalDiskUsageLimit, newOnDiskRetryQueueTelemetry(resolver.GetBaseDomain()), pointCountTelemetry)

		// If the storage on disk cannot be used, log the error and continue.
		// Returning `nil, err` would mean not using `TransactionRetryQueue` and so not using `forwarder_retry_queue_payloads_max_size` config.
		if err != nil {
			log.Errorf("Error when creating the file storage: %v", err)
		}
	}

	return NewTransactionRetryQueue(
		storage,
		maxMemSizeInBytes,
		flushToStorageRatio,
		NewTransactionRetryQueueTelemetry(domain),
		pointCountTelemetry)
}

// NewTransactionRetryQueue creates a new instance of NewTransactionRetryQueue
func NewTransactionRetryQueue(
	optionalTransactionStorage TransactionDiskStorage,
	maxMemSizeInBytes int,
	flushToStorageRatio float64,
	telemetry TransactionRetryQueueTelemetry,
	pointCountTelemetry *PointCountTelemetry) *TransactionRetryQueue {
	return &TransactionRetryQueue{
		maxMemSizeInBytes:   maxMemSizeInBytes,
		flushToStorageRatio: flushToStorageRatio,
		optionalStorage:     optionalTransactionStorage,
		telemetry:           telemetry,
		pointCountTelemetry: pointCountTelemetry,
	}
}

// Add adds a new transaction and flush transactions to disk if the memory limit is exceeded.
// The amount of transactions flushed to disk is control by
// `flushToStorageRatio` which is the ratio of the transactions to be flushed.
// Consider the following payload sizes 10, 20, 30, 40, 15 with `maxMemSizeInBytes=100` and
// `flushToStorageRatio=0.6`
// When adding the last payload `15`, the buffer becomes full (10+20+30+40+15 > 100) and
// 100*0.6=60 bytes must be flushed on disk.
// The first 3 transactions are flushed to the disk as 10 + 20 + 30 >= 60
// If disk serialization failed or is not enabled, remove old transactions such as
// `currentMemSizeInBytes` <= `maxMemSizeInBytes`
// It returns the number of transactions lost: dropped from memory or not stored on disk.
func (tc *TransactionRetryQueue) Add(t transaction.Transaction) (int, error) {
	lost, err := tc.AddReportingLost(t)
	total := 0
	for _, n := range lost {
		total += n
	}
	return total, err
}

// AddReportingLost is Add, returning the transactions lost by endpoint name.
func (tc *TransactionRetryQueue) AddReportingLost(t transaction.Transaction) (map[string]int, error) {
	tc.mutex.Lock()
	defer tc.mutex.Unlock()

	lost := map[string]int{}
	var diskErr error
	payloadSize := t.GetPayloadSize()
	if tc.optionalStorage != nil {
		payloadsGroupToFlush := tc.extractTransactionsForDisk(payloadSize)
		var diskErrs []error
		for _, payloads := range payloadsGroupToFlush {
			if err := tc.optionalStorage.Store(payloads); err != nil {
				diskErrs = append(diskErrs, err)
				// Assuming all payloads failed during serialization
				pointCountDroppped := 0
				for _, payload := range payloads {
					pointCountDroppped += payload.GetPointCount()
					lost[payload.GetEndpointName()]++
				}
				tc.onDropPoints(pointCountDroppped)
			} else {
				// Store skips transactions that are not storable on disk.
				for _, payload := range payloads {
					if !transaction.IsStorableOnDisk(payload) {
						lost[payload.GetEndpointName()]++
					}
				}
			}
		}
		diskErr = errors.Join(diskErrs...)
		if diskErr != nil {
			diskErr = fmt.Errorf("Cannot store transactions on disk: %v", diskErr)
			tc.telemetry.incErrorsCount()
		}
	}

	// If disk serialization failed or is not enabled, make sure `currentMemSizeInBytes` <= `maxMemSizeInBytes`
	payloadSizeInBytesToDrop := (tc.currentMemSizeInBytes + payloadSize) - tc.maxMemSizeInBytes
	if payloadSizeInBytesToDrop > 0 {
		transactions := tc.extractTransactionsFromMemory(payloadSizeInBytesToDrop)
		pointCountDroppped := 0
		for _, tr := range transactions {
			pointCountDroppped += tr.GetPointCount()
			lost[tr.GetEndpointName()]++
		}
		tc.onDropPoints(pointCountDroppped)
		tc.telemetry.addTransactionsDropped(transactions)
	}

	tc.transactions = append(tc.transactions, t)
	tc.inMemoryCount.Store(int64(len(tc.transactions)))
	tc.currentMemSizeInBytes += payloadSize
	tc.telemetry.setCurrentMemSizeInBytes(tc.currentMemSizeInBytes)
	tc.telemetry.setTransactionsCount(len(tc.transactions))

	return lost, diskErr
}

func (tc *TransactionRetryQueue) onDropPoints(count int) {
	tc.telemetry.addPointDroppedCount(count)
	tc.pointCountTelemetry.OnPointDropped(count)
}

// ExtractTransactions extracts transactions from the container.
// If some transactions exist in memory extract them otherwise extract transactions
// from the disk.
// No transactions are in memory after calling this method.
func (tc *TransactionRetryQueue) ExtractTransactions() ([]transaction.Transaction, error) {
	tc.mutex.Lock()
	defer tc.mutex.Unlock()

	var transactions []transaction.Transaction
	var err error
	if len(tc.transactions) > 0 {
		transactions = tc.transactions
		tc.transactions = nil
		tc.inMemoryCount.Store(0)
	} else if tc.optionalStorage != nil {
		transactions, err = tc.optionalStorage.ExtractLast()
		if err != nil {
			tc.telemetry.incErrorsCount()
			return nil, err
		}
	}
	tc.currentMemSizeInBytes = 0
	tc.telemetry.setCurrentMemSizeInBytes(tc.currentMemSizeInBytes)
	tc.telemetry.setTransactionsCount(len(tc.transactions))
	return transactions, nil
}

// GetTransactionCount gets the number of transactions in the container
func (tc *TransactionRetryQueue) GetTransactionCount() int {
	tc.mutex.RLock()
	defer tc.mutex.RUnlock()

	return len(tc.transactions)
}

// GetTransactionCountNonBlocking returns the number of transactions in memory without
// waiting for the lock, which disk I/O can hold for long.
func (tc *TransactionRetryQueue) GetTransactionCountNonBlocking() int {
	return int(tc.inMemoryCount.Load())
}

// GetMaxMemSizeInBytes gets the maximum memory usage for storing transactions
func (tc *TransactionRetryQueue) GetMaxMemSizeInBytes() int {
	tc.mutex.RLock()
	defer tc.mutex.RUnlock()

	return tc.maxMemSizeInBytes
}

// GetDiskSpaceUsed returns the current disk space used for storing transactions.
func (tc *TransactionRetryQueue) GetDiskSpaceUsed() int64 {
	tc.mutex.RLock()
	defer tc.mutex.RUnlock()
	if tc.optionalStorage != nil {
		return tc.optionalStorage.GetDiskSpaceUsed()
	}
	return 0
}

// FlushToDisk is called on shutdown and persists all transactions to disk. The normal limits
// on capacity still apply, and the same rules are followed as during normal operation in terms
// of which transactions are dropped and which are persisted.
// It returns the number of transactions not persisted, by endpoint name: all of them when disk
// storage is disabled (they stay in memory) or fails, otherwise those not storable on disk.
func (tc *TransactionRetryQueue) FlushToDisk() (map[string]int, error) {
	tc.mutex.Lock()
	defer tc.mutex.Unlock()

	notPersisted := map[string]int{}
	if tc.optionalStorage == nil {
		for _, t := range tc.transactions {
			notPersisted[t.GetEndpointName()]++
		}
		return notPersisted, nil
	}
	transactions := tc.extractTransactionsFromMemory(tc.maxMemSizeInBytes)
	err := tc.optionalStorage.Store(transactions)
	for _, t := range transactions {
		if err != nil || !transaction.IsStorableOnDisk(t) {
			notPersisted[t.GetEndpointName()]++
		}
	}
	return notPersisted, err
}

func (tc *TransactionRetryQueue) extractTransactionsForDisk(payloadSize int) [][]transaction.Transaction {
	sizeInBytesToFlush := int(float64(tc.maxMemSizeInBytes) * tc.flushToStorageRatio)
	var payloadsGroupToFlush [][]transaction.Transaction
	for tc.currentMemSizeInBytes+payloadSize > tc.maxMemSizeInBytes && len(tc.transactions) > 0 {
		// Flush the N last (lowest-priority/oldest) transactions whose payload size sum is greater than `sizeInBytesToFlush`
		transactions := tc.extractTransactionsFromMemory(sizeInBytesToFlush)

		if len(transactions) == 0 {
			// Happens when `sizeInBytesToFlush == 0`
			// Avoid infinite loop
			break
		}
		payloadsGroupToFlush = append(payloadsGroupToFlush, transactions)
	}

	return payloadsGroupToFlush
}

// Extracts transactions whose combined payload size is not less than `payloadSizeInBytesToExtract`.
func (tc *TransactionRetryQueue) extractTransactionsFromMemory(payloadSizeInBytesToExtract int) []transaction.Transaction {
	i := len(tc.transactions) - 1
	sizeInBytesExtracted := 0
	var transactionsExtracted []transaction.Transaction

	// SortByCreatedTimeAndPriority places high-priority/newest transactions at the
	// front (index 0) and low-priority/oldest at the tail. Extracting from the tail
	// evicts the least-valuable transactions first and lets us shrink the slice
	// with a simple reslice instead of cutting from the front, so this way we
	// preserve the capacity.
	transaction.SortByCreatedTimeAndPriority(tc.transactions)
	for ; i >= 0 && sizeInBytesExtracted < payloadSizeInBytesToExtract; i-- {
		transaction := tc.transactions[i]
		sizeInBytesExtracted += transaction.GetPayloadSize()
		transactionsExtracted = append(transactionsExtracted, transaction)
		tc.transactions[i] = nil
	}

	tc.transactions = tc.transactions[:i+1]
	tc.inMemoryCount.Store(int64(len(tc.transactions)))
	tc.currentMemSizeInBytes -= sizeInBytesExtracted
	return transactionsExtracted
}
