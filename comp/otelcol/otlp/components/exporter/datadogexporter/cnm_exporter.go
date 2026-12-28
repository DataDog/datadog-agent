// Unless explicitly stated otherwise all files in this repository are licensed
// under the Apache License Version 2.0.
// This product includes software developed at Datadog (https://www.datadoghq.com/).
// Copyright 2016-present Datadog, Inc.

package datadogexporter

import (
	"context"
	"errors"
	"maps"
	"slices"
	"strings"

	"go.opentelemetry.io/collector/component"
	"go.opentelemetry.io/collector/consumer"
	"go.opentelemetry.io/collector/consumer/consumererror"
	"go.opentelemetry.io/collector/exporter"
	"go.opentelemetry.io/collector/pdata/pmetric"

	"github.com/DataDog/datadog-agent/comp/otelcol/otlp/components/exporter/datadogexporter/internal/cnm"
)

// errCNMUnsupported is returned when no CNM payload sender was injected. Only standalone DDOT
// injects one: with a Datadog Agent, the Agent's system-probe provides CNM.
var errCNMUnsupported = errors.New("cnm::enabled requires DDOT in standalone mode; with a Datadog Agent, use the Agent's Cloud Network Monitoring")

// cnmMetricsExporter diverts OBI network metrics to the CNM assembler and passes every other
// metric to the regular metrics exporter.
type cnmMetricsExporter struct {
	exporter.Metrics
	asm *cnm.Assembler
}

func newCNMMetricsExporter(next exporter.Metrics, set cnm.Settings) (*cnmMetricsExporter, error) {
	asm, err := cnm.NewAssembler(set)
	if err != nil {
		return nil, err
	}
	return &cnmMetricsExporter{Metrics: next, asm: asm}, nil
}

func (e *cnmMetricsExporter) Start(ctx context.Context, host component.Host) error {
	if err := e.Metrics.Start(ctx, host); err != nil {
		return err
	}
	if r := containerResolver(host); r != nil {
		e.asm.SetContainerResolver(r)
	}
	e.asm.Start()
	return nil
}

// containerResolver returns the first extension, by ID, that resolves containers, such as
// DDOT's dogtel extension.
func containerResolver(host component.Host) cnm.ContainerResolver {
	exts := host.GetExtensions()
	for _, id := range slices.SortedFunc(maps.Keys(exts), func(a, b component.ID) int { return strings.Compare(a.String(), b.String()) }) {
		if r, ok := exts[id].(cnm.ContainerResolver); ok {
			return r
		}
	}
	return nil
}

func (e *cnmMetricsExporter) Shutdown(ctx context.Context) error {
	return errors.Join(e.asm.Shutdown(ctx), e.Metrics.Shutdown(ctx))
}

// Capabilities reports that the exporter mutates data: CNM metrics are moved out of md.
func (e *cnmMetricsExporter) Capabilities() consumer.Capabilities {
	return consumer.Capabilities{MutatesData: true}
}

// ConsumeMetrics passes the other metrics on first, and folds the CNM ones into the assembler
// unless that fails with a retryable error: the client then resends the whole request, which
// would count them twice.
func (e *cnmMetricsExporter) ConsumeMetrics(ctx context.Context, md pmetric.Metrics) error {
	if !hasCNMMetrics(md) {
		return e.Metrics.ConsumeMetrics(ctx, md)
	}
	cnmMD := splitCNMMetrics(md)
	var err error
	if md.ResourceMetrics().Len() > 0 {
		err = e.Metrics.ConsumeMetrics(ctx, md)
	}
	if err == nil || consumererror.IsPermanent(err) {
		e.asm.ConsumeMetrics(cnmMD)
	}
	return err
}

func hasCNMMetrics(md pmetric.Metrics) bool {
	rms := md.ResourceMetrics()
	for i := 0; i < rms.Len(); i++ {
		sms := rms.At(i).ScopeMetrics()
		for j := 0; j < sms.Len(); j++ {
			ms := sms.At(j).Metrics()
			for k := 0; k < ms.Len(); k++ {
				if cnm.IsCNMMetric(ms.At(k).Name()) {
					return true
				}
			}
		}
	}
	return false
}

// splitCNMMetrics moves the CNM metrics of md into a new Metrics under copies of their resources
// and scopes, and drops the scopes and resources this empties from md.
func splitCNMMetrics(md pmetric.Metrics) pmetric.Metrics {
	out := pmetric.NewMetrics()
	md.ResourceMetrics().RemoveIf(func(rm pmetric.ResourceMetrics) bool {
		var outRM pmetric.ResourceMetrics
		hasRM := false
		rm.ScopeMetrics().RemoveIf(func(sm pmetric.ScopeMetrics) bool {
			var outSM pmetric.ScopeMetrics
			hasSM := false
			sm.Metrics().RemoveIf(func(m pmetric.Metric) bool {
				if !cnm.IsCNMMetric(m.Name()) {
					return false
				}
				if !hasRM {
					outRM, hasRM = out.ResourceMetrics().AppendEmpty(), true
					rm.Resource().CopyTo(outRM.Resource())
					outRM.SetSchemaUrl(rm.SchemaUrl())
				}
				if !hasSM {
					outSM, hasSM = outRM.ScopeMetrics().AppendEmpty(), true
					sm.Scope().CopyTo(outSM.Scope())
					outSM.SetSchemaUrl(sm.SchemaUrl())
				}
				m.MoveTo(outSM.Metrics().AppendEmpty())
				return true
			})
			return sm.Metrics().Len() == 0
		})
		return rm.ScopeMetrics().Len() == 0
	})
	return out
}
