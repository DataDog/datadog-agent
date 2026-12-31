// Unless explicitly stated otherwise all files in this repository are licensed
// under the Apache License Version 2.0.
// This product includes software developed at Datadog (https://www.datadoghq.com/).
// Copyright 2016-present Datadog, Inc.

//go:build kubelet

package cadvisor

import (
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/mock"
	"github.com/stretchr/testify/suite"
	"go.uber.org/fx"

	"github.com/DataDog/datadog-agent/comp/core"
	tagger "github.com/DataDog/datadog-agent/comp/core/tagger/def"
	taggerfxmock "github.com/DataDog/datadog-agent/comp/core/tagger/fx-mock"
	taggertypes "github.com/DataDog/datadog-agent/comp/core/tagger/types"
	workloadfilterfxmock "github.com/DataDog/datadog-agent/comp/core/workloadfilter/fx-mock"
	workloadmeta "github.com/DataDog/datadog-agent/comp/core/workloadmeta/def"
	workloadmetafxmock "github.com/DataDog/datadog-agent/comp/core/workloadmeta/fx-mock"
	workloadmetamock "github.com/DataDog/datadog-agent/comp/core/workloadmeta/mock"
	"github.com/DataDog/datadog-agent/pkg/aggregator/mocksender"
	checkid "github.com/DataDog/datadog-agent/pkg/collector/check/id"
	"github.com/DataDog/datadog-agent/pkg/collector/corechecks/containers/kubelet/common"
	commontesting "github.com/DataDog/datadog-agent/pkg/collector/corechecks/containers/kubelet/common/testing"
	"github.com/DataDog/datadog-agent/pkg/collector/corechecks/containers/kubelet/provider/prometheus"
	"github.com/DataDog/datadog-agent/pkg/util/fxutil"
	prom "github.com/DataDog/datadog-agent/pkg/util/prometheus"
)

const (
	endpoint = "/metrics/cadvisor"
)

var (
	metricsWithDeviceTagRate = map[string]string{
		common.KubeletMetricsPrefix + "io.read_bytes":  "/dev/sda",
		common.KubeletMetricsPrefix + "io.write_bytes": "/dev/sda",
	}

	metricsWithDeviceTagGauge = map[string]string{
		common.KubeletMetricsPrefix + "filesystem.usage": "/dev/sda1",
	}

	metricsWithInterfaceTag = map[string]string{
		common.KubeletMetricsPrefix + "network.rx_bytes":   "eth0",
		common.KubeletMetricsPrefix + "network.tx_bytes":   "eth0",
		common.KubeletMetricsPrefix + "network.rx_errors":  "eth0",
		common.KubeletMetricsPrefix + "network.tx_errors":  "eth0",
		common.KubeletMetricsPrefix + "network.rx_dropped": "eth0",
		common.KubeletMetricsPrefix + "network.tx_dropped": "eth0",
	}

	expectedMetricsPrometheus = []string{
		common.KubeletMetricsPrefix + "cpu.usage.total",
		common.KubeletMetricsPrefix + "cpu.load.10s.avg",
		common.KubeletMetricsPrefix + "cpu.system.total",
		common.KubeletMetricsPrefix + "cpu.user.total",
		common.KubeletMetricsPrefix + "cpu.cfs.periods",
		common.KubeletMetricsPrefix + "cpu.cfs.throttled.periods",
		common.KubeletMetricsPrefix + "cpu.cfs.throttled.seconds",
		common.KubeletMetricsPrefix + "network.rx_dropped",
		common.KubeletMetricsPrefix + "network.rx_errors",
		common.KubeletMetricsPrefix + "network.tx_dropped",
		common.KubeletMetricsPrefix + "network.tx_errors",
		common.KubeletMetricsPrefix + "network.rx_bytes",
		common.KubeletMetricsPrefix + "network.tx_bytes",
		common.KubeletMetricsPrefix + "io.write_bytes",
		common.KubeletMetricsPrefix + "io.read_bytes",
		common.KubeletMetricsPrefix + "filesystem.usage",
		common.KubeletMetricsPrefix + "filesystem.usage_pct",
		common.KubeletMetricsPrefix + "memory.usage",
		common.KubeletMetricsPrefix + "memory.usage_pct",
		common.KubeletMetricsPrefix + "memory.sw_limit",
		common.KubeletMetricsPrefix + "memory.sw_in_use",
		common.KubeletMetricsPrefix + "memory.working_set",
		common.KubeletMetricsPrefix + "memory.cache",
		common.KubeletMetricsPrefix + "memory.rss",
		common.KubeletMetricsPrefix + "memory.swap",
	}

	// expectedMetricsPrometheusWithStatsSummary is the subset of cAdvisor
	// metrics still emitted when use_stats_summary_as_source is enabled. The
	// summary provider takes over cpu.usage.total, memory.usage,
	// memory.working_set, filesystem.usage, filesystem.usage_pct, and the
	// pod-level network.{rx,tx}_bytes; emitting them here as well would
	// double-count (issue #50544). memory.usage_pct is intentionally kept:
	// the summary provider does not emit it, so we still derive it locally
	// from container_spec_memory_limit_bytes against the cache populated by
	// the (silenced) container_memory_usage_bytes transformer.
	expectedMetricsPrometheusWithStatsSummary = []string{
		common.KubeletMetricsPrefix + "cpu.load.10s.avg",
		common.KubeletMetricsPrefix + "cpu.system.total",
		common.KubeletMetricsPrefix + "cpu.user.total",
		common.KubeletMetricsPrefix + "cpu.cfs.periods",
		common.KubeletMetricsPrefix + "cpu.cfs.throttled.periods",
		common.KubeletMetricsPrefix + "cpu.cfs.throttled.seconds",
		common.KubeletMetricsPrefix + "network.rx_dropped",
		common.KubeletMetricsPrefix + "network.rx_errors",
		common.KubeletMetricsPrefix + "network.tx_dropped",
		common.KubeletMetricsPrefix + "network.tx_errors",
		common.KubeletMetricsPrefix + "io.write_bytes",
		common.KubeletMetricsPrefix + "io.read_bytes",
		common.KubeletMetricsPrefix + "memory.usage_pct",
		common.KubeletMetricsPrefix + "memory.sw_limit",
		common.KubeletMetricsPrefix + "memory.sw_in_use",
		common.KubeletMetricsPrefix + "memory.cache",
		common.KubeletMetricsPrefix + "memory.rss",
		common.KubeletMetricsPrefix + "memory.swap",
	}
)

