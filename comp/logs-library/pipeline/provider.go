// Unless explicitly stated otherwise all files in this repository are licensed
// under the Apache License Version 2.0.
// This product includes software developed at Datadog (https://www.datadoghq.com/).
// Copyright 2016-present Datadog, Inc.

package pipeline

import (
	"context"
	"strconv"
	"sync"

	"go.uber.org/atomic"

	hostnameinterface "github.com/DataDog/datadog-agent/comp/core/hostname/hostnameinterface/def"
	secrets "github.com/DataDog/datadog-agent/comp/core/secrets/def"
	"github.com/DataDog/datadog-agent/comp/logs-library/client"
	"github.com/DataDog/datadog-agent/comp/logs-library/client/http"
	"github.com/DataDog/datadog-agent/comp/logs-library/diagnostic"
	"github.com/DataDog/datadog-agent/comp/logs-library/metrics"
	"github.com/DataDog/datadog-agent/comp/logs-library/sender"
	"github.com/DataDog/datadog-agent/comp/logs-library/sender/foldspace"
	httpsender "github.com/DataDog/datadog-agent/comp/logs-library/sender/http"
	tcpsender "github.com/DataDog/datadog-agent/comp/logs-library/sender/tcp"
	"github.com/DataDog/datadog-agent/comp/logs-library/tagfilter"
	"github.com/DataDog/datadog-agent/comp/logs/agent/config"
	logscompression "github.com/DataDog/datadog-agent/comp/serializer/logscompression/def"
	pkgconfigmodel "github.com/DataDog/datadog-agent/pkg/config/model"
	"github.com/DataDog/datadog-agent/pkg/config/setup/constants"
	"github.com/DataDog/datadog-agent/pkg/logs/message"
	"github.com/DataDog/datadog-agent/pkg/logs/status/statusinterface"
	"github.com/DataDog/datadog-agent/pkg/util/log"
	"github.com/DataDog/datadog-agent/pkg/util/startstop"
)

const (
	// maxConcurrencyPerPipeline is used to determine the maxSenderConcurrency value for the default provider creation logic.
	// We don't want to require users to know enough about our underlying architecture to understand what this value is meant
	// to do, so it's currently housed in a constant rather than a config entry. Users who wish to influence min/max
	// SenderConcurrency via config options should utilize the endpoint's BatchMaxConcurrentSend override instead.
	maxConcurrencyPerPipeline = 10

	// componentName is the name used for destination telemetry
	componentName = "logs"
)

var httpSenderFactory = httpsender.NewHTTPSender
var tcpSenderFactory = tcpsender.NewTCPSender

// Provider provides message channels
type Provider interface {
	Start()
	Stop()
	NextPipelineChan() chan *message.Message
	GetOutputChan() chan *message.Message
	NextPipelineChanWithMonitor() (chan *message.Message, *metrics.CapacityMonitor)
	// GetPipelineMonitor returns the pipeline monitor owning this provider's component snapshots.
	GetPipelineMonitor() metrics.PipelineMonitor
	// Flush flushes all pipeline contained in this Provider
	Flush(ctx context.Context)
}

// provider implements providing logic
type provider struct {
	numberOfPipelines         int
	diagnosticMessageReceiver diagnostic.MessageReceiver
	processingRules           []*config.ProcessingRule
	tagFilters                *tagfilter.Filters
	endpoints                 *config.Endpoints
	sender                    sender.PipelineComponent
	// foldspaceGroup holds one driver per pipeline, indexed alongside pipelines.
	foldspaceGroup    *foldspace.DriverGroup
	foldspaceDualShip bool

	pipelines            []*Pipeline
	currentPipelineIndex *atomic.Uint32
	serverlessMeta       sender.ServerlessMeta

	hostname    hostnameinterface.Component
	cfg         pkgconfigmodel.Reader
	compression logscompression.Component

	failoverEnabled    bool
	routerChannels     []chan *message.Message
	currentRouterIndex *atomic.Uint32
	forwarderWaitGroup sync.WaitGroup
}

