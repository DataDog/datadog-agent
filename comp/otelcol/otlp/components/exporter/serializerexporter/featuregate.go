// Unless explicitly stated otherwise all files in this repository are licensed
// under the Apache License Version 2.0.
// This product includes software developed at Datadog (https://www.datadoghq.com/).
// Copyright 2025-present Datadog, Inc.

package serializerexporter

import "go.opentelemetry.io/collector/featuregate"

// gaugeIntervalGate enables explicit reporting intervals for number metrics mapped
// to Datadog gauges. Disabled by default; the attribute remains a metric tag.
// Enable via --feature-gates=+datadog.serializerexporter.EnableGaugeInterval.
var gaugeIntervalGate = featuregate.GlobalRegistry().MustRegister(
	"datadog.serializerexporter.EnableGaugeInterval",
	featuregate.StageAlpha,
	featuregate.WithRegisterDescription("Use datadog.gauge.interval as the reporting interval for number metrics mapped to Datadog gauges."),
)

// useSyncForwarderGate, when enabled, swaps the asynchronous DefaultForwarder
// behind the metric serializer for a synchronous, error-propagating forwarder
// (OTelSyncForwarder). With it on, send failures surface back through
// ConsumeMetrics so OTel's exporterhelper queue/retry layer can observe and
// retry — fixing the silent-drop behavior described in OTAGENT-1024.
//
// Disabled by default (Alpha). Enable via
//
//	--feature-gates=+datadog.serializerexporter.UseSyncForwarder
var useSyncForwarderGate = featuregate.GlobalRegistry().MustRegister(
	"datadog.serializerexporter.UseSyncForwarder",
	featuregate.StageAlpha,
	featuregate.WithRegisterDescription("Send metrics synchronously inside the serializer exporter so failures propagate to OTel exporterhelper."),
	featuregate.WithRegisterReferenceURL("https://datadoghq.atlassian.net/browse/OTAGENT-1024"),
)

// IsSyncForwarderEnabled reports whether the UseSyncForwarder feature gate is
// currently enabled. Used by the DDOT otel-agent command to decide whether to
// inject an OTelSyncForwarder (sync, error-propagating) or the default async
// DefaultForwarder into the shared serializer (OTAGENT-1024).
func IsSyncForwarderEnabled() bool {
	return useSyncForwarderGate.IsEnabled()
}

// nativeOTelHistogramsGate, when enabled, makes DDOT translate metrics with the
// minimal translator: OTel histograms are sent as is (V3 histogram types)
// instead of being converted to DDSketch. Only delta histograms are sent;
// cumulative histograms are dropped, so the pipeline needs cumulativetodelta.
// The V2 sketch payload cannot carry these histograms, so DDOT refuses to start
// unless every metrics destination receives sketches over V3.
//
// Disabled by default (Alpha). Enable via
//
//	--feature-gates=+datadog.serializerexporter.NativeOTelHistograms
var nativeOTelHistogramsGate = featuregate.GlobalRegistry().MustRegister(
	"datadog.serializerexporter.NativeOTelHistograms",
	featuregate.StageAlpha,
	featuregate.WithRegisterDescription("Send OTel histograms from DDOT in the native V3 format instead of converting them to DDSketch."),
)

// metricMetadataGate, when enabled, submits the descriptions and units of OTLP
// metrics to the Datadog metric metadata API. It needs an api::app_key with the
// metrics_read and metrics_metadata_write permissions.
//
// Disabled by default (Alpha). Enable via
//
//	--feature-gates=+datadog.serializerexporter.SubmitMetricMetadata
var metricMetadataGate = featuregate.GlobalRegistry().MustRegister(
	"datadog.serializerexporter.SubmitMetricMetadata",
	featuregate.StageAlpha,
	featuregate.WithRegisterDescription("Submit OTLP metric descriptions and units to the Datadog metric metadata API. Needs an api::app_key with the metrics_read and metrics_metadata_write permissions."),
)
