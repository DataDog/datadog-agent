// Unless explicitly stated otherwise all files in this repository are licensed
// under the Apache License Version 2.0.
// This product includes software developed at Datadog (https://www.datadoghq.com/).
// Copyright 2026-present Datadog, Inc.

package agenttelemetryimpl

import (
	dto "github.com/prometheus/client_model/go"
	"google.golang.org/protobuf/proto"

	"github.com/DataDog/datadog-agent/pkg/config/model"
	"github.com/DataDog/datadog-agent/pkg/util/installinfo"
	"github.com/DataDog/datadog-agent/pkg/version"
)

const (
	processRunningMetricName = "runtime__process_running"
	unknownTagValue          = "unknown"
)

// installInfoGetter is a variable so tests don't depend on the install info of the host.
var installInfoGetter = installinfo.Get

// processRunningLabels returns the tags of runtime.process_running, sorted by name like gathered prometheus labels.
//
// The series is added by the component itself at gather time instead of being registered in the telemetry registry:
// the registry is process-global and every binary embedding this component reports it, so registering it would
// panic whenever the component is built twice in the same process.
func processRunningLabels(cfg model.Reader) []*dto.LabelPair {
	agentVersion := unknownTagValue
	if v, err := version.Agent(); err == nil {
		agentVersion = v.GetNumberAndPre()
	}

	installMethod, installMethodVersion := unknownTagValue, unknownTagValue
	if info, err := installInfoGetter(cfg); err == nil && info != nil {
		if info.Tool != "" {
			installMethod = info.Tool
		}
		if info.ToolVersion != "" {
			installMethodVersion = info.ToolVersion
		}
	}

	return []*dto.LabelPair{
		{Name: proto.String("install_method"), Value: proto.String(installMethod)},
		{Name: proto.String("install_method_version"), Value: proto.String(installMethodVersion)},
		{Name: proto.String("version"), Value: proto.String(agentVersion)},
	}
}

// processRunningFamily builds a fresh runtime.process_running family, the process being identified by the mandatory
// emitter tag added when the profile is applied.
func processRunningFamily(labels []*dto.LabelPair) *dto.MetricFamily {
	metricLabels := make([]*dto.LabelPair, 0, len(labels))
	for _, label := range labels {
		metricLabels = append(metricLabels, proto.Clone(label).(*dto.LabelPair))
	}
	return &dto.MetricFamily{
		Name: proto.String(processRunningMetricName),
		Help: proto.String("Set to 1 by every running Agent process reporting agent telemetry"),
		Type: dto.MetricType_GAUGE.Enum(),
		Metric: []*dto.Metric{{
			Label: metricLabels,
			Gauge: &dto.Gauge{Value: proto.Float64(1)},
		}},
	}
}