// NewProvider returns a new Provider.
// When secretsComp is backed by a real secrets backend, HTTP destinations will trigger an async API key refresh
// on 403 responses and retry the payload instead of dropping it, and foldspace senders trigger the same refresh
// when the intake rejects a stream's key. Pass a SecretNoop when no secrets backend is available.
func NewProvider(
	numberOfPipelines int,
	sink sender.Sink,
	diagnosticMessageReceiver diagnostic.MessageReceiver,
	processingRules []*config.ProcessingRule,
	tagFilters *tagfilter.Filters,
	endpoints *config.Endpoints,
	destinationsContext *client.DestinationsContext,
	status statusinterface.Status,
	hostname hostnameinterface.Component,
	cfg pkgconfigmodel.Reader,
	compression logscompression.Component,
	legacyMode bool,
	serverless bool,
	secretsComp secrets.Component,
) Provider {
	var senderImpl sender.PipelineComponent
	serverlessMeta := sender.NewServerlessMeta(serverless)
	var fsGroup *foldspace.DriverGroup
	dualShip := config.FoldspaceDualShip(cfg)

	if config.FoldspaceActive(cfg, endpoints) && !serverless {
		if dest, err := foldspace.BuildDestinationConfig(cfg, endpoints); err != nil {
			log.Errorf("foldspace configuration rejected: %v", err)
		} else if drivers := foldspaceDrivers(numberOfPipelines, dest, cfg, sink, dualShip, secretsComp); len(drivers) > 0 {
			fsGroup = foldspace.NewDriverGroup(drivers)
		}
	}

	if endpoints.UseHTTP {
		senderImpl = httpSender(numberOfPipelines, cfg, sink, endpoints, destinationsContext, serverlessMeta, legacyMode, secretsComp)
	} else {
		senderImpl = tcpSender(numberOfPipelines, cfg, sink, endpoints, destinationsContext, status, serverlessMeta, legacyMode)
	}

	if fsGroup != nil && !dualShip {
		senderImpl = fsGroup
	}

	p := newProvider(
		numberOfPipelines,
		diagnosticMessageReceiver,
		processingRules,
		tagFilters,
		endpoints,
		hostname,
		cfg,
		compression,
		serverlessMeta,
		senderImpl,
	).(*provider)
	p.foldspaceGroup = fsGroup
	p.foldspaceDualShip = dualShip && fsGroup != nil
	return p
}

// foldspaceDrivers builds one Driver per pipeline, each with its own Core. A
// Core's ingest region admits one caller at a time, so N pipelines encoding
// concurrently need N cores; a single shared core would serialize every
// pipeline's stateful encoding behind one ingest loop.
//
// Every core carries the configured inflight window, so the destination sees up
// to numberOfPipelines times max_inflight_payloads outstanding. That mirrors how
// the HTTP sender scales its concurrency with the pipeline count.
//
// Construction is all-or-nothing: a partial set would leave some pipelines
// shipping to foldspace and others silently not.
func foldspaceDrivers(
	numberOfPipelines int,
	dest *foldspace.DestinationConfig,
	cfg pkgconfigmodel.Reader,
	sink sender.Sink,
	dualShip bool,
	secretsComp secrets.Component,
) []*foldspace.Driver {
	// One monitor for the whole set, so the provider reports a single set of
	// component snapshots however many drivers back it.
	monitor := metrics.NewTelemetryPipelineMonitor()
	cores := make([]foldspace.Core, 0, numberOfPipelines)
	for i := 0; i < numberOfPipelines; i++ {
		core, err := newFoldspaceCore(dest)
		if err != nil {
			log.Errorf("foldspace core: %v", err)
			for _, c := range cores {
				c.Close()
			}
			return nil
		}
		cores = append(cores, core)
	}

	var mrfRoute foldspace.Route
	for i, s := range dest.Senders {
		if s.IsMRF {
			mrfRoute = mrfRoute.WithSender(foldspace.SenderID(i))
		}
	}

	drivers := make([]*foldspace.Driver, 0, numberOfPipelines)
	for i, core := range cores {
		drivers = append(drivers, foldspace.NewDriver(foldspace.DriverOptions{
			Core:              core,
			Transport:         foldspace.NewGRPCTransport(dest, secretsComp),
			Sink:              sink,
			PipelineMonitor:   monitor,
			InputSize:         config.FoldspaceTapChannelSize(cfg),
			PipelineDepth:     dest.PipelineDepth,
			ConnectTimeout:    dest.ConnectTimeout,
			SendTimeout:       dest.SendTimeout,
			AckTimeout:        dest.AckTimeout,
			ShutdownTimeout:   dest.ShutdownTimeout,
			StateRequestBytes: dest.StateRequestBytes,
			BatchWait:         dest.BatchWait,
			DualShip:          dualShip,
			Config:            cfg,
			MRFRoute:          mrfRoute,
			Pipeline:          i,
			Budgets:           dest.Budgets,
		}))
	}
	return drivers
}

