// Unless explicitly stated otherwise all files in this repository are licensed
// under the Apache License Version 2.0.
// This product includes software developed at Datadog (https://www.datadoghq.com/).
// Copyright 2016-present Datadog, Inc.

package logssourceimpl

import (
	"context"

	observer "github.com/DataDog/datadog-agent/comp/anomalydetection/observer/def"
	"github.com/DataDog/datadog-agent/comp/core/hostname/hostnameinterface/def"
	"github.com/DataDog/datadog-agent/comp/logs-library/diagnostic"
	"github.com/DataDog/datadog-agent/comp/logs-library/metrics"
	"github.com/DataDog/datadog-agent/comp/logs-library/processor"
	logsconfig "github.com/DataDog/datadog-agent/comp/logs/agent/config"
	pkgconfigmodel "github.com/DataDog/datadog-agent/pkg/config/model"
	"github.com/DataDog/datadog-agent/pkg/logs/message"
)

// observerPipeline is a pipeline.Provider that forwards log messages to the
// observer without a network sender.
type observerPipeline struct {
	proc           *processor.Processor
	inputChan      chan *message.Message
	outputChan     chan *message.Message
	drainDone      chan struct{}
	observerHandle observer.Handle
}

func newObserverPipeline(
	cfg pkgconfigmodel.Reader,
	processingRules []*logsconfig.ProcessingRule,
	hostname hostnameinterface.Component,
	observerHandle observer.Handle,
) *observerPipeline {
	chanSize := cfg.GetInt("logs_config.message_channel_size")
	inputChan := make(chan *message.Message, chanSize)
	outputChan := make(chan *message.Message, chanSize)
	const pipelineID = "observer-logs-0"
	pipelineMonitor := metrics.NewNoopPipelineMonitor(pipelineID)
	proc := processor.New(
		cfg,
		inputChan,
		outputChan,
		processingRules,
		nil, // Tag filters are intake-only; AAD reads canonical Origin tags.
		observerEncoder{},
		diagnostic.NewBufferedMessageReceiver(nil, hostname, cfg),
		hostname,
		pipelineMonitor,
		pipelineID,
	)
	return &observerPipeline{
		proc:           proc,
		inputChan:      inputChan,
		outputChan:     outputChan,
		drainDone:      make(chan struct{}),
		observerHandle: observerHandle,
	}
}

// start starts the processor and the output drain goroutine.
// The drain goroutine MUST outlive proc.Stop() — see logssource.go OnStop for
// the required shutdown sequence.
func (p *observerPipeline) start() {
	go p.drainOutputChan()
	p.proc.Start()
}

// drainOutputChan consumes p.outputChan until it is closed, forwarding each
// message to the observer.
// It closes p.drainDone when it returns.
func (p *observerPipeline) drainOutputChan() {
	defer close(p.drainDone)
	for msg := range p.outputChan {
		p.observerHandle.ObserveLog(&messageLogView{msg: msg})
	}
}

// NextPipelineChan implements pipeline.Provider.
func (p *observerPipeline) NextPipelineChan() chan *message.Message {
	return p.inputChan
}

// NextPipelineChanWithMonitor implements pipeline.Provider.
func (p *observerPipeline) NextPipelineChanWithMonitor() (chan *message.Message, *metrics.CapacityMonitor) {
	return p.inputChan, nil //nolint:nilnil
}

// GetPipelineMonitor implements pipeline.Provider; the observer pipeline does not surface on the status page.
func (p *observerPipeline) GetPipelineMonitor() metrics.PipelineMonitor {
	return metrics.NewNoopPipelineMonitor("observer-logs-0")
}

// GetOutputChan implements pipeline.Provider.
func (p *observerPipeline) GetOutputChan() chan *message.Message {
	return p.outputChan
}

// Start implements pipeline.Provider — logssource.go calls start() directly instead.
func (p *observerPipeline) Start() {}

// Stop implements pipeline.Provider — logssource.go handles ordered shutdown.
func (p *observerPipeline) Stop() {}

// Flush implements pipeline.Provider.
func (p *observerPipeline) Flush(ctx context.Context) {
	p.proc.Flush(ctx)
}

// observerEncoder preserves the rendered log content unchanged (like
// processor.PassthroughEncoder) while populating msg.Hostname from the
// processor's resolved hostname when unset, so Observer log observations carry
// the same host identity as DogStatsD and check metrics.
type observerEncoder struct{}

func (observerEncoder) Encode(msg *message.Message, hostname string) error {
	if msg.Hostname == "" && hostname != "" {
		msg.Hostname = hostname
	}
	return processor.PassthroughEncoder.Encode(msg, hostname)
}

// messageLogView adapts *message.Message to observer.LogView.
// GetContent performs the single []byte→string conversion at the pipeline
// boundary; downstream extractors receive an immutable string with zero copies.
type messageLogView struct {
	msg *message.Message
}

func (v *messageLogView) GetSource() string {
	if v.msg == nil || v.msg.Origin == nil {
		return ""
	}
	return v.msg.Origin.Source()
}
func (v *messageLogView) GetService() string {
	if v.msg == nil || v.msg.Origin == nil {
		return ""
	}
	return v.msg.Origin.Service()
}
func (v *messageLogView) GetContent() string           { return string(v.msg.GetContent()) }
func (v *messageLogView) GetStatus() string            { return v.msg.GetStatus() }
func (v *messageLogView) Tags() []string               { return v.msg.Tags() }
func (v *messageLogView) GetHostname() string          { return v.msg.GetHostname() }
func (v *messageLogView) GetTimestampUnixMilli() int64 { return v.msg.GetTimestampUnixMilli() }
