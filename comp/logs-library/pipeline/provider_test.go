// Unless explicitly stated otherwise all files in this repository are licensed
// under the Apache License Version 2.0.
// This product includes software developed at Datadog (https://www.datadoghq.com/).
// Copyright 2016-present Datadog, Inc.

package pipeline

import (
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	secrets "github.com/DataDog/datadog-agent/comp/core/secrets/def"
	secretsnoopimpl "github.com/DataDog/datadog-agent/comp/core/secrets/noop-impl"
	"github.com/DataDog/datadog-agent/comp/logs-library/client"
	"github.com/DataDog/datadog-agent/comp/logs-library/diagnostic"
	"github.com/DataDog/datadog-agent/comp/logs-library/metrics"
	"github.com/DataDog/datadog-agent/comp/logs-library/sender"
	"github.com/DataDog/datadog-agent/comp/logs-library/sender/foldspace"
	"github.com/DataDog/datadog-agent/comp/logs/agent/config"
	compressionfx "github.com/DataDog/datadog-agent/comp/serializer/logscompression/fx-mock"
	configmock "github.com/DataDog/datadog-agent/pkg/config/mock"
	pkgconfigmodel "github.com/DataDog/datadog-agent/pkg/config/model"
	"github.com/DataDog/datadog-agent/pkg/config/setup/constants"
	"github.com/DataDog/datadog-agent/pkg/logs/message"
	"github.com/DataDog/datadog-agent/pkg/logs/status/statusinterface"
)

// mockSenderFactory captures the configuration passed to NewSenderV2
type mockSenderFactory struct {
	queueCount      int
	workersPerQueue int
	minConcurrency  int
	maxConcurrency  int
	serverlessMeta  sender.ServerlessMeta
	isHTTP          bool
}

func newMockSenderFactory() *mockSenderFactory {
	return &mockSenderFactory{}
}

func (f *mockSenderFactory) NewTCPSender(
	_ pkgconfigmodel.Reader,
	_ sender.Sink,
	_ int,
	serverlessMeta sender.ServerlessMeta,
	_ *config.Endpoints,
	_ *client.DestinationsContext,
	_ statusinterface.Status,
	_ string,
	queueCount int,
	workersPerQueue int,
	_ metrics.PipelineMonitor,
) *sender.Sender {
	f.queueCount = queueCount
	f.workersPerQueue = workersPerQueue
	f.minConcurrency = 1
	f.maxConcurrency = 1
	f.serverlessMeta = serverlessMeta
	f.isHTTP = false

	return &sender.Sender{}
}

func (f *mockSenderFactory) NewHTTPSender(
	_ pkgconfigmodel.Reader,
	_ sender.Sink,
	_ int,
	serverlessMeta sender.ServerlessMeta,
	_ *config.Endpoints,
	_ *client.DestinationsContext,
	_ string,
	_ string,
	_ string,
	queueCount int,
	workersPerQueue int,
	minWorkerConcurrency int,
	maxWorkerConcurrency int,
	_ secrets.Component,
	_ metrics.PipelineMonitor,
) *sender.Sender {
	f.queueCount = queueCount
	f.workersPerQueue = workersPerQueue
	f.minConcurrency = minWorkerConcurrency
	f.maxConcurrency = maxWorkerConcurrency
	f.serverlessMeta = serverlessMeta
	f.isHTTP = true

	return &sender.Sender{}
}