// NewMockProvider creates a new provider that will not provide any pipelines.
func NewMockProvider() Provider {
	return &provider{}
}

func tcpSender(
	numberOfPipelines int,
	cfg pkgconfigmodel.Reader,
	sink sender.Sink,
	endpoints *config.Endpoints,
	destinationsContext *client.DestinationsContext,
	status statusinterface.Status,
	serverlessMeta sender.ServerlessMeta,
	legacy bool,
) *sender.Sender {
	var queueCount, workersPerQueue int
	if legacy {
		queueCount = numberOfPipelines
		workersPerQueue = 1
	} else {
		// Currently the tcp destination is a synchronous entity. All concurrency needs to be in the form
		// of discrete sender workers, so we spin up one per pipeline.
		queueCount = sender.DefaultQueuesCount
		workersPerQueue = numberOfPipelines
	}
	return tcpSenderFactory(
		cfg,
		sink,
		cfg.GetInt("logs_config.payload_channel_size"),
		serverlessMeta,
		endpoints,
		destinationsContext,
		status,
		componentName,
		queueCount,
		workersPerQueue,
		metrics.NewTelemetryPipelineMonitor(),
	)
}

func httpSender(
	numberOfPipelines int,
	cfg pkgconfigmodel.Reader,
	sink sender.Sink,
	endpoints *config.Endpoints,
	destinationsContext *client.DestinationsContext,
	serverlessMeta sender.ServerlessMeta,
	legacyMode bool,
	secretsComp secrets.Component,
) *sender.Sender {
	var queueCount, workersPerQueue, minSenderConcurrency, maxSenderConcurrency int
	if legacyMode {
		queueCount = numberOfPipelines
		workersPerQueue = 1
		minSenderConcurrency = endpoints.BatchMaxConcurrentSend
		maxSenderConcurrency = endpoints.BatchMaxConcurrentSend
	} else if serverlessMeta.IsEnabled() {
		// Currently the serverless destination is a synchronous entity. All concurrency needs to be in the form
		// of discrete sender workers, so we spin up one per pipeline.
		queueCount = sender.DefaultQueuesCount
		workersPerQueue = numberOfPipelines
		minSenderConcurrency = 1
		maxSenderConcurrency = 1
	} else {
		// If utililizing http, we can offload a large amount of concurrency to the http destination, while keeping queue and
		// worker counts low.
		queueCount = sender.DefaultQueuesCount
		workersPerQueue = sender.DefaultWorkersPerQueue
		// RTT fairness is retired: run a fixed sender concurrency (min == max, so the worker
		// pool never scales with latency) instead of dynamically scaling with it. Operators who
		// need to control the connection count should set the endpoint's batch_max_concurrent_send.
		minSenderConcurrency = numberOfPipelines * maxConcurrencyPerPipeline
		maxSenderConcurrency = minSenderConcurrency
		if endpoints.BatchMaxConcurrentSend != constants.DefaultBatchMaxConcurrentSend {
			// If the BatchMaxConcurrentSend parameter is set, we use it to control the concurrency of the destination.
			// Legacy behavior ran numberOfPipelines senders, each with a concurrency of BatchMaxConcurrentSend, so
			// we mimic that behavior here.
			minSenderConcurrency = numberOfPipelines * endpoints.BatchMaxConcurrentSend
			maxSenderConcurrency = minSenderConcurrency
		}
	}

	return httpSenderFactory(
		cfg,
		sink,
		cfg.GetInt("logs_config.payload_channel_size"),
		serverlessMeta,
		endpoints,
		destinationsContext,
		componentName,
		http.JSONContentType,
		"",
		queueCount,
		workersPerQueue,
		minSenderConcurrency,
		maxSenderConcurrency,
		secretsComp,
		metrics.NewTelemetryPipelineMonitor(),
	)
}

func newProvider(
	numberOfPipelines int,
	diagnosticMessageReceiver diagnostic.MessageReceiver,
	processingRules []*config.ProcessingRule,
	tagFilters *tagfilter.Filters,
	endpoints *config.Endpoints,
	hostname hostnameinterface.Component,
	cfg pkgconfigmodel.Reader,
	compression logscompression.Component,
	serverlessMeta sender.ServerlessMeta,
	senderImpl sender.PipelineComponent,
) Provider {
	return &provider{
		numberOfPipelines:         numberOfPipelines,
		diagnosticMessageReceiver: diagnosticMessageReceiver,
		processingRules:           processingRules,
		tagFilters:                tagFilters,
		endpoints:                 endpoints,
		sender:                    senderImpl,
		pipelines:                 []*Pipeline{},
		currentPipelineIndex:      atomic.NewUint32(0),
		serverlessMeta:            serverlessMeta,
		hostname:                  hostname,
		cfg:                       cfg,
		compression:               compression,

		failoverEnabled:    cfg.GetBool("logs_config.pipeline_failover.enabled"),
		currentRouterIndex: atomic.NewUint32(0),
	}
}

