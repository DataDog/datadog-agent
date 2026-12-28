// Unless explicitly stated otherwise all files in this repository are licensed
// under the Apache License Version 2.0.
// This product includes software developed at Datadog (https://www.datadoghq.com/).
// Copyright 2021-present Datadog, Inc.

//go:build otlp

package otlp

import (
	"fmt"
	"strings"

	"go.opentelemetry.io/collector/confmap"
	"go.uber.org/multierr"

	taggertypes "github.com/DataDog/datadog-agent/comp/core/tagger/types"
	"github.com/DataDog/datadog-agent/comp/otelcol/otlp/internal/configutils"
)

// buildKey creates a key for referencing a nested field.
func buildKey(keys ...string) string {
	return strings.Join(keys, confmap.KeyDelimiter)
}

func buildTracesMap(cfg PipelineConfig) (*confmap.Conf, error) {
	baseMap, err := configutils.NewMapFromYAMLString(defaultTracesConfig)
	if err != nil {
		return nil, err
	}

	// Remove infraattributes if disabled
	if !cfg.TracesInfraAttributesEnabled {
		if err := removeInfraAttributesProcessor(baseMap, "traces"); err != nil {
			return nil, err
		}
	}

	smap := map[string]interface{}{
		buildKey("exporters", "otlp", "endpoint"): fmt.Sprintf("%s:%d", "localhost", cfg.TracePort),
	}
	// An empty value is left unset so the processor falls back to its own default ("off").
	if cfg.TracesContainerTagPromotion != "" {
		smap[buildKey("processors", "infraattributes/traces")] = map[string]interface{}{
			"trace_container_tag_promotion": cfg.TracesContainerTagPromotion,
		}
	}
	{
		configMap := confmap.NewFromStringMap(smap)
		err = baseMap.Merge(configMap)
	}
	return baseMap, err
}

// ensureNonNilMap converts a nil map to an empty map.
// This ensures consistent behavior when merging configurations.
func ensureNonNilMap(m map[string]interface{}) map[string]interface{} {
	if m == nil {
		return map[string]interface{}{}
	}
	return m
}

// metricsInfraAttributesProcessor is the infraattributes instance used only by
// the metrics pipeline. It is separate from the `infraattributes` instance of
// the logs pipeline so metrics-only options (tag_cardinality,
// metrics_attributes_as_tags) do not leak into logs.
const metricsInfraAttributesProcessor = "infraattributes/metrics"

func buildMetricsMap(cfg PipelineConfig) (*confmap.Conf, error) {
	baseMap, err := configutils.NewMapFromYAMLString(defaultMetricsConfig)
	if err != nil {
		return nil, err
	}
	smap := map[string]interface{}{
		buildKey("exporters", "serializer", "metrics"):                cfg.Metrics,
		buildKey("exporters", "serializer", "sending_queue", "batch"): ensureNonNilMap(cfg.MetricsBatch),
	}
	// Serverless builds have no infraattributes processor in the metrics
	// pipeline; declaring its options there would reference an unregistered
	// component type.
	if pipelineHasProcessor(baseMap, "metrics", metricsInfraAttributesProcessor) {
		opts, err := buildMetricsInfraAttributesOptions(cfg)
		if err != nil {
			return nil, err
		}
		if len(opts) > 0 {
			smap[buildKey("processors", metricsInfraAttributesProcessor)] = opts
		}
	}
	{
		configMap := confmap.NewFromStringMap(smap)
		err = baseMap.Merge(configMap)
	}
	return baseMap, err
}

// buildMetricsInfraAttributesOptions returns the options of the metrics
// pipeline's infraattributes processor.
func buildMetricsInfraAttributesOptions(cfg PipelineConfig) (map[string]interface{}, error) {
	opts := map[string]interface{}{}
	if cfg.MetricsTagCardinality != "" {
		card, err := taggertypes.StringToTagCardinality(cfg.MetricsTagCardinality)
		if err != nil {
			return nil, err
		}
		// The processor's `cardinality` field is a taggertypes.TagCardinality (int).
		opts["cardinality"] = int(card)
	}
	if cfg.MetricsInfraAttrsAsTags {
		opts["metrics_attributes_as_tags"] = true
	}
	return opts, nil
}

// pipelineHasProcessor reports whether the given pipeline lists the processor.
func pipelineHasProcessor(cfg *confmap.Conf, pipelineType, name string) bool {
	processors, _ := cfg.Get(buildKey("service", "pipelines", pipelineType, "processors")).([]interface{})
	for _, p := range processors {
		if p == name {
			return true
		}
	}
	return false
}