func TestProviderConfigurations(t *testing.T) {
	tests := []struct {
		name                   string
		useHTTP                bool
		legacyMode             bool
		numberOfPipelines      int
		serverless             bool
		expectedQueues         int
		expectedWorkers        int
		expectedMinConcurrency int
		expectedMaxConcurrency int
		batchMaxConcurrentSend int
	}{
		{
			name:                   "TCP sender default",
			useHTTP:                false,
			legacyMode:             false,
			numberOfPipelines:      3,
			serverless:             false,
			expectedQueues:         sender.DefaultQueuesCount, // 1
			expectedWorkers:        3,                         // numberOfPipelines
			expectedMinConcurrency: 1,
			expectedMaxConcurrency: 1,
			batchMaxConcurrentSend: constants.DefaultBatchMaxConcurrentSend,
		},
		{
			name:                   "TCP sender legacy",
			useHTTP:                false,
			legacyMode:             true,
			numberOfPipelines:      3,
			serverless:             false,
			expectedQueues:         3, // numberOfPipelines
			expectedWorkers:        1, // 1 worker per queue
			expectedMinConcurrency: 1,
			expectedMaxConcurrency: 1,
			batchMaxConcurrentSend: constants.DefaultBatchMaxConcurrentSend,
		},
		{
			// RTT fairness retired by default: concurrency is pinned static at the cap (min == max).
			name:                   "HTTP sender default",
			useHTTP:                true,
			legacyMode:             false,
			numberOfPipelines:      3,
			serverless:             false,
			expectedQueues:         sender.DefaultQueuesCount,     // 1
			expectedWorkers:        sender.DefaultWorkersPerQueue, // 1
			expectedMinConcurrency: 30,                            // pinned at pipelines * maxConcurrencyPerPipeline
			expectedMaxConcurrency: 30,
			batchMaxConcurrentSend: constants.DefaultBatchMaxConcurrentSend,
		},
		{
			name:                   "HTTP sender with batch_max_concurrent_send",
			useHTTP:                true,
			legacyMode:             false,
			numberOfPipelines:      3,
			serverless:             false,
			expectedQueues:         sender.DefaultQueuesCount,     // 1
			expectedWorkers:        sender.DefaultWorkersPerQueue, // 1
			expectedMinConcurrency: 24,
			expectedMaxConcurrency: 24,
			batchMaxConcurrentSend: 8,
		},
		{
			name:                   "Http sender legacy",
			useHTTP:                true,
			legacyMode:             true,
			numberOfPipelines:      3,
			serverless:             false,
			expectedQueues:         3, // numberOfPipelines
			expectedWorkers:        1, // 1 worker per queue
			expectedMinConcurrency: constants.DefaultBatchMaxConcurrentSend,
			expectedMaxConcurrency: constants.DefaultBatchMaxConcurrentSend,
			batchMaxConcurrentSend: constants.DefaultBatchMaxConcurrentSend,
		},
		{
			name:                   "Http sender legacy with batch_max_concurrent_send",
			useHTTP:                true,
			legacyMode:             true,
			numberOfPipelines:      3,
			serverless:             false,
			expectedQueues:         3, // numberOfPipelines
			expectedWorkers:        1, // 1 worker per queue
			expectedMinConcurrency: 8,
			expectedMaxConcurrency: 8,
			batchMaxConcurrentSend: 8,
		},
		{
			name:                   "Serverless default",
			useHTTP:                true,
			legacyMode:             false,
			numberOfPipelines:      2,
			serverless:             true,
			expectedQueues:         1, // 1 queue
			expectedWorkers:        2, // numberOfPipelines
			expectedMinConcurrency: 1,
			expectedMaxConcurrency: 1,
			batchMaxConcurrentSend: constants.DefaultBatchMaxConcurrentSend,
		},
		{
			name:                   "Serverless legacy",
			useHTTP:                true,
			legacyMode:             true,
			numberOfPipelines:      2,
			serverless:             true,
			expectedQueues:         2, // numberOfPipelines
			expectedWorkers:        1, // 1 workers per queue
			expectedMinConcurrency: constants.DefaultBatchMaxConcurrentSend,
			expectedMaxConcurrency: constants.DefaultBatchMaxConcurrentSend,
			batchMaxConcurrentSend: constants.DefaultBatchMaxConcurrentSend,
		},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			// Setup
			cfg := configmock.New(t)

			endpoints := config.NewMockEndpointsWithOptions([]config.Endpoint{config.NewMockEndpoint()}, map[string]interface{}{
				"use_http":                  tc.useHTTP,
				"batch_max_concurrent_send": tc.batchMaxConcurrentSend,
			})

			mockFactory := newMockSenderFactory()
			originalHTTPFactory := httpSenderFactory
			originalTCPFactory := tcpSenderFactory
			httpSenderFactory = mockFactory.NewHTTPSender
			tcpSenderFactory = mockFactory.NewTCPSender
			defer func() {
				httpSenderFactory = originalHTTPFactory
				tcpSenderFactory = originalTCPFactory
			}()

			destinationsContext := &client.DestinationsContext{}
			diagnosticMessageReceiver := &diagnostic.BufferedMessageReceiver{}
			status := statusinterface.NewStatusProviderMock()
			compression := compressionfx.NewMockCompressor()

			providerImpl := NewProvider(
				tc.numberOfPipelines,
				&sender.NoopSink{},
				diagnosticMessageReceiver,
				nil, // processing rules
				nil, // tag filters
				endpoints,
				destinationsContext,
				status,
				nil, // hostname
				cfg,
				compression,
				tc.legacyMode,
				tc.serverless,
				secretsnoopimpl.NewComponent().Comp,
			)
			require.NotNil(t, providerImpl)

			// Verify sender configuration
			assert.Equal(t, tc.expectedQueues, mockFactory.queueCount, "incorrect queue count")
			assert.Equal(t, tc.expectedWorkers, mockFactory.workersPerQueue, "incorrect workers per queue")
			assert.Equal(t, tc.expectedMinConcurrency, mockFactory.minConcurrency, "incorrect min concurrency")
			assert.Equal(t, tc.expectedMaxConcurrency, mockFactory.maxConcurrency, "incorrect max concurrency")
			assert.Equal(t, tc.useHTTP, mockFactory.isHTTP, "incorrect sender type")

			if tc.serverless {
				assert.True(t, mockFactory.serverlessMeta.IsEnabled())
			} else {
				assert.False(t, mockFactory.serverlessMeta.IsEnabled())
			}
		})
	}
}