// Start initializes the pipelines and starts the sender.
// If failover is enabled, creates N router channels (one per pipeline) and starts
// N forwarder goroutines. Each forwarder reads from its own router channel and
// routes messages to pipelines with automatic failover when the primary is blocked.
func (p *provider) Start() {
	// In dual-ship the group is not p.sender, so it needs starting here; in
	// foldspace-only p.sender is the group and covers it.
	if p.foldspaceDualShip {
		p.foldspaceGroup.Start()
	}
	p.sender.Start()

	var fsDrivers []*foldspace.Driver
	if p.foldspaceGroup != nil {
		fsDrivers = p.foldspaceGroup.Drivers()
	}
	for i := 0; i < p.numberOfPipelines; i++ {
		var fsDriver *foldspace.Driver
		if i < len(fsDrivers) {
			fsDriver = fsDrivers[i]
		}
		pipeline := NewPipeline(
			p.processingRules,
			p.tagFilters,
			p.endpoints,
			p.sender,
			p.diagnosticMessageReceiver,
			p.serverlessMeta,
			p.hostname,
			p.cfg,
			p.compression,
			strconv.Itoa(i),
			fsDriver,
			p.foldspaceDualShip,
		)
		pipeline.Start()
		p.pipelines = append(p.pipelines, pipeline)
	}

	if p.failoverEnabled {
		routerChannelSize := p.cfg.GetInt("logs_config.pipeline_failover.router_channel_size")
		p.routerChannels = make([]chan *message.Message, p.numberOfPipelines)
		for i := 0; i < p.numberOfPipelines; i++ {
			p.routerChannels[i] = make(chan *message.Message, routerChannelSize)
			p.forwarderWaitGroup.Add(1)
			go p.forwardWithFailover(i)
		}

	}
}

// Stop stops all pipelines in parallel. This call blocks until all pipelines are stopped.
// If failover is enabled, closes all router channels and waits for forwarder goroutines
// to finish draining before stopping pipelines.
func (p *provider) Stop() {
	if p.sender == nil {
		return
	}
	// Stop the sampler before pipelines so a flush blocked on a backed-up sender can't leak it.
	p.sender.PipelineMonitor().Stop()

	stopper := startstop.NewParallelStopper()

	for _, ch := range p.routerChannels {
		close(ch)
	}
	p.forwarderWaitGroup.Wait()

	// close the pipelines
	for _, pipeline := range p.pipelines {
		stopper.Add(pipeline)
	}

	// A pipeline below can be backpressured on a Tap or Offer into a foldspace
	// driver whose core and input buffer are both full (its intake being down
	// is enough). That driver only starts its own bounded drain-then-abandon
	// once its Stop runs, so that Stop needs to start alongside stopper.Stop,
	// not after it: sequenced later, it would wait on a release only itself
	// can raise, and stopper.Stop would never return.
	var fsStopDone chan struct{}
	if p.foldspaceGroup != nil {
		fsStopDone = make(chan struct{})
		go func() {
			defer close(fsStopDone)
			if p.foldspaceDualShip {
				p.foldspaceGroup.Stop()
			} else {
				// foldspace-only: p.sender is the group itself.
				p.sender.Stop()
			}
		}()
	}

	stopper.Stop()
	if fsStopDone != nil {
		<-fsStopDone
	}
	if p.foldspaceGroup == nil || p.foldspaceDualShip {
		p.sender.Stop()
	}
	p.pipelines = p.pipelines[:0]
	p.routerChannels = nil
}

// NextPipelineChan returns a channel for sending log messages to the pipeline.
// If failover is enabled, returns a router channel selected by round-robin.
// Each router has its own forwarder goroutine with failover capability.
// If failover is disabled, returns a direct pipeline InputChan (legacy behavior).
func (p *provider) NextPipelineChan() chan *message.Message {
	pipelinesLen := len(p.pipelines)
	if pipelinesLen == 0 {
		return nil
	}

	if !p.failoverEnabled {
		// Legacy: direct pipeline access
		index := p.currentPipelineIndex.Inc() % uint32(pipelinesLen)
		nextPipeline := p.pipelines[index]
		return nextPipeline.InputChan
	}

	index := p.currentRouterIndex.Inc() % uint32(len(p.routerChannels))
	return p.routerChannels[index]
}