type ProviderTestSuite struct {
	suite.Suite
	provider   *Provider
	mockSender *mocksender.MockSender
	store      workloadmeta.Component
	tagger     tagger.Component
}

func (suite *ProviderTestSuite) SetupTest() {
	var err error

	store := fxutil.Test[workloadmetamock.Mock](suite.T(), fx.Options(
		core.MockBundle(),
		workloadmetafxmock.MockModule(workloadmeta.NewParams()),
	))

	mockSender := mocksender.NewMockSender(suite.T(), checkid.ID(suite.T().Name()))
	mockSender.SetupAcceptAll()
	suite.mockSender = mockSender

	fakeTagger := taggerfxmock.SetupFakeTagger(suite.T())

	for entity, tags := range commontesting.CommonTags {
		prefix, id, _ := taggertypes.ExtractPrefixAndID(entity)
		entityID := taggertypes.NewEntityID(prefix, id)
		fakeTagger.SetTags(entityID, "foo", tags, nil, nil, nil)
	}
	suite.tagger = fakeTagger

	podUtils := common.NewPodUtils(fakeTagger)

	podsFile := "../../testdata/pods.json"
	err = commontesting.StorePopulatedFromFile(store, podsFile, podUtils)
	if err != nil {
		suite.T().Errorf("unable to populate store from file at: %s, err: %v", podsFile, err)
	}
	suite.store = store

	// Pin the flag so the default cAdvisor test set is deterministic across
	// platforms — UseStatsSummaryAsSource=nil resolves to true on Windows.
	config := &common.KubeletConfig{
		Tags:                    commontesting.InstanceTags,
		SendHistogramBuckets:    new(true),
		Namespace:               common.KubeletMetricsPrefix,
		UseStatsSummaryAsSource: new(false),
	}
	mockFilterStore := workloadfilterfxmock.SetupMockFilter(suite.T())

	p, err := NewProvider(
		mockFilterStore,
		config,
		store,
		podUtils,
		fakeTagger,
	)
	assert.NoError(suite.T(), err)
	suite.provider = p
}

func TestProviderTestSuite(t *testing.T) {
	suite.Run(t, new(ProviderTestSuite))
}

func (suite *ProviderTestSuite) TestExpectedMetricsShowUp() {
	type want struct {
		metrics []string
		err     error
	}
	tests := []struct {
		name     string
		response commontesting.EndpointResponse
		want     want
	}{
		{
			name: "pre 1.16 metrics all show up",
			response: commontesting.NewEndpointResponse(
				"../../testdata/cadvisor_metrics_pre_1_16.txt", 200, nil),
			want: want{
				metrics: expectedMetricsPrometheus,
			},
		},
		{
			// All the metrics reported by this provider require container or pod metadata in the store, and drop the
			// metrics if no matching entry is found. So, there should be no reported metrics if there is no pod data
			// (or, in this case, no matching pod data)
			name: "no matching pod data no metrics show up",
			response: commontesting.NewEndpointResponse(
				"../../testdata/cadvisor_metrics_1_21.txt", 200, nil),
			want: want{
				metrics: []string{},
			},
		},
	}
	for _, tt := range tests {
		suite.T().Run(tt.name, func(t *testing.T) {
			suite.SetupTest()
			kubeletMock, err := commontesting.CreateKubeletMock(tt.response, endpoint)
			if err != nil {
				suite.T().Fatalf("error created kubelet mock: %v", err)
			}

			// Provide is called twice so pct metrics are guaranteed to be there
			_ = suite.provider.Provide(kubeletMock, suite.mockSender)
			suite.mockSender.ResetCalls()
			err = suite.provider.Provide(kubeletMock, suite.mockSender)
			if err != tt.want.err {
				t.Errorf("Collect() error = %v, wantErr %v", err, tt.want.err)
				return
			}

			commontesting.AssertMetricCallsMatch(t, tt.want.metrics, suite.mockSender)
		})
	}
}