func TestPipelineChannelDistribution(t *testing.T) {
	tests := []struct {
		name              string
		numberOfPipelines int
		expectedChannels  int
	}{
		{
			name:              "single pipeline",
			numberOfPipelines: 1,
			expectedChannels:  1,
		},
		{
			name:              "multiple pipelines",
			numberOfPipelines: 3,
			expectedChannels:  3,
		},
		{
			name:              "many pipelines",
			numberOfPipelines: 10,
			expectedChannels:  10,
		},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			// Setup
			cfg := configmock.New(t)
			endpoints := config.NewMockEndpointsWithOptions([]config.Endpoint{config.NewMockEndpoint()}, map[string]interface{}{
				"use_http": true,
			})

			destinationsContext := &client.DestinationsContext{}
			diagnosticMessageReceiver := &diagnostic.BufferedMessageReceiver{}
			status := statusinterface.NewStatusProviderMock()
			compression := compressionfx.NewMockCompressor()

			providerImpl := NewProvider(
				tc.numberOfPipelines,
				&sender.NoopSink{},
				diagnosticMessageReceiver,
				nil, // processing rules
				nil, // tag filters
				endpoints,
				destinationsContext,
				status,
				nil, // hostname
				cfg,
				compression,
				false, // legacy mode
				false, // serverless
				secretsnoopimpl.NewComponent().Comp,
			)

			require.NotNil(t, providerImpl)
			p := providerImpl.(*provider)

			// Start provider and verify pipelines
			p.Start()
			assert.Equal(t, tc.numberOfPipelines, len(p.pipelines))

			// Test pipeline channel distribution
			seenChannels := make(map[chan *message.Message]struct{})
			for i := 0; i < tc.numberOfPipelines*2; i++ {
				ch := p.NextPipelineChan()
				require.NotNil(t, ch)
				seenChannels[ch] = struct{}{}
			}
			assert.Equal(t, tc.expectedChannels, len(seenChannels), "expected %d unique channels, got %d", tc.expectedChannels, len(seenChannels))

			// Test NextPipelineChanWithMonitor
			ch, monitor := p.NextPipelineChanWithMonitor()
			require.NotNil(t, ch)
			require.NotNil(t, monitor)

			// Cleanup
			p.Stop()
			assert.Empty(t, p.pipelines)
		})
	}
}

func TestFoldspaceFactoryPick(t *testing.T) {
	cfg := configmock.New(t)
	cfg.SetInTest("logs_config.foldspace.enabled", true)
	cfg.SetInTest("logs_config.foldspace.max_inflight_payloads", 16)
	cfg.SetInTest("logs_config.foldspace.pipeline_depth", 8)
	cfg.SetInTest("logs_config.message_channel_size", 10)

	orig := newFoldspaceCore
	newFoldspaceCore = func(dest *foldspace.DestinationConfig) (foldspace.Core, error) {
		classes := make([]foldspace.SenderClass, len(dest.Senders))
		for i, s := range dest.Senders {
			classes[i] = s.Class
		}
		return foldspace.NewFakeCore(foldspace.FakeCoreConfig{Classes: classes}), nil
	}
	defer func() { newFoldspaceCore = orig }()

	main := config.NewMockEndpointWithOptions(map[string]interface{}{"host": "localhost", "port": 443, "use_ssl": false})
	endpoints := config.NewMockEndpointsWithOptions([]config.Endpoint{main}, map[string]interface{}{"use_http": true})
	endpoints.Main = main

	providerImpl := NewProvider(
		1,
		&sender.NoopSink{},
		&diagnostic.BufferedMessageReceiver{},
		nil,
		nil,
		endpoints,
		&client.DestinationsContext{},
		statusinterface.NewStatusProviderMock(),
		nil,
		cfg,
		compressionfx.NewMockCompressor(),
		false,
		false,
		secretsnoopimpl.NewComponent().Comp,
	)
	p := providerImpl.(*provider)
	require.NotNil(t, p.foldspaceGroup)
	assert.False(t, p.foldspaceDualShip)
	_, ok := p.sender.(*foldspace.DriverGroup)
	assert.True(t, ok)
}