func (p *provider) GetOutputChan() chan *message.Message {
	return nil
}

// NextPipelineChanWithMonitor returns a channel for sending log messages along with
// a capacity monitor. Used by file tailers which track capacity metrics.
// If failover is enabled, returns a router channel with a nil monitor. Ingress tracking
// is handled by the forwarder goroutine on the actual destination pipeline.
// If failover is disabled, returns a direct pipeline InputChan with its monitor.
func (p *provider) NextPipelineChanWithMonitor() (chan *message.Message, *metrics.CapacityMonitor) {
	pipelinesLen := len(p.pipelines)
	if pipelinesLen == 0 {
		return nil, nil
	}

	if !p.failoverEnabled {
		// Legacy behavior: direct pipeline access with pipeline monitor
		index := p.currentPipelineIndex.Inc() % uint32(pipelinesLen)
		nextPipeline := p.pipelines[index]
		return nextPipeline.InputChan, nextPipeline.pipelineMonitor.GetCapacityMonitor(metrics.ProcessorTlmName, strconv.Itoa(int(index)))
	}

	index := p.currentRouterIndex.Inc() % uint32(len(p.routerChannels))
	return p.routerChannels[index], nil
}

// GetPipelineMonitor returns the shared pipeline monitor that owns this provider's component
// snapshots. Returns a no-op monitor when the provider has no sender (e.g. mock providers).
func (p *provider) GetPipelineMonitor() metrics.PipelineMonitor {
	if p.sender == nil {
		return metrics.NewNoopPipelineMonitor("")
	}
	return p.sender.PipelineMonitor()
}

// forwardWithFailover reads messages from routerChannels[routerIndex] and routes
// them to pipelines. Tries pipeline[routerIndex] first (primary), then iterates
// through other pipelines via non-blocking sends. If all pipelines are blocked,
// applies backpressure by blocking on the primary pipeline.
func (p *provider) forwardWithFailover(routerIndex int) {
	defer p.forwarderWaitGroup.Done()

	primaryPipelineIndex := uint32(routerIndex)
	for msg := range p.routerChannels[routerIndex] {
		if !p.trySendToPipeline(msg, primaryPipelineIndex) {
			// All pipelines blocked, apply backpressure via blocking
			// and AddIngress on the primary pipeline
			p.pipelines[primaryPipelineIndex].InputChan <- msg // Blocks until pipeline accepts
			monitor := p.pipelines[primaryPipelineIndex].pipelineMonitor.GetCapacityMonitor(metrics.ProcessorTlmName, strconv.Itoa(int(primaryPipelineIndex)))
			monitor.AddIngress(msg)
		}
	}
}

// trySendToPipeline attempts to send a message to a pipeline using non-blocking sends.
// It first tries the primary pipeline, then iterates through other pipelines if blocked.
// Returns true if the message was successfully sent, false if all pipelines are blocked.
// Tracks ingress metrics on the pipeline that actually receives the message.
func (p *provider) trySendToPipeline(msg *message.Message, primaryPipelineIndex uint32) bool {
	for attempt := 0; attempt < len(p.pipelines); attempt++ {
		idx := (primaryPipelineIndex + uint32(attempt)) % uint32(len(p.pipelines))
		pipeline := p.pipelines[idx]

		select {
		case pipeline.InputChan <- msg:
			// Ingress tracking on the pipeline
			monitor := pipeline.pipelineMonitor.GetCapacityMonitor(metrics.ProcessorTlmName, strconv.Itoa(int(idx)))
			monitor.AddIngress(msg)
			return true
		default:
			continue
		}
	}
	return false
}

// Flush flushes synchronously all the contained pipeline of this provider.
func (p *provider) Flush(ctx context.Context) {
	for _, p := range p.pipelines {
		select {
		case <-ctx.Done():
			return
		default:
			p.Flush(ctx)
		}
	}
	if p.serverlessMeta.IsEnabled() {
		p.serverlessMeta.Lock()
		defer p.serverlessMeta.Unlock()
		// Wait for the logs sender to finish sending payloads to all destinations before allowing the flush to finish
		p.serverlessMeta.WaitGroup().Wait()
	}
}

var newFoldspaceCore = func(dest *foldspace.DestinationConfig) (foldspace.Core, error) {
	return foldspace.NewNativeCore(dest.Core)
}
