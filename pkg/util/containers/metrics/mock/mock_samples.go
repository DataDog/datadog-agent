// Unless explicitly stated otherwise all files in this repository are licensed
// under the Apache License Version 2.0.
// This product includes software developed at Datadog (https://www.datadoghq.com/).
// Copyright 2016-present Datadog, Inc.

//go:build test

package mock

import (
	"github.com/DataDog/datadog-agent/pkg/util/containers/metrics"
)

// GetFullSampleContainerEntry returns a sample MockContainerEntry with
func GetFullSampleContainerEntry() ContainerEntry {
	return ContainerEntry{
		Error: nil,
		NetworkStats: &metrics.ContainerNetworkStats{
			BytesSent:   new(42.0),
			BytesRcvd:   new(43.0),
			PacketsSent: new(420.0),
			PacketsRcvd: new(421.0),
			Interfaces: map[string]metrics.InterfaceNetStats{
				"eth42": {
					BytesSent:   new(42.0),
					BytesRcvd:   new(43.0),
					PacketsSent: new(420.0),
					PacketsRcvd: new(421.0),
				},
			},
		},
		ContainerStats: &metrics.ContainerStats{
			CPU: &metrics.ContainerCPUStats{
				Total:            new(100.0),
				System:           new(200.0),
				User:             new(300.0),
				Shares:           new(400.0),
				Limit:            new(50.0),
				ElapsedPeriods:   new(500.0),
				ThrottledPeriods: new(0.0),
				ThrottledTime:    new(100.0),
				PartialStallTime: new(96000.0),
			},
			Memory: &metrics.ContainerMemStats{
				UsageTotal:       new(42000.0),
				KernelMemory:     new(40.0),
				Limit:            new(42000.0),
				SwapLimit:        new(500.0),
				Softlimit:        new(40000.0),
				RSS:              new(300.0),
				WorkingSet:       new(350.0),
				Cache:            new(200.0),
				Swap:             new(0.0),
				OOMEvents:        new(10.0),
				PartialStallTime: new(97000.0),
				Peak:             new(50000.0),

				Pgfault:    new(97001.0),
				Pgmajfault: new(50002.0),

				// extended metrics
				Shmem:         new(1481.0),
				FileMapped:    new(1482.0),
				FileDirty:     new(1483.0),
				FileWriteback: new(1484.0),
				RefaultAnon:   new(1485.0),
				RefaultFile:   new(1486.0),

				PageTables:   new(661.0),
				ActiveAnon:   new(662.0),
				InactiveAnon: new(663.0),
				ActiveFile:   new(664.0),
				InactiveFile: new(665.0),
				Unevictable:  new(666.0),
			},
			IO: &metrics.ContainerIOStats{
				Devices: map[string]metrics.DeviceIOStats{
					"/dev/foo": {
						ReadBytes:       new(100.0),
						WriteBytes:      new(200.0),
						ReadOperations:  new(10.0),
						WriteOperations: new(20.0),
					},
					"/dev/bar": {
						ReadBytes:       new(100.0),
						WriteBytes:      new(200.0),
						ReadOperations:  new(10.0),
						WriteOperations: new(20.0),
					},
				},
				ReadBytes:        new(200.0),
				WriteBytes:       new(400.0),
				ReadOperations:   new(20.0),
				WriteOperations:  new(40.0),
				PartialStallTime: new(98000.0),
			},
			PID: &metrics.ContainerPIDStats{
				ThreadCount: new(10.0),
				ThreadLimit: new(20.0),
			},
		},
		OpenFiles: new(uint64(200)),
		PIDs:      []int{4, 2},
	}
}
