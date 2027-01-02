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
	"sync"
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
	for mt := range metrics.NumMetricTypes {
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
		for mt := range metrics.NumMetricTypes {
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
	for mt := range metrics.NumMetricTypes {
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

type metricFilterSnapshot struct {
	serviceFilter *servicefilter.Filter
	rules         []metricsCompiledRule
	hasUserRules  bool
	muted         map[uint64]struct{}
	blockAll      bool
	useCache      bool
}

func newMetricFilterSnapshot(serviceFilter *servicefilter.Filter, rules []metricsCompiledRule, hasUserRules bool, muted map[uint64]struct{}) *metricFilterSnapshot {
	if serviceFilter != nil && serviceFilter.AllowsAll() {
		serviceFilter = nil
	}
	blockAll := serviceFilter != nil && serviceFilter.BlocksAll()
	useCache := !blockAll && (serviceFilter != nil || hasUserRules || len(muted) > 0)
	return &metricFilterSnapshot{
		serviceFilter: serviceFilter,
		rules:         rules,
		hasUserRules:  hasUserRules,
		muted:         muted,
		blockAll:      blockAll,
		useCache:      useCache,
	}
}

func (s *metricFilterSnapshot) evaluate(source, name, host string, sample observerdef.MetricView, seriesKey uint64, checkMuted bool) (bool, tagset.CompositeTags, bool) {
	if s == nil || source == LogMetricsExtractorName {
		return true, tagset.CompositeTags{}, false
	}
	if s.blockAll {
		return false, tagset.CompositeTags{}, false
	}
	if checkMuted && len(s.muted) > 0 {
		if _, muted := s.muted[seriesKey]; muted {
			return false, tagset.CompositeTags{}, false
		}
	}
	for i, rule := range s.rules {
		if !rule.matchesNameSourceAndHost(name, source, host) {
			continue
		}
		if len(rule.tags) == 0 {
			if rule.exclude {
				return false, tagset.CompositeTags{}, false
			}
			break
		}
		tags := sample.GetTags()
		if s.serviceFilter != nil && !s.serviceFilter.AllowsCompositeTags(tags) {
			return false, tags, true
		}
		return isAllowedByRulesFromWithHostComposite(s.rules, name, source, host, tags, i), tags, true
	}
	if s.serviceFilter != nil {
		tags := sample.GetTags()
		return s.serviceFilter.AllowsCompositeTags(tags), tags, true
	}
	return true, tagset.CompositeTags{}, false
}

// metricsFilterRules evaluates the ordered rule list against incoming metrics.
type metricsFilterRules struct {
	typeFilter         metricTypeFilter
	pipelineTypeFilter atomic.Uint32
	mu                 sync.Mutex
	snapshot           atomic.Pointer[metricFilterSnapshot]
}

func (f *metricsFilterRules) loadSnapshot() *metricFilterSnapshot {
	if f == nil {
		return nil
	}
	return f.snapshot.Load()
}

// setServiceFilter atomically updates the service filter snapshot.
func (f *metricsFilterRules) setServiceFilter(filter *servicefilter.Filter) {
	if f == nil {
		return
	}
	f.mu.Lock()
	defer f.mu.Unlock()
	old := f.snapshot.Load()
	var rules []metricsCompiledRule
	var hasUserRules bool
	var muted map[uint64]struct{}
	if old != nil {
		rules = old.rules
		hasUserRules = old.hasUserRules
		muted = old.muted
	}
	f.snapshot.Store(newMetricFilterSnapshot(filter, rules, hasUserRules, muted))
}

// isServiceAllowed returns true when the metric's service is permitted or bypasses service filtering.
func (f *metricsFilterRules) isServiceAllowed(source string, sample observerdef.MetricView, contextKey uint64) bool {
	if f == nil || source == LogMetricsExtractorName {
		return true
	}
	snap := f.snapshot.Load()
	if snap == nil {
		return true
	}
	if snap.blockAll {
		return false
	}
	if snap.serviceFilter == nil {
		return true
	}
	_ = contextKey
	return snap.serviceFilter.AllowsCompositeTags(sample.GetTags())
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
	return newMetricsFilterRulesWithUserFlag(rules, len(rules) > 0)
}

func newMetricsFilterRulesWithUserFlag(rules []metricsProcessingRule, hasUserRules bool) (*metricsFilterRules, error) {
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

	filter := &metricsFilterRules{}
	filter.snapshot.Store(newMetricFilterSnapshot(nil, compiled, hasUserRules, nil))
	return filter, nil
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
	return newMetricsFilterRulesWithUserFlag(implicitMetricsProcessingRules(), false)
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

	hasUserRules := len(rules) > 0
	rules = append(implicitMetricsProcessingRules(), rules...)

	filter, err := newMetricsFilterRulesWithUserFlag(rules, hasUserRules)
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

	if snap := f.snapshot.Load(); snap != nil && snap.muted != nil {
		if _, ok := snap.muted[key]; ok {
			return true
		}
	}
	return false
}

func (f *metricsFilterRules) isAllowedByRulesFromWithHost(name, source, host string, tags []string, start int) bool {
	snap := f.snapshot.Load()
	if snap == nil {
		return true
	}
	for _, rule := range snap.rules[start:] {
		if rule.matchesWithHost(name, source, host, tags) {
			return !rule.exclude
		}
	}

	return true
}

// isAllowedByRulesFromWithHostComposite evaluates tag-aware rules against an
// immutable CompositeTags view without flattening or sorting it.
func isAllowedByRulesFromWithHostComposite(rules []metricsCompiledRule, name, source, host string, tags tagset.CompositeTags, start int) bool {
	for _, rule := range rules[start:] {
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
	if f == nil {
		return
	}
	f.mu.Lock()
	defer f.mu.Unlock()
	old := f.snapshot.Load()
	var serviceFilter *servicefilter.Filter
	var rules []metricsCompiledRule
	var hasUserRules bool
	if old != nil {
		serviceFilter = old.serviceFilter
		rules = old.rules
		hasUserRules = old.hasUserRules
	}
	f.snapshot.Store(newMetricFilterSnapshot(serviceFilter, rules, hasUserRules, m))
}

func (f *metricsFilterRules) clearMuted() {
	f.publishMutedSnapshot(nil)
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
