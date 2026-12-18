// Unless explicitly stated otherwise all files in this repository are licensed
// under the Apache License Version 2.0.
// This product includes software developed at Datadog (https://www.datadoghq.com/).
// Copyright 2016-present Datadog, Inc.
//
// Usage:
//   datadog.yaml:
//     anomaly_detection:
//       metrics:
//         processing_rules:
//           - type: exclude_at_match
//             name: drop_dev_dogstatsd
//             source: dogstatsd
//             host: noisy-host
//             tags: ["env:dev"]
//
//   code:
//     if rules.isAllowedWithHost(sample.GetName(), source, sample.GetHost(), sample.GetTags()) { ... }

package observerimpl

import (
	"errors"
	"fmt"
	"slices"
	"strings"
	"sync/atomic"

	"github.com/DataDog/datadog-agent/comp/anomalydetection/internal/servicefilter"
	observerdef "github.com/DataDog/datadog-agent/comp/anomalydetection/observer/def"
	config "github.com/DataDog/datadog-agent/comp/core/config"
	"github.com/DataDog/datadog-agent/pkg/config/structure"
	"github.com/DataDog/datadog-agent/pkg/metrics"
	"github.com/DataDog/datadog-agent/pkg/tagset"
)

const (
	excludeAtMatch = "exclude_at_match"
	includeAtMatch = "include_at_match"

	metricProcessingRulesConfigKey = "anomaly_detection.metrics.processing_rules"
	metricAllowedTypesConfigKey    = "anomaly_detection.metrics.allowed_types"
)

// Compile-time check that observerdef.UnknownType (-1) plus all metrics.MetricType
// values (0..metrics.NumMetricTypes-1) fit within a 32-bit bitmask when shifted by mt+1.
const (
	_ = uint(observerdef.UnknownType + 1)
	_ = uint(31 - (metrics.NumMetricTypes + 1))
)

// metricTypeFilter is a bitmask of allowed metric types.
// A zero value means all metric types (including UnknownType) are allowed.
// Bit (1 << uint(mt+1)) corresponds to mt, so bit 0 is UnknownType (-1)
// and bits 1..NumMetricTypes are metrics.GaugeType..metrics.NumMetricTypes-1.
type metricTypeFilter uint32

func metricTypeBit(mt metrics.MetricType) (uint32, bool) {
	if mt < observerdef.UnknownType || mt >= metrics.NumMetricTypes {
		return 0, false
	}
	return uint32(1) << uint(mt+1), true
}

// isTypeAllowed reports whether mt is permitted by the bitmask filter.
// A zero filter permits every metric type.
func (f metricTypeFilter) isTypeAllowed(mt metrics.MetricType) bool {
	if f == 0 {
		return true
	}
	bit, ok := metricTypeBit(mt)
	if !ok {
		return false
	}
	return (uint32(f) & bit) != 0
}

// ValidMetricTypeNames returns all supported metric type names in canonical order,
// starting with "Unknown" followed by each metrics.MetricType.String().
func ValidMetricTypeNames() []string {
	names := make([]string, 0, int(metrics.NumMetricTypes)+1)
	names = append(names, "Unknown")
	for mt := metrics.MetricType(0); mt < metrics.NumMetricTypes; mt++ {
		names = append(names, mt.String())
	}
	return names
}

// ParseMetricTypeName resolves a metric type name (case-insensitive, ignoring
// underscores and hyphens) into its metrics.MetricType value, including UnknownType.
func ParseMetricTypeName(raw string) (metrics.MetricType, error) {
	normalized := normalizeMetricTypeToken(raw)
	if normalized != "" {
		if normalized == "unknown" {
			return observerdef.UnknownType, nil
		}
		for mt := metrics.MetricType(0); mt < metrics.NumMetricTypes; mt++ {
			if normalizeMetricTypeToken(mt.String()) == normalized {
				return mt, nil
			}
		}
	}
	return observerdef.UnknownType, fmt.Errorf(
		"invalid metric type %q (valid types: %s)",
		strings.TrimSpace(raw),
		strings.Join(ValidMetricTypeNames(), ", "),
	)
}

// ValidateAllowedMetricTypes validates that every entry in raw is a supported metric type name.
func ValidateAllowedMetricTypes(raw []string) error {
	_, err := parseAllowedMetricTypes(raw)
	return err
}

