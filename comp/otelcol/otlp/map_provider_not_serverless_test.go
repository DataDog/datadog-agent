// Unless explicitly stated otherwise all files in this repository are licensed
// under the Apache License Version 2.0.
// This product includes software developed at Datadog (https://www.datadoghq.com/).
// Copyright 2021-present Datadog, Inc.

//go:build otlp && !serverless && test

package otlp

import (
	"context"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.opentelemetry.io/collector/component"
	"go.opentelemetry.io/collector/confmap"
	"go.opentelemetry.io/collector/otelcol"

	"github.com/DataDog/datadog-agent/comp/core/hostname/hostnameimpl"
	taggerfxmock "github.com/DataDog/datadog-agent/comp/core/tagger/fx-mock"
	taggertypes "github.com/DataDog/datadog-agent/comp/core/tagger/types"
	"github.com/DataDog/datadog-agent/comp/otelcol/otlp/components/exporter/logsagentexporter"
	"github.com/DataDog/datadog-agent/comp/otelcol/otlp/components/exporter/serializerexporter"
	"github.com/DataDog/datadog-agent/comp/otelcol/otlp/components/processor/infraattributesprocessor"
	"github.com/DataDog/datadog-agent/comp/otelcol/otlp/internal/configutils"
	"github.com/DataDog/datadog-agent/comp/otelcol/otlp/testutil"
	"github.com/DataDog/datadog-agent/pkg/logs/message"
	serializermock "github.com/DataDog/datadog-agent/pkg/serializer/mocks"
)

