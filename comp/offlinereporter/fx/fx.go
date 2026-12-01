// Unless explicitly stated otherwise all files in this repository are licensed
// under the Apache License Version 2.0.
// This product includes software developed at Datadog (https://www.datadoghq.com/).
// Copyright 2024-present Datadog, Inc.

// Package fx provides the fx module for the offlinereporter component in the
// core agent: heartbeat file agent_heartbeat, and SendOfflineDuration sends
// through the demultiplexer.
package fx

import (
	"context"

	"github.com/benbjohnson/clock"
	"go.uber.org/fx"

	demultiplexer "github.com/DataDog/datadog-agent/comp/aggregator/demultiplexer/def"
	hostnameinterface "github.com/DataDog/datadog-agent/comp/core/hostname/hostnameinterface/def"
	offlinereporter "github.com/DataDog/datadog-agent/comp/offlinereporter/def"
	offlinereporterimpl "github.com/DataDog/datadog-agent/comp/offlinereporter/impl"
	"github.com/DataDog/datadog-agent/pkg/metrics"
	"github.com/DataDog/datadog-agent/pkg/util/fxutil"
)

// Module defines the fx options for this component.
func Module() fxutil.Module {
	return fxutil.Component(
		fxutil.ProvideComponentConstructor(offlinereporterimpl.NewComponent),
		fx.Supply(offlinereporterimpl.NewParams()),
		fx.Provide(newDemuxSender),
	)
}

// sampleSender is the subset of demultiplexer.Component demuxSender uses.
type sampleSender interface {
	SendSamplesWithoutAggregation(metrics.MetricSampleBatch)
}

// demuxSender sends the gauge straight to the demultiplexer, tagged with the
// agent's hostname. It lives here rather than in the impl package so that the
// trace agent, which uses the impl without a demultiplexer, doesn't link the
// aggregator.
type demuxSender struct {
	demux    sampleSender
	hostname string
	clk      clock.Clock
}

func newDemuxSender(demux demultiplexer.Component, hostname hostnameinterface.Component, params offlinereporterimpl.Params) offlinereporter.Sender {
	return &demuxSender{
		demux:    demux,
		hostname: hostname.GetSafe(context.Background()),
		clk:      params.Clk,
	}
}

// Gauge implements offlinereporter.Sender.
func (s *demuxSender) Gauge(name string, value float64, tags []string, rate float64) error {
	s.demux.SendSamplesWithoutAggregation(metrics.MetricSampleBatch{
		{
			Name:       name,
			Value:      value,
			Mtype:      metrics.GaugeType,
			Tags:       tags,
			Host:       s.hostname,
			SampleRate: rate,
			Timestamp:  float64(s.clk.Now().Unix()),
		},
	})
	return nil
}