// TestFoldspaceOffOnTCP asserts TCP endpoints get the TCP sender and no
// foldspace driver, even with logs_config.foldspace.enabled set.
func TestFoldspaceOffOnTCP(t *testing.T) {
	cfg := configmock.New(t)
	cfg.SetInTest("logs_config.foldspace.enabled", true)

	orig := newFoldspaceCore
	newFoldspaceCore = func(*foldspace.DestinationConfig) (foldspace.Core, error) {
		t.Fatal("no foldspace core is built for TCP endpoints")
		return nil, nil
	}
	defer func() { newFoldspaceCore = orig }()

	main := config.NewMockEndpointWithOptions(map[string]interface{}{"host": "localhost", "port": 10516})
	endpoints := config.NewMockEndpointsWithOptions([]config.Endpoint{main}, map[string]interface{}{"use_http": false})
	endpoints.Main = main

	providerImpl := NewProvider(
		1,
		&sender.NoopSink{},
		&diagnostic.BufferedMessageReceiver{},
		nil,
		nil,
		endpoints,
		&client.DestinationsContext{},
		statusinterface.NewStatusProviderMock(),
		nil,
		cfg,
		compressionfx.NewMockCompressor(),
		false,
		false,
		secretsnoopimpl.NewComponent().Comp,
	)
	p := providerImpl.(*provider)
	assert.Nil(t, p.foldspaceGroup)
	_, isFoldspace := p.sender.(*foldspace.DriverGroup)
	assert.False(t, isFoldspace)
}

func TestFoldspaceDualShipKeepsHTTPSender(t *testing.T) {
	cfg := configmock.New(t)
	cfg.SetInTest("logs_config.foldspace.enabled", true)
	cfg.SetInTest("logs_config.foldspace.dual_ship", true)
	cfg.SetInTest("logs_config.foldspace.max_inflight_payloads", 16)
	cfg.SetInTest("logs_config.foldspace.pipeline_depth", 8)
	cfg.SetInTest("logs_config.message_channel_size", 10)

	orig := newFoldspaceCore
	newFoldspaceCore = func(_ *foldspace.DestinationConfig) (foldspace.Core, error) {
		return foldspace.NewFakeCore(foldspace.FakeCoreConfig{Classes: []foldspace.SenderClass{foldspace.Reliable}}), nil
	}
	defer func() { newFoldspaceCore = orig }()

	main := config.NewMockEndpointWithOptions(map[string]interface{}{"host": "localhost", "port": 443, "use_ssl": false})
	endpoints := config.NewMockEndpointsWithOptions([]config.Endpoint{main}, map[string]interface{}{"use_http": true})
	endpoints.Main = main

	providerImpl := NewProvider(
		1,
		&sender.NoopSink{},
		&diagnostic.BufferedMessageReceiver{},
		nil,
		nil,
		endpoints,
		&client.DestinationsContext{},
		statusinterface.NewStatusProviderMock(),
		nil,
		cfg,
		compressionfx.NewMockCompressor(),
		false,
		false,
		secretsnoopimpl.NewComponent().Comp,
	)
	p := providerImpl.(*provider)
	require.NotNil(t, p.foldspaceGroup)
	assert.True(t, p.foldspaceDualShip)
	_, ok := p.sender.(*foldspace.DriverGroup)
	assert.False(t, ok)
}