func TestNewMap(t *testing.T) {
	tests := []struct {
		name string
		pcfg PipelineConfig
		ocfg map[string]any
	}{
		{
			name: "only gRPC, only Traces",
			pcfg: PipelineConfig{
				OTLPReceiverConfig:           testutil.OTLPConfigFromPorts("bindhost", 1234, 0),
				TracePort:                    5003,
				TracesEnabled:                true,
				TracesInfraAttributesEnabled: true,
				TracesContainerTagPromotion:  "off",
				Debug: map[string]any{
					"verbosity": "none",
				},
			},
			ocfg: map[string]any{
				"receivers": map[string]any{
					"otlp": map[string]any{
						"protocols": map[string]any{
							"grpc": map[string]any{
								"endpoint": "bindhost:1234",
							},
						},
					},
				},
				"processors": map[string]any{
					"infraattributes/traces": map[string]any{"trace_container_tag_promotion": "off"},
				},
				"exporters": map[string]any{
					"otlp": map[string]any{
						"tls": map[string]any{
							"insecure": true,
						},
						"compression": "none",
						"endpoint":    "localhost:5003",
						"sending_queue": map[string]any{
							"enabled": false,
						},
					},
				},
				"service": map[string]any{
					"telemetry": map[string]any{"metrics": map[string]any{"level": "none"}},
					"pipelines": map[string]any{
						"traces": map[string]any{
							"receivers":  []any{"otlp"},
							"processors": []any{"infraattributes/traces"},
							"exporters":  []any{"otlp"},
						},
					},
				},
			},
		},
		{
			name: "only HTTP, metrics and traces",
			pcfg: PipelineConfig{
				OTLPReceiverConfig:           testutil.OTLPConfigFromPorts("bindhost", 0, 1234),
				TracePort:                    5003,
				TracesEnabled:                true,
				TracesInfraAttributesEnabled: true,
				TracesContainerTagPromotion:  "off",
				MetricsEnabled:               true,
				Metrics: map[string]any{
					"delta_ttl":                              2000,
					"resource_attributes_as_tags":            true,
					"instrumentation_scope_metadata_as_tags": true,
					"histograms": map[string]any{
						"mode":                   "counters",
						"send_count_sum_metrics": true,
					},
				},
				MetricsBatch: map[string]any{
					"min_size":      100,
					"max_size":      200,
					"flush_timeout": "10s",
				},
				Debug: map[string]any{
					"verbosity": "none",
				},
			},
			ocfg: map[string]any{
				"receivers": map[string]any{
					"otlp": map[string]any{
						"protocols": map[string]any{
							"http": map[string]any{
								"endpoint": "bindhost:1234",
							},
						},
					},
				},
				"processors": map[string]any{
					"infraattributes/metrics": nil,
					"infraattributes/traces":  map[string]any{"trace_container_tag_promotion": "off"},
				},
				"exporters": map[string]any{
					"otlp": map[string]any{
						"tls": map[string]any{
							"insecure": true,
						},
						"compression": "none",
						"endpoint":    "localhost:5003",
						"sending_queue": map[string]any{
							"enabled": false,
						},
					},
					"serializer": map[string]any{
						"metrics": map[string]any{
							"delta_ttl":                              2000,
							"resource_attributes_as_tags":            true,
							"instrumentation_scope_metadata_as_tags": true,
							"histograms": map[string]any{
								"mode":                   "counters",
								"send_count_sum_metrics": true,
							},
						},
						"sending_queue": map[string]any{
							"batch": map[string]any{
								"min_size":      100,
								"max_size":      200,
								"flush_timeout": "10s",
							},
						},
					},
				},
				"service": map[string]any{
					"telemetry": map[string]any{"metrics": map[string]any{"level": "none"}},
					"pipelines": map[string]any{
						"traces": map[string]any{
							"receivers":  []any{"otlp"},
							"processors": []any{"infraattributes/traces"},
							"exporters":  []any{"otlp"},
						},
						"metrics": map[string]any{
							"receivers":  []any{"otlp"},
							"processors": []any{"infraattributes/metrics"},
							"exporters":  []any{"serializer"},
						},
					},
				},
			},
		},
		{
			name: "only HTTP, metrics and traces, invalid verbosity (ignored)",
			pcfg: PipelineConfig{
				OTLPReceiverConfig:           testutil.OTLPConfigFromPorts("bindhost", 0, 1234),
				TracePort:                    5003,
				TracesEnabled:                true,
				MetricsEnabled:               true,
				TracesInfraAttributesEnabled: true,
				TracesContainerTagPromotion:  "off",
				Metrics: map[string]any{
					"delta_ttl":                              2000,
					"resource_attributes_as_tags":            true,
					"instrumentation_scope_metadata_as_tags": true,
					"histograms": map[string]any{
						"mode":                   "counters",
						"send_count_sum_metrics": true,
					},
				},
				MetricsBatch: map[string]any{
					"min_size":      100,
					"max_size":      200,
					"flush_timeout": "10s",
				},
				Debug: map[string]any{
					"verbosity": "foo",
				},
			},
			ocfg: map[string]any{
				"receivers": map[string]any{
					"otlp": map[string]any{
						"protocols": map[string]any{
							"http": map[string]any{
								"endpoint": "bindhost:1234",
							},
						},
					},
				},
				"processors": map[string]any{
					"infraattributes/metrics": nil,
					"infraattributes/traces":  map[string]any{"trace_container_tag_promotion": "off"},
				},
				"exporters": map[string]any{
					"otlp": map[string]any{
						"tls": map[string]any{
							"insecure": true,
						},
						"compression": "none",
						"endpoint":    "localhost:5003",
						"sending_queue": map[string]any{
							"enabled": false,
						},
					},
					"serializer": map[string]any{
						"metrics": map[string]any{
							"delta_ttl":                              2000,
							"resource_attributes_as_tags":            true,
							"instrumentation_scope_metadata_as_tags": true,
							"histograms": map[string]any{
								"mode":                   "counters",
								"send_count_sum_metrics": true,
							},
						},
						"sending_queue": map[string]any{
							"batch": map[string]any{
								"min_size":      100,
								"max_size":      200,
								"flush_timeout": "10s",
							},
						},
					},
				},
				"service": map[string]any{
					"telemetry": map[string]any{"metrics": map[string]any{"level": "none"}},
					"pipelines": map[string]any{
						"traces": map[string]any{
							"receivers":  []any{"otlp"},
							"processors": []any{"infraattributes/traces"},
							"exporters":  []any{"otlp"},
						},
						"metrics": map[string]any{
							"receivers":  []any{"otlp"},
							"processors": []any{"infraattributes/metrics"},
							"exporters":  []any{"serializer"},
						},
					},
				},
			},
		},
		{
			name: "with both",
			pcfg: PipelineConfig{
				OTLPReceiverConfig:           testutil.OTLPConfigFromPorts("bindhost", 1234, 5678),
				TracePort:                    5003,
				TracesEnabled:                true,
				TracesInfraAttributesEnabled: true,
				TracesContainerTagPromotion:  "off",
				Debug: map[string]any{
					"verbosity": "none",
				},
			},
			ocfg: map[string]any{
				"receivers": map[string]any{
					"otlp": map[string]any{
						"protocols": map[string]any{
							"grpc": map[string]any{
								"endpoint": "bindhost:1234",
							},
							"http": map[string]any{
								"endpoint": "bindhost:5678",
							},
						},
					},
				},
				"processors": map[string]any{
					"infraattributes/traces": map[string]any{"trace_container_tag_promotion": "off"},
				},
				"exporters": map[string]any{
					"otlp": map[string]any{
						"tls": map[string]any{
							"insecure": true,
						},
						"compression": "none",
						"endpoint":    "localhost:5003",
						"sending_queue": map[string]any{
							"enabled": false,
						},
					},
				},
				"service": map[string]any{
					"telemetry": map[string]any{"metrics": map[string]any{"level": "none"}},
					"pipelines": map[string]any{
						"traces": map[string]any{
							"receivers":  []any{"otlp"},
							"processors": []any{"infraattributes/traces"},
							"exporters":  []any{"otlp"},
						},
					},
				},
			},
		},
		{
			name: "only HTTP, only metrics",
			pcfg: PipelineConfig{
				OTLPReceiverConfig:           testutil.OTLPConfigFromPorts("bindhost", 0, 1234),
				TracePort:                    5003,
				MetricsEnabled:               true,
				TracesInfraAttributesEnabled: true,
				TracesContainerTagPromotion:  "off",
				Metrics: map[string]any{
					"delta_ttl":                              1500,
					"resource_attributes_as_tags":            false,
					"instrumentation_scope_metadata_as_tags": false,
					"histograms": map[string]any{
						"mode":                   "nobuckets",
						"send_count_sum_metrics": true,
					},
				},
				MetricsBatch: map[string]interface{}{
					"min_size":      100,
					"max_size":      200,
					"flush_timeout": "10s",
				},
				Debug: map[string]any{
					"verbosity": "none",
				},
			},
			ocfg: map[string]any{
				"receivers": map[string]any{
					"otlp": map[string]any{
						"protocols": map[string]any{
							"http": map[string]any{
								"endpoint": "bindhost:1234",
							},
						},
					},
				},
				"processors": map[string]any{
					"infraattributes/metrics": nil,
				},
				"exporters": map[string]any{
					"serializer": map[string]any{
						"metrics": map[string]any{
							"delta_ttl":                              1500,
							"resource_attributes_as_tags":            false,
							"instrumentation_scope_metadata_as_tags": false,
							"histograms": map[string]any{
								"mode":                   "nobuckets",
								"send_count_sum_metrics": true,
							},
						},
						"sending_queue": map[string]any{
							"batch": map[string]any{
								"min_size":      100,
								"max_size":      200,
								"flush_timeout": "10s",
							},
						},
					},
				},
				"service": map[string]any{
					"telemetry": map[string]any{"metrics": map[string]any{"level": "none"}},
					"pipelines": map[string]any{
						"metrics": map[string]any{
							"receivers":  []any{"otlp"},
							"processors": []any{"infraattributes/metrics"},
							"exporters":  []any{"serializer"},
						},
					},
				},
			},
		},
		{
			name: "only metrics, metrics_attributes_as_tags on",
			pcfg: PipelineConfig{
				OTLPReceiverConfig:           testutil.OTLPConfigFromPorts("bindhost", 0, 1234),
				TracePort:                    5003,
				MetricsEnabled:               true,
				TracesInfraAttributesEnabled: true,
				TracesContainerTagPromotion:  "off",
				MetricsInfraAttrsAsTags:      true,
				Metrics: map[string]any{
					"delta_ttl":                              1500,
					"resource_attributes_as_tags":            false,
					"instrumentation_scope_metadata_as_tags": false,
					"histograms": map[string]any{
						"mode":                   "nobuckets",
						"send_count_sum_metrics": true,
					},
				},
				Debug: map[string]any{
					"verbosity": "none",
				},
			},
			ocfg: map[string]any{
				"receivers": map[string]any{
					"otlp": map[string]any{
						"protocols": map[string]any{
							"http": map[string]any{
								"endpoint": "bindhost:1234",
							},
						},
					},
				},
				"processors": map[string]any{
					"infraattributes/metrics": map[string]any{"metrics_attributes_as_tags": true},
				},
				"exporters": map[string]any{
					"serializer": map[string]any{
						"metrics": map[string]any{
							"delta_ttl":                              1500,
							"resource_attributes_as_tags":            false,
							"instrumentation_scope_metadata_as_tags": false,
							"histograms": map[string]any{
								"mode":                   "nobuckets",
								"send_count_sum_metrics": true,
							},
						},
						"sending_queue": map[string]any{
							"batch": map[string]any{},
						},
					},
				},
				"service": map[string]any{
					"telemetry": map[string]any{"metrics": map[string]any{"level": "none"}},
					"pipelines": map[string]any{
						"metrics": map[string]any{
							"receivers":  []any{"otlp"},
							"processors": []any{"infraattributes/metrics"},
							"exporters":  []any{"serializer"},
						},
					},
				},
			},
		},
		{
			name: "only gRPC, only Traces, logging with normal verbosity",
			pcfg: PipelineConfig{
				OTLPReceiverConfig:           testutil.OTLPConfigFromPorts("bindhost", 1234, 0),
				TracePort:                    5003,
				TracesEnabled:                true,
				TracesInfraAttributesEnabled: true,
				TracesContainerTagPromotion:  "off",
				Debug: map[string]any{
					"verbosity": "normal",
				},
			},
			ocfg: map[string]any{
				"receivers": map[string]any{
					"otlp": map[string]any{
						"protocols": map[string]any{
							"grpc": map[string]any{
								"endpoint": "bindhost:1234",
							},
						},
					},
				},
				"processors": map[string]any{
					"infraattributes/traces": map[string]any{"trace_container_tag_promotion": "off"},
				},
				"exporters": map[string]any{
					"otlp": map[string]any{
						"tls": map[string]any{
							"insecure": true,
						},
						"compression": "none",
						"endpoint":    "localhost:5003",
						"sending_queue": map[string]any{
							"enabled": false,
						},
					},
					"debug": map[string]any{
						"verbosity": "normal",
					},
				},
				"service": map[string]any{
					"telemetry": map[string]any{"metrics": map[string]any{"level": "none"}},
					"pipelines": map[string]any{
						"traces": map[string]any{
							"receivers":  []any{"otlp"},
							"processors": []any{"infraattributes/traces"},
							"exporters":  []any{"otlp", "debug"},
						},
					},
				},
			},
		},
		{
			name: "only HTTP, only metrics, logging with detailed verbosity",
			pcfg: PipelineConfig{
				OTLPReceiverConfig:           testutil.OTLPConfigFromPorts("bindhost", 0, 1234),
				TracePort:                    5003,
				MetricsEnabled:               true,
				TracesInfraAttributesEnabled: true,
				TracesContainerTagPromotion:  "off",
				Metrics: map[string]any{
					"delta_ttl":                   1500,
					"resource_attributes_as_tags": false,
					"histograms": map[string]any{
						"mode":                   "nobuckets",
						"send_count_sum_metrics": true,
					},
				},
				MetricsBatch: map[string]interface{}{
					"min_size":      100,
					"max_size":      200,
					"flush_timeout": "10s",
				},
				Debug: map[string]any{
					"verbosity": "detailed",
				},
			},
			ocfg: map[string]any{
				"receivers": map[string]any{
					"otlp": map[string]any{
						"protocols": map[string]any{
							"http": map[string]any{
								"endpoint": "bindhost:1234",
							},
						},
					},
				},
				"processors": map[string]any{
					"infraattributes/metrics": nil,
				},
				"exporters": map[string]any{
					"serializer": map[string]any{
						"metrics": map[string]any{
							"delta_ttl":                   1500,
							"resource_attributes_as_tags": false,
							"histograms": map[string]any{
								"mode":                   "nobuckets",
								"send_count_sum_metrics": true,
							},
						},
						"sending_queue": map[string]any{
							"batch": map[string]any{
								"min_size":      100,
								"max_size":      200,
								"flush_timeout": "10s",
							},
						},
					},
					"debug": map[string]any{
						"verbosity": "detailed",
					},
				},
				"service": map[string]any{
					"telemetry": map[string]any{"metrics": map[string]any{"level": "none"}},
					"pipelines": map[string]any{
						"metrics": map[string]any{
							"receivers":  []any{"otlp"},
							"processors": []any{"infraattributes/metrics"},
							"exporters":  []any{"serializer", "debug"},
						},
					},
				},
			},
		},
		{
			name: "only HTTP, metrics and traces, logging with basic verbosity",
			pcfg: PipelineConfig{
				OTLPReceiverConfig:           testutil.OTLPConfigFromPorts("bindhost", 0, 1234),
				TracePort:                    5003,
				TracesEnabled:                true,
				MetricsEnabled:               true,
				TracesInfraAttributesEnabled: true,
				TracesContainerTagPromotion:  "off",
				Metrics: map[string]any{
					"delta_ttl":                   2000,
					"resource_attributes_as_tags": true,
					"histograms": map[string]any{
						"mode":                   "counters",
						"send_count_sum_metrics": true,
					},
				},
				MetricsBatch: map[string]interface{}{
					"min_size":      100,
					"max_size":      200,
					"flush_timeout": "10s",
				},
				Debug: map[string]any{
					"verbosity": "basic",
				},
			},
			ocfg: map[string]any{
				"receivers": map[string]any{
					"otlp": map[string]any{
						"protocols": map[string]any{
							"http": map[string]any{
								"endpoint": "bindhost:1234",
							},
						},
					},
				},
				"processors": map[string]any{
					"infraattributes/metrics": nil,
					"infraattributes/traces":  map[string]any{"trace_container_tag_promotion": "off"},
				},
				"exporters": map[string]any{
					"otlp": map[string]any{
						"tls": map[string]any{
							"insecure": true,
						},
						"compression": "none",
						"endpoint":    "localhost:5003",
						"sending_queue": map[string]any{
							"enabled": false,
						},
					},
					"serializer": map[string]any{
						"metrics": map[string]any{
							"delta_ttl":                   2000,
							"resource_attributes_as_tags": true,
							"histograms": map[string]any{
								"mode":                   "counters",
								"send_count_sum_metrics": true,
							},
						},
						"sending_queue": map[string]any{
							"batch": map[string]any{
								"min_size":      100,
								"max_size":      200,
								"flush_timeout": "10s",
							},
						},
					},
					"debug": map[string]any{
						"verbosity": "basic",
					},
				},
				"service": map[string]any{
					"telemetry": map[string]any{"metrics": map[string]any{"level": "none"}},
					"pipelines": map[string]any{
						"traces": map[string]any{
							"receivers":  []any{"otlp"},
							"processors": []any{"infraattributes/traces"},
							"exporters":  []any{"otlp", "debug"},
						},
						"metrics": map[string]any{
							"receivers":  []any{"otlp"},
							"processors": []any{"infraattributes/metrics"},
							"exporters":  []any{"serializer", "debug"},
						},
					},
				},
			},
		},
		{
			name: "only gRPC, traces and logs",
			pcfg: PipelineConfig{
				OTLPReceiverConfig:           testutil.OTLPConfigFromPorts("bindhost", 1234, 0),
				TracePort:                    5003,
				TracesEnabled:                true,
				LogsEnabled:                  true,
				TracesInfraAttributesEnabled: true,
				TracesContainerTagPromotion:  "off",
				Debug: map[string]any{
					"verbosity": "none",
				},
			},
			ocfg: map[string]any{
				"receivers": map[string]any{
					"otlp": map[string]any{
						"protocols": map[string]any{
							"grpc": map[string]any{
								"endpoint": "bindhost:1234",
							},
						},
					},
				},
				"processors": map[string]any{
					"infraattributes":        any(nil),
					"infraattributes/traces": map[string]any{"trace_container_tag_promotion": "off"},
				},
				"exporters": map[string]any{
					"otlp": map[string]any{
						"tls": map[string]any{
							"insecure": true,
						},
						"compression": "none",
						"endpoint":    "localhost:5003",
						"sending_queue": map[string]any{
							"enabled": false,
						},
					},
					"logsagent": map[string]any{
						"sending_queue": map[string]any{
							"batch": any(nil),
						},
					},
				},
				"service": map[string]any{
					"telemetry": map[string]any{"metrics": map[string]any{"level": "none"}},
					"pipelines": map[string]any{
						"traces": map[string]any{
							"receivers":  []any{"otlp"},
							"processors": []any{"infraattributes/traces"},
							"exporters":  []any{"otlp"},
						},
						"logs": map[string]any{
							"receivers":  []any{"otlp"},
							"processors": []any{"infraattributes"},
							"exporters":  []any{"logsagent"},
						},
					},
				},
			},
		},
		{
			name: "only HTTP; metrics, logs and traces",
			pcfg: PipelineConfig{
				OTLPReceiverConfig:           testutil.OTLPConfigFromPorts("bindhost", 0, 1234),
				TracePort:                    5003,
				TracesEnabled:                true,
				MetricsEnabled:               true,
				LogsEnabled:                  true,
				TracesInfraAttributesEnabled: true,
				TracesContainerTagPromotion:  "off",
				Logs: map[string]interface{}{
					"batch": map[string]interface{}{
						"min_size":      100,
						"max_size":      200,
						"flush_timeout": "10s",
					},
				},
				Metrics: map[string]any{
					"delta_ttl":                              2000,
					"resource_attributes_as_tags":            true,
					"instrumentation_scope_metadata_as_tags": true,
					"histograms": map[string]any{
						"mode":                   "counters",
						"send_count_sum_metrics": true,
					},
				},
				MetricsBatch: map[string]interface{}{
					"min_size":      100,
					"max_size":      200,
					"flush_timeout": "10s",
				},
				Debug: map[string]any{
					"verbosity": "none",
				},
			},
			ocfg: map[string]any{
				"receivers": map[string]any{
					"otlp": map[string]any{
						"protocols": map[string]any{
							"http": map[string]any{
								"endpoint": "bindhost:1234",
							},
						},
					},
				},
				"processors": map[string]any{
					"infraattributes":         any(nil),
					"infraattributes/metrics": nil,
					"infraattributes/traces":  map[string]any{"trace_container_tag_promotion": "off"},
				},
				"exporters": map[string]any{
					"otlp": map[string]any{
						"tls": map[string]any{
							"insecure": true,
						},
						"compression": "none",
						"endpoint":    "localhost:5003",
						"sending_queue": map[string]any{
							"enabled": false,
						},
					},
					"serializer": map[string]any{
						"metrics": map[string]any{
							"delta_ttl":                              2000,
							"resource_attributes_as_tags":            true,
							"instrumentation_scope_metadata_as_tags": true,
							"histograms": map[string]any{
								"mode":                   "counters",
								"send_count_sum_metrics": true,
							},
						},
						"sending_queue": map[string]any{
							"batch": map[string]any{
								"min_size":      100,
								"max_size":      200,
								"flush_timeout": "10s",
							},
						},
					},
					"logsagent": map[string]any{
						"sending_queue": map[string]any{
							"batch": map[string]any{
								"min_size":      100,
								"max_size":      200,
								"flush_timeout": "10s",
							},
						},
					},
				},
				"service": map[string]any{
					"telemetry": map[string]any{"metrics": map[string]any{"level": "none"}},
					"pipelines": map[string]any{
						"traces": map[string]any{
							"receivers":  []any{"otlp"},
							"processors": []any{"infraattributes/traces"},
							"exporters":  []any{"otlp"},
						},
						"metrics": map[string]any{
							"receivers":  []any{"otlp"},
							"processors": []any{"infraattributes/metrics"},
							"exporters":  []any{"serializer"},
						},
						"logs": map[string]any{
							"receivers":  []any{"otlp"},
							"processors": []any{"infraattributes"},
							"exporters":  []any{"logsagent"},
						},
					},
				},
			},
		},
		{
			name: "only HTTP; metrics, logs and traces; invalid verbosity (ignored)",
			pcfg: PipelineConfig{
				OTLPReceiverConfig:           testutil.OTLPConfigFromPorts("bindhost", 0, 1234),
				TracePort:                    5003,
				TracesEnabled:                true,
				MetricsEnabled:               true,
				LogsEnabled:                  true,
				TracesInfraAttributesEnabled: true,
				TracesContainerTagPromotion:  "off",
				Logs: map[string]interface{}{
					"batch": map[string]interface{}{
						"min_size":      100,
						"max_size":      200,
						"flush_timeout": "10s",
					},
				},
				Metrics: map[string]any{
					"delta_ttl":                              2000,
					"resource_attributes_as_tags":            true,
					"instrumentation_scope_metadata_as_tags": true,
					"histograms": map[string]any{
						"mode":                   "counters",
						"send_count_sum_metrics": true,
					},
				},
				MetricsBatch: map[string]interface{}{
					"min_size":      100,
					"max_size":      200,
					"flush_timeout": "10s",
				},
				Debug: map[string]any{
					"verbosity": "foo",
				},
			},
			ocfg: map[string]any{
				"receivers": map[string]any{
					"otlp": map[string]any{
						"protocols": map[string]any{
							"http": map[string]any{
								"endpoint": "bindhost:1234",
							},
						},
					},
				},
				"processors": map[string]any{
					"infraattributes":         any(nil),
					"infraattributes/metrics": nil,
					"infraattributes/traces":  map[string]any{"trace_container_tag_promotion": "off"},
				},
				"exporters": map[string]any{
					"otlp": map[string]any{
						"tls": map[string]any{
							"insecure": true,
						},
						"compression": "none",
						"endpoint":    "localhost:5003",
						"sending_queue": map[string]any{
							"enabled": false,
						},
					},
					"serializer": map[string]any{
						"metrics": map[string]any{
							"delta_ttl":                              2000,
							"resource_attributes_as_tags":            true,
							"instrumentation_scope_metadata_as_tags": true,
							"histograms": map[string]any{
								"mode":                   "counters",
								"send_count_sum_metrics": true,
							},
						},
						"sending_queue": map[string]any{
							"batch": map[string]any{
								"min_size":      100,
								"max_size":      200,
								"flush_timeout": "10s",
							},
						},
					},
					"logsagent": map[string]any{
						"sending_queue": map[string]any{
							"batch": map[string]any{
								"min_size":      100,
								"max_size":      200,
								"flush_timeout": "10s",
							},
						},
					},
				},
				"service": map[string]any{
					"telemetry": map[string]any{"metrics": map[string]any{"level": "none"}},
					"pipelines": map[string]any{
						"traces": map[string]any{
							"receivers":  []any{"otlp"},
							"processors": []any{"infraattributes/traces"},
							"exporters":  []any{"otlp"},
						},
						"metrics": map[string]any{
							"receivers":  []any{"otlp"},
							"processors": []any{"infraattributes/metrics"},
							"exporters":  []any{"serializer"},
						},
						"logs": map[string]any{
							"receivers":  []any{"otlp"},
							"processors": []any{"infraattributes"},
							"exporters":  []any{"logsagent"},
						},
					},
				},
			},
		},
		{
			name: "traces and logs, with both gRPC and HTTP",
			pcfg: PipelineConfig{
				OTLPReceiverConfig:           testutil.OTLPConfigFromPorts("bindhost", 1234, 5678),
				TracePort:                    5003,
				TracesEnabled:                true,
				LogsEnabled:                  true,
				TracesInfraAttributesEnabled: true,
				TracesContainerTagPromotion:  "off",
				Logs: map[string]interface{}{
					"batch": map[string]interface{}{
						"min_size":      100,
						"max_size":      200,
						"flush_timeout": "10s",
					},
				},
				Debug: map[string]any{
					"verbosity": "none",
				},
			},
			ocfg: map[string]any{
				"receivers": map[string]any{
					"otlp": map[string]any{
						"protocols": map[string]any{
							"grpc": map[string]any{
								"endpoint": "bindhost:1234",
							},
							"http": map[string]any{
								"endpoint": "bindhost:5678",
							},
						},
					},
				},
				"processors": map[string]any{
					"infraattributes":        any(nil),
					"infraattributes/traces": map[string]any{"trace_container_tag_promotion": "off"},
				},
				"exporters": map[string]any{
					"otlp": map[string]any{
						"tls": map[string]any{
							"insecure": true,
						},
						"compression": "none",
						"endpoint":    "localhost:5003",
						"sending_queue": map[string]any{
							"enabled": false,
						},
					},
					"logsagent": map[string]any{
						"sending_queue": map[string]any{
							"batch": map[string]any{
								"min_size":      100,
								"max_size":      200,
								"flush_timeout": "10s",
							},
						},
					},
				},
				"service": map[string]any{
					"telemetry": map[string]any{"metrics": map[string]any{"level": "none"}},
					"pipelines": map[string]any{
						"traces": map[string]any{
							"receivers":  []any{"otlp"},
							"processors": []any{"infraattributes/traces"},
							"exporters":  []any{"otlp"},
						},
						"logs": map[string]any{
							"receivers":  []any{"otlp"},
							"processors": []any{"infraattributes"},
							"exporters":  []any{"logsagent"},
						},
					},
				},
			},
		},
		{
			name: "only HTTP, metrics and logs",
			pcfg: PipelineConfig{
				OTLPReceiverConfig:           testutil.OTLPConfigFromPorts("bindhost", 0, 1234),
				TracePort:                    5003,
				MetricsEnabled:               true,
				LogsEnabled:                  true,
				TracesInfraAttributesEnabled: true,
				TracesContainerTagPromotion:  "off",
				Logs: map[string]interface{}{
					"batch": map[string]interface{}{
						"min_size":      100,
						"max_size":      200,
						"flush_timeout": "10s",
					},
				},
				Metrics: map[string]any{
					"delta_ttl":                              1500,
					"resource_attributes_as_tags":            false,
					"instrumentation_scope_metadata_as_tags": false,
					"histograms": map[string]any{
						"mode":                   "nobuckets",
						"send_count_sum_metrics": true,
					},
				},
				MetricsBatch: map[string]interface{}{
					"min_size":      100,
					"max_size":      200,
					"flush_timeout": "10s",
				},
				Debug: map[string]any{
					"verbosity": "none",
				},
			},
			ocfg: map[string]any{
				"receivers": map[string]any{
					"otlp": map[string]any{
						"protocols": map[string]any{
							"http": map[string]any{
								"endpoint": "bindhost:1234",
							},
						},
					},
				},
				"processors": map[string]any{
					"infraattributes":         any(nil),
					"infraattributes/metrics": nil,
				},
				"exporters": map[string]any{
					"serializer": map[string]any{
						"metrics": map[string]any{
							"delta_ttl":                              1500,
							"resource_attributes_as_tags":            false,
							"instrumentation_scope_metadata_as_tags": false,
							"histograms": map[string]any{
								"mode":                   "nobuckets",
								"send_count_sum_metrics": true,
							},
						},
						"sending_queue": map[string]any{
							"batch": map[string]any{
								"min_size":      100,
								"max_size":      200,
								"flush_timeout": "10s",
							},
						},
					},
					"logsagent": map[string]any{
						"sending_queue": map[string]any{
							"batch": map[string]any{
								"min_size":      100,
								"max_size":      200,
								"flush_timeout": "10s",
							},
						},
					},
				},
				"service": map[string]any{
					"telemetry": map[string]any{"metrics": map[string]any{"level": "none"}},
					"pipelines": map[string]any{
						"metrics": map[string]any{
							"receivers":  []any{"otlp"},
							"processors": []any{"infraattributes/metrics"},
							"exporters":  []any{"serializer"},
						},
						"logs": map[string]any{
							"receivers":  []any{"otlp"},
							"processors": []any{"infraattributes"},
							"exporters":  []any{"logsagent"},
						},
					},
				},
			},
		},
		{
			name: "only gRPC, traces and logs, logging with normal verbosity",
			pcfg: PipelineConfig{
				OTLPReceiverConfig:           testutil.OTLPConfigFromPorts("bindhost", 1234, 0),
				TracePort:                    5003,
				TracesEnabled:                true,
				LogsEnabled:                  true,
				TracesInfraAttributesEnabled: true,
				TracesContainerTagPromotion:  "off",
				Logs: map[string]interface{}{
					"batch": map[string]interface{}{
						"min_size":      100,
						"max_size":      200,
						"flush_timeout": "10s",
					},
				},
				Debug: map[string]any{
					"verbosity": "normal",
				},
			},
			ocfg: map[string]any{
				"receivers": map[string]any{
					"otlp": map[string]any{
						"protocols": map[string]any{
							"grpc": map[string]any{
								"endpoint": "bindhost:1234",
							},
						},
					},
				},
				"processors": map[string]any{
					"infraattributes":        any(nil),
					"infraattributes/traces": map[string]any{"trace_container_tag_promotion": "off"},
				},
				"exporters": map[string]any{
					"otlp": map[string]any{
						"tls": map[string]any{
							"insecure": true,
						},
						"compression": "none",
						"endpoint":    "localhost:5003",
						"sending_queue": map[string]any{
							"enabled": false,
						},
					},
					"debug": map[string]any{
						"verbosity": "normal",
					},
					"logsagent": map[string]any{
						"sending_queue": map[string]any{
							"batch": map[string]any{
								"min_size":      100,
								"max_size":      200,
								"flush_timeout": "10s",
							},
						},
					},
				},
				"service": map[string]any{
					"telemetry": map[string]any{"metrics": map[string]any{"level": "none"}},
					"pipelines": map[string]any{
						"traces": map[string]any{
							"receivers":  []any{"otlp"},
							"processors": []any{"infraattributes/traces"},
							"exporters":  []any{"otlp", "debug"},
						},
						"logs": map[string]any{
							"receivers":  []any{"otlp"},
							"processors": []any{"infraattributes"},
							"exporters":  []any{"logsagent", "debug"},
						},
					},
				},
			},
		},
		{
			name: "only HTTP, metrics and logs, logging with detailed verbosity",
			pcfg: PipelineConfig{
				OTLPReceiverConfig:           testutil.OTLPConfigFromPorts("bindhost", 0, 1234),
				TracePort:                    5003,
				MetricsEnabled:               true,
				LogsEnabled:                  true,
				TracesInfraAttributesEnabled: true,
				TracesContainerTagPromotion:  "off",
				Logs: map[string]interface{}{
					"batch": map[string]interface{}{
						"min_size":      100,
						"max_size":      200,
						"flush_timeout": "10s",
					},
				},
				Metrics: map[string]any{
					"delta_ttl":                   1500,
					"resource_attributes_as_tags": false,
					"histograms": map[string]any{
						"mode":                   "nobuckets",
						"send_count_sum_metrics": true,
					},
				},
				MetricsBatch: map[string]interface{}{
					"min_size":      100,
					"max_size":      200,
					"flush_timeout": "10s",
				},
				Debug: map[string]any{
					"verbosity": "detailed",
				},
			},
			ocfg: map[string]any{
				"receivers": map[string]any{
					"otlp": map[string]any{
						"protocols": map[string]any{
							"http": map[string]any{
								"endpoint": "bindhost:1234",
							},
						},
					},
				},
				"processors": map[string]any{
					"infraattributes":         any(nil),
					"infraattributes/metrics": nil,
				},
				"exporters": map[string]any{
					"serializer": map[string]any{
						"metrics": map[string]any{
							"delta_ttl":                   1500,
							"resource_attributes_as_tags": false,
							"histograms": map[string]any{
								"mode":                   "nobuckets",
								"send_count_sum_metrics": true,
							},
						},
						"sending_queue": map[string]any{
							"batch": map[string]any{
								"min_size":      100,
								"max_size":      200,
								"flush_timeout": "10s",
							},
						},
					},
					"debug": map[string]any{
						"verbosity": "detailed",
					},
					"logsagent": map[string]any{
						"sending_queue": map[string]any{
							"batch": map[string]any{
								"min_size":      100,
								"max_size":      200,
								"flush_timeout": "10s",
							},
						},
					},
				},
				"service": map[string]any{
					"telemetry": map[string]any{"metrics": map[string]any{"level": "none"}},
					"pipelines": map[string]any{
						"metrics": map[string]any{
							"receivers":  []any{"otlp"},
							"processors": []any{"infraattributes/metrics"},
							"exporters":  []any{"serializer", "debug"},
						},
						"logs": map[string]any{
							"receivers":  []any{"otlp"},
							"processors": []any{"infraattributes"},
							"exporters":  []any{"logsagent", "debug"},
						},
					},
				},
			},
		},
		{
			name: "only HTTP; metrics, traces, and logs; logging with basic verbosity",
			pcfg: PipelineConfig{
				OTLPReceiverConfig:           testutil.OTLPConfigFromPorts("bindhost", 0, 1234),
				TracePort:                    5003,
				TracesEnabled:                true,
				MetricsEnabled:               true,
				LogsEnabled:                  true,
				TracesInfraAttributesEnabled: true,
				TracesContainerTagPromotion:  "off",
				Logs: map[string]interface{}{
					"batch": map[string]interface{}{
						"min_size":      100,
						"max_size":      200,
						"flush_timeout": "10s",
					},
				},
				Metrics: map[string]any{
					"delta_ttl":                   2000,
					"resource_attributes_as_tags": true,
					"histograms": map[string]any{
						"mode":                   "counters",
						"send_count_sum_metrics": true,
					},
				},
				MetricsBatch: map[string]interface{}{
					"min_size":      100,
					"max_size":      200,
					"flush_timeout": "10s",
				},
				Debug: map[string]any{
					"verbosity": "basic",
				},
			},
			ocfg: map[string]any{
				"receivers": map[string]any{
					"otlp": map[string]any{
						"protocols": map[string]any{
							"http": map[string]any{
								"endpoint": "bindhost:1234",
							},
						},
					},
				},
				"processors": map[string]any{
					"infraattributes":         any(nil),
					"infraattributes/metrics": nil,
					"infraattributes/traces":  map[string]any{"trace_container_tag_promotion": "off"},
				},
				"exporters": map[string]any{
					"otlp": map[string]any{
						"tls": map[string]any{
							"insecure": true,
						},
						"compression": "none",
						"endpoint":    "localhost:5003",
						"sending_queue": map[string]any{
							"enabled": false,
						},
					},
					"serializer": map[string]any{
						"metrics": map[string]any{
							"delta_ttl":                   2000,
							"resource_attributes_as_tags": true,
							"histograms": map[string]any{
								"mode":                   "counters",
								"send_count_sum_metrics": true,
							},
						},
						"sending_queue": map[string]any{
							"batch": map[string]any{
								"min_size":      100,
								"max_size":      200,
								"flush_timeout": "10s",
							},
						},
					},
					"debug": map[string]any{
						"verbosity": "basic",
					},
					"logsagent": map[string]any{
						"sending_queue": map[string]any{
							"batch": map[string]any{
								"min_size":      100,
								"max_size":      200,
								"flush_timeout": "10s",
							},
						},
					},
				},
				"service": map[string]any{
					"telemetry": map[string]any{"metrics": map[string]any{"level": "none"}},
					"pipelines": map[string]any{
						"traces": map[string]any{
							"receivers":  []any{"otlp"},
							"processors": []any{"infraattributes/traces"},
							"exporters":  []any{"otlp", "debug"},
						},
						"metrics": map[string]any{
							"receivers":  []any{"otlp"},
							"processors": []any{"infraattributes/metrics"},
							"exporters":  []any{"serializer", "debug"},
						},
						"logs": map[string]any{
							"receivers":  []any{"otlp"},
							"processors": []any{"infraattributes"},
							"exporters":  []any{"logsagent", "debug"},
						},
					},
				},
			},
		},
		{
			name: "only Traces, container_tag_promotion off",
			pcfg: PipelineConfig{
				OTLPReceiverConfig:           testutil.OTLPConfigFromPorts("bindhost", 1234, 0),
				TracePort:                    5003,
				TracesEnabled:                true,
				TracesInfraAttributesEnabled: true,
				TracesContainerTagPromotion:  "off",
				Debug: map[string]any{
					"verbosity": "none",
				},
			},
			ocfg: map[string]any{
				"receivers": map[string]any{
					"otlp": map[string]any{
						"protocols": map[string]any{
							"grpc": map[string]any{
								"endpoint": "bindhost:1234",
							},
						},
					},
				},
				"processors": map[string]any{
					"infraattributes/traces": map[string]any{"trace_container_tag_promotion": "off"},
				},
				"exporters": map[string]any{
					"otlp": map[string]any{
						"tls": map[string]any{
							"insecure": true,
						},
						"compression": "none",
						"endpoint":    "localhost:5003",
						"sending_queue": map[string]any{
							"enabled": false,
						},
					},
				},
				"service": map[string]any{
					"telemetry": map[string]any{"metrics": map[string]any{"level": "none"}},
					"pipelines": map[string]any{
						"traces": map[string]any{
							"receivers":  []any{"otlp"},
							"processors": []any{"infraattributes/traces"},
							"exporters":  []any{"otlp"},
						},
					},
				},
			},
		},
		{
			name: "only Traces, container_tag_promotion rename",
			pcfg: PipelineConfig{
				OTLPReceiverConfig:           testutil.OTLPConfigFromPorts("bindhost", 1234, 0),
				TracePort:                    5003,
				TracesEnabled:                true,
				TracesInfraAttributesEnabled: true,
				TracesContainerTagPromotion:  "rename",
				Debug: map[string]any{
					"verbosity": "none",
				},
			},
			ocfg: map[string]any{
				"receivers": map[string]any{
					"otlp": map[string]any{
						"protocols": map[string]any{
							"grpc": map[string]any{
								"endpoint": "bindhost:1234",
							},
						},
					},
				},
				"processors": map[string]any{
					"infraattributes/traces": map[string]any{"trace_container_tag_promotion": "rename"},
				},
				"exporters": map[string]any{
					"otlp": map[string]any{
						"tls": map[string]any{
							"insecure": true,
						},
						"compression": "none",
						"endpoint":    "localhost:5003",
						"sending_queue": map[string]any{
							"enabled": false,
						},
					},
				},
				"service": map[string]any{
					"telemetry": map[string]any{"metrics": map[string]any{"level": "none"}},
					"pipelines": map[string]any{
						"traces": map[string]any{
							"receivers":  []any{"otlp"},
							"processors": []any{"infraattributes/traces"},
							"exporters":  []any{"otlp"},
						},
					},
				},
			},
		},
		{
			// An empty container_tag_promotion leaves the processor node unset so it
			// falls back to the processor's own default ("off").
			name: "only Traces, container_tag_promotion unset",
			pcfg: PipelineConfig{
				OTLPReceiverConfig:           testutil.OTLPConfigFromPorts("bindhost", 1234, 0),
				TracePort:                    5003,
				TracesEnabled:                true,
				TracesInfraAttributesEnabled: true,
				Debug: map[string]any{
					"verbosity": "none",
				},
			},
			ocfg: map[string]any{
				"receivers": map[string]any{
					"otlp": map[string]any{
						"protocols": map[string]any{
							"grpc": map[string]any{
								"endpoint": "bindhost:1234",
							},
						},
					},
				},
				"processors": map[string]any{
					"infraattributes/traces": any(nil),
				},
				"exporters": map[string]any{
					"otlp": map[string]any{
						"tls": map[string]any{
							"insecure": true,
						},
						"compression": "none",
						"endpoint":    "localhost:5003",
						"sending_queue": map[string]any{
							"enabled": false,
						},
					},
				},
				"service": map[string]any{
					"telemetry": map[string]any{"metrics": map[string]any{"level": "none"}},
					"pipelines": map[string]any{
						"traces": map[string]any{
							"receivers":  []any{"otlp"},
							"processors": []any{"infraattributes/traces"},
							"exporters":  []any{"otlp"},
						},
					},
				},
			},
		},
	}

	for _, testInstance := range tests {
		t.Run(testInstance.name, func(t *testing.T) {
			cfg, err := buildMap(testInstance.pcfg)
			require.NoError(t, err)
			tcfg := confmap.NewFromStringMap(testInstance.ocfg)
			assert.Equal(t, tcfg.ToStringMap(), cfg.ToStringMap())
		})
	}
}