// TestExpectedMetricsWithStatsSummaryAsSource is a regression test for issue
// #50544: enabling use_stats_summary_as_source must stop the cAdvisor provider
// from emitting metrics that are also produced by the summary provider, so
// sums are not double-counted.
func (suite *ProviderTestSuite) TestExpectedMetricsWithStatsSummaryAsSource() {
	suite.SetupTest()

	// Rebuild the provider with use_stats_summary_as_source enabled.
	cfg := suite.provider.Config
	cfg.UseStatsSummaryAsSource = new(true)

	p, err := NewProvider(
		workloadfilterfxmock.SetupMockFilter(suite.T()),
		cfg,
		suite.store,
		suite.provider.podUtils,
		suite.tagger,
	)
	assert.NoError(suite.T(), err)
	suite.provider = p

	response := commontesting.NewEndpointResponse(
		"../../testdata/cadvisor_metrics_pre_1_16.txt", 200, nil)
	kubeletMock, err := commontesting.CreateKubeletMock(response, endpoint)
	if err != nil {
		suite.T().Fatalf("error creating kubelet mock: %v", err)
	}

	// Provide is called twice so cached *_pct metrics are guaranteed to show up.
	_ = suite.provider.Provide(kubeletMock, suite.mockSender)
	suite.mockSender.ResetCalls()
	if err := suite.provider.Provide(kubeletMock, suite.mockSender); err != nil {
		suite.T().Fatalf("unexpected error from provider.Provide: %v", err)
	}

	commontesting.AssertMetricCallsMatch(suite.T(), expectedMetricsPrometheusWithStatsSummary, suite.mockSender)

	// Explicitly assert the suppressed metrics never reach the sender from
	// cAdvisor — the summary provider is the sole source of truth for them.
	for _, suppressed := range []string{
		common.KubeletMetricsPrefix + "cpu.usage.total",
		common.KubeletMetricsPrefix + "memory.usage",
		common.KubeletMetricsPrefix + "memory.working_set",
		common.KubeletMetricsPrefix + "filesystem.usage",
		common.KubeletMetricsPrefix + "filesystem.usage_pct",
		common.KubeletMetricsPrefix + "network.rx_bytes",
		common.KubeletMetricsPrefix + "network.tx_bytes",
	} {
		suite.mockSender.AssertNotCalled(suite.T(), "Rate", suppressed, mock.Anything, mock.Anything, mock.Anything)
		suite.mockSender.AssertNotCalled(suite.T(), "Gauge", suppressed, mock.Anything, mock.Anything, mock.Anything)
	}

	// kubernetes.memory.usage_pct is derived locally by
	// containerSpecMemoryLimitBytes against the memUsageBytes cache populated
	// by the (silenced) container_memory_usage_bytes transformer. Asserting it
	// is still emitted guards the cache-only path in processUsageMetric.
	suite.mockSender.AssertMetricTaggedWith(suite.T(), "Gauge", common.KubeletMetricsPrefix+"memory.usage_pct", commontesting.InstanceTags)
}

func (suite *ProviderTestSuite) TestPrometheusFiltering() {
	tests := []struct {
		name                string
		response            commontesting.EndpointResponse
		expectedSampleCount int
	}{
		{
			name: "pre 1.16 missing pod_name is excluded",
			response: commontesting.NewEndpointResponse(
				"../../testdata/cadvisor_metrics_pre_1_16.txt", 200, nil),
			expectedSampleCount: 12, // 12 out of 45 total metric points should show up
		},
		{
			name: "post 1.16 missing pod is excluded",
			response: commontesting.NewEndpointResponse(
				"../../testdata/cadvisor_metrics_post_1_16.txt", 200, nil),
			expectedSampleCount: 27, // 27 out of 31 total metric points should show up
		},
	}
	for _, tt := range tests {
		suite.T().Run(tt.name, func(t *testing.T) {
			suite.SetupTest()
			kubeletMock, err := commontesting.CreateKubeletMock(tt.response, endpoint)
			if err != nil {
				suite.T().Fatalf("error created kubelet mock: %v", err)
			}

			prometheus.ParseMetricsWithFilterFunc = func(data []byte, filter []string) ([]prom.MetricFamily, error) {
				// We are going to intercept the parsed prometheus metric family data to determine if the configured provider
				// has the expected text blacklist settings by default, and that this functionality still works
				metrics, err := prom.ParseMetricsWithFilter(data, filter)
				var found bool
				for _, metric := range metrics {
					if metric.Name == "container_cpu_usage_seconds_total" {
						found = true
						if len(metric.Samples) != tt.expectedSampleCount {
							t.Errorf("Expected %v samples for metric 'container_cpu_usage_seconds_total', got %v", tt.expectedSampleCount, len(metric.Samples))
						}
						break
					}
				}
				if !found {
					t.Errorf("Expected to find metric 'container_cpu_usage_seconds_total' in parsed output, but it was not there")
				}
				return metrics, err
			}

			err = suite.provider.Provide(kubeletMock, suite.mockSender)
			if err != nil {
				suite.T().Fatalf("unexpected error returned by call to provider.Provide: %v", err)
			}
			suite.T().Cleanup(func() {
				// reset the ParseMetricsWithFilterFunc back to what it is supposed to be
				prometheus.ParseMetricsWithFilterFunc = prom.ParseMetricsWithFilter
			})
		})
	}
}

