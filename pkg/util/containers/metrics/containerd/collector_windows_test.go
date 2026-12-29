// Unless explicitly stated otherwise all files in this repository are licensed
// under the Apache License Version 2.0.
// This product includes software developed at Datadog (https://www.datadoghq.com/).
// Copyright 2016-present Datadog, Inc.

//go:build containerd && windows

package containerd

import (
	"testing"
	"time"

	"github.com/opencontainers/runtime-spec/specs-go"

	"github.com/DataDog/datadog-agent/comp/core/config"
	log "github.com/DataDog/datadog-agent/comp/core/log/def"
	logmock "github.com/DataDog/datadog-agent/comp/core/log/mock"
	workloadmeta "github.com/DataDog/datadog-agent/comp/core/workloadmeta/def"
	workloadmetafxmock "github.com/DataDog/datadog-agent/comp/core/workloadmeta/fx-mock"
	workloadmetamock "github.com/DataDog/datadog-agent/comp/core/workloadmeta/mock"
	"github.com/DataDog/datadog-agent/pkg/util/containers/metrics/provider"
	"github.com/DataDog/datadog-agent/pkg/util/fxutil"
	"github.com/DataDog/datadog-agent/pkg/util/system"

	wstats "github.com/Microsoft/hcsshim/cmd/containerd-shim-runhcs-v1/stats"
	"github.com/containerd/containerd/api/types"
	"github.com/containerd/containerd/v2/pkg/oci"
	"github.com/containerd/typeurl/v2"
	"github.com/google/go-cmp/cmp"
	"github.com/stretchr/testify/assert"
	"go.uber.org/fx"
	"google.golang.org/protobuf/types/known/anypb"
	"google.golang.org/protobuf/types/known/timestamppb"
)

func TestGetContainerStats_Containerd(t *testing.T) {
	currentTime := time.Now()

	windowsMetrics := wstats.Statistics{
		Container: &wstats.Statistics_Windows{
			Windows: &wstats.WindowsContainerStatistics{
				Timestamp: timestamppb.New(currentTime),
				Processor: &wstats.WindowsContainerProcessorStatistics{
					TotalRuntimeNS:  1000,
					RuntimeUserNS:   400,
					RuntimeKernelNS: 600,
				},
				Memory: &wstats.WindowsContainerMemoryStatistics{
					MemoryUsageCommitBytes:            1000,
					MemoryUsageCommitPeakBytes:        1500,
					MemoryUsagePrivateWorkingSetBytes: 100,
				},
				Storage: &wstats.WindowsContainerStorageStatistics{
					ReadCountNormalized:  2,
					ReadSizeBytes:        20,
					WriteCountNormalized: 1,
					WriteSizeBytes:       10,
				},
			},
		},
	}
	windowsMetricsAny, err := typeurl.MarshalAny(&windowsMetrics)
	assert.NoError(t, err)

	tests := []struct {
		name                   string
		containerdMetrics      *types.Metric
		expectedContainerStats *provider.ContainerStats
	}{
		{
			name: "Windows metrics",
			containerdMetrics: &types.Metric{
				Data: &anypb.Any{
					TypeUrl: windowsMetricsAny.GetTypeUrl(),
					Value:   windowsMetricsAny.GetValue(),
				},
			},
			expectedContainerStats: &provider.ContainerStats{
				Timestamp: currentTime,
				CPU: &provider.ContainerCPUStats{
					Total:  new(1000.0),
					System: new(600.0),
					User:   new(400.0),
				},
				Memory: &provider.ContainerMemStats{
					UsageTotal:        new(1000.0),
					PrivateWorkingSet: new(100.0),
					CommitBytes:       new(1000.0),
					CommitPeakBytes:   new(1500.0),
				},
				IO: &provider.ContainerIOStats{
					ReadBytes:       new(20.0),
					WriteBytes:      new(10.0),
					ReadOperations:  new(2.0),
					WriteOperations: new(1.0),
				},
			},
		},
	}

	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			containerID := "1"

			// The container needs to exist in the workloadmeta store and have a
			// namespace.
			workloadmetaStore := fxutil.Test[workloadmetamock.Mock](t, fx.Options(
				fx.Provide(func() log.Component { return logmock.New(t) }),
				fx.Provide(func() config.Component { return config.NewMock(t) }),
				workloadmetafxmock.MockModule(workloadmeta.NewParams()),
			))

			workloadmetaStore.Set(&workloadmeta.Container{
				EntityID: workloadmeta.EntityID{
					Kind: workloadmeta.KindContainer,
					ID:   containerID,
				},
				EntityMeta: workloadmeta.EntityMeta{
					Namespace: "test-namespace",
				},
			})

			collector := containerdCollector{
				client: containerdClient(test.containerdMetrics),
			}

			// ID and cache TTL not relevant for these tests
			result, err := collector.GetContainerStats("test-namespace", containerID, 10*time.Second)
			assert.NoError(t, err)

			result.CPU.Limit = nil         // Don't check this field. It's complex to calculate. Needs separate tests.
			result.Timestamp = currentTime // We have no control over it, so set it to avoid checking it.

			assert.Empty(t, cmp.Diff(test.expectedContainerStats, result))
		})
	}
}

