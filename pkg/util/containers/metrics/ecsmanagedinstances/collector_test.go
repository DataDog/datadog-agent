// Unless explicitly stated otherwise all files in this repository are licensed
// under the Apache License Version 2.0.
// This product includes software developed at Datadog (https://www.datadoghq.com/).
// Copyright 2025-present Datadog, Inc.

//go:build docker

package ecsmanagedinstances

import (
	"testing"
	"time"

	"github.com/stretchr/testify/assert"

	"github.com/DataDog/datadog-agent/pkg/util/containers/metrics/provider"
	v4 "github.com/DataDog/datadog-agent/pkg/util/ecs/metadata/v3or4"
)

func TestConvertEcsNetworkStats(t *testing.T) {
	testTimeStr := "2020-10-02T00:51:13.410254284Z"
	testTime, err := time.Parse(time.RFC3339Nano, testTimeStr)
	assert.NoError(t, err)

	type args struct {
		ecsStats *v4.ContainerStatsV4
	}
	tests := []struct {
		name string
		args args
		want *provider.ContainerNetworkStats
	}{
		{
			name: "nominal case",
			args: args{
				ecsStats: &v4.ContainerStatsV4{
					Timestamp: testTimeStr,
					Networks:  v4.NetStatsMap{"eth1": v4.NetStats{RxBytes: 2398415937, RxPackets: 1898631, TxBytes: 1259037719, TxPackets: 428002}},
				},
			},
			want: &provider.ContainerNetworkStats{
				Timestamp:   testTime,
				Interfaces:  map[string]provider.InterfaceNetStats{"eth1": {BytesRcvd: new(2398415937.0), PacketsRcvd: new(1898631.0), BytesSent: new(1259037719.0), PacketsSent: new(428002.0)}},
				BytesRcvd:   new(2398415937.0),
				PacketsRcvd: new(1898631.0),
				BytesSent:   new(1259037719.0),
				PacketsSent: new(428002.0),
			},
		},
		{
			name: "multiple interfaces",
			args: args{
				ecsStats: &v4.ContainerStatsV4{
					Timestamp: testTimeStr,
					Networks: v4.NetStatsMap{
						"eth0": v4.NetStats{RxBytes: 2398415937, RxPackets: 1898631, TxBytes: 1259037719, TxPackets: 428002},
						"eth1": v4.NetStats{TxBytes: 2398415936, TxPackets: 1898630, RxBytes: 1259037718, RxPackets: 428001},
					},
				},
			},
			want: &provider.ContainerNetworkStats{
				Timestamp: testTime,
				Interfaces: map[string]provider.InterfaceNetStats{
					"eth0": {BytesRcvd: new(2398415937.0), PacketsRcvd: new(1898631.0), BytesSent: new(1259037719.0), PacketsSent: new(428002.0)},
					"eth1": {BytesSent: new(2398415936.0), PacketsSent: new(1898630.0), BytesRcvd: new(1259037718.0), PacketsRcvd: new(428001.0)},
				},
				BytesRcvd:   new(3657453655.0),
				PacketsRcvd: new(2326632.0),
				BytesSent:   new(3657453655.0),
				PacketsSent: new(2326632.0),
			},
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			assert.EqualValues(t, tt.want, convertNetworkStats(tt.args.ecsStats))
		})
	}
}

func TestConvertEcsStats(t *testing.T) {
	testTimeStr := "2020-10-02T00:51:13.410254284Z"
	testTime, err := time.Parse(time.RFC3339Nano, testTimeStr)
	assert.NoError(t, err)

	type args struct {
		ecsStats *v4.ContainerStatsV4
	}
	tests := []struct {
		name string
		args args
		want *provider.ContainerStats
	}{
		{
			name: "nominal case",
			args: args{
				ecsStats: &v4.ContainerStatsV4{
					Timestamp: testTimeStr,
					CPU:       v4.CPUStats{Usage: v4.CPUUsage{Total: 1137691504, Kernelmode: 80000000, Usermode: 810000000}},
					Memory:    v4.MemStats{Usage: 6504448, Details: v4.DetailedMem{RSS: 4669440, Cache: 651264, PgFault: 42}},
					IO: v4.IOStats{
						BytesPerDeviceAndKind: []v4.OPStat{
							{
								Major: 202,
								Minor: 26368,
								Kind:  "Read",
								Value: 638976,
							},
							{
								Major: 202,
								Minor: 26368,
								Kind:  "Write",
								Value: 0,
							},
							{
								Major: 202,
								Minor: 26368,
								Kind:  "Sync",
								Value: 638976,
							},
							{
								Major: 202,
								Minor: 26368,
								Kind:  "Async",
								Value: 0,
							},
							{
								Major: 202,
								Minor: 26368,
								Kind:  "Total",
								Value: 638976,
							},
						},
						OPPerDeviceAndKind: []v4.OPStat{
							{
								Major: 202,
								Minor: 26368,
								Kind:  "Read",
								Value: 12,
							},
							{
								Major: 202,
								Minor: 26368,
								Kind:  "Write",
								Value: 0,
							},
							{
								Major: 202,
								Minor: 26368,
								Kind:  "Sync",
								Value: 12,
							},
							{
								Major: 202,
								Minor: 26368,
								Kind:  "Async",
								Value: 0,
							},
							{
								Major: 202,
								Minor: 26368,
								Kind:  "Total",
								Value: 12,
							},
						},
					},
				},
			},
			want: &provider.ContainerStats{
				Timestamp: testTime,
				CPU: &provider.ContainerCPUStats{
					Total:  new(1137691504.0),
					System: new(80000000.0),
					User:   new(810000000.0),
				},
				Memory: &provider.ContainerMemStats{
					UsageTotal: new(6504448.0),
					RSS:        new(4669440.0),
					Cache:      new(651264.0),
					Pgfault:    new(42.0),
				},
				IO: &provider.ContainerIOStats{
					ReadBytes:       new(638976.0),
					WriteBytes:      new(0.0),
					ReadOperations:  new(12.0),
					WriteOperations: new(0.0),
				},
			},
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			got := convertEcsStats(tt.args.ecsStats)
			assert.EqualValues(t, tt.want, got)
		})
	}
}

func TestFillFromSpec(t *testing.T) {
	testSpec := &v4.Task{
		Limits: map[string]float64{
			cpuKey:    0.5,
			memoryKey: 4096,
		},
	}

	// Nominal case, no limits found from stats
	containerStats := &provider.ContainerStats{
		CPU:    &provider.ContainerCPUStats{},
		Memory: &provider.ContainerMemStats{},
	}
	fillFromSpec(containerStats, testSpec)
	assert.EqualValues(t, &provider.ContainerStats{
		CPU: &provider.ContainerCPUStats{
			Limit: new(50.0),
		},
		Memory: &provider.ContainerMemStats{
			Limit: new(4294967296.0),
		},
	}, containerStats)

	// Test no memory override
	containerStats = &provider.ContainerStats{
		CPU: &provider.ContainerCPUStats{},
		Memory: &provider.ContainerMemStats{
			Limit: new(1024.0),
		},
	}
	fillFromSpec(containerStats, testSpec)
	assert.EqualValues(t, &provider.ContainerStats{
		CPU: &provider.ContainerCPUStats{
			Limit: new(50.0),
		},
		Memory: &provider.ContainerMemStats{
			Limit: new(1024.0),
		},
	}, containerStats)
}
