// Unless explicitly stated otherwise all files in this repository are licensed
// under the Apache License Version 2.0.
// This product includes software developed at Datadog (https://www.datadoghq.com/).
// Copyright 2016-present Datadog, Inc.

package worker

import (
	"errors"
	"expvar"
	"fmt"

	"github.com/DataDog/datadog-agent/pkg/collector/runner/expvars"
)

// OverviewData - a summary of the workers in the system.
// All of the fields describe the non-excluded workers only (see
// expvars.WorkerStats.Excluded), so they reflect the pool that is actually
// available to schedule checks on.
type OverviewData struct {
	TotalWorkers         int
	Threshold            float64
	WorkersOverThreshold []string
	AverageUtilization   float64
	// MaxUtilization is the utilization of the most loaded worker, or 0 when
	// there are no workers to report on.
	MaxUtilization float64
}

// UtilizationMonitor - manages the checking of the worker utilization
type UtilizationMonitor struct {
	Threshold float64
}

// NewUtilizationMonitor - creates a new UtilizationMonitor
func NewUtilizationMonitor(threshold float64) *UtilizationMonitor {
	return &UtilizationMonitor{
		Threshold: threshold,
	}
}

// GetWorkerUtilization - returns the current utilization for a specific worker
func (m *UtilizationMonitor) GetWorkerUtilization(workerName string) (float64, error) {
	// Retrieve the worker instance data from expvars (needs several expvar lookups)
	// Race conditions are possible here since expvar is global state

	// Get instances map using the new getter function
	instancesMap := expvars.GetWorkerInstances()
	if instancesMap == nil {
		return 0.0, errors.New("worker instances not found in expvars")
	}

	// Look for the specific worker
	worker := instancesMap.Get(workerName)
	if worker == nil {
		return 0.0, fmt.Errorf("worker %s not found", workerName)
	}
	workerStats, ok := worker.(*expvars.WorkerStats)
	if !ok {
		return 0.0, fmt.Errorf("unable to retrieve utilization for worker %s", workerName)
	}

	return workerStats.Utilization, nil
}

// GetAllWorkerUtilizations - returns utilization data for all non-excluded workers
func (m *UtilizationMonitor) GetAllWorkerUtilizations() (map[string]float64, error) {
	// Retrieve the worker instance data from expvars (needs several expvar lookups)
	// Race conditions are possible here since expvar is global state

	// Get instances map
	instancesMap := expvars.GetWorkerInstances()
	if instancesMap == nil {
		return nil, errors.New("worker instances not found in expvars")
	}

	// Add non-excluded data to the return map
	// Workers are excluded if they are not representative of actual utilization
	utilizations := make(map[string]float64)
	instancesMap.Do(func(kv expvar.KeyValue) {
		if workerStats, ok := kv.Value.(*expvars.WorkerStats); ok && !workerStats.Excluded {
			utilizations[kv.Key] = workerStats.Utilization
		}
	})

	return utilizations, nil
}

// GetWorkerOverview - returns detailed status information about workers
func (m *UtilizationMonitor) GetWorkerOverview() (OverviewData, error) {
	overview := OverviewData{
		TotalWorkers:         0,
		Threshold:            m.Threshold,
		WorkersOverThreshold: make([]string, 0),
		AverageUtilization:   0.0,
		MaxUtilization:       0.0,
	}

	utilizations, err := m.GetAllWorkerUtilizations()
	if err != nil {
		return overview, err
	}

	overview.TotalWorkers = len(utilizations)
	totalUtilization := 0.0

	for workerName, utilization := range utilizations {
		totalUtilization += utilization
		if utilization > overview.MaxUtilization {
			overview.MaxUtilization = utilization
		}
		if utilization >= m.Threshold {
			overview.WorkersOverThreshold = append(overview.WorkersOverThreshold, workerName)
		}
	}

	if len(utilizations) > 0 {
		overview.AverageUtilization = totalUtilization / float64(len(utilizations))
	}

	return overview, nil
}