func (suite *ProviderTestSuite) TestIgnoreMetrics() {
	oldIgnore := ignoreMetrics
	ignoreMetrics = []string{"container_network_[Aa-zZ]*_bytes_total"}
	defer suite.T().Cleanup(func() {
		// reset ignoreMetrics back to what it is supposed to be
		ignoreMetrics = oldIgnore
	})
	// since we updated ignoreMetrics, we need to recreate the provider
	suite.provider, _ = NewProvider(workloadfilterfxmock.SetupMockFilter(suite.T()), suite.provider.Config, suite.provider.store, suite.provider.podUtils, suite.tagger)

	response := commontesting.NewEndpointResponse(
		"../../testdata/cadvisor_metrics_pre_1_16.txt", 200, nil)

	kubeletMock, err := commontesting.CreateKubeletMock(response, endpoint)
	if err != nil {
		suite.T().Fatalf("error created kubelet mock: %v", err)
	}

	err = suite.provider.Provide(kubeletMock, suite.mockSender)
	if err != nil {
		suite.T().Fatalf("unexpected error returned by call to provider.Provide: %v", err)
	}

	// this metric is not filtered out by the regex
	suite.mockSender.AssertMetricTaggedWith(suite.T(), "Rate", common.KubeletMetricsPrefix+"network.tx_dropped", commontesting.InstanceTags)
	// these metrics are disabled
	suite.mockSender.AssertMetricNotTaggedWith(suite.T(), "Rate", common.KubeletMetricsPrefix+"network.tx_bytes", commontesting.InstanceTags)
	suite.mockSender.AssertMetricNotTaggedWith(suite.T(), "Rate", common.KubeletMetricsPrefix+"network.rx_bytes", commontesting.InstanceTags)
}

func (suite *ProviderTestSuite) TestPrometheusNetSummed() {
	response := commontesting.NewEndpointResponse(
		"../../testdata/cadvisor_metrics_pre_1_16.txt", 200, nil)

	kubeletMock, err := commontesting.CreateKubeletMock(response, endpoint)
	if err != nil {
		suite.T().Fatalf("error created kubelet mock: %v", err)
	}

	err = suite.provider.Provide(kubeletMock, suite.mockSender)
	if err != nil {
		suite.T().Fatalf("unexpected error returned by call to provider.Provide: %v", err)
	}

	// Make sure we submit the summed rates correctly for pods:
	// - dd-agent-q6hpw has two interfaces, we need to sum (1.2638051777 + 2.2638051777) * 10**10 = 35276103554
	// - fluentd-gcp-v2.0.10-9q9t4 has one interface only, we submit 5.8107648 * 10**07 = 58107648
	suite.mockSender.AssertMetric(suite.T(), "Rate", common.KubeletMetricsPrefix+"network.rx_bytes", 35276103554.0, "", append(commontesting.InstanceTags, "pod_name:dd-agent-q6hpw", "interface:eth0"))
	suite.mockSender.AssertMetric(suite.T(), "Rate", common.KubeletMetricsPrefix+"network.rx_bytes", 58107648.0, "", append(commontesting.InstanceTags, "pod_name:fluentd-gcp-v2.0.10-9q9t4", "interface:eth0"))

	// Make sure none of the following "bad cases" are submitted:
	// Make sure the per-interface metrics are not submitted
	suite.mockSender.AssertNotCalled(suite.T(), "Rate", common.KubeletMetricsPrefix+"network.rx_bytes", 12638051777.0, "", append(commontesting.InstanceTags, "pod_name:dd-agent-q6hpw"))
	suite.mockSender.AssertNotCalled(suite.T(), "Rate", common.KubeletMetricsPrefix+"network.rx_bytes", 22638051777.0, "", append(commontesting.InstanceTags, "pod_name:dd-agent-q6hpw"))
	// Make sure hostNetwork pod metrics are not submitted, test with and without sum to be sure
	suite.mockSender.AssertNotCalled(suite.T(), "Rate", common.KubeletMetricsPrefix+"network.rx_bytes", 4917138204.0+698882782.0, "", append(commontesting.InstanceTags, "pod_name:kube-proxy-gke-haissam-default-pool-be5066f1-wnvn"))
	suite.mockSender.AssertNotCalled(suite.T(), "Rate", common.KubeletMetricsPrefix+"network.rx_bytes", 4917138204.0, "", append(commontesting.InstanceTags, "pod_name:kube-proxy-gke-haissam-default-pool-be5066f1-wnvn"))
	suite.mockSender.AssertNotCalled(suite.T(), "Rate", common.KubeletMetricsPrefix+"network.rx_bytes", 698882782.0, "", append(commontesting.InstanceTags, "pod_name:kube-proxy-gke-haissam-default-pool-be5066f1-wnvn"))
}

func (suite *ProviderTestSuite) TestStaticPods() {
	response := commontesting.NewEndpointResponse(
		"../../testdata/cadvisor_metrics_pre_1_16.txt", 200, nil)

	kubeletMock, err := commontesting.CreateKubeletMock(response, endpoint)
	if err != nil {
		suite.T().Fatalf("error created kubelet mock: %v", err)
	}

	err = suite.provider.Provide(kubeletMock, suite.mockSender)
	if err != nil {
		suite.T().Fatalf("unexpected error returned by call to provider.Provide: %v", err)
	}

	// Test that we get metrics for this static pod
	suite.mockSender.AssertMetric(suite.T(), "Rate", common.KubeletMetricsPrefix+"cpu.user.total", 109.76, "", append(commontesting.InstanceTags, "kube_container_name:kube-proxy", "pod_name:kube-proxy-gke-haissam-default-pool-be5066f1-wnvn"))
}