// canonicalNames returns the allowed metric type names in canonical
// ValidMetricTypeNames order, or nil when f allows all metric types.
func (f metricTypeFilter) canonicalNames() []string {
	if f == 0 {
		return nil
	}
	names := make([]string, 0, int(metrics.NumMetricTypes)+1)
	if f.isTypeAllowed(observerdef.UnknownType) {
		names = append(names, "Unknown")
	}
	for mt := metrics.MetricType(0); mt < metrics.NumMetricTypes; mt++ {
		if f.isTypeAllowed(mt) {
			names = append(names, mt.String())
		}
	}
	return names
}

// parseAllowedMetricTypes validates and compiles a list of metric type names into a bitmask.
// An empty slice produces a zero filter that allows all metric types.
func parseAllowedMetricTypes(raw []string) (metricTypeFilter, error) {
	if len(raw) == 0 {
		return 0, nil
	}
	var mask metricTypeFilter
	for _, item := range raw {
		mt, err := ParseMetricTypeName(item)
		if err != nil {
			return 0, err
		}
		bit, ok := metricTypeBit(mt)
		if !ok {
			return 0, fmt.Errorf("metric type %q out of bitmask range", item)
		}
		mask |= metricTypeFilter(bit)
	}
	return mask, nil
}

func normalizeMetricTypeToken(s string) string {
	s = strings.TrimSpace(s)
	if s == "" {
		return ""
	}
	var b strings.Builder
	b.Grow(len(s))
	for i := 0; i < len(s); i++ {
		c := s[i]
		if c == '_' || c == '-' || c == ' ' {
			continue
		}
		if c >= 'A' && c <= 'Z' {
			c += 'a' - 'A'
		}
		b.WriteByte(c)
	}
	return b.String()
}

// metricsProcessingRule is one entry in anomaly_detection.metrics.processing_rules.
type metricsProcessingRule struct {
	Type        string   `mapstructure:"type"`
	Name        string   `mapstructure:"name"`
	NamePattern string   `mapstructure:"name_pattern"`
	Tags        []string `mapstructure:"tags"`
	Source      string   `mapstructure:"source"`
	Host        string   `mapstructure:"host"`
}

// metricsFilterRules evaluates the ordered rule list against incoming metrics.
type metricsFilterRules struct {
	typeFilter         metricTypeFilter
	pipelineTypeFilter atomic.Uint32
	rules              []metricsCompiledRule
	serviceCache       serviceDecisionCache

	// muted tracks metrics that are muted by baseline analysis, these metrics are totally dropped from the storage/engine.
	// It is used by the baseline analysis to reduce false positives.
	muted atomic.Pointer[map[uint64]struct{}]
}

// setServiceFilter atomically updates the service filter and resets cached metric decisions.
func (f *metricsFilterRules) setServiceFilter(filter *servicefilter.Filter) {
	if f == nil {
		return
	}
	f.serviceCache.setFilter(filter)
}

// maybeShrinkServiceCache periodically shrinks the service decision cache when usage stays low.
func (f *metricsFilterRules) maybeShrinkServiceCache() {
	if f == nil {
		return
	}
	f.serviceCache.maybeShrink()
}

// isServiceAllowed returns true when the metric's service is permitted or bypasses service filtering.
func (f *metricsFilterRules) isServiceAllowed(source string, sample observerdef.MetricView, contextKey uint64) bool {
	if f == nil || source == LogMetricsExtractorName {
		return true
	}
	return f.serviceCache.isAllowedView(sample, contextKey)
}

// setPipelineTypeFilter atomically updates the MetricPipeline-derived type allowlist.
func (f *metricsFilterRules) setPipelineTypeFilter(filter metricTypeFilter) {
	if f == nil {
		return
	}
	f.pipelineTypeFilter.Store(uint32(filter))
}

// isMetricTypeAllowed reports whether mt is permitted by the metric type allowlist.
func (f *metricsFilterRules) isMetricTypeAllowed(mt metrics.MetricType) bool {
	if f == nil {
		return true
	}
	if !f.typeFilter.isTypeAllowed(mt) {
		return false
	}
	return metricTypeFilter(f.pipelineTypeFilter.Load()).isTypeAllowed(mt)
}

type metricsCompiledRule struct {
	exclude    bool
	name       string
	namePrefix string
	tags       []string
	source     string
	host       string
}

