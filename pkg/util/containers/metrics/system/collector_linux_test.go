// Unless explicitly stated otherwise all files in this repository are licensed
// under the Apache License Version 2.0.
// This product includes software developed at Datadog (https://www.datadoghq.com/).
// Copyright 2016-present Datadog, Inc.

//go:build linux

package system

import (
	"errors"
	"testing"

	"github.com/DataDog/datadog-agent/pkg/util/cgroups"
	"github.com/DataDog/datadog-agent/pkg/util/containers/metrics/provider"
	utilsystem "github.com/DataDog/datadog-agent/pkg/util/system"

	"github.com/google/go-cmp/cmp"
	"github.com/stretchr/testify/assert"
)

func TestBuildContainerMetrics(t *testing.T) {
	tests := []struct {
		name      string
		cg        cgroups.Cgroup
		wantStats *provider.ContainerStats
		wantErr   bool
	}{
		{
			name: "everything empty",
			cg: &cgroups.MockCgroup{
				CPUError:    errors.New("not found"),
				MemoryError: errors.New("not found"),
				IOError:     errors.New("not found"),
				PIDError:    errors.New("not found"),
			},
			wantStats: nil,
			wantErr:   true,
		},
		{
			name: "structs with all stats",
			cg: &cgroups.MockCgroup{
				CPU: &cgroups.CPUStats{
					Total:            new(uint64(100)),
					System:           new(uint64(200)),
					User:             new(uint64(300)),
					Shares:           new(uint64(400)),
					ElapsedPeriods:   new(uint64(500)),
					ThrottledPeriods: new(uint64(0)),
					ThrottledTime:    new(uint64(100)),
					CPUCount:         new(uint64(10)),
					SchedulerPeriod:  new(uint64(100)),
					SchedulerQuota:   new(uint64(50)),
					PSISome: cgroups.PSIStats{
						Total: new(uint64(96)),
					},
				},
				Memory: &cgroups.MemoryStats{
					UsageTotal:    new(uint64(10000)),
					KernelMemory:  new(uint64(40)),
					Limit:         new(uint64(42000)),
					LowThreshold:  new(uint64(40000)),
					RSS:           new(uint64(300)),
					Cache:         new(uint64(200)),
					Shmem:         new(uint64(1001)),
					FileMapped:    new(uint64(1002)),
					FileDirty:     new(uint64(1003)),
					FileWriteback: new(uint64(1004)),
					PageTables:    new(uint64(1005)),
					InactiveAnon:  new(uint64(1006)),
					ActiveAnon:    new(uint64(1007)),
					InactiveFile:  new(uint64(1008)),
					ActiveFile:    new(uint64(1009)),
					Unevictable:   new(uint64(1010)),
					Swap:          new(uint64(0)),
					SwapLimit:     new(uint64(500)),
					OOMEvents:     new(uint64(10)),
					Peak:          new(uint64(1024)),
					PSISome: cgroups.PSIStats{
						Total: new(uint64(97)),
					},
				},
				IOStats: &cgroups.IOStats{
					ReadBytes:       new(uint64(100)),
					WriteBytes:      new(uint64(200)),
					ReadOperations:  new(uint64(10)),
					WriteOperations: new(uint64(20)),
					PSISome: cgroups.PSIStats{
						Total: new(uint64(98)),
					},
					// Device will be ignored as no matching device name
					Devices: map[string]cgroups.DeviceIOStats{
						"foo": {
							ReadBytes:       new(uint64(100)),
							WriteBytes:      new(uint64(200)),
							ReadOperations:  new(uint64(10)),
							WriteOperations: new(uint64(20)),
						},
					},
				},
				PIDStats: &cgroups.PIDStats{
					HierarchicalThreadCount: new(uint64(10)),
					HierarchicalThreadLimit: new(uint64(20)),
				},
				PIDs: []int{4, 2},
			},
			wantStats: &provider.ContainerStats{
				CPU: &provider.ContainerCPUStats{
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
				Memory: &provider.ContainerMemStats{
					UsageTotal:       new(10000.0),
					WorkingSet:       new(8992.0),
					KernelMemory:     new(40.0),
					Limit:            new(42000.0),
					Softlimit:        new(40000.0),
					RSS:              new(300.0),
					Cache:            new(200.0),
					Swap:             new(0.0),
					SwapLimit:        new(500.0),
					OOMEvents:        new(10.0),
					PartialStallTime: new(97000.0),
					Peak:             new(1024.0),
					Shmem:            new(1001.0),
					FileMapped:       new(1002.0),
					FileDirty:        new(1003.0),
					FileWriteback:    new(1004.0),
					PageTables:       new(1005.0),
					InactiveAnon:     new(1006.0),
					ActiveAnon:       new(1007.0),
					InactiveFile:     new(1008.0),
					ActiveFile:       new(1009.0),
					Unevictable:      new(1010.0),
				},
				IO: &provider.ContainerIOStats{
					ReadBytes:        new(100.0),
					WriteBytes:       new(200.0),
					ReadOperations:   new(10.0),
					WriteOperations:  new(20.0),
					PartialStallTime: new(98000.0),
				},
				PID: &provider.ContainerPIDStats{
					ThreadCount: new(10.0),
					ThreadLimit: new(20.0),
				},
			},
			wantErr: false,
		},
		{
			name: "structs with partial errors",
			cg: &cgroups.MockCgroup{
				CPU: &cgroups.CPUStats{
					Total:            new(uint64(100)),
					System:           new(uint64(200)),
					User:             new(uint64(300)),
					Shares:           new(uint64(400)),
					ElapsedPeriods:   new(uint64(500)),
					ThrottledPeriods: new(uint64(0)),
					ThrottledTime:    new(uint64(100)),
					CPUCount:         new(uint64(10)),
					SchedulerPeriod:  new(uint64(100)),
					SchedulerQuota:   new(uint64(50)),
				},
				Memory: &cgroups.MemoryStats{
					UsageTotal:   new(uint64(100)),
					KernelMemory: new(uint64(40)),
					Limit:        new(uint64(42000)),
					LowThreshold: new(uint64(40000)),
					RSS:          new(uint64(300)),
					Cache:        new(uint64(200)),
					Swap:         new(uint64(0)),
					SwapLimit:    new(uint64(500)),
					OOMEvents:    new(uint64(10)),
				},
				IOStats: &cgroups.IOStats{
					ReadBytes:       new(uint64(100)),
					WriteBytes:      new(uint64(200)),
					ReadOperations:  new(uint64(10)),
					WriteOperations: new(uint64(20)),
					// Device will be ignored as no matching device name
					Devices: map[string]cgroups.DeviceIOStats{
						"foo": {
							ReadBytes:       new(uint64(100)),
							WriteBytes:      new(uint64(200)),
							ReadOperations:  new(uint64(10)),
							WriteOperations: new(uint64(20)),
						},
					},
				},
				PIDStats:  nil,
				PIDError:  errors.New("unable to get PIDs"),
				PIDsError: errors.New("unable to get PIDs"),
			},
			wantStats: &provider.ContainerStats{
				CPU: &provider.ContainerCPUStats{
					Total:            new(100.0),
					System:           new(200.0),
					User:             new(300.0),
					Shares:           new(400.0),
					Limit:            new(50.0),
					ElapsedPeriods:   new(500.0),
					ThrottledPeriods: new(0.0),
					ThrottledTime:    new(100.0),
				},
				Memory: &provider.ContainerMemStats{
					UsageTotal:   new(100.0),
					KernelMemory: new(40.0),
					Limit:        new(42000.0),
					Softlimit:    new(40000.0),
					RSS:          new(300.0),
					Cache:        new(200.0),
					Swap:         new(0.0),
					SwapLimit:    new(500.0),
					OOMEvents:    new(10.0),
				},
				IO: &provider.ContainerIOStats{
					ReadBytes:       new(100.0),
					WriteBytes:      new(200.0),
					ReadOperations:  new(10.0),
					WriteOperations: new(20.0),
				},
			},
			wantErr: false,
		},
		{
			name: "limit cpu count no quota",
			cg: &cgroups.MockCgroup{
				CPU: &cgroups.CPUStats{
					CPUCount: new(uint64(10)),
				},
			},
			wantStats: &provider.ContainerStats{
				CPU: &provider.ContainerCPUStats{
					Limit: new(1000.0),
				},
				PID:    &provider.ContainerPIDStats{},
				Memory: &provider.ContainerMemStats{},
				IO:     &provider.ContainerIOStats{},
			},
			wantErr: false,
		},
		{
			name: "limit no cpu count, no quota",
			cg: &cgroups.MockCgroup{
				CPU: &cgroups.CPUStats{},
			},
			wantStats: &provider.ContainerStats{
				CPU: &provider.ContainerCPUStats{
					Limit:          new(float64(utilsystem.HostCPUCount()) * 100),
					DefaultedLimit: true,
				},
				PID:    &provider.ContainerPIDStats{},
				Memory: &provider.ContainerMemStats{},
				IO:     &provider.ContainerIOStats{},
			},
			wantErr: false,
		},
		{
			name: "limit cpu count on parent",
			cg: &cgroups.MockCgroup{
				CPU: &cgroups.CPUStats{
					CPUCount: new(uint64(utilsystem.HostCPUCount())),
				},
				Parent: &cgroups.MockCgroup{
					CPU: &cgroups.CPUStats{
						CPUCount:        new(uint64(utilsystem.HostCPUCount())),
						SchedulerPeriod: new(uint64(100)),
						SchedulerQuota:  new(uint64(10)),
					},
				},
			},
			wantStats: &provider.ContainerStats{
				CPU: &provider.ContainerCPUStats{
					Limit: new(10.0),
				},
				PID:    &provider.ContainerPIDStats{},
				Memory: &provider.ContainerMemStats{},
				IO:     &provider.ContainerIOStats{},
			},
			wantErr: false,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			c := &systemCollector{}
			got, err := c.buildContainerMetrics(tt.cg, 0)
			if tt.wantErr {
				assert.NotNil(t, err)
			} else {
				assert.NoError(t, err)
			}
			if tt.wantStats != nil {
				tt.wantStats.Timestamp = got.Timestamp
			}
			assert.Empty(t, cmp.Diff(tt.wantStats, got))
		})
	}
}