func (suite *ProviderTestSuite) TestAddLabelsToTags() {
	response := commontesting.NewEndpointResponse(
		"../../testdata/cadvisor_metrics_pre_1_16.txt", 200, nil)

	kubeletMock, err := commontesting.CreateKubeletMock(response, endpoint)
	if err != nil {
		suite.T().Fatalf("error created kubelet mock: %v", err)
	}

	err = suite.provider.Provide(kubeletMock, suite.mockSender)
	if err != nil {
		suite.T().Fatalf("unexpected error returned by call to provider.Provide: %v", err)
	}

	for k, v := range metricsWithDeviceTagRate {
		tag := "device:" + v
		suite.mockSender.AssertMetricTaggedWith(suite.T(), "Rate", k, append(commontesting.InstanceTags, tag))
	}

	for k, v := range metricsWithDeviceTagGauge {
		tag := "device:" + v
		suite.mockSender.AssertMetricTaggedWith(suite.T(), "Gauge", k, append(commontesting.InstanceTags, tag))
	}

	for k, v := range metricsWithInterfaceTag {
		tag := "interface:" + v
		suite.mockSender.AssertMetricTaggedWith(suite.T(), "Rate", k, append(commontesting.InstanceTags, tag))
	}
}

func (suite *ProviderTestSuite) TestContainerFiltering() {
	// Use test data with containers that should all be filtered out
	response := commontesting.NewEndpointResponse(
		"../../testdata/cadvisor_metrics_filtered_containers.txt", 200, nil)

	kubeletMock, err := commontesting.CreateKubeletMock(response, endpoint)
	if err != nil {
		suite.T().Fatalf("error created kubelet mock: %v", err)
	}

	// Populate the workloadmeta store with pods containing only filtered containers
	storeMock := suite.store.(workloadmetamock.Mock)
	err = commontesting.StorePopulatedFromFile(storeMock, "../../testdata/pods_filtered_containers.json", suite.provider.podUtils)
	if err != nil {
		suite.T().Fatalf("error populating store: %v", err)
	}

	err = suite.provider.Provide(kubeletMock, suite.mockSender)
	if err != nil {
		suite.T().Errorf("Unexpected error from provider.Provide: %v", err)
		return
	}

	// Verify that NO metrics are collected for any of the filtered containers

	// Test pause containers are filtered out - both by name and by image patterns
	suite.mockSender.AssertMetricNotTaggedWith(suite.T(), "Rate", common.KubeletMetricsPrefix+"cpu.usage.total", []string{"kube_container_name:agent"})
	suite.mockSender.AssertMetricNotTaggedWith(suite.T(), "Gauge", common.KubeletMetricsPrefix+"memory.usage", []string{"kube_container_name:agent"})
	suite.mockSender.AssertMetricNotTaggedWith(suite.T(), "Rate", common.KubeletMetricsPrefix+"cpu.usage.total", []string{"kube_container_name:pause-container"})
	suite.mockSender.AssertMetricNotTaggedWith(suite.T(), "Gauge", common.KubeletMetricsPrefix+"memory.usage", []string{"kube_container_name:pause-container"})

	// Test sidecar containers are filtered out
	suite.mockSender.AssertMetricNotTaggedWith(suite.T(), "Rate", common.KubeletMetricsPrefix+"cpu.usage.total", []string{"kube_container_name:istio-proxy"})
	suite.mockSender.AssertMetricNotTaggedWith(suite.T(), "Gauge", common.KubeletMetricsPrefix+"memory.usage", []string{"kube_container_name:istio-proxy"})

	// Test init containers are filtered out
	suite.mockSender.AssertMetricNotTaggedWith(suite.T(), "Rate", common.KubeletMetricsPrefix+"cpu.usage.total", []string{"kube_container_name:init-container"})
	suite.mockSender.AssertMetricNotTaggedWith(suite.T(), "Gauge", common.KubeletMetricsPrefix+"memory.usage", []string{"kube_container_name:init-container"})

	// Test workload-filtered containers (fluentd) are filtered out
	suite.mockSender.AssertMetricNotTaggedWith(suite.T(), "Rate", common.KubeletMetricsPrefix+"cpu.usage.total", []string{"kube_container_name:fluentd-gcp"})
	suite.mockSender.AssertMetricNotTaggedWith(suite.T(), "Gauge", common.KubeletMetricsPrefix+"memory.usage", []string{"kube_container_name:fluentd-gcp"})
}