// TestBuildMapInfraAttributesProcessorOptions checks that the metrics-only
// option (metrics_attributes_as_tags, on `infraattributes/metrics`) and the
// logs-only option (logs_tags_as_ddtags, on `infraattributes`) both survive
// when metrics and logs pipelines are enabled together, and do not leak into
// each other's processor instance. The logs default pipeline config declares
// an empty `infraattributes:` block, and confmap/koanf overwrites a map value
// with a nil one during merge (regression for OTELS-1131).
func TestBuildMapInfraAttributesProcessorOptions(t *testing.T) {
	tests := []struct {
		name                    string
		metricsInfraAttrsAsTags bool
		logsTagsAsDDTags        bool
		wantMetricsAttrsAsTags  bool
		wantLogsTagsAsDDTags    bool
	}{
		{
			name:                    "metrics_attributes_as_tags with logs enabled",
			metricsInfraAttrsAsTags: true,
			logsTagsAsDDTags:        false,
			wantMetricsAttrsAsTags:  true,
			wantLogsTagsAsDDTags:    false,
		},
		{
			name:                    "logs_tags_as_ddtags with metrics enabled",
			metricsInfraAttrsAsTags: false,
			logsTagsAsDDTags:        true,
			wantMetricsAttrsAsTags:  false,
			wantLogsTagsAsDDTags:    true,
		},
		{
			name:                    "both options enabled",
			metricsInfraAttrsAsTags: true,
			logsTagsAsDDTags:        true,
			wantMetricsAttrsAsTags:  true,
			wantLogsTagsAsDDTags:    true,
		},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			pcfg := PipelineConfig{
				OTLPReceiverConfig:      testutil.OTLPConfigFromPorts("bindhost", 0, 1234),
				TracePort:               5003,
				MetricsEnabled:          true,
				LogsEnabled:             true,
				MetricsInfraAttrsAsTags: tc.metricsInfraAttrsAsTags,
				LogsTagsAsDDTags:        tc.logsTagsAsDDTags,
				Metrics:                 map[string]any{},
			}
			cfg, err := buildMap(pcfg)
			require.NoError(t, err)

			metricsAttrs, _ := cfg.Get(buildKey("processors", "infraattributes/metrics")).(map[string]any)
			logsAttrs, _ := cfg.Get(buildKey("processors", "infraattributes")).(map[string]any)
			assert.Equal(t, tc.wantMetricsAttrsAsTags, metricsAttrs["metrics_attributes_as_tags"] == true,
				"metrics_attributes_as_tags on infraattributes/metrics processor")
			assert.Equal(t, tc.wantLogsTagsAsDDTags, logsAttrs["logs_tags_as_ddtags"] == true,
				"logs_tags_as_ddtags on infraattributes processor")
			assert.NotContains(t, metricsAttrs, "logs_tags_as_ddtags")
			assert.NotContains(t, logsAttrs, "metrics_attributes_as_tags")
		})
	}
}

