// Unless explicitly stated otherwise all files in this repository are licensed
// under the Apache License Version 2.0.
// This product includes software developed at Datadog (https://www.datadoghq.com/).
// Copyright 2016-present Datadog, Inc.

// Package pipeline provides log processing pipeline functionality
package pipeline

import (
	"context"

	hostnameinterface "github.com/DataDog/datadog-agent/comp/core/hostname/hostnameinterface/def"
	"github.com/DataDog/datadog-agent/comp/logs-library/client/droppedlogs"
	"github.com/DataDog/datadog-agent/comp/logs-library/diagnostic"
	"github.com/DataDog/datadog-agent/comp/logs-library/metrics"
	"github.com/DataDog/datadog-agent/comp/logs-library/processor"
	"github.com/DataDog/datadog-agent/comp/logs-library/quota"
	"github.com/DataDog/datadog-agent/comp/logs-library/sender"
	"github.com/DataDog/datadog-agent/comp/logs-library/tagfilter"
	"github.com/DataDog/datadog-agent/comp/logs/agent/config"
	logscompression "github.com/DataDog/datadog-agent/comp/serializer/logscompression/def"
	pkgconfigmodel "github.com/DataDog/datadog-agent/pkg/config/model"
	"github.com/DataDog/datadog-agent/pkg/logs/message"
	compressioncommon "github.com/DataDog/datadog-agent/pkg/util/compression"
)

// Pipeline processes and sends messages to the backend
type Pipeline struct {
	InputChan       chan *message.Message
	flushChan       chan struct{}
	processor       *processor.Processor
	strategy        sender.Strategy
	pipelineMonitor metrics.PipelineMonitor
}

// NewPipeline returns a new Pipeline
func NewPipeline(
	processingRules []*config.ProcessingRule,
	tagFilters *tagfilter.Filters,
	endpoints *config.Endpoints,
	senderImpl sender.PipelineComponent,
	diagnosticMessageReceiver diagnostic.MessageReceiver,
	serverlessMeta sender.ServerlessMeta,
	hostname hostnameinterface.Component,
	cfg pkgconfigmodel.Reader,
	compression logscompression.Component,
	instanceID string,
) *Pipeline {
	strategyInput := make(chan *message.Message, cfg.GetInt("logs_config.message_channel_size"))
	flushChan := make(chan struct{})

	useContainerTimestamp := cfg.GetBool("logs_config.use_container_timestamp")

	var encoder processor.Encoder
	if serverlessMeta.IsEnabled() {
		encoder = processor.JSONServerlessInitEncoder
	} else if endpoints.UseHTTP {
		encoder = processor.NewJSONEncoder(useContainerTimestamp)
	} else if endpoints.UseProto {
		encoder = processor.NewProtoEncoder(useContainerTimestamp)
	} else {
		encoder = processor.NewRawEncoder(useContainerTimestamp)
	}
	strategy := getStrategy(strategyInput, senderImpl.In(), flushChan, endpoints, serverlessMeta, senderImpl.PipelineMonitor(), compression, instanceID)

	inputChan := make(chan *message.Message, cfg.GetInt("logs_config.message_channel_size"))

	processor := processor.New(cfg, inputChan, strategyInput, processingRules,
		tagFilters, encoder, diagnosticMessageReceiver, hostname, senderImpl.PipelineMonitor(), instanceID)
	processor.SetQuotaEnforcer(quota.Default())
	// Only this pipeline records what the processor cannot encode as dropped logs:
	// the anomaly detection observer and the analyze-logs command reuse the
	// processor, and their drops are not logs lost to Datadog.
	processor.SetEncodeLoss(recordEncodeLoss)

	return &Pipeline{
		InputChan:       inputChan,
		flushChan:       flushChan,
		processor:       processor,
		strategy:        strategy,
		pipelineMonitor: senderImpl.PipelineMonitor(),
	}
}

// recordEncodeLoss records a log the processor could not render or encode: it is
// dropped before any destination got it.
func recordEncodeLoss(msg *message.Message) {
	droppedlogs.RecordMessages([]*message.MessageMetadata{&msg.MessageMetadata}, metrics.DropReasonEncodeFailed, droppedlogs.BeforeSending())
}

// Start launches the pipeline
func (p *Pipeline) Start() {
	p.strategy.Start()
	p.processor.Start()
}

// Stop stops the pipeline
func (p *Pipeline) Stop() {
	p.processor.Stop()
	p.strategy.Stop()
}

// Flush flushes synchronously the processor and sender managed by this pipeline.
func (p *Pipeline) Flush(ctx context.Context) {
	p.processor.Flush(ctx) // flush messages in the processor into the strategy before flushing it
	// The batch strategy's Flush returns once the flushed payloads are handed to the sender,
	// so a caller waiting for in-flight sends afterwards also waits for these payloads.
	if f, ok := p.strategy.(interface{ Flush(context.Context) }); ok {
		f.Flush(ctx)
		return
	}
	p.flushChan <- struct{}{}
}

func getStrategy(
	inputChan chan *message.Message,
	outputChan chan *message.Payload,
	flushChan chan struct{},
	endpoints *config.Endpoints,
	serverlessMeta sender.ServerlessMeta,
	pipelineMonitor metrics.PipelineMonitor,
	compressor logscompression.Component,
	instanceID string,
) sender.Strategy {
	if endpoints.UseHTTP || serverlessMeta.IsEnabled() {
		var encoder compressioncommon.Compressor
		encoder = compressor.NewCompressor(compressioncommon.NoneKind, 0)
		if endpoints.Main.UseCompression {
			encoder = compressor.NewCompressor(endpoints.Main.CompressionKind, endpoints.Main.CompressionLevel)
		}

		return sender.NewBatchStrategy(
			inputChan,
			outputChan,
			flushChan,
			serverlessMeta,
			endpoints.BatchWait,
			endpoints.BatchMaxSize,
			endpoints.BatchMaxContentSize,
			"logs",
			encoder,
			pipelineMonitor,
			instanceID)
	}
	return sender.NewStreamStrategy(inputChan, outputChan, compressor.NewCompressor(compressioncommon.NoneKind, 0))
}