func (suite *ProviderTestSuite) TestAutodiscoveryAnnotationFiltering() {
	// Use test data with containers that should be filtered by annotations
	response := commontesting.NewEndpointResponse(
		"../../testdata/cadvisor_metrics_filtered_containers.txt", 200, nil)

	kubeletMock, err := commontesting.CreateKubeletMock(response, endpoint)
	if err != nil {
		suite.T().Fatalf("error created kubelet mock: %v", err)
	}

	// Populate the workloadmeta store with pods that include annotation-based filtering
	storeMock := suite.store.(workloadmetamock.Mock)
	err = commontesting.StorePopulatedFromFile(storeMock, "../../testdata/pods_filtered_containers.json", suite.provider.podUtils)
	if err != nil {
		suite.T().Fatalf("error populating store: %v", err)
	}

	err = suite.provider.Provide(kubeletMock, suite.mockSender)
	if err != nil {
		suite.T().Errorf("Unexpected error from provider.Provide: %v", err)
		return
	}

	// Verify that containers with exclude annotations are filtered out
	suite.mockSender.AssertMetricNotTaggedWith(suite.T(), "Rate", common.KubeletMetricsPrefix+"cpu.usage.total", []string{"kube_container_name:excluded-by-annotation"})
	suite.mockSender.AssertMetricNotTaggedWith(suite.T(), "Gauge", common.KubeletMetricsPrefix+"memory.usage", []string{"kube_container_name:excluded-by-annotation"})

	// Also test by pod name to be thorough
	suite.mockSender.AssertMetricNotTaggedWith(suite.T(), "Rate", common.KubeletMetricsPrefix+"cpu.usage.total", []string{"pod_name:excluded-pod"})
	suite.mockSender.AssertMetricNotTaggedWith(suite.T(), "Gauge", common.KubeletMetricsPrefix+"memory.usage", []string{"pod_name:excluded-pod"})
}

func (suite *ProviderTestSuite) TestPauseContainerFiltering() {
	// Use test data with pause containers that should be filtered
	response := commontesting.NewEndpointResponse(
		"../../testdata/cadvisor_metrics_filtered_containers.txt", 200, nil)

	kubeletMock, err := commontesting.CreateKubeletMock(response, endpoint)
	if err != nil {
		suite.T().Fatalf("error created kubelet mock: %v", err)
	}

	// Populate the workloadmeta store with pods that include pause containers
	storeMock := suite.store.(workloadmetamock.Mock)
	err = commontesting.StorePopulatedFromFile(storeMock, "../../testdata/pods_filtered_containers.json", suite.provider.podUtils)
	if err != nil {
		suite.T().Fatalf("error populating store: %v", err)
	}

	err = suite.provider.Provide(kubeletMock, suite.mockSender)
	if err != nil {
		suite.T().Errorf("Unexpected error from provider.Provide: %v", err)
		return
	}

	// Verify that pause containers are filtered out - test various pause container patterns

	// Test by pod name for different pause container types
	suite.mockSender.AssertMetricNotTaggedWith(suite.T(), "Rate", common.KubeletMetricsPrefix+"cpu.usage.total", []string{"pod_name:pause-pod"})
	suite.mockSender.AssertMetricNotTaggedWith(suite.T(), "Rate", common.KubeletMetricsPrefix+"cpu.usage.total", []string{"pod_name:pause-pod2"})
	suite.mockSender.AssertMetricNotTaggedWith(suite.T(), "Rate", common.KubeletMetricsPrefix+"cpu.usage.total", []string{"pod_name:pause-pod3"})

	// Test memory metrics for pause containers are also filtered
	suite.mockSender.AssertMetricNotTaggedWith(suite.T(), "Gauge", common.KubeletMetricsPrefix+"memory.usage", []string{"pod_name:pause-pod"})
	suite.mockSender.AssertMetricNotTaggedWith(suite.T(), "Gauge", common.KubeletMetricsPrefix+"memory.usage", []string{"pod_name:pause-pod2"})
	suite.mockSender.AssertMetricNotTaggedWith(suite.T(), "Gauge", common.KubeletMetricsPrefix+"memory.usage", []string{"pod_name:pause-pod3"})

	// Test by container name patterns
	suite.mockSender.AssertMetricNotTaggedWith(suite.T(), "Rate", common.KubeletMetricsPrefix+"cpu.usage.total", []string{"kube_container_name:agent"})
	suite.mockSender.AssertMetricNotTaggedWith(suite.T(), "Gauge", common.KubeletMetricsPrefix+"memory.usage", []string{"kube_container_name:agent"})
	suite.mockSender.AssertMetricNotTaggedWith(suite.T(), "Rate", common.KubeletMetricsPrefix+"cpu.usage.total", []string{"kube_container_name:pause-container"})
	suite.mockSender.AssertMetricNotTaggedWith(suite.T(), "Gauge", common.KubeletMetricsPrefix+"memory.usage", []string{"kube_container_name:pause-container"})
}

func (suite *ProviderTestSuite) setGVisorRuntime() {
	pod, err := suite.store.GetKubernetesPodByName("fluentd-gcp-v2.0.10-9q9t4", "kube-system")
	suite.Require().NoError(err)
	for _, ctr := range pod.Containers {
		suite.store.(workloadmetamock.Mock).Set(&workloadmeta.Container{
			EntityID:      workloadmeta.EntityID{Kind: workloadmeta.KindContainer, ID: ctr.ID},
			RuntimeFlavor: workloadmeta.ContainerRuntimeFlavorGVisor,
		})
	}
}

