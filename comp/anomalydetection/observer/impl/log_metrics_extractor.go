// Unless explicitly stated otherwise all files in this repository are licensed
// under the Apache License Version 2.0.
// This product includes software developed at Datadog (https://www.datadoghq.com/).
// Copyright 2016-present Datadog, Inc.

package observerimpl

import (
	"bytes"
	"encoding/json"
	"math"
	"strconv"
	"strings"
	"unicode"

	observer "github.com/DataDog/datadog-agent/comp/anomalydetection/observer/def"
	"github.com/DataDog/datadog-agent/comp/anomalydetection/observer/impl/logsignature"
	pkgmetrics "github.com/DataDog/datadog-agent/pkg/metrics"
	"github.com/DataDog/datadog-agent/pkg/tagset"
)

const (
	maxRetainedJSONScratchBytes = 64 * 1024
	maxRetainedJSONScratchKeys  = 128
)

// LogMetricsExtractorConfig holds configuration for the LogMetricsExtractor.
type LogMetricsExtractorConfig struct {
	MaxEvalBytes       int     `json:"max_eval_bytes,omitempty"`
	MinTokenMatchRatio float64 `json:"min_token_match_ratio,omitempty"`
	// MinClusterSizeBeforeEmit is the minimum number of logs matching a pattern
	// before metrics are emitted for that pattern. Zero uses the default (5).
	MinClusterSizeBeforeEmit int `json:"min_cluster_size_before_emit,omitempty"`

	// Cache bounds are internal; non-positive values use the defaults.
	maxPatterns           int
	maxPatternsPerGroup   int
	maxTagGroups          int
	patternIdleTTLSeconds int64

	// IncludeFields, if non-empty, restricts JSON numeric extraction to these field names.
	IncludeFields map[string]struct{} `json:"include_fields,omitempty"`
	// ExcludeFields always excludes JSON fields from numeric extraction.
	ExcludeFields map[string]struct{} `json:"exclude_fields"`
}

// DefaultLogMetricsExtractorConfig returns a LogMetricsExtractorConfig with default values.
func DefaultLogMetricsExtractorConfig() LogMetricsExtractorConfig {
	return LogMetricsExtractorConfig{
		MaxEvalBytes:             4096,
		MinTokenMatchRatio:       0.6,
		MinClusterSizeBeforeEmit: 5,
		maxPatterns:              3000,
		maxPatternsPerGroup:      1024,
		maxTagGroups:             256,
		patternIdleTTLSeconds:    4 * 60 * 60,
		ExcludeFields: map[string]struct{}{
			"timestamp": {}, "ts": {}, "time": {},
			"pid": {}, "ppid": {}, "uid": {}, "gid": {},
		},
	}
}

// LogMetricsExtractorName is the canonical name for the log metrics extractor.
const LogMetricsExtractorName = "log_metrics_extractor"

// LogMetricsExtractor converts logs into timeseries metric outputs:
// - JSON logs: numeric fields -> Avg aggregation
// - Unstructured logs: pattern frequency -> Sum aggregation
//
// The engine is the single writer; the cache reuses tokenizer scratch and
// retains only bounded, owned representatives.
type LogMetricsExtractor struct {
	config           LogMetricsExtractorConfig
	patterns         *logsignature.Cache
	telemetry        *observerTelemetry
	lastPatternCount int
	jsonBuf          []byte
	jsonObj          map[string]json.RawMessage
}

func (a *LogMetricsExtractor) effectiveConfig() any {
	cfg := a.config
	if cfg.ExcludeFields == nil {
		cfg.ExcludeFields = map[string]struct{}{}
	}
	return cfg
}

// resolveLogMetricsExtractorConfig applies bounded defaults before ingestion.
func resolveLogMetricsExtractorConfig(config LogMetricsExtractorConfig) LogMetricsExtractorConfig {
	defaults := DefaultLogMetricsExtractorConfig()
	if config.MaxEvalBytes <= 0 {
		config.MaxEvalBytes = defaults.MaxEvalBytes
	}
	if config.MinTokenMatchRatio <= 0 || config.MinTokenMatchRatio > 1 || math.IsNaN(config.MinTokenMatchRatio) {
		config.MinTokenMatchRatio = defaults.MinTokenMatchRatio
	}
	if config.MinClusterSizeBeforeEmit <= 0 {
		config.MinClusterSizeBeforeEmit = defaults.MinClusterSizeBeforeEmit
	}
	if config.maxPatterns <= 0 {
		config.maxPatterns = defaults.maxPatterns
	}
	if config.maxPatternsPerGroup <= 0 {
		config.maxPatternsPerGroup = defaults.maxPatternsPerGroup
	}
	if config.maxTagGroups <= 0 {
		config.maxTagGroups = defaults.maxTagGroups
	}
	if config.patternIdleTTLSeconds <= 0 {
		config.patternIdleTTLSeconds = defaults.patternIdleTTLSeconds
	}
	return config
}

// NewLogMetricsExtractor constructs a bounded pattern cache and JSON field extractor.
func NewLogMetricsExtractor(config LogMetricsExtractorConfig) *LogMetricsExtractor {
	config = resolveLogMetricsExtractorConfig(config)
	return &LogMetricsExtractor{config: config, patterns: logsignature.NewCache(logsignature.CacheConfig{
		MaxEvalBytes: config.MaxEvalBytes, MatchThreshold: config.MinTokenMatchRatio,
		MaxPatterns: config.maxPatterns, MaxPatternsPerGroup: config.maxPatternsPerGroup,
		MaxGroups: config.maxTagGroups, IdleTTLSeconds: config.patternIdleTTLSeconds,
		MinEmitCount: uint64(config.MinClusterSizeBeforeEmit),
	})}
}