// The state budgets reach the core every pipeline builds, and each running
// driver reports them in the logs-foldspace expvar.
func TestFoldspaceStateBudgetsReachCoresAndExpvar(t *testing.T) {
	cfg := configmock.New(t)
	cfg.SetInTest("logs_config.foldspace.enabled", true)
	cfg.SetInTest("logs_config.foldspace.dictionary_budget_bytes", 3<<20)
	cfg.SetInTest("logs_config.foldspace.pattern_budget_bytes", 9<<20)
	cfg.SetInTest("logs_config.foldspace.state_request_bytes", 20<<20)
	cfg.SetInTest("logs_config.message_channel_size", 10)

	orig := newFoldspaceCore
	var built []foldspace.Config
	newFoldspaceCore = func(dest *foldspace.DestinationConfig) (foldspace.Core, error) {
		built = append(built, dest.Core)
		return foldspace.NewFakeCore(foldspace.FakeCoreConfig{Classes: []foldspace.SenderClass{foldspace.Reliable}}), nil
	}
	defer func() { newFoldspaceCore = orig }()

	main := config.NewMockEndpointWithOptions(map[string]interface{}{"host": "localhost", "port": 443, "use_ssl": false})
	endpoints := config.NewMockEndpointsWithOptions([]config.Endpoint{main}, map[string]interface{}{"use_http": true})
	endpoints.Main = main

	const pipelines = 2
	providerImpl := NewProvider(
		pipelines,
		&sender.NoopSink{},
		&diagnostic.BufferedMessageReceiver{},
		nil,
		nil,
		endpoints,
		&client.DestinationsContext{},
		statusinterface.NewStatusProviderMock(),
		nil,
		cfg,
		compressionfx.NewMockCompressor(),
		false,
		false,
		secretsnoopimpl.NewComponent().Comp,
	)
	p := providerImpl.(*provider)
	require.NotNil(t, p.foldspaceGroup)
	require.Len(t, built, pipelines)
	for _, core := range built {
		assert.Equal(t, 3<<20, core.DictionaryBudgetBytes)
		assert.Equal(t, 9<<20, core.PatternBudgetBytes)
	}

	drivers := p.foldspaceGroup.Drivers()
	require.Len(t, drivers, pipelines)
	for _, d := range drivers {
		d.Start()
	}
	reported := foldspace.CurrentStats().Pipelines
	for _, d := range drivers {
		d.Stop()
	}
	require.Len(t, reported, pipelines)
	for _, stats := range reported {
		assert.Equal(t, 3<<20, stats.Budgets.DictionaryBytes)
		assert.Equal(t, 9<<20, stats.Budgets.PatternBytes)
		assert.Equal(t, 20<<20, stats.Budgets.StateRequestBytes)
	}
}

// Stateful encoding parallelizes only by running parallel cores, so each pipeline
// gets its own driver and each driver its own core: a Core admits one ingest
// caller at a time, so sharing one across pipelines would serialize their
// stateful encoding behind a single ingest loop.
func TestFoldspaceDriverPerPipeline(t *testing.T) {
	cfg := configmock.New(t)
	cfg.SetInTest("logs_config.foldspace.enabled", true)
	cfg.SetInTest("logs_config.foldspace.dual_ship", true)
	cfg.SetInTest("logs_config.foldspace.max_inflight_payloads", 16)
	cfg.SetInTest("logs_config.foldspace.pipeline_depth", 8)
	cfg.SetInTest("logs_config.message_channel_size", 10)

	orig := newFoldspaceCore
	var cores int
	newFoldspaceCore = func(_ *foldspace.DestinationConfig) (foldspace.Core, error) {
		cores++
		return foldspace.NewFakeCore(foldspace.FakeCoreConfig{Classes: []foldspace.SenderClass{foldspace.Reliable}}), nil
	}
	defer func() { newFoldspaceCore = orig }()

	main := config.NewMockEndpointWithOptions(map[string]interface{}{"host": "localhost", "port": 443, "use_ssl": false})
	endpoints := config.NewMockEndpointsWithOptions([]config.Endpoint{main}, map[string]interface{}{"use_http": true})
	endpoints.Main = main

	const pipelines = 4
	providerImpl := NewProvider(
		pipelines,
		&sender.NoopSink{},
		&diagnostic.BufferedMessageReceiver{},
		nil,
		nil,
		endpoints,
		&client.DestinationsContext{},
		statusinterface.NewStatusProviderMock(),
		nil,
		cfg,
		compressionfx.NewMockCompressor(),
		false,
		false,
		secretsnoopimpl.NewComponent().Comp,
	)
	p := providerImpl.(*provider)
	require.NotNil(t, p.foldspaceGroup)

	assert.Equal(t, pipelines, cores, "one core per pipeline")

	drivers := p.foldspaceGroup.Drivers()
	require.Len(t, drivers, pipelines)

	// Distinct drivers, each with its own tap onto its own ingest, prove they are
	// not aliases of one another, which is what lets the pipelines encode
	// concurrently.
	taps := make(map[any]struct{}, pipelines)
	for _, d := range drivers {
		taps[d.Tap()] = struct{}{}
	}
	assert.Len(t, taps, pipelines, "each driver owns its own ingest")

	// One monitor backs the whole group, so the provider still reports a single
	// set of component snapshots.
	for _, d := range drivers {
		assert.Same(t, p.foldspaceGroup.PipelineMonitor(), d.PipelineMonitor())
	}
}