func (suite *ProviderTestSuite) TestGVisorResourceUsage() {
	suite.setGVisorRuntime()
	// On runsc the pod and the pause container both have an empty container
	// label. Application cgroups can have zero memory and no CPU samples.
	kc, err := commontesting.CreateKubeletMock(commontesting.NewEndpointResponse("", 200, nil), endpoint)
	suite.Require().NoError(err)
	kc.MockReplies[endpoint].Data = []byte(`# TYPE container_cpu_usage_seconds_total counter
container_cpu_usage_seconds_total{namespace="kube-system",pod="fluentd-gcp-v2.0.10-9q9t4",container="",name="",image="",id="/pod",cpu="total"} 12.5
container_cpu_usage_seconds_total{namespace="kube-system",pod="fluentd-gcp-v2.0.10-9q9t4",container="",name="sandbox",image="pause",id="/pod/sandbox",cpu="total"} 14
# TYPE container_memory_working_set_bytes gauge
container_memory_working_set_bytes{namespace="kube-system",pod="fluentd-gcp-v2.0.10-9q9t4",container="",name="",image="",id="/pod"} 512
container_memory_working_set_bytes{namespace="kube-system",pod="fluentd-gcp-v2.0.10-9q9t4",container="",name="sandbox",image="pause",id="/pod/sandbox"} 510
container_memory_working_set_bytes{namespace="kube-system",pod="fluentd-gcp-v2.0.10-9q9t4",container="fluentd-gcp",name="app",image="fluentd",id="/pod/app"} 0
# TYPE container_memory_usage_bytes gauge
container_memory_usage_bytes{namespace="kube-system",pod="fluentd-gcp-v2.0.10-9q9t4",container="",name="",image="",id="/pod"} 1024
# TYPE container_memory_rss gauge
container_memory_rss{namespace="kube-system",pod="fluentd-gcp-v2.0.10-9q9t4",container="",name="",image="",id="/pod"} 128
`)
	suite.Require().NoError(suite.provider.Provide(kc, suite.mockSender))
	tags := append(commontesting.InstanceTags, "pod_name:fluentd-gcp-v2.0.10-9q9t4")
	suite.mockSender.AssertMetric(suite.T(), "Rate", "kubernetes.cpu.usage.total", 12.5e9, "", tags)
	suite.mockSender.AssertMetric(suite.T(), "Gauge", "kubernetes.memory.working_set", 512, "", tags)
	suite.mockSender.AssertMetric(suite.T(), "Gauge", "kubernetes.memory.usage", 1024, "", tags)
	// Host RSS excludes much of the sandbox memory. Do not expose it as application RSS.
	suite.mockSender.AssertNotCalled(suite.T(), "Gauge", "kubernetes.memory.rss", mock.Anything, mock.Anything, mock.Anything)
	suite.mockSender.AssertNumberOfCalls(suite.T(), "Rate", 1)
	suite.mockSender.AssertNumberOfCalls(suite.T(), "Gauge", 2)

	// In summary mode the usage transformer only populates the limit cache.
	cfg := *suite.provider.Config
	cfg.UseStatsSummaryAsSource = new(true)
	summaryMode, err := NewProvider(workloadfilterfxmock.SetupMockFilter(suite.T()), &cfg, suite.store, suite.provider.podUtils, suite.tagger)
	suite.Require().NoError(err)
	suite.mockSender.ResetCalls()
	suite.Require().NoError(summaryMode.Provide(kc, suite.mockSender))
	suite.mockSender.AssertNumberOfCalls(suite.T(), "Rate", 0)
	suite.mockSender.AssertNumberOfCalls(suite.T(), "Gauge", 0)
}

func (suite *ProviderTestSuite) TestGVisorFallbackPreservesContainerMetrics() {
	suite.setGVisorRuntime()
	kc, err := commontesting.CreateKubeletMock(commontesting.NewEndpointResponse("", 200, nil), endpoint)
	suite.Require().NoError(err)
	// Only the first pod runs under gVisor. Its nonzero container samples
	// win even when the pod sample comes first or is much larger.
	kc.MockReplies[endpoint].Data = []byte(`# TYPE container_cpu_usage_seconds_total counter
container_cpu_usage_seconds_total{namespace="kube-system",pod="fluentd-gcp-v2.0.10-9q9t4",container="",name="",image="",id="/pod",cpu="total"} 25
container_cpu_usage_seconds_total{namespace="kube-system",pod="fluentd-gcp-v2.0.10-9q9t4",container="fluentd-gcp",name="app",image="fluentd",id="/pod/app",cpu="total"} 0.125
# TYPE container_memory_working_set_bytes gauge
container_memory_working_set_bytes{namespace="kube-system",pod="fluentd-gcp-v2.0.10-9q9t4",container="fluentd-gcp",name="app",image="fluentd",id="/pod/app"} 123
container_memory_working_set_bytes{namespace="kube-system",pod="fluentd-gcp-v2.0.10-9q9t4",container="",name="",image="",id="/pod"} 150
container_memory_working_set_bytes{namespace="kube-system",pod="fluentd-gcp-v2.0.10-p13r3",container="",name="",image="",id="/other"} 75
container_memory_working_set_bytes{namespace="kube-system",pod="fluentd-gcp-v2.0.10-p13r3",container="fluentd-gcp",name="other",image="fluentd",id="/other/app"} 0
`)
	suite.Require().NoError(suite.provider.Provide(kc, suite.mockSender))
	tags := append(commontesting.InstanceTags, "kube_container_name:fluentd-gcp")
	suite.mockSender.AssertMetric(suite.T(), "Rate", "kubernetes.cpu.usage.total", 0.125e9, "", tags)
	suite.mockSender.AssertNumberOfCalls(suite.T(), "Rate", 1)
	suite.mockSender.AssertMetric(suite.T(), "Gauge", "kubernetes.memory.working_set", 123, "", tags)
	suite.mockSender.AssertMetric(suite.T(), "Gauge", "kubernetes.memory.working_set", 0, "", tags)
	suite.mockSender.AssertNumberOfCalls(suite.T(), "Gauge", 2)
}