func TestGetContainerNetworkStats_Containerd(t *testing.T) {
	windowsMetrics := wstats.Statistics{
		Container: &wstats.Statistics_Windows{
			Windows: &wstats.WindowsContainerStatistics{},
		},
	}
	windowsMetricsAny, err := typeurl.MarshalAny(&windowsMetrics)
	assert.NoError(t, err)

	tests := []struct {
		name                 string
		containerdMetrics    *types.Metric
		interfaceMapping     map[string]string
		expectedNetworkStats *provider.ContainerNetworkStats
	}{
		{
			name: "Windows",
			containerdMetrics: &types.Metric{
				Data: &anypb.Any{
					TypeUrl: windowsMetricsAny.GetTypeUrl(),
					Value:   windowsMetricsAny.GetValue(),
				},
			},
			expectedNetworkStats: nil, // Does not return anything on Windows
		},
	}

	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			containerID := "1"

			// The container needs to exist in the workloadmeta store and have a
			// namespace.
			workloadmetaStore := fxutil.Test[workloadmetamock.Mock](t, fx.Options(
				fx.Provide(func() log.Component { return logmock.New(t) }),
				fx.Provide(func() config.Component { return config.NewMock(t) }),
				workloadmetafxmock.MockModule(workloadmeta.NewParams()),
			))

			workloadmetaStore.Set(&workloadmeta.Container{
				EntityID: workloadmeta.EntityID{
					Kind: workloadmeta.KindContainer,
					ID:   containerID,
				},
				EntityMeta: workloadmeta.EntityMeta{
					Namespace: "test-namespace",
				},
			})

			collector := containerdCollector{
				client: containerdClient(test.containerdMetrics),
			}

			// ID and cache TTL not relevant for these tests
			result, err := collector.GetContainerNetworkStats("test-namespace", containerID, 10*time.Second)

			assert.NoError(t, err)
			assert.Empty(t, cmp.Diff(test.expectedNetworkStats, result))
		})
	}
}

func Test_fillStatsFromSpec(t *testing.T) {
	tests := []struct {
		name     string
		spec     *oci.Spec
		expected *provider.ContainerStats
	}{
		{
			name: "Test CPU Count",
			spec: &oci.Spec{
				Windows: &specs.Windows{
					Resources: &specs.WindowsResources{
						CPU: &specs.WindowsCPUResources{
							Count: new(uint64(5)),
						},
					},
				},
			},
			expected: &provider.ContainerStats{
				CPU: &provider.ContainerCPUStats{
					Limit: new(500.0),
				},
				Memory: &provider.ContainerMemStats{},
			},
		},
		{
			name: "Test CPU Maximum",
			spec: &oci.Spec{
				Windows: &specs.Windows{
					Resources: &specs.WindowsResources{
						CPU: &specs.WindowsCPUResources{
							Maximum: new(uint16(5000)),
						},
					},
				},
			},
			expected: &provider.ContainerStats{
				CPU: &provider.ContainerCPUStats{
					Limit: new(50 * float64(system.HostCPUCount())),
				},
				Memory: &provider.ContainerMemStats{},
			},
		},
		{
			name: "Test memory, no CPU",
			spec: &oci.Spec{
				Windows: &specs.Windows{
					Resources: &specs.WindowsResources{
						Memory: &specs.WindowsMemoryResources{
							Limit: new(uint64(500)),
						},
					},
				},
			},
			expected: &provider.ContainerStats{
				CPU: &provider.ContainerCPUStats{
					Limit:          new(100 * float64(system.HostCPUCount())),
					DefaultedLimit: true,
				},
				Memory: &provider.ContainerMemStats{
					Limit: new(500.0),
				},
			},
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			outContainerStats := &provider.ContainerStats{
				CPU:    &provider.ContainerCPUStats{},
				Memory: &provider.ContainerMemStats{},
			}

			fillStatsFromSpec(outContainerStats, tt.spec)
			assert.Empty(t, cmp.Diff(tt.expected, outContainerStats))
		})
	}
}