func buildLogsMap(cfg PipelineConfig) (*confmap.Conf, error) {
	baseMap, err := configutils.NewMapFromYAMLString(defaultLogsConfig)
	if err != nil {
		return nil, err
	}

	smap := map[string]interface{}{
		buildKey("exporters", "logsagent", "sending_queue", "batch"): ensureNonNilMap(cfg.Logs)["batch"],
	}
	// NOTE: logs_tags_as_ddtags is intentionally NOT set here: it is applied as
	// a final merge in buildMap (see buildInfraAttributesMap).

	{
		configMap := confmap.NewFromStringMap(smap)
		err = baseMap.Merge(configMap)
	}

	return baseMap, err
}

func buildReceiverMap(cfg PipelineConfig) *confmap.Conf {
	rcvs := map[string]interface{}{
		"otlp": cfg.OTLPReceiverConfig,
	}
	return confmap.NewFromStringMap(map[string]interface{}{"receivers": rcvs})
}

// removeInfraAttributesProcessor removes any infraattributes processor
// instance (base `infraattributes` or a named variant such as
// `infraattributes/traces`) from the given pipeline's processor list.
func removeInfraAttributesProcessor(cfg *confmap.Conf, pipelineType string) error {
	// Remove from processors section
	processorsKey := buildKey("service", "pipelines", pipelineType, "processors")
	if processors, ok := cfg.Get(processorsKey).([]interface{}); ok {
		filtered := make([]interface{}, 0, len(processors))
		for _, p := range processors {
			name, _ := p.(string)
			if name == "infraattributes" || strings.HasPrefix(name, "infraattributes/") {
				continue
			}
			filtered = append(filtered, p)
		}
		return cfg.Merge(confmap.NewFromStringMap(map[string]interface{}{
			processorsKey: filtered,
		}))
	}
	return nil
}

// buildInfraAttributesMap returns the options for the logs pipeline's
// `infraattributes` processor, or nil if none are set.
//
// These options MUST be applied after the per-pipeline maps are merged. The
// logs default config declares an empty `infraattributes:` block, and
// confmap/koanf overwrites a map value with a nil one when merging, so an
// option merged before that block is lost (OTELS-1131). Applying them last, as
// a real (non-nil) map, is safe regardless of order. The metrics pipeline uses
// its own `infraattributes/metrics` instance, configured in buildMetricsMap.
func buildInfraAttributesMap(cfg PipelineConfig) *confmap.Conf {
	if !cfg.LogsEnabled || !cfg.LogsTagsAsDDTags {
		return nil
	}
	return confmap.NewFromStringMap(map[string]interface{}{
		buildKey("processors", "infraattributes"): map[string]interface{}{
			"logs_tags_as_ddtags": true,
		},
	})
}

func buildMap(cfg PipelineConfig) (*confmap.Conf, error) {
	retMap := confmap.New()
	var errs []error
	if cfg.TracesEnabled {
		traceMap, err := buildTracesMap(cfg)
		if err != nil {
			return nil, err
		}
		errs = append(errs, retMap.Merge(traceMap))
	}
	if cfg.MetricsEnabled {
		metricsMap, err := buildMetricsMap(cfg)
		if err != nil {
			return nil, err
		}
		errs = append(errs, retMap.Merge(metricsMap))
	}
	if cfg.LogsEnabled {
		logsMap, err := buildLogsMap(cfg)
		if err != nil {
			return nil, err
		}
		errs = append(errs, retMap.Merge(logsMap))
	}
	if cfg.shouldSetLoggingSection() {
		m := map[string]interface{}{
			"exporters": map[string]interface{}{
				"debug": cfg.Debug,
			},
		}
		if cfg.MetricsEnabled {
			key := buildKey("service", "pipelines", "metrics", "exporters")
			if v, ok := retMap.Get(key).([]interface{}); ok {
				m[key] = append(v, "debug")
			} else {
				m[key] = []interface{}{"debug"}
			}
		}
		if cfg.TracesEnabled {
			key := buildKey("service", "pipelines", "traces", "exporters")
			if v, ok := retMap.Get(key).([]interface{}); ok {
				m[key] = append(v, "debug")
			} else {
				m[key] = []interface{}{"debug"}
			}
		}
		if cfg.LogsEnabled {
			key := buildKey("service", "pipelines", "logs", "exporters")
			if v, ok := retMap.Get(key).([]interface{}); ok {
				m[key] = append(v, "debug")
			} else {
				m[key] = []interface{}{"debug"}
			}
		}
		errs = append(errs, retMap.Merge(confmap.NewFromStringMap(m)))
	}

	err := retMap.Merge(buildReceiverMap(cfg))
	errs = append(errs, err)

	// Apply the logs infraattributes processor options last so that the logs
	// pipeline's empty `infraattributes:` block cannot clobber them during
	// merge (see buildInfraAttributesMap).
	if infraAttrsMap := buildInfraAttributesMap(cfg); infraAttrsMap != nil {
		errs = append(errs, retMap.Merge(infraAttrsMap))
	}

	return retMap, multierr.Combine(errs...)
}