func (suite *ProviderTestSuite) TestGVisorFallbackRespectsExclusions() {
	suite.setGVisorRuntime()
	pod, err := suite.store.GetKubernetesPodByName("fluentd-gcp-v2.0.10-9q9t4", "kube-system")
	suite.Require().NoError(err)
	pod.Annotations = map[string]string{"ad.datadoghq.com/fluentd-gcp.exclude": "true"}
	suite.store.(workloadmetamock.Mock).Set(pod)

	kc, err := commontesting.CreateKubeletMock(commontesting.NewEndpointResponse("", 200, nil), endpoint)
	suite.Require().NoError(err)
	kc.MockReplies[endpoint].Data = []byte(`# TYPE container_memory_working_set_bytes gauge
container_memory_working_set_bytes{namespace="kube-system",pod="fluentd-gcp-v2.0.10-9q9t4",container="",name="",image="",id="/pod"} 512
`)
	suite.Require().NoError(suite.provider.Provide(kc, suite.mockSender))
	suite.mockSender.AssertNumberOfCalls(suite.T(), "Gauge", 0)
}

func (suite *ProviderTestSuite) TestGVisorFallbackRequiresSinglePodSample() {
	suite.setGVisorRuntime()
	kc, err := commontesting.CreateKubeletMock(commontesting.NewEndpointResponse("", 200, nil), endpoint)
	suite.Require().NoError(err)
	// A pause container alone is not a pod sample. Two pod cgroups with
	// the same pod name are ambiguous during pod replacement.
	kc.MockReplies[endpoint].Data = []byte(`# TYPE container_cpu_usage_seconds_total counter
container_cpu_usage_seconds_total{namespace="kube-system",pod="fluentd-gcp-v2.0.10-9q9t4",container="",name="sandbox",image="pause",id="/pod/sandbox",cpu="total"} 14
# TYPE container_memory_working_set_bytes gauge
container_memory_working_set_bytes{namespace="kube-system",pod="fluentd-gcp-v2.0.10-9q9t4",container="",name="",image="",id="/old"} 512
container_memory_working_set_bytes{namespace="kube-system",pod="fluentd-gcp-v2.0.10-9q9t4",container="",name="",image="",id="/new"} 256
`)
	suite.Require().NoError(suite.provider.Provide(kc, suite.mockSender))
	suite.mockSender.AssertNumberOfCalls(suite.T(), "Rate", 0)
	suite.mockSender.AssertNumberOfCalls(suite.T(), "Gauge", 0)
}

type networkRateSender struct {
	*mocksender.MockSender
	samples []float64
}

func (s *networkRateSender) SeedRate(_ string, _ string, _ []string, _ float64) {
	s.samples = append(s.samples, 0)
}

func (s *networkRateSender) Rate(_ string, value float64, _ string, _ []string) {
	s.samples = append(s.samples, value)
}

func (suite *ProviderTestSuite) TestNetworkRatePodReplacement() {
	pod, err := suite.store.GetKubernetesPodByName("dd-agent-q6hpw", "default")
	suite.Require().NoError(err)
	replacement := *pod
	start := time.Unix(105, 0)
	replacement.StartTime = &start
	suite.store.(workloadmetamock.Mock).Set(&replacement)
	suite.provider.lastScrape = time.Unix(100, 0)

	const old = "/kubepods/burstable/pod24d6daa3-10d8-11e8-bd5a-42010af00137/sandbox"
	current := "/kubepods/burstable/pod" + pod.ID + "/sandbox"
	systemd := "/kubepods.slice/kubepods-burstable-podd2e71e36_10d0_11e8_bd5a_42010af00137.slice/cri-containerd-sandbox.scope"
	sample := func(id string, value float64) prom.Sample {
		return prom.Sample{Metric: prom.Metric{"namespace": pod.Namespace, "pod": pod.Name, "id": id, "interface": "eth0"}, Value: value}
	}
	for _, tc := range []struct {
		name string
		rows []prom.Sample
		want []float64
	}{
		{"old pod only", []prom.Sample{sample(old, 9000)}, nil},
		{"old first", []prom.Sample{sample(old, 9000), sample(current, 80)}, []float64{0, 80}},
		{"old last", []prom.Sample{sample(systemd, 80), sample(old, 9000)}, []float64{0, 80}},
		{"both verified", []prom.Sample{sample(current, 80), sample(systemd, 20)}, []float64{0, 100}},
		{"unknown first", []prom.Sample{sample("", 20), sample(current, 80)}, []float64{100}},
		{"unknown last", []prom.Sample{sample(current, 80), sample("/", 20)}, []float64{100}},
	} {
		suite.Run(tc.name, func() {
			s := &networkRateSender{MockSender: suite.mockSender}
			family := &prom.MetricFamily{Type: "COUNTER", Samples: tc.rows}
			suite.provider.containerNetworkReceiveBytesTotal(family, s)
			suite.Equal(tc.want, s.samples)
		})
	}
}
