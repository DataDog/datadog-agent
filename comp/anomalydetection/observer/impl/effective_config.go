// Unless explicitly stated otherwise all files in this repository are licensed
// under the Apache License Version 2.0.
// This product includes software developed at Datadog (https://www.datadoghq.com/).
// Copyright 2016-present Datadog, Inc.

package observerimpl

import (
	"bytes"
	"encoding/json"
	"fmt"

	observerdef "github.com/DataDog/datadog-agent/comp/anomalydetection/observer/def"
)

// EffectiveObserverConfig is the resolved, post-normalization observer
// configuration active in the engine. It is intended for testbench
// introspection and experiment reproducibility.
type EffectiveObserverConfig struct {
	UseMetricPipeline           bool                                 `json:"use_metric_pipeline"`
	MetricPipelineAnomalyCutoff *bool                                `json:"anomaly_cutoff,omitempty"`
	StablePipeline              *StablePipelineConfig                `json:"stable,omitempty"`
	LinearPipeline              *LinearPipelineConfig                `json:"linear,omitempty"`
	KindMatcher                 *observerdef.MetricKindMatcherConfig `json:"kind_matcher,omitempty"`
	Components                  map[string]map[string]any            `json:"components"`
	LogCountBuckets             LogCountBucketConfig                 `json:"log_time_buckets"`
	Baseline                    BaselineConfig                       `json:"baseline"`
	Storage                     StorageConfig                        `json:"-"`
	AllowedMetricTypes          []string                             `json:"allowed_types,omitempty"`
}

// effectiveConfigProvider is implemented by every catalog component with
// tunable parameters. It returns the config the component runs with, after its
// constructor has applied defaults and normalization.
type effectiveConfigProvider interface {
	effectiveConfig() any
}

// resolvedComponentConfig captures a catalog component's enabled state and
// post-normalization config value without retaining the component instance.
type resolvedComponentConfig struct {
	enabled bool
	config  any
}

func snapshotComponentConfigs(components map[string]*componentInstance) map[string]resolvedComponentConfig {
	out := make(map[string]resolvedComponentConfig, len(components))
	for name, ci := range components {
		var cfg any
		if provider, ok := ci.instance.(effectiveConfigProvider); ok {
			cfg = provider.effectiveConfig()
		}
		out[name] = resolvedComponentConfig{
			enabled: ci.enabled,
			config:  cfg,
		}
	}
	return out
}

// buildEffectiveObserverConfig reads the effective config from the snapshotted
// component configs and live engine state. The result shares no mutable memory
// with them. Callers must hold eng.mu (at least RLock).
func buildEffectiveObserverConfig(
	componentConfigs map[string]resolvedComponentConfig,
	eng *engine,
	metricFilter *metricsFilterRules,
) (EffectiveObserverConfig, error) {
	eff := EffectiveObserverConfig{
		Components:      make(map[string]map[string]any, len(componentConfigs)),
		LogCountBuckets: DefaultLogCountBucketConfig(),
	}

	for name, rc := range componentConfigs {
		fields, err := resolveEffectiveComponentConfig(rc)
		if err != nil {
			return EffectiveObserverConfig{}, fmt.Errorf("component %q: %w", name, err)
		}
		eff.Components[name] = fields
	}

	for _, reg := range eng.detectors {
		if pipeline, ok := reg.detector.(*MetricPipeline); ok {
			cutoff := pipeline.anomalyCutoff
			eff.UseMetricPipeline = true
			eff.MetricPipelineAnomalyCutoff = &cutoff
			eff.StablePipeline = resolveEffectiveStablePipeline(pipeline)
			eff.LinearPipeline = resolveEffectiveLinearPipeline(pipeline)
			if km, ok := pipeline.matcher.(*metricKindMatcher); ok {
				kmCfg := km.cfg
				eff.KindMatcher = &kmCfg
			}
			break
		}
	}
	if eng.logCounts != nil {
		eff.LogCountBuckets = eng.logCounts.config
	}
	if eng.baseline != nil {
		eff.Baseline = eng.baseline.config
	}
	eff.Storage = eng.storage.cfg
	eff.AllowedMetricTypes = metricFilter.typeFilter.canonicalNames()

	return eff, nil
}

func resolveEffectiveStablePipeline(pipeline *MetricPipeline) *StablePipelineConfig {
	for _, reg := range pipeline.registrations {
		if reg.kind != observerdef.STABLE {
			continue
		}
		if stable, ok := reg.detector.(*StablePipeline); ok {
			cfg := stable.effectiveConfig()
			return &cfg
		}
	}
	return nil
}

func resolveEffectiveLinearPipeline(pipeline *MetricPipeline) *LinearPipelineConfig {
	for _, reg := range pipeline.registrations {
		if reg.kind != observerdef.LINEAR {
			continue
		}
		if linear, ok := reg.detector.(*LinearPipeline); ok {
			cfg := linear.effectiveConfig()
			return &cfg
		}
	}
	cfg := DefaultLinearPipelineConfig()
	cfg.Enabled = false
	return &cfg
}

// resolveEffectiveComponentConfig returns the component's effective config as
// a JSON object plus its enabled state. Components with a nil config have no
// tunable parameters.
func resolveEffectiveComponentConfig(rc resolvedComponentConfig) (map[string]any, error) {
	fields := map[string]any{}
	if rc.config != nil {
		var err error
		if fields, err = structToJSONMap(rc.config); err != nil {
			return nil, err
		}
	}
	fields["enabled"] = rc.enabled
	return fields, nil
}

// structToJSONMap converts v to a fresh JSON object, keeping numbers as
// json.Number so integers round-trip exactly.
func structToJSONMap(v any) (map[string]any, error) {
	data, err := json.Marshal(v)
	if err != nil {
		return nil, fmt.Errorf("failed to marshal %T: %w", v, err)
	}
	dec := json.NewDecoder(bytes.NewReader(data))
	dec.UseNumber()
	var m map[string]any
	if err := dec.Decode(&m); err != nil {
		return nil, fmt.Errorf("failed to decode %T: %w", v, err)
	}
	return m, nil
}