// newMetricsFilterRules parses, validates, and compiles rules.
func newMetricsFilterRules(rules []metricsProcessingRule) (*metricsFilterRules, error) {
	compiled := make([]metricsCompiledRule, 0, len(rules))
	for i, rule := range rules {
		name := strings.TrimSpace(rule.Name)
		if name == "" {
			return nil, fmt.Errorf("rule %d: name is required", i)
		}

		var exclude bool
		switch strings.TrimSpace(rule.Type) {
		case excludeAtMatch:
			exclude = true
		case includeAtMatch:
			exclude = false
		default:
			return nil, fmt.Errorf("rule %q: unsupported type %q", name, rule.Type)
		}

		namePrefix, err := compileNamePattern(rule.NamePattern)
		if err != nil {
			return nil, fmt.Errorf("rule %q: %w", name, err)
		}

		tags, err := compileRuleTags(rule.Tags)
		if err != nil {
			return nil, fmt.Errorf("rule %q: %w", name, err)
		}

		compiled = append(compiled, metricsCompiledRule{
			exclude:    exclude,
			name:       name,
			namePrefix: namePrefix,
			tags:       tags,
			source:     strings.TrimSpace(rule.Source),
			host:       strings.TrimSpace(rule.Host),
		})
	}

	return &metricsFilterRules{rules: compiled}, nil
}

// implicitMetricsProcessingRules are evaluated before user-configured rules.
// They protect the observer from ingesting its own Agent telemetry and must not
// be overridable by an include_at_match rule.
func implicitMetricsProcessingRules() []metricsProcessingRule {
	return []metricsProcessingRule{
		{
			Type:        excludeAtMatch,
			Name:        "drop_observer_telemetry",
			NamePattern: observerTelemetryMetricPrefix + "*",
			Source:      observerdef.AgentNamespace,
		},
	}
}

func newDefaultMetricsFilterRules() (*metricsFilterRules, error) {
	return newMetricsFilterRules(implicitMetricsProcessingRules())
}

func loadMetricFilter(cfg config.Component) (*metricsFilterRules, error) {
	return loadMetricFilterWithServiceFilter(cfg, servicefilter.LoadFromConfig(cfg))
}

func loadMetricFilterWithServiceFilter(cfg config.Component, serviceFilter *servicefilter.Filter) (*metricsFilterRules, error) {
	var typeFilter metricTypeFilter
	if cfg != nil && cfg.IsConfigured(metricAllowedTypesConfigKey) {
		var rawTypes []string
		if err := structure.UnmarshalKey(cfg, metricAllowedTypesConfigKey, &rawTypes); err != nil {
			return nil, fmt.Errorf("%s: decode failed: %w", metricAllowedTypesConfigKey, err)
		}
		var err error
		typeFilter, err = parseAllowedMetricTypes(rawTypes)
		if err != nil {
			return nil, fmt.Errorf("%s: %w", metricAllowedTypesConfigKey, err)
		}
	}

	var rules []metricsProcessingRule
	if cfg != nil && cfg.IsConfigured(metricProcessingRulesConfigKey) {
		if err := structure.UnmarshalKey(cfg, metricProcessingRulesConfigKey, &rules); err != nil {
			return nil, fmt.Errorf("%s: decode failed: %w", metricProcessingRulesConfigKey, err)
		}
	}

	rules = append(implicitMetricsProcessingRules(), rules...)

	filter, err := newMetricsFilterRules(rules)
	if err != nil {
		return nil, fmt.Errorf("%s: %w", metricProcessingRulesConfigKey, err)
	}
	filter.typeFilter = typeFilter
	filter.setServiceFilter(serviceFilter)

	return filter, nil
}

func compileNamePattern(pattern string) (string, error) {
	pattern = strings.TrimSpace(pattern)
	if pattern == "" {
		return "", nil
	}

	if idx := strings.IndexByte(pattern, '*'); idx >= 0 && idx != len(pattern)-1 {
		return "", errors.New("name_pattern must be a prefix with an optional trailing *")
	}

	return strings.TrimSuffix(pattern, "*"), nil
}

func compileRuleTags(tags []string) ([]string, error) {
	if len(tags) == 0 {
		return nil, nil
	}

	compiled := make([]string, 0, len(tags))
	for _, tag := range tags {
		trimmed := strings.TrimSpace(tag)
		if trimmed == "" {
			return nil, errors.New("tags must not contain empty values")
		}
		compiled = append(compiled, trimmed)
	}
	slices.Sort(compiled)
	compiled = slices.Compact(compiled)
	return compiled, nil
}

type metricFilterPrecheck struct {
	reject         bool
	needsTags      bool
	firstCandidate int
}