// TestBuildMapMetricsTagCardinality checks that otlp_config.metrics.tag_cardinality
// reaches the metrics pipeline's infraattributes processor (it was silently
// ignored from 7.71, see OTAGENT-1524) and does not change the logs pipeline's
// processor.
func TestBuildMapMetricsTagCardinality(t *testing.T) {
	tests := []struct {
		name        string
		cardinality string
		want        any
	}{
		{name: "unset keeps processor default", cardinality: "", want: nil},
		{name: "low", cardinality: "low", want: int(taggertypes.LowCardinality)},
		{name: "orchestrator", cardinality: "orchestrator", want: int(taggertypes.OrchestratorCardinality)},
		{name: "high", cardinality: "high", want: int(taggertypes.HighCardinality)},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			pcfg := PipelineConfig{
				OTLPReceiverConfig:    testutil.OTLPConfigFromPorts("bindhost", 0, 1234),
				TracePort:             5003,
				MetricsEnabled:        true,
				LogsEnabled:           true,
				MetricsTagCardinality: tc.cardinality,
				Metrics:               map[string]any{},
			}
			cfg, err := buildMap(pcfg)
			require.NoError(t, err)

			metricsAttrs, _ := cfg.Get(buildKey("processors", "infraattributes/metrics")).(map[string]any)
			assert.Equal(t, tc.want, metricsAttrs["cardinality"])
			assert.Equal(t, []any{"infraattributes/metrics"},
				cfg.Get(buildKey("service", "pipelines", "metrics", "processors")))
			assert.Nil(t, cfg.Get(buildKey("processors", "infraattributes")),
				"logs infraattributes processor must keep its defaults")
		})
	}

	t.Run("invalid", func(t *testing.T) {
		_, err := buildMap(PipelineConfig{
			OTLPReceiverConfig:    testutil.OTLPConfigFromPorts("bindhost", 0, 1234),
			MetricsEnabled:        true,
			MetricsTagCardinality: "bogus",
			Metrics:               map[string]any{},
		})
		require.Error(t, err)
	})
}