// Reset drops cached representatives when the engine resets its series.
func (a *LogMetricsExtractor) Reset() {
	a.patterns.Reset()
	a.lastPatternCount = 0
	a.jsonBuf = nil
	a.jsonObj = nil
	if a.telemetry != nil {
		a.telemetry.setLogMetricsPatternCount(0)
	}
}

// SetObserverTelemetry publishes the active pattern count without scanning.
func (a *LogMetricsExtractor) SetObserverTelemetry(t *observerTelemetry) {
	a.telemetry = t
	if t != nil {
		currentCount := a.patterns.Len()
		a.lastPatternCount = currentCount
		t.setLogMetricsPatternCount(currentCount)
	}
}

func (a *LogMetricsExtractor) Name() string { return LogMetricsExtractorName }

func (a *LogMetricsExtractor) ProcessLog(log observer.LogView) observer.LogMetricsExtractorOutput {
	return a.processLogWithGroup(log, resolveLogGroup(log))
}

func (a *LogMetricsExtractor) processLogWithGroup(log observer.LogView, groupKey TagGroupByKey) observer.LogMetricsExtractorOutput {
	content := log.GetContent()
	group := logsignature.Group{
		Source:  groupKey.Source,
		Service: groupKey.Service,
		Env:     groupKey.Env,
		Host:    groupKey.Host,
	}
	tags := tagset.CompositeTagsFromSlice(log.Tags())

	pattern, evicted := a.patterns.Match(group, content, log.GetTimestampUnixMilli()/1000)
	if a.telemetry != nil {
		currentCount := a.patterns.Len()
		if currentCount != a.lastPatternCount {
			a.lastPatternCount = currentCount
			a.telemetry.setLogMetricsPatternCount(currentCount)
		}
	}
	if pattern == nil || pattern.Count() < uint64(a.config.MinClusterSizeBeforeEmit) {
		return observer.LogMetricsExtractorOutput{EvictedMetricNames: evicted}
	}

	example := truncate(content, 160)
	metrics := []observer.MetricOutput{{
		Name:       pattern.SeriesName,
		Value:      1,
		MetricType: pkgmetrics.CountType,
		Tags:       tags,
		HasContext: true,
		Context: observer.MetricContext{
			Pattern: pattern.SignatureString(),
			Example: example,
			Source:  "log_metrics_extractor",
			Service: group.Service,
		},
	}}

	// For JSON object logs, also extract numeric field metrics in a single parse.
	trimmed := strings.TrimSpace(content)
	if len(trimmed) >= 2 && trimmed[0] == '{' && trimmed[len(trimmed)-1] == '}' {
		metrics = append(metrics, a.extractJSONFieldMetrics(trimmed, example, tags, group.Service)...)
	}

	return observer.LogMetricsExtractorOutput{Metrics: metrics, EvictedMetricNames: evicted}
}

// extractJSONFieldMetrics extracts numeric field metrics from a trimmed JSON
// object in a single pass, skipping nested value decoding via json.RawMessage.
func (a *LogMetricsExtractor) extractJSONFieldMetrics(trimmed, example string, tags tagset.CompositeTags, service string) []observer.MetricOutput {
	a.jsonBuf = append(a.jsonBuf[:0], trimmed...)
	if a.jsonObj == nil {
		a.jsonObj = make(map[string]json.RawMessage)
	} else {
		clear(a.jsonObj)
	}
	defer func() {
		if len(a.jsonObj) > maxRetainedJSONScratchKeys {
			a.jsonObj = nil
		} else {
			clear(a.jsonObj)
		}
		if cap(a.jsonBuf) > maxRetainedJSONScratchBytes {
			a.jsonBuf = nil
		}
	}()

	if err := json.Unmarshal(a.jsonBuf, &a.jsonObj); err != nil {
		return nil
	}

	var out []observer.MetricOutput
	for k, raw := range a.jsonObj {
		if a.config.ExcludeFields != nil {
			if _, ok := a.config.ExcludeFields[k]; ok {
				continue
			}
		}
		if len(a.config.IncludeFields) > 0 {
			if _, ok := a.config.IncludeFields[k]; !ok {
				continue
			}
		}

		raw = bytes.TrimSpace(raw)
		if len(raw) == 0 || (raw[0] != '-' && (raw[0] < '0' || raw[0] > '9')) {
			continue
		}
		f, err := strconv.ParseFloat(string(raw), 64)
		if err != nil || math.IsNaN(f) || math.IsInf(f, 0) {
			continue
		}

		out = append(out, observer.MetricOutput{
			Name:       "log.field." + sanitizeMetricFragment(k),
			Value:      f,
			MetricType: pkgmetrics.GaugeType,
			Tags:       tags,
			HasContext: true,
			Context: observer.MetricContext{
				Pattern: k,
				Example: example,
				Source:  "log_metrics_extractor",
				Service: service,
			},
		})
	}

	return out
}

func sanitizeMetricFragment(s string) string {
	s = strings.TrimSpace(s)
	if s == "" {
		return "unknown"
	}
	clean := true
	for i := 0; i < len(s); i++ {
		c := s[i]
		if !((c >= 'a' && c <= 'z') || (c >= '0' && c <= '9') || c == '_' || c == '.') {
			clean = false
			break
		}
	}
	if clean {
		return s
	}
	var b strings.Builder
	b.Grow(len(s))
	for _, r := range s {
		switch {
		case r >= 'a' && r <= 'z':
			b.WriteRune(r)
		case r >= 'A' && r <= 'Z':
			b.WriteRune(unicode.ToLower(r))
		case r >= '0' && r <= '9':
			b.WriteRune(r)
		case r == '_' || r == '.':
			b.WriteRune(r)
		default:
			b.WriteRune('_')
		}
	}
	return b.String()
}