// precheck evaluates the portions of the ordered rule list that do not depend
// on tags.
//
// This lets the high-volume rejected path avoid copying and sorting tags. It
// deliberately never admits a metric early: admitted metrics still need their
// tags for the mute check and storage. If the first name/source candidate has
// tag conditions, firstCandidate lets the tag-aware pass resume there without
// rescanning rules that cannot match.
func (f *metricsFilterRules) precheck(name, source, host string) metricFilterPrecheck {
	if f == nil || source == LogMetricsExtractorName {
		return metricFilterPrecheck{}
	}

	for i, rule := range f.rules {
		if !rule.matchesNameSourceAndHost(name, source, host) {
			continue
		}
		if len(rule.tags) > 0 {
			return metricFilterPrecheck{needsTags: true, firstCandidate: i}
		}
		return metricFilterPrecheck{reject: rule.exclude}
	}

	return metricFilterPrecheck{}
}

// isAllowed returns true if the metric should be ingested.
// tags must be sorted for rule matching and mute-key construction.
func (f *metricsFilterRules) isAllowed(name, source string, tags []string) bool {
	return f.isAllowedWithHost(name, source, "", tags)
}

func (f *metricsFilterRules) isAllowedWithHost(name, source, host string, tags []string) bool {
	if f == nil {
		return true
	}

	if source == LogMetricsExtractorName {
		return true
	}

	if f.isMutedWithHost(name, source, host, tags) {
		return false
	}

	return f.isAllowedByRulesFromWithHost(name, source, host, tags, 0)
}

func (f *metricsFilterRules) isMutedWithHost(name, source, host string, tags []string) bool {
	return f.isMutedWithKey(source, storageKeyForIdentity(source, name, host, tags))
}

func (f *metricsFilterRules) isMutedWithKey(source string, key uint64) bool {
	if f == nil || source == LogMetricsExtractorName {
		return false
	}

	if m := f.muted.Load(); m != nil {
		if _, ok := (*m)[key]; ok {
			return true
		}
	}
	return false
}

func (f *metricsFilterRules) isAllowedByRulesFromWithHost(name, source, host string, tags []string, start int) bool {
	for _, rule := range f.rules[start:] {
		if rule.matchesWithHost(name, source, host, tags) {
			return !rule.exclude
		}
	}

	return true
}

// isAllowedByRulesFromWithHostComposite evaluates tag-aware rules against an
// immutable CompositeTags view without flattening or sorting it.
func (f *metricsFilterRules) isAllowedByRulesFromWithHostComposite(name, source, host string, tags tagset.CompositeTags, start int) bool {
	for _, rule := range f.rules[start:] {
		if rule.matchesWithHostComposite(name, source, host, tags) {
			return !rule.exclude
		}
	}

	return true
}

// publishMutedSnapshot atomically publishes an immutable baseline mute union.
// The engine owns constructing this copy-on-write snapshot; callers and
// readers must never mutate m after publication.
func (f *metricsFilterRules) publishMutedSnapshot(m map[uint64]struct{}) {
	f.muted.Store(&m)
}

func (r metricsCompiledRule) matchesWithHost(name, source, host string, tags []string) bool {
	return r.matchesNameSourceAndHost(name, source, host) && containsAllTagsSorted(tags, r.tags)
}

func (r metricsCompiledRule) matchesWithHostComposite(name, source, host string, tags tagset.CompositeTags) bool {
	if !r.matchesNameSourceAndHost(name, source, host) {
		return false
	}
	for _, ruleTag := range r.tags {
		if !tags.Find(func(tag string) bool { return tag == ruleTag }) {
			return false
		}
	}
	return true
}

func (r metricsCompiledRule) matchesNameSourceAndHost(name, source, host string) bool {
	if r.source != "" && source != r.source {
		return false
	}
	if r.host != "" && host != r.host {
		return false
	}

	if r.namePrefix != "" && !strings.HasPrefix(name, r.namePrefix) {
		return false
	}

	return true
}

// containsAllTagsSorted reports whether all ruleTags appear in sampleTags.
// Both slices must be sorted in ascending order.
func containsAllTagsSorted(sampleTags, ruleTags []string) bool {
	j := 0
	for i := 0; i < len(sampleTags) && j < len(ruleTags); i++ {
		if sampleTags[i] == ruleTags[j] {
			j++
		}
	}
	return j == len(ruleTags)
}