func TestUnmarshal(t *testing.T) {
	pcfg := PipelineConfig{
		OTLPReceiverConfig:           testutil.OTLPConfigFromPorts("localhost", 4317, 4318),
		TracePort:                    5001,
		MetricsEnabled:               true,
		TracesEnabled:                true,
		LogsEnabled:                  true,
		TracesInfraAttributesEnabled: true,
		TracesContainerTagPromotion:  "off",
		MetricsTagCardinality:        "orchestrator",
		Metrics: map[string]any{
			"delta_ttl":                              2000,
			"resource_attributes_as_tags":            true,
			"instrumentation_scope_metadata_as_tags": true,
			"histograms": map[string]any{
				"mode":                   "counters",
				"send_count_sum_metrics": true,
			},
		},
	}
	cfgMap, err := buildMap(pcfg)
	require.NoError(t, err)

	mapSettings := otelcol.ConfigProviderSettings{
		ResolverSettings: confmap.ResolverSettings{
			URIs: []string{"map:hardcoded"},
			ProviderFactories: []confmap.ProviderFactory{
				configutils.NewProviderFactory(cfgMap),
			},
		},
	}

	provider, err := otelcol.NewConfigProvider(mapSettings)
	require.NoError(t, err)
	fakeTagger := taggerfxmock.SetupFakeTagger(t)

	components, err := getComponents(serializermock.NewMetricSerializer(t), make(chan *message.Message), fakeTagger, hostnameimpl.NewHostnameService(), nil)
	require.NoError(t, err)

	svccfg, err := provider.Get(context.Background(), components)
	require.NoError(t, err)

	scfgRaw := svccfg.Exporters[component.MustNewID(serializerexporter.TypeStr)]
	require.NotNil(t, scfgRaw)
	scfg, ok := scfgRaw.(*serializerexporter.ExporterConfig)
	require.True(t, ok, "failed to cast serializerexporter.ExporterConfig")
	sBatchCfg := scfg.QueueBatchConfig.Get().Batch.Get()
	assert.Equal(t, 200*time.Millisecond, sBatchCfg.FlushTimeout)
	assert.Equal(t, int64(8192), sBatchCfg.MinSize)
	assert.Equal(t, int64(0), sBatchCfg.MaxSize)

	lcfgRaw := svccfg.Exporters[component.MustNewID(logsagentexporter.TypeStr)]
	require.NotNil(t, lcfgRaw)
	lcfg, ok := lcfgRaw.(*logsagentexporter.Config)
	require.True(t, ok, "failed to cast logsagentexporter.Config")
	lBatchCfg := lcfg.QueueSettings.Get().Batch.Get()
	assert.Equal(t, 200*time.Millisecond, lBatchCfg.FlushTimeout)
	assert.Equal(t, int64(8192), lBatchCfg.MinSize)
	assert.Equal(t, int64(0), lBatchCfg.MaxSize)

	// tag_cardinality reaches the metrics infraattributes processor only.
	metricsIACfg, ok := svccfg.Processors[component.MustNewIDWithName("infraattributes", "metrics")].(*infraattributesprocessor.Config)
	require.True(t, ok, "failed to cast infraattributes/metrics config")
	assert.Equal(t, taggertypes.OrchestratorCardinality, metricsIACfg.Cardinality)
	logsIACfg, ok := svccfg.Processors[component.MustNewID("infraattributes")].(*infraattributesprocessor.Config)
	require.True(t, ok, "failed to cast infraattributes config")
	assert.Equal(t, taggertypes.LowCardinality, logsIACfg.Cardinality)
}
