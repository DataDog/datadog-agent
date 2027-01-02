// Unless explicitly stated otherwise all files in this repository are licensed
// under the Apache License Version 2.0.
// This product includes software developed at Datadog (https://www.datadoghq.com/).
// Copyright 2016-present Datadog, Inc.

// Package observerimpl implements the observer component.
package observerimpl

import (
	"context"
	"errors"
	"fmt"
	"math"
	"path/filepath"
	"sort"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	compdef "github.com/DataDog/datadog-agent/comp/def"

	anomalydetectionconfig "github.com/DataDog/datadog-agent/comp/anomalydetection/config"
	"github.com/DataDog/datadog-agent/comp/anomalydetection/internal/logging"
	"github.com/DataDog/datadog-agent/comp/anomalydetection/internal/logsfilter"
	"github.com/DataDog/datadog-agent/comp/anomalydetection/internal/servicefilter"
	observerdef "github.com/DataDog/datadog-agent/comp/anomalydetection/observer/def"
	recorderdef "github.com/DataDog/datadog-agent/comp/anomalydetection/recorder/def"
	reporterdef "github.com/DataDog/datadog-agent/comp/anomalydetection/reporter/def"
	severityeventsdef "github.com/DataDog/datadog-agent/comp/anomalydetection/severityevents/def"
	config "github.com/DataDog/datadog-agent/comp/core/config"
	tagger "github.com/DataDog/datadog-agent/comp/core/tagger/def"
	telemetry "github.com/DataDog/datadog-agent/comp/core/telemetry/def"
	workloadmeta "github.com/DataDog/datadog-agent/comp/core/workloadmeta/def"

	"github.com/DataDog/datadog-agent/pkg/metrics"
	"github.com/DataDog/datadog-agent/pkg/tagset"
	"github.com/DataDog/datadog-agent/pkg/util/option"
)

// Requires declares the input types to the observer component constructor.
type Requires struct {
	Lifecycle compdef.Lifecycle
	Config    config.Component
	Telemetry telemetry.Component

	WMeta  option.Option[workloadmeta.Component]
	Tagger option.Option[tagger.Component]

	// Recorder is an optional component that records handle observations.
	Recorder option.Option[recorderdef.Component]

	// Reporters are provided by reporter/fx, reporter/fx-testbench, etc. via the
	// `anomalydetection_reporters` Fx group. Each reporter gets its own subscription
	// so it receives advance events independently. StorageConsumer reporters receive
	// storage for windowed log-rate annotations.
	Reporters []reporterdef.Reporter `group:"anomalydetection_reporters"`
}

// Provides defines the output of the observer component.
type Provides struct {
	Comp observerdef.Component
}

// observation is a message sent from handles to the observer.
type observation struct {
	source string
	metric metricHandoff
	// hasMetric distinguishes a metric observation from the zero-value union.
	hasMetric      bool
	log            *logObs
	errorHeartbeat *errorCountHeartbeat
	// flush, when non-nil, is closed by the dispatch loop once this observation
	// is reached, signalling that all prior observations in its queue have been processed.
	flush chan struct{}
}

// errorCountHeartbeat notifies the engine that an active (host, service) scope
// produced a below-minimum log so its zero-compressed log.errors.count series
// stays populated without admitting the log into pattern extractors.
type errorCountHeartbeat struct {
	host      string
	service   string
	timestamp int64
}

// metricHandoff is the immutable value queued by metric producers. Scalar
// fields are snapshotted while the caller-owned MetricView is valid. tags is a
// read-only view whose backing storage is guaranteed by the MetricView contract
// to remain valid after ObserveMetric returns.
type metricHandoff struct {
	name       string
	value      float64
	metricType metrics.MetricType
	host       string
	tags       tagset.CompositeTags
	timestamp  int64
	contextKey uint64
	seriesKey  uint64
}

func newMetricHandoff(sample observerdef.MetricView, name, host string, resolvedTags tagset.CompositeTags, hasTags bool, contextKey, seriesKey uint64) metricHandoff {
	timestamp := sample.GetTimestampUnix()
	if timestamp == 0 {
		timestamp = time.Now().Unix()
	}
	if !hasTags {
		resolvedTags = sample.GetTags()
	}
	return metricHandoff{
		name:       name,
		value:      sample.GetValue(),
		metricType: sample.GetMetricType(),
		host:       host,
		tags:       resolvedTags,
		timestamp:  timestamp,
		contextKey: contextKey,
		seriesKey:  seriesKey,
	}
}

// metricObs contains copied metric data and implements observerdef.MetricView.
type metricObs struct {
	name       string
	value      float64
	metricType metrics.MetricType
	host       string
	tags       tagset.CompositeTags
	timestamp  int64
	storageKey uint64
}

// Ensure metricObs implements observerdef.MetricView
var _ observerdef.MetricView = (*metricObs)(nil)

func (m *metricObs) GetName() string {
	return m.name
}

func (m *metricObs) GetValue() float64 {
	return m.value
}

func (m *metricObs) GetTags() tagset.CompositeTags {
	return m.tags
}

func (m *metricObs) GetHost() string { return m.host }

func (m *metricObs) GetTimestampUnix() int64 { return m.timestamp }

// Observer does not store samplerate; just return 1.0
func (m *metricObs) GetSampleRate() float64 {
	return 1.0
}

func (m *metricObs) GetMetricType() metrics.MetricType { return m.metricType }

// logObs contains copied log data and implements observerdef.LogView.
type logObs struct {
	source        string
	service       string
	logSource     string
	content       string
	status        string
	tags          []string
	hostname      string
	timestampMs   int64
	admissionTime time.Time
}

// Ensure logObs implements observerdef.LogView
var _ observerdef.LogView = (*logObs)(nil)

func (l *logObs) GetSource() string {
	return l.source
}

func (l *logObs) GetService() string {
	return l.service
}

func (l *logObs) GetContent() string {
	return l.content
}

func (l *logObs) GetStatus() string {
	return l.status
}

func (l *logObs) Tags() []string {
	return l.tags
}

func (l *logObs) GetHostname() string {
	return l.hostname
}

// GetTimestampUnixMilli implements observerdef.LogView.
func (l *logObs) GetTimestampUnixMilli() int64 {
	return l.timestampMs
}

// logSourceRateState holds min_severity and per-priority rate windows for one
// log source category ("internal", "kubelet", or "containers").
type logSourceRateState struct {
	minBucket     logsfilter.PriorityBucket
	maxRateHigh   float64
	maxRateMedium float64
	maxRateLow    float64
	highW         logsfilter.RateWindow
	mediumW       logsfilter.RateWindow
	lowW          logsfilter.RateWindow
}

func newLogSourceRateState(minSeverity string, maxRateHigh, maxRateMedium, maxRateLow float64) logSourceRateState {
	return logSourceRateState{
		minBucket:     logsfilter.MinBucketForSeverity(minSeverity),
		maxRateHigh:   maxRateHigh,
		maxRateMedium: maxRateMedium,
		maxRateLow:    maxRateLow,
	}
}

func (s *logSourceRateState) allowAt(bucket logsfilter.PriorityBucket, now time.Time) (bool, string) {
	tier := logsfilter.RateTierForBucket(bucket)
	var allowed bool
	switch tier {
	case "high":
		allowed = s.highW.AllowAt(s.maxRateHigh, now)
	case "medium":
		allowed = s.mediumW.AllowAt(s.maxRateMedium, now)
	default:
		allowed = s.lowW.AllowAt(s.maxRateLow, now)
	}
	if allowed {
		return true, ""
	}
	return false, tier
}

// logAdmissionFilter holds the log service filter, compiled processing rules,
// and per-source rate limiters. Producers run service filtering, mayAllowSource,
// and minBucketForSource before enqueueing; the observer dispatch goroutine
// runs admit before recording and analysis.
type logAdmissionFilter struct {
	rules         *logsfilter.Rules
	serviceFilter atomic.Pointer[servicefilter.Filter]
	// Pad to a separate 64-byte cache line to avoid false sharing with rate limiter writes.
	_          [64]byte
	internal   logSourceRateState
	kubelet    logSourceRateState
	containers logSourceRateState
	// admitDeclaredErrors admits logs whose transport status is below a source's
	// minimum when the application itself declares ERROR or higher. Container
	// stdout is transported as info, so error-count extraction would otherwise
	// never see application errors written there. Set before handles are created.
	admitDeclaredErrors bool
}

func loadLogAdmissionFilter(cfg config.Component, logsEnabled, agentLogsEnabled bool) *logAdmissionFilter {
	const logsProcessingRulesKey = "anomaly_detection.logs.processing_rules"
	logsRules, err := logsfilter.LoadRules(cfg, logsProcessingRulesKey)
	if err != nil {
		logging.Warnf("%s: invalid rules, proceeding without log filtering: %v", logsProcessingRulesKey, err)
		logsRules = &logsfilter.Rules{}
	}

	internalMin := cfg.GetString("anomaly_detection.logs.internal.min_severity")
	internalHigh := cfg.GetFloat64("anomaly_detection.logs.internal.max_rate_high_priority")
	internalMedium := cfg.GetFloat64("anomaly_detection.logs.internal.max_rate_medium_priority")
	internalLow := cfg.GetFloat64("anomaly_detection.logs.internal.max_rate_low_priority")

	kubeletMin := cfg.GetString("anomaly_detection.logs.kubelet.min_severity")
	kubeletHigh := cfg.GetFloat64("anomaly_detection.logs.kubelet.max_rate_high_priority")
	kubeletMedium := cfg.GetFloat64("anomaly_detection.logs.kubelet.max_rate_medium_priority")
	kubeletLow := cfg.GetFloat64("anomaly_detection.logs.kubelet.max_rate_low_priority")

	containersMin := cfg.GetString("anomaly_detection.logs.containers.min_severity")
	containersHigh := cfg.GetFloat64("anomaly_detection.logs.containers.max_rate_high_priority")
	containersMedium := cfg.GetFloat64("anomaly_detection.logs.containers.max_rate_medium_priority")
	containersLow := cfg.GetFloat64("anomaly_detection.logs.containers.max_rate_low_priority")

	if logsEnabled {
		logsfilter.WarnRateLimitDiscrepancies("anomaly_detection.logs.kubelet", kubeletLow, kubeletMedium, kubeletHigh)
		logsfilter.WarnRateLimitDiscrepancies("anomaly_detection.logs.containers", containersLow, containersMedium, containersHigh)
		logsfilter.WarnInvalidMinSeverity("anomaly_detection.logs.kubelet.min_severity", kubeletMin)
		logsfilter.WarnInvalidMinSeverity("anomaly_detection.logs.containers.min_severity", containersMin)
		if agentLogsEnabled {
			logsfilter.WarnInvalidMinSeverity("anomaly_detection.logs.internal.min_severity", internalMin)
			logsfilter.WarnRateLimitDiscrepancies("anomaly_detection.logs.internal", internalLow, internalMedium, internalHigh)
		}
	}

	return &logAdmissionFilter{
		rules:      logsRules,
		internal:   newLogSourceRateState(internalMin, internalHigh, internalMedium, internalLow),
		kubelet:    newLogSourceRateState(kubeletMin, kubeletHigh, kubeletMedium, kubeletLow),
		containers: newLogSourceRateState(containersMin, containersHigh, containersMedium, containersLow),
	}
}

func (f *logAdmissionFilter) mayAllowSource(source string) bool {
	if f == nil {
		return true
	}
	return f.rules.MayAllowSource(source)
}

// setServiceFilter atomically updates the log service filter.
func (f *logAdmissionFilter) setServiceFilter(filter *servicefilter.Filter) {
	if f == nil {
		return
	}
	f.serviceFilter.Store(filter)
}

// activeServiceFilter returns the active log service filter, or nil if unset.
func (f *logAdmissionFilter) activeServiceFilter() *servicefilter.Filter {
	if f == nil {
		return nil
	}
	return f.serviceFilter.Load()
}

// allowsLogView reports whether msg is permitted by the active log service filter.
func (f *logAdmissionFilter) allowsLogView(msg observerdef.LogView) bool {
	filter := f.activeServiceFilter()
	if filter == nil {
		return true
	}
	if filter.BlocksAll() {
		return false
	}
	if service := msg.GetService(); service != "" {
		return filter.AllowsService(service)
	}
	return filter.AllowsTags(msg.Tags())
}

func (f *logAdmissionFilter) minBucketForSource(logSource string) logsfilter.PriorityBucket {
	if f == nil {
		return logsfilter.TracePriority - 1
	}
	switch logSource {
	case "internal":
		return f.internal.minBucket
	case "kubelet":
		return f.kubelet.minBucket
	default:
		return f.containers.minBucket
	}
}

func (f *logAdmissionFilter) admit(l *logObs) (bool, string) {
	if f == nil {
		return true, ""
	}
	if !f.rules.IsAllowed(l.source, l.tags) {
		return false, "filtered"
	}
	bucket := logsfilter.BucketForStatus(l.status)
	switch l.logSource {
	case "internal":
		return f.internal.allowAt(bucket, l.admissionTime)
	case "kubelet":
		return f.kubelet.allowAt(bucket, l.admissionTime)
	default:
		return f.containers.allowAt(bucket, l.admissionTime)
	}
}

// settingsFromAgentConfig reads component configuration from the agent config
// system (datadog.yaml). Keys follow the pattern:
//
//	anomaly_detection.detectors.<name>.enabled        (bool)
//	anomaly_detection.detectors.<name>.<field>        (type-specific)
//
// Keys are declared in pkg/config/schema/yaml/. Component-specific fields
// are populated by each catalog entry's readConfig callback.
func settingsFromAgentConfig(catalog *componentCatalog, cfg config.Component) (ComponentSettings, error) {
	var settings ComponentSettings
	if cfg == nil {
		return settings, nil
	}
	settings.UseMetricPipeline = true
	if cfg.IsConfigured("anomaly_detection.metric_pipeline.enabled") && !cfg.GetBool("anomaly_detection.metric_pipeline.enabled") {
		logging.Warnf("anomaly_detection.metric_pipeline.enabled=false is deprecated and ignored; the metric pipeline is always used")
	}
	for _, legacyDetector := range []string{"bocpd", "scanmw", "scanwelch", "holt_residual", "tukey_biweight"} {
		key := "anomaly_detection.detectors." + legacyDetector
		if cfg.HasSection(key) {
			logging.Warnf("%s is deprecated and ignored; configure anomaly_detection.metric_pipeline instead", key)
		}
	}
	stableConfig, err := readStablePipelineConfig(cfg)
	if err != nil {
		logging.Warnf("invalid anomaly_detection.metric_pipeline.stable config, falling back to default ScanMW detector: %v", err)
		stableConfig = nil
	}
	settings.StablePipeline = stableConfig
	linearConfig, err := readLinearPipelineConfig(cfg)
	if err != nil {
		logging.Warnf("invalid anomaly_detection.metric_pipeline.linear config, falling back to default slope ScanMW detector: %v", err)
		fallback := DefaultLinearPipelineConfig()
		if cfg.IsConfigured("anomaly_detection.metric_pipeline.linear.enabled") {
			fallback.Enabled = cfg.GetBool("anomaly_detection.metric_pipeline.linear.enabled")
		}
		linearConfig = &fallback
	}
	settings.LinearPipeline = linearConfig
	settings.KindMatcher = readKindMatcherConfig(cfg)
	if cfg.IsConfigured("anomaly_detection.metric_pipeline.anomaly_cutoff") {
		cutoff := cfg.GetBool("anomaly_detection.metric_pipeline.anomaly_cutoff")
		settings.MetricPipelineAnomalyCutoff = &cutoff
	}
	settings.Enabled = make(map[string]bool, len(catalog.entries))
	for _, entry := range catalog.Entries() {
		// The anomaly_scorer has its own dedicated config prefix outside detectors.*.
		if entry.name == "anomaly_scorer" {
			continue
		}
		prefix := "anomaly_detection.detectors." + entry.name + "."
		if cfg.IsConfigured(prefix + "enabled") {
			settings.Enabled[entry.name] = cfg.GetBool(prefix + "enabled")
		}
		if entry.readConfig != nil {
			if settings.configs == nil {
				settings.configs = make(map[string]any)
			}
			settings.configs[entry.name] = entry.readConfig(cfg, prefix)
		}
	}

	// Dedicated scorer read path under anomaly_detection.anomaly_scorer.*
	const scorerPrefix = "anomaly_detection.anomaly_scorer."
	if anomalydetectionconfig.ScorerRequired(cfg) {
		settings.Enabled["anomaly_scorer"] = true
		if settings.configs == nil {
			settings.configs = make(map[string]any)
		}
		scorerCfg := readAnomalyScorerConfig(cfg, scorerPrefix)
		if anomalydetectionconfig.AnomalyScorerDryRunEnabled(cfg) {
			scorerCfg.CorrelationEvents = false
		}
		settings.configs["anomaly_scorer"] = scorerCfg
	}

	settings.Baseline = DefaultBaselineConfig()
	const basePrefix = "anomaly_detection.baseline_analysis."
	if cfg.IsConfigured(basePrefix + "enabled") {
		settings.Baseline.Enabled = cfg.GetBool(basePrefix + "enabled")
	}
	if cfg.IsConfigured(basePrefix + "mute_noisy_metrics") {
		settings.Baseline.MuteNoisyMetrics = cfg.GetBool(basePrefix + "mute_noisy_metrics")
	}
	if cfg.IsConfigured(basePrefix + "duration") {
		settings.Baseline.DurationSec = int64(cfg.GetDuration(basePrefix + "duration").Seconds())
	}
	if cfg.IsConfigured(basePrefix + "verbose") {
		settings.Baseline.Verbose = cfg.GetBool(basePrefix + "verbose")
	}

	return settings, nil
}

// readStablePipelineConfig reads the metric pipeline stable detector configuration.
func readStablePipelineConfig(cfg config.Component) (*StablePipelineConfig, error) {
	const stablePrefix = "anomaly_detection.metric_pipeline.stable"
	prefix := stablePrefix + "."
	if !cfg.HasSection(stablePrefix) {
		return nil, nil
	}

	stable := DefaultStablePipelineConfig()
	if cfg.IsConfigured(prefix + "min_relative_change") {
		stable.MinRelativeChange = cfg.GetFloat64(prefix + "min_relative_change")
	}

	detectorNames := map[string]struct{}{
		"scanmw":    {},
		"scanwelch": {},
		"bocpd":     {},
	}
	for key := range cfg.GetStringMap(stablePrefix) {
		if key != "min_relative_change" {
			if _, known := detectorNames[key]; !known {
				return nil, fmt.Errorf("unknown stable pipeline detector %q", key)
			}
		}
	}

	selected := 0
	if cfg.HasSection(prefix + "scanmw") {
		if err := validateStableDetectorBlock(cfg, stablePrefix+".scanmw", "min_points", "max_points", "min_segment"); err != nil {
			return nil, err
		}
		minSeg := cfg.GetInt(prefix + "scanmw.min_segment")
		if cfg.IsConfigured(prefix+"scanmw.min_segment") && minSeg <= 0 {
			defaults := DefaultScanMWConfig()
			logging.Warnf("anomaly_detection.metric_pipeline.stable.scanmw.min_segment=%d must be > 0; using %d", minSeg, defaults.MinSegment)
			minSeg = defaults.MinSegment
		}
		stable.ScanMW = &StableScanMWConfig{
			MinPoints:  cfg.GetInt(prefix + "scanmw.min_points"),
			MaxPoints:  cfg.GetInt(prefix + "scanmw.max_points"),
			MinSegment: minSeg,
		}
		selected++
	}
	if cfg.HasSection(prefix + "scanwelch") {
		if err := validateStableDetectorBlock(cfg, stablePrefix+".scanwelch", "min_points", "max_points", "min_segment"); err != nil {
			return nil, err
		}
		minSeg := cfg.GetInt(prefix + "scanwelch.min_segment")
		if cfg.IsConfigured(prefix+"scanwelch.min_segment") && minSeg <= 0 {
			defaults := DefaultScanWelchConfig()
			logging.Warnf("anomaly_detection.metric_pipeline.stable.scanwelch.min_segment=%d must be > 0; using %d", minSeg, defaults.MinSegment)
			minSeg = defaults.MinSegment
		}
		stable.ScanWelch = &StableScanWelchConfig{
			MinPoints:  cfg.GetInt(prefix + "scanwelch.min_points"),
			MaxPoints:  cfg.GetInt(prefix + "scanwelch.max_points"),
			MinSegment: minSeg,
		}
		selected++
	}
	if cfg.HasSection(prefix + "bocpd") {
		if err := validateStableDetectorBlock(cfg, stablePrefix+".bocpd", "warmup_points", "max_run_length"); err != nil {
			return nil, err
		}
		stable.BOCPD = &StableBOCPDConfig{
			WarmupPoints: cfg.GetInt(prefix + "bocpd.warmup_points"),
			MaxRunLength: cfg.GetInt(prefix + "bocpd.max_run_length"),
		}
		selected++
	}
	if selected > 1 {
		return nil, errors.New("stable pipeline accepts at most one detector block")
	}
	return &stable, nil
}

// validateStableDetectorBlock rejects unknown fields in a stable detector block.
func validateStableDetectorBlock(cfg config.Component, prefix string, allowedKeys ...string) error {
	allowed := make(map[string]struct{}, len(allowedKeys))
	for _, key := range allowedKeys {
		allowed[key] = struct{}{}
	}
	for key := range cfg.GetStringMap(prefix) {
		if _, ok := allowed[key]; !ok {
			return fmt.Errorf("unknown stable detector setting %q", key)
		}
	}
	return nil
}

// readLinearPipelineConfig reads the metric pipeline linear detector configuration.
func readLinearPipelineConfig(cfg config.Component) (*LinearPipelineConfig, error) {
	const linearPrefix = "anomaly_detection.metric_pipeline.linear"
	prefix := linearPrefix + "."
	if !cfg.HasSection(linearPrefix) {
		return nil, nil
	}

	linear := DefaultLinearPipelineConfig()
	allowedTop := map[string]struct{}{
		"enabled":             {},
		"min_relative_change": {},
		"scanmw":              {},
		"holt_residual":       {},
	}
	for key := range cfg.GetStringMap(linearPrefix) {
		if _, known := allowedTop[key]; !known {
			return nil, fmt.Errorf("unknown linear pipeline setting %q", key)
		}
	}
	if cfg.IsConfigured(prefix + "enabled") {
		linear.Enabled = cfg.GetBool(prefix + "enabled")
	}
	if cfg.IsConfigured(prefix + "min_relative_change") {
		linear.MinRelativeChange = cfg.GetFloat64(prefix + "min_relative_change")
	}

	if cfg.HasSection(prefix + "scanmw") {
		scanPrefix := linearPrefix + ".scanmw"
		allowedScan := map[string]struct{}{
			"min_points":  {},
			"max_points":  {},
			"min_segment": {},
		}
		for key := range cfg.GetStringMap(scanPrefix) {
			if _, ok := allowedScan[key]; !ok {
				return nil, fmt.Errorf("unknown linear detector setting %q", key)
			}
		}
		sPrefix := scanPrefix + "."
		scanmw := &LinearScanMWConfig{}
		if cfg.IsConfigured(sPrefix + "min_points") {
			v := cfg.GetInt(sPrefix + "min_points")
			if v <= 0 {
				return nil, fmt.Errorf("linear scanmw min_points must be > 0, got %d", v)
			}
			scanmw.MinPoints = v
		}
		if cfg.IsConfigured(sPrefix + "max_points") {
			v := cfg.GetInt(sPrefix + "max_points")
			if v <= 0 {
				return nil, fmt.Errorf("linear scanmw max_points must be > 0, got %d", v)
			}
			scanmw.MaxPoints = v
		}
		if cfg.IsConfigured(sPrefix + "min_segment") {
			v := cfg.GetInt(sPrefix + "min_segment")
			if v <= 0 {
				return nil, fmt.Errorf("linear scanmw min_segment must be > 0, got %d", v)
			}
			scanmw.MinSegment = v
		}
		linear.ScanMW = scanmw
	}

	if cfg.HasSection(prefix + "holt_residual") {
		holtPrefix := linearPrefix + ".holt_residual"
		allowedHolt := map[string]struct{}{
			"warmup_points":   {},
			"residual_window": {},
		}
		for key := range cfg.GetStringMap(holtPrefix) {
			if _, ok := allowedHolt[key]; !ok {
				return nil, fmt.Errorf("unknown linear detector setting %q", key)
			}
		}
		hPrefix := holtPrefix + "."
		holt := &LinearHoltResidualConfig{}
		if cfg.IsConfigured(hPrefix + "warmup_points") {
			v := cfg.GetInt(hPrefix + "warmup_points")
			if v <= 0 {
				return nil, fmt.Errorf("linear holt_residual warmup_points must be > 0, got %d", v)
			}
			holt.WarmupPoints = v
		}
		if cfg.IsConfigured(hPrefix + "residual_window") {
			v := cfg.GetInt(hPrefix + "residual_window")
			if v <= 0 {
				return nil, fmt.Errorf("linear holt_residual residual_window must be > 0, got %d", v)
			}
			holt.ResidualWindow = v
		}
		linear.HoltResidual = holt
	}

	if err := validateLinearPipelineConfig(linear); err != nil {
		return nil, err
	}
	return &linear, nil
}

// readKindMatcherConfig reads the metric pipeline kind matcher configuration.
func readKindMatcherConfig(cfg config.Component) *observerdef.MetricKindMatcherConfig {
	const matcherPrefix = "anomaly_detection.metric_pipeline.kind_matcher"
	prefix := matcherPrefix + "."
	if !cfg.HasSection(matcherPrefix) {
		return nil
	}

	matcher := DefaultMetricKindMatcherConfig()
	if cfg.IsConfigured(prefix + "min_points") {
		matcher.MinPoints = cfg.GetInt(prefix + "min_points")
	}
	if cfg.IsConfigured(prefix + "max_points") {
		matcher.MaxPoints = cfg.GetInt(prefix + "max_points")
	}
	if cfg.IsConfigured(prefix + "transition_confirmations") {
		matcher.TransitionConfirmations = cfg.GetInt(prefix + "transition_confirmations")
	}
	if matcher.MinPoints <= 0 {
		defaults := DefaultMetricKindMatcherConfig()
		logging.Warnf("%s.min_points=%d must be > 0; using %d", prefix, matcher.MinPoints, defaults.MinPoints)
		matcher.MinPoints = defaults.MinPoints
	}
	if matcher.MaxPoints < matcher.MinPoints {
		logging.Warnf("%s.max_points=%d is below min_points=%d; using %d", prefix, matcher.MaxPoints, matcher.MinPoints, matcher.MinPoints)
		matcher.MaxPoints = matcher.MinPoints
	}
	return &matcher
}

func logCountBucketConfigFromAgent(cfg config.Component) LogCountBucketConfig {
	config := DefaultLogCountBucketConfig()
	if cfg == nil {
		return config
	}
	config.Enabled = cfg.GetBool("anomaly_detection.logs.time_buckets.enabled")
	if width := cfg.GetDuration("anomaly_detection.logs.time_buckets.bucket_width"); width > 0 {
		config.BucketSeconds = int64(width.Seconds())
	} else if config.Enabled {
		logging.Warnf("anomaly_detection.logs.time_buckets.bucket_width must be > 0, got %s; using 5s", width)
	}
	if ttl := cfg.GetDuration("anomaly_detection.logs.time_buckets.idle_ttl"); ttl >= 0 {
		config.IdleTTLSeconds = int64(ttl.Seconds())
	} else if config.Enabled {
		logging.Warnf("anomaly_detection.logs.time_buckets.idle_ttl must be >= 0, got %s; using 5m", ttl)
	}
	if retention := cfg.GetDuration("anomaly_detection.logs.time_buckets.retention"); retention >= 0 {
		config.RetentionSeconds = int64(retention.Seconds())
	} else if config.Enabled {
		logging.Warnf("anomaly_detection.logs.time_buckets.retention must be >= 0, got %s; using 10m", retention)
	}
	return config
}

// disabledObserver is the zero-overhead stub returned when config is absent.
// It allocates nothing and starts no goroutines.
type disabledObserver struct{}

func (*disabledObserver) GetHandle(_ string) observerdef.Handle { return &noopObserveHandle{} }
func (*disabledObserver) DumpMetrics(_ string) error            { return nil }

func (*disabledObserver) SubscribeSeverityEvents(_ severityeventsdef.SeverityEventsConfiguration, _ severityeventsdef.SeverityEventListener) (severityeventsdef.SeverityEventsSubscription, error) {
	return severityeventsdef.SeverityEventsSubscription{}, errors.New("no active anomaly scorer")
}

func (*disabledObserver) SubscribeSeverityEventsReader(_ severityeventsdef.SeverityEventsConfiguration) (severityeventsdef.SeverityEventsReaderSubscription, error) {
	return severityeventsdef.SeverityEventsReaderSubscription{}, errors.New("no active anomaly scorer")
}

func (*disabledObserver) SubscribeScopedSeverityEvents(_ severityeventsdef.SeverityEventsConfiguration, _ severityeventsdef.ScopedSeverityEventListener) (severityeventsdef.ScopedSeverityEventsSubscription, error) {
	return severityeventsdef.ScopedSeverityEventsSubscription{}, errors.New("no active scoped anomaly scorer")
}

func (*disabledObserver) WatchScope(_ severityeventsdef.ScopeKey) {}

func (*disabledObserver) UnwatchScope(_ severityeventsdef.ScopeKey) {}

// NewComponent creates an observer.Component.
func NewComponent(deps Requires) (Provides, error) {
	cfg := deps.Config
	if cfg == nil {
		return Provides{Comp: &disabledObserver{}}, nil
	}
	// Off-by-default fast path: when neither analysis nor recording is active the
	// live observer noops every handle (see handleFunc below) and installs no log
	// tap, so skip building the catalog, engine, storage, 1000-cap channels, and
	// dispatch goroutine — return the zero-allocation stub instead. The predicate
	// mirrors the observerRequired/recorderEnabled gates used further down.
	if !anomalydetectionconfig.ObserverRequired(cfg) {
		if _, recorderEnabled := deps.Recorder.Get(); !recorderEnabled {
			return Provides{Comp: &disabledObserver{}}, nil
		}
	}

	catalog := defaultCatalog()
	settings, err := settingsFromAgentConfig(catalog, cfg)
	if err != nil {
		return Provides{}, err
	}
	detectors, correlators, rawScorer, extractors, components, err := catalog.Instantiate(settings)
	if err != nil {
		return Provides{}, err
	}

	storageCfg := storageConfigFromAgentConfig(cfg, detectors)

	baseServiceConfig := servicefilter.LoadConfig(cfg)
	serviceFilter := baseServiceConfig.BuildFilter(nil)

	compiledMetricFilter, err := loadMetricFilterWithServiceFilter(cfg, serviceFilter)
	if err != nil {
		return Provides{}, err
	}

	obsTelemetry := newObserverTelemetry(deps.Telemetry)

	// Upgrade the raw scorer (no telemetry) to one with gauges. The catalog
	// returns a plain *anomalyScorer; here we reconstruct it with the watcher
	// enabled so the live observer gets full telemetry. Replay enables the same
	// watcher with nil gauges when settings are reset below.
	var scorer *anomalyScorer
	var scopedScorer *scopedAnomalyScorer
	if rawScorer != nil {
		scorer = newAnomalyScorerWithTelemetry(rawScorer.config, obsTelemetry.scorerGauges)
		logging.Infof("anomaly scorer registered (logs=%v, correlation_events=%v, cooldown=%ds)",
			scorer.config.Logs, scorer.config.CorrelationEvents, scorer.config.CooldownSecs)
		optInOnly := anomalydetectionconfig.SmartSeverityProfilesOptInOnly(cfg)
		if optInOnly || anomalydetectionconfig.AnomalyScorerScopedEnabled(cfg) {
			scopedCfg, perServiceTelemetry := readScopedAnomalyScorerConfig(cfg, scopedScorerConfigPrefix, rawScorer.config)
			scopedCfg.OnScopeEvicted = obsTelemetry.recordScopedScorerEvicted
			scopedCfg.FilterWatchedScopes = optInOnly
			if perServiceTelemetry {
				scopedCfg.Gauges = obsTelemetry.scopedScorerGauges
			}
			scopedScorer = newScopedAnomalyScorer(scopedCfg)
			logging.Infof("scoped anomaly scorer registered (max_scopes=%d, idle_eviction_ttl=%ds, per_service_telemetry=%v, host_scoring_enabled=%v, workload_scoring_enabled=%v)",
				scopedCfg.MaxScopes, scopedCfg.IdleEvictionSec, perServiceTelemetry, scopedCfg.HostScoringEnabled, scopedCfg.WorkloadScoringEnabled)
		}
	}

	eng, err := newEngine(engineConfig{
		storage:         newTimeSeriesStorageWith(storageCfg),
		extractors:      extractors,
		detectors:       detectors,
		correlators:     correlators,
		metricFilter:    compiledMetricFilter,
		scorer:          scorer,
		scopedScorer:    scopedScorer,
		scheduler:       &currentBehaviorPolicy{},
		baseline:        settings.Baseline,
		logCountBuckets: logCountBucketConfigFromAgent(cfg),
	})
	if err != nil {
		return Provides{}, err
	}

	eng.onStorageSeriesEvicted = obsTelemetry.recordStorageSeriesEvicted
	eng.onStorageCapacityHit = obsTelemetry.recordStorageCapacityHit
	eng.onErrorCountCapacityHit = obsTelemetry.recordErrorCountCapacityHit
	eng.onAnomalyDedupEvicted = obsTelemetry.recordAnomalyDedupEvicted
	eng.onAdvanceSkipped = obsTelemetry.recordAdvanceSkipped
	for _, extractor := range extractors {
		if sinkAware, ok := extractor.(interface{ SetObserverTelemetry(*observerTelemetry) }); ok {
			sinkAware.SetObserverTelemetry(obsTelemetry)
		}
	}

	// Wire each injected reporter into its own reporterEventSink subscription.
	// StorageConsumer reporters receive engine storage for windowed log-rate annotations.
	for _, r := range deps.Reporters {
		if sc, ok := r.(reporterdef.StorageConsumer); ok {
			sc.SetStorage(eng.Storage())
		}
		eng.Subscribe(&reporterEventSink{
			reporters: []reporterdef.Reporter{r},
			state:     eng.StateView(),
		})
	}

	logsEnabled := !cfg.IsConfigured("anomaly_detection.logs.enabled") || cfg.GetBool("anomaly_detection.logs.enabled")
	agentLogsEnabled := !cfg.IsConfigured("anomaly_detection.logs.internal.enabled") || cfg.GetBool("anomaly_detection.logs.internal.enabled")
	observerRequired := anomalydetectionconfig.ObserverRequired(cfg)
	recorder, recorderEnabled := deps.Recorder.Get()
	recordingOnly := recorderEnabled && anomalydetectionconfig.RecordingOnly(cfg)
	logFilter := loadLogAdmissionFilter(cfg, (observerRequired || recorderEnabled) && logsEnabled, agentLogsEnabled)
	logFilter.admitDeclaredErrors = hasLogErrorCountExtractor(extractors)
	logFilter.setServiceFilter(serviceFilter)

	obs := &observerImpl{
		engine:               eng,
		catalog:              catalog,
		componentConfigs:     snapshotComponentConfigs(components),
		metricsCh:            make(chan observation, 1000),
		logsCh:               make(chan observation, 1000),
		telemetry:            obsTelemetry,
		ingestMetricsEnabled: !cfg.IsConfigured("anomaly_detection.metrics.enabled") || cfg.GetBool("anomaly_detection.metrics.enabled"),
		metricFilter:         compiledMetricFilter,
		logFilter:            logFilter,
		recorder:             recorder,
		skipAnalysis:         !observerRequired || recordingOnly,
	}

	// When baseline muting is enabled, subscribe a sink that publishes the mute
	// hash set to the shared filter on window end. Handles on all goroutines share
	// the same *metricsFilterRules pointer, so the atomic Store is visible to all.
	if settings.Baseline.Enabled && settings.Baseline.MuteNoisyMetrics {
		eng.Subscribe(&baselineEventSink{filter: compiledMetricFilter})
	}

	if !obs.ingestMetricsEnabled {
		logging.Warn("anomaly_detection.metrics.enabled=false: externally-ingested metrics will be dropped at the handle factory")
	}

	// Set up handle function based on recording and analysis configuration.
	// A configured recorder wraps handles. Recording-only mode bypasses analysis
	// while keeping the recorder in the observation path.
	if observerRequired || recorderEnabled {
		obsTelemetry.initLogsInFlight()
	}
	if observerRequired {
		obsTelemetry.setSeriesCount(0)
	}

	obs.handleFunc = obs.noopHandle
	if !obs.skipAnalysis {
		obs.handleFunc = obs.innerHandle
	}

	if recorderEnabled {
		obs.handleFunc = recorder.GetHandle(obs.handleFunc)

		// Record detect digests and advance log alongside observations for parity debugging.
		parquetDir := cfg.GetString("anomaly_detection.recording.output_dir")
		if parquetDir != "" {
			digestPath := filepath.Join(parquetDir, detectDigestFileName)
			cleanup, err := enableDetectDigestRecordingToFile(eng, digestPath)
			if err != nil {
				logging.Warnf("detect digest recording disabled: %v", err)
			} else {
				obs.digestCleanup = cleanup
			}

			advPath := filepath.Join(parquetDir, advanceLogFileName)
			advRec, err := newAdvanceLogRecorder(advPath)
			if err != nil {
				logging.Warnf("advance log recording disabled: %v", err)
			} else {
				eng.onAdvance = advRec.record
				obs.advanceLogCleanup = func() {
					eng.onAdvance = nil
					_ = advRec.close()
				}
			}
		}
	}

	go obs.run()

	if deps.Lifecycle != nil {
		deps.Lifecycle.Append(compdef.Hook{
			OnStop: func(ctx context.Context) error {
				return obs.flushCtx(ctx)
			},
		})
	}

	if wmeta, ok := deps.WMeta.Get(); ok && deps.Lifecycle != nil {
		var taggerStore podTaggerStore
		if taggerComp, hasTagger := deps.Tagger.Get(); hasTagger {
			taggerStore = taggerComp
		}
		watcher := newPodServiceWatcher(baseServiceConfig, wmeta, taggerStore, obs.setServiceFilter)
		deps.Lifecycle.Append(compdef.Hook{
			OnStart: func(_ context.Context) error {
				watcher.start(context.Background())
				return nil
			},
			OnStop: func(_ context.Context) error {
				watcher.stop()
				return nil
			},
		})
	}

	// Wire agent-internal logs into the observer via the pkg/util/log tap.
	// anomaly_detection.logs.enabled is the parent gate; without it,
	// internal logs are also disabled. anomaly_detection.logs.internal.enabled
	// defaults to true when unset (explicit false disables it).
	if (observerRequired || recorderEnabled) && logsEnabled && agentLogsEnabled {
		minSeverity := cfg.GetString("anomaly_detection.logs.internal.min_severity")
		agentLogsHandle := obs.GetHandle("agent_logs")
		agentLogTap := installAgentLogTap(agentLogsHandle, minSeverity, func(count uint64) {
			obsTelemetry.recordObservationsDropped("logs", "internal", count)
		})
		agentLogTap.setSuppressed(serviceFilter != nil && !serviceFilter.AllowsUntagged())
		obs.agentLogTap = agentLogTap
		deps.Lifecycle.Append(compdef.Hook{
			OnStop: func(_ context.Context) error {
				agentLogTap.stop()
				return nil
			},
		})
	}

	// Start periodic metric dump if configured
	dumpPath := cfg.GetString("anomaly_detection.debug.dump_path")
	dumpInterval := cfg.GetDuration("anomaly_detection.debug.dump_interval")
	if dumpPath != "" && dumpInterval > 0 {
		go func() {
			ticker := time.NewTicker(dumpInterval)
			defer ticker.Stop()
			for range ticker.C {
				if err := obs.DumpMetrics(dumpPath); err != nil {
					logging.Errorf("dump error: %v", err)
				} else {
					logging.Debugf("dumped metrics to %s", dumpPath)
				}
			}
		}()
	}

	return Provides{Comp: obs}, nil
}

const (
	storagePointInterval = 15 * time.Second
	storageRetentionPad  = 16 * time.Second
)

func storageConfigFromAgentConfig(cfg config.Component, detectors []detectorRegistration) StorageConfig {
	storageCfg := DefaultStorageConfig()
	maxPoints := maxDetectorPoints(detectors)
	requiredRetention := time.Duration(maxPoints)*storagePointInterval + storageRetentionPad
	storageCfg.MaxPointsPerSeries = maxPoints
	storageCfg.PointRetentionSecs = int64(requiredRetention.Seconds())

	if cfg == nil {
		return storageCfg
	}
	if cfg.IsConfigured("anomaly_detection.storage.max_series") {
		configuredMaxSeries := cfg.GetInt("anomaly_detection.storage.max_series")
		if configuredMaxSeries <= 0 {
			logging.Warnf("anomaly_detection.storage.max_series must be > 0, got %d; using default %d", configuredMaxSeries, storageCfg.MaxSeries)
		} else {
			storageCfg.MaxSeries = configuredMaxSeries
		}
	}
	if cfg.IsConfigured("anomaly_detection.storage.eviction_floor_ratio") {
		configuredRatio := cfg.GetFloat64("anomaly_detection.storage.eviction_floor_ratio")
		if math.IsNaN(configuredRatio) || configuredRatio < 0 || configuredRatio >= 1 {
			logging.Warnf("anomaly_detection.storage.eviction_floor_ratio must be >= 0 and < 1, got %g; using default %g", configuredRatio, storageCfg.EvictionFloorRatio)
		} else {
			storageCfg.EvictionFloorRatio = configuredRatio
		}
	}
	if cfg.IsConfigured("anomaly_detection.storage.point_retention") {
		configuredRetention := cfg.GetDuration("anomaly_detection.storage.point_retention")
		switch {
		case configuredRetention == 0:
			// Keep the detector-derived retention.
		case configuredRetention < 0:
			logging.Warnf("anomaly_detection.storage.point_retention must be >= 0, got %s; using %s derived from enabled detector windows", configuredRetention, requiredRetention)
		case configuredRetention < requiredRetention:
			logging.Warnf("anomaly_detection.storage.point_retention=%s is below the %s required by enabled detector windows; using %s", configuredRetention, requiredRetention, requiredRetention)
		default:
			storageCfg.PointRetentionSecs = int64(configuredRetention.Seconds())
		}
	}
	if cfg.IsConfigured("anomaly_detection.storage.inactive_series_ttl") {
		d := cfg.GetDuration("anomaly_detection.storage.inactive_series_ttl")
		if d < 0 {
			logging.Warnf("anomaly_detection.storage.inactive_series_ttl must be >= 0, got %s — using default", d)
		} else {
			storageCfg.InactiveSeriesTTLSeconds = int64(d.Seconds())
		}
	}
	if cfg.IsConfigured("anomaly_detection.storage.inactive_series_check_interval") {
		d := cfg.GetDuration("anomaly_detection.storage.inactive_series_check_interval")
		if d < 0 {
			logging.Warnf("anomaly_detection.storage.inactive_series_check_interval must be >= 0, got %s — using default", d)
		} else {
			storageCfg.InactiveSeriesCheckIntervalSeconds = int64(d.Seconds())
		}
	}
	return storageCfg
}

func maxDetectorPoints(detectors []detectorRegistration) int {
	var maxPoints int
	for _, registration := range detectors {
		detector := registration.detector
		if requirement, ok := detector.(observerdef.DetectorPointWindowRequirement); ok {
			maxPoints = max(maxPoints, requirement.DetectorPointWindow().MaxPoints)
		}
	}
	return maxPoints
}

// observerImpl is the implementation of the observer component.
// It is a thin driver around the engine, which holds storage, extractors,
// detectors, correlators, and raw anomaly tracking.
type observerImpl struct {
	engine     *engine
	catalog    *componentCatalog
	metricsCh  chan observation
	logsCh     chan observation
	handleFunc observerdef.HandleFunc // Handle factory (may wrap with recorder middleware)

	telemetry         *observerTelemetry
	digestCleanup     func() // flushes detect digest recording file
	advanceLogCleanup func() // flushes advance log recording file

	// ingestMetricsEnabled gates externally-ingested metrics at the handle
	// factory. When false, handles return a metricDropHandle wrapper that drops
	// ObserveMetric calls. ObserveLog still passes through, and log-derived
	// virtual metrics produced inside the engine by LogMetricsExtractors are
	// unaffected because they bypass the handle.
	ingestMetricsEnabled bool
	metricFilter         *metricsFilterRules
	logFilter            *logAdmissionFilter
	serviceFilterMu      sync.Mutex
	agentLogTap          *agentLogTap
	recorder             recorderdef.Component
	skipAnalysis         bool
	// componentConfigs holds every catalog component's enabled state and
	// resolved config so GetEffectiveConfig can snapshot them lazily without
	// retaining disabled component instances. Protected by replayMu.
	componentConfigs map[string]resolvedComponentConfig

	// replayMu serialises engine access between the run() dispatch loop and
	// the testbench's direct-ingest path (IngestLogForReplay, IngestMetricSync).
	// In production these methods are never called so this mutex is always
	// uncontended. In the testbench it prevents a data race between the
	// agent-internal-log observer (which can post to logsCh while run() is
	// processing) and a concurrent testbench ingest call.
	replayMu sync.Mutex
}

// run is the main dispatch loop, processing all observations sequentially.
func (o *observerImpl) run() {
	// One generator per dispatch goroutine; its scratch space is not thread-safe.
	keyGenerator := NewSliceKeyGenerator()
	// Keep one engine writer while independently buffering each telemetry kind.
	// Nil out closed queues so the other queue can finish draining.
	metricsCh, logsCh := o.metricsCh, o.logsCh
	ticker := time.NewTicker(telemetryFlushInterval)
	defer ticker.Stop()
	o.engine.publishMetricKindTelemetry(o.telemetry)
	defer o.engine.publishMetricKindTelemetry(o.telemetry)
	o.engine.publishScopedScorerTelemetry(o.telemetry)
	defer o.engine.publishScopedScorerTelemetry(o.telemetry)
	for metricsCh != nil || logsCh != nil {
		var obs observation
		var ok bool
		select {
		case obs, ok = <-metricsCh:
			if !ok {
				metricsCh = nil
				continue
			}
		case obs, ok = <-logsCh:
			if !ok {
				logsCh = nil
				continue
			}
		case <-ticker.C:
			o.telemetry.flush()
			o.replayMu.Lock()
			o.telemetry.flushEngine()
			o.replayMu.Unlock()
			o.publishSeriesFreshness()
			o.engine.publishMetricKindTelemetry(o.telemetry)
			o.engine.publishScopedScorerTelemetry(o.telemetry)
			continue
		}
		if obs.flush != nil {
			o.telemetry.flush()
			o.replayMu.Lock()
			o.telemetry.flushEngine()
			o.replayMu.Unlock()
			close(obs.flush)
			continue
		}
		if obs.errorHeartbeat != nil {
			if !o.skipAnalysis {
				o.replayMu.Lock()
				hb := obs.errorHeartbeat
				requests := o.engine.IngestErrorCountHeartbeat(hb.host, hb.service, hb.timestamp)
				for _, req := range requests {
					_ = o.engine.advanceWithReason(req.upToSec, req.reason)
				}
				if len(requests) > 0 {
					o.publishSeriesCount()
				}
				o.replayMu.Unlock()
			}
			continue
		}
		var metric *metricObs
		if obs.hasMetric {
			decision := prepareMetricHandoff(obs.source, obs.metric, o.metricFilter, keyGenerator)
			if decision.metric == nil {
				if o.telemetry != nil && decision.source != "" {
					o.telemetry.recordFilteredMetric(decision.source)
				}
				continue
			}
			obs.source = decision.source
			metric = decision.metric
			if o.telemetry != nil {
				o.telemetry.recordMetricAccepted(decision.source)
			}
		}

		if obs.log != nil {
			logSource := obs.log.logSource
			if logSource == "" {
				logSource = classifyLogSource(obs.source, obs.log.tags)
			}
			admitted, rejectReason := o.logFilter.admit(obs.log)
			if !admitted {
				if o.telemetry != nil {
					if rejectReason == "filtered" {
						o.telemetry.recordFilteredLog()
					} else if rejectReason != "" {
						o.telemetry.recordInputRateLimiterDropped(logSource, rejectReason)
					}
					o.telemetry.decrementLogsInFlight(logSource)
				}
				continue
			}
			if o.telemetry != nil {
				o.telemetry.recordLogAccepted(logSource, len(obs.log.content))
			}
			if o.recorder != nil {
				o.recorder.RecordLog(obs.source, obs.log)
			}
			if o.skipAnalysis {
				if o.telemetry != nil {
					o.telemetry.decrementLogsInFlight(logSource)
				}
				continue
			}
		}

		o.replayMu.Lock()
		var requests []advanceRequest
		if metric != nil {
			requests = o.engine.IngestMetric(obs.source, metric)
		}
		if obs.log != nil {
			logRequests := o.engine.IngestLog(obs.source, obs.log)
			requests = append(requests, logRequests...)
			if o.telemetry != nil {
				logSource := obs.log.logSource
				if logSource == "" {
					logSource = classifyLogSource(obs.source, obs.log.tags)
				}
				o.telemetry.decrementLogsInFlight(logSource)
			}
		}
		for _, req := range requests {
			_ = o.engine.advanceWithReason(req.upToSec, req.reason)
		}
		if len(requests) > 0 {
			o.publishSeriesCount()
		}
		o.replayMu.Unlock()
	}
	o.telemetry.flush()
	o.replayMu.Lock()
	o.telemetry.flushEngine()
	o.replayMu.Unlock()
	o.publishSeriesFreshness()
}

// publishSeriesCount updates the series-count gauge after an analysis advance,
// when any storage capacity eviction triggered by that advance has completed.
func (o *observerImpl) publishSeriesCount() {
	if o.telemetry == nil {
		return
	}
	o.telemetry.setSeriesCount(o.engine.Storage().TotalSeriesCount())
}

// publishSeriesFreshness drains sampled fresh-series counts. Sampling itself
// happens on engine advances; this method is publication-only.
func (o *observerImpl) publishSeriesFreshness() {
	if n := o.engine.pendingFreshSeries.Swap(0); n != 0 && o.telemetry != nil {
		o.telemetry.recordFreshSeries(int(n))
	}
}

// defaultDetectorWindowSec is the default window (in seconds) that limits how
// far back seriesDetectorAdapter reads when running detection. 300s = 5 minutes.
const defaultDetectorWindowSec = 300

// seriesDetectorAdapter wraps a stateless SeriesDetector to implement Detector.
// It runs the wrapped detector on eligible series.
//
// The adapter tracks the visible point count per series so it can skip
// re-running the detector when no new data has arrived. This keeps the
// stateless detector path simple and correct even as storage internals evolve.
type seriesDetectorAdapter struct {
	detector observerdef.SeriesDetector

	// windowSec limits how far back GetSeriesRange reads. 0 means unbounded
	// (read from timestamp 0). A positive value reads [dataTime-windowSec, dataTime],
	// bounding per-call cost to O(windowSec) instead of O(totalPoints).
	windowSec int64

	// Refresh on catalog or filterable metadata changes.
	selection detectorSeriesSelection

	lastVisibleCount map[observerdef.SeriesRef]int
}

func newSeriesDetectorAdapter(detector observerdef.SeriesDetector) *seriesDetectorAdapter {
	return &seriesDetectorAdapter{
		detector:         detector,
		windowSec:        defaultDetectorWindowSec,
		lastVisibleCount: make(map[observerdef.SeriesRef]int),
	}
}

func (a *seriesDetectorAdapter) Name() string {
	return a.detector.Name()
}

func (a *seriesDetectorAdapter) Ready() bool {
	return a.detector.Ready()
}

// Reset clears adapter-local caches and resets the wrapped detector when supported.
func (a *seriesDetectorAdapter) Reset() {
	a.lastVisibleCount = make(map[observerdef.SeriesRef]int)
	a.selection = detectorSeriesSelection{}
	if resetter, ok := a.detector.(interface{ Reset() }); ok {
		resetter.Reset()
	}
}

// RemoveSeries drops adapter-local point-count tracking for the given refs
// and forwards the call to the wrapped detector if it also tracks per-series
// state. Without this hook lastVisibleCount grows with the cumulative number
// of series ever observed even after storage frees them.
//
// Concurrency invariant: this method runs on the single observerImpl.run()
// goroutine that drives every other adapter callback (Detect, Reset). The
// engine's fanOutSeriesRemoval is the only caller. Mutating lastVisibleCount
// and the selection cache without a lock is safe under that invariant only.
func (a *seriesDetectorAdapter) RemoveSeries(refs []observerdef.SeriesRef) {
	if len(refs) == 0 {
		return
	}
	if len(a.lastVisibleCount) > 0 {
		for _, ref := range refs {
			delete(a.lastVisibleCount, ref)
		}
	}
	a.selection = detectorSeriesSelection{}
	if remover, ok := a.detector.(observerdef.SeriesRemover); ok {
		remover.RemoveSeries(refs)
	}
}

func (a *seriesDetectorAdapter) Detect(storage observerdef.StorageReader, dataTime int64, filter observerdef.DetectionFilter) observerdef.DetectionResult {
	a.selection.refresh(storage, filter)

	var allAnomalies []observerdef.Anomaly

	for _, ref := range a.selection.refs {
		visibleCount := storage.PointCountUpTo(ref, dataTime)
		if prev, ok := a.lastVisibleCount[ref]; ok && prev == visibleCount {
			continue
		}
		a.lastVisibleCount[ref] = visibleCount
		start := int64(0)
		if a.windowSec > 0 {
			start = dataTime - a.windowSec
		}
		series := storage.GetSeriesRange(ref, start, dataTime)
		if series == nil || len(series.Points) == 0 {
			continue
		}

		result := a.detector.Detect(*series)
		for j := range result.Anomalies {
			seriesRef := ref
			result.Anomalies[j].Type = observerdef.AnomalyTypeMetric
			result.Anomalies[j].DetectorName = a.detector.Name()
			result.Anomalies[j].Source = observerdef.SeriesDescriptor{
				Namespace: series.Namespace,
				Name:      series.Name,
				Host:      series.Host,
				Tags:      series.Tags,
			}
			result.Anomalies[j].SourceRef = &seriesRef
		}
		allAnomalies = append(allAnomalies, result.Anomalies...)
	}

	return observerdef.DetectionResult{Anomalies: allAnomalies}
}

// RawAnomalies returns replay/debug history when anomaly history is enabled.
// Live production mode returns an empty slice.
func (o *observerImpl) RawAnomalies() []observerdef.Anomaly {
	return o.engine.RawAnomalies()
}

// TotalAnomalyCount returns the total number of anomalies ever detected (no cap).
func (o *observerImpl) TotalAnomalyCount() int {
	return o.engine.TotalAnomalyCount()
}

// UniqueAnomalySourceCount returns the number of unique sources that had anomalies.
func (o *observerImpl) UniqueAnomalySourceCount() int {
	return o.engine.UniqueAnomalySourceCount()
}

// GetHandle returns a lightweight handle for a named source.
// If a recorder is configured, the handle will be wrapped to record observations.
func (o *observerImpl) GetHandle(name string) observerdef.Handle {
	logging.Infof("getting handle for %s", name)
	return o.handleFunc(name)
}

// setServiceFilter updates the service filter across metric, log, and agent-log paths.
func (o *observerImpl) setServiceFilter(filter *servicefilter.Filter) {
	o.serviceFilterMu.Lock()
	defer o.serviceFilterMu.Unlock()
	o.metricFilter.setServiceFilter(filter)
	o.logFilter.setServiceFilter(filter)
	o.agentLogTap.setSuppressed(filter != nil && !filter.AllowsUntagged())
}

// innerHandle creates the base handle for a named source. When
// anomaly_detection.metrics.enabled=false, the handle is wrapped with
// metricDropHandle so external metrics are dropped at the edge, while
// ObserveLog calls still pass through.
func (o *observerImpl) innerHandle(name string) observerdef.Handle {
	h := &handle{
		metricsCh:  o.metricsCh,
		logsCh:     o.logsCh,
		source:     name,
		sourceHash: fnv64aString(name),
		telemetry:  o.telemetry,
		filter:     o.metricFilter,
		logFilter:  o.logFilter,
	}
	h.initTelemetryHandles()
	o.engine.registerHandle(h)
	var out observerdef.Handle = h
	if !o.ingestMetricsEnabled {
		out = &metricDropHandle{inner: out}
	}
	return out
}

// metricDropHandle drops every ObserveMetric call but lets ObserveLog
// through. Used when anomaly_detection.metrics.enabled=false so
// external metric sources (DogStatsD, check samplers) do not feed the engine.
// Virtual metrics produced by LogMetricsExtractors during engine.IngestLog are
// unaffected because they bypass this handle path entirely.
type metricDropHandle struct{ inner observerdef.Handle }

var _ observerdef.Handle = (*metricDropHandle)(nil)

func (m *metricDropHandle) ObserveMetric(_ observerdef.MetricView, _ uint64) {}
func (m *metricDropHandle) ObserveLog(msg observerdef.LogView)               { m.inner.ObserveLog(msg) }

// ObserveMetricAndReportDrop reports a metric suppressed by configuration.
func (m *metricDropHandle) ObserveMetricAndReportDrop(_ observerdef.MetricView, _ uint64) bool {
	return true
}

// noopHandle returns a handle that discards all observations.
// Used when analysis is disabled so the analysis pipeline is not started.
func (o *observerImpl) noopHandle(name string) observerdef.Handle {
	if o.recorder != nil {
		return &noopObserveHandle{
			logHandle: &handle{metricsCh: o.metricsCh, logsCh: o.logsCh, source: name, telemetry: o.telemetry, logFilter: o.logFilter},
		}
	}
	return &noopObserveHandle{}
}

// noopObserveHandle discards all observations.
type noopObserveHandle struct {
	logHandle *handle
}

func (h *noopObserveHandle) ObserveMetric(_ observerdef.MetricView, _ uint64) {}
func (h *noopObserveHandle) ObserveLog(msg observerdef.LogView) {
	if h.logHandle != nil {
		h.logHandle.ObserveLog(msg)
	}
}

// ObserveMetricAndReportDrop reports that the disabled analysis handle does not
// drop observations through backpressure.
func (h *noopObserveHandle) ObserveMetricAndReportDrop(_ observerdef.MetricView, _ uint64) bool {
	return false
}

// DumpMetrics writes all stored metrics to the specified file as JSON.
func (o *observerImpl) DumpMetrics(path string) error {
	// For simplicity, just dump directly (storage access is single-threaded from run loop,
	// but this is a debug tool so approximate snapshot is fine)
	return o.engine.Storage().DumpToFile(path)
}

// SubscribeSeverityEvents registers listener described by cfg. Delegates to
// the engine scorer when one is configured.
func (o *observerImpl) SubscribeSeverityEvents(cfg severityeventsdef.SeverityEventsConfiguration, listener severityeventsdef.SeverityEventListener) (severityeventsdef.SeverityEventsSubscription, error) {
	o.engine.mu.RLock()
	scorer := o.engine.scorer
	o.engine.mu.RUnlock()
	if scorer == nil {
		return severityeventsdef.SeverityEventsSubscription{}, errors.New("no active anomaly scorer")
	}
	return scorer.SubscribeSeverityEvents(cfg, listener)
}

// SubscribeSeverityEventsReader is a convenience for pull-only consumers.
// Delegates to the engine scorer when one is configured.
func (o *observerImpl) SubscribeSeverityEventsReader(cfg severityeventsdef.SeverityEventsConfiguration) (severityeventsdef.SeverityEventsReaderSubscription, error) {
	o.engine.mu.RLock()
	scorer := o.engine.scorer
	o.engine.mu.RUnlock()
	if scorer == nil {
		return severityeventsdef.SeverityEventsReaderSubscription{}, errors.New("no active anomaly scorer")
	}
	return scorer.SubscribeSeverityEventsReader(cfg)
}

// SubscribeScopedSeverityEvents registers listener for per-scope severity transitions.
func (o *observerImpl) SubscribeScopedSeverityEvents(cfg severityeventsdef.SeverityEventsConfiguration, listener severityeventsdef.ScopedSeverityEventListener) (severityeventsdef.ScopedSeverityEventsSubscription, error) {
	o.engine.mu.RLock()
	scopedScorer := o.engine.scopedScorer
	o.engine.mu.RUnlock()
	if scopedScorer == nil {
		return severityeventsdef.ScopedSeverityEventsSubscription{}, errors.New("no active scoped anomaly scorer")
	}
	return scopedScorer.SubscribeScopedSeverityEvents(cfg, listener)
}

// WatchScope registers key in the scoped anomaly scorer allowlist.
func (o *observerImpl) WatchScope(key severityeventsdef.ScopeKey) {
	o.engine.mu.RLock()
	scopedScorer := o.engine.scopedScorer
	o.engine.mu.RUnlock()
	if scopedScorer != nil {
		scopedScorer.WatchScope(key)
	}
}

// UnwatchScope removes key from the scoped anomaly scorer allowlist and evicts its child scorer.
func (o *observerImpl) UnwatchScope(key severityeventsdef.ScopeKey) {
	o.engine.mu.RLock()
	scopedScorer := o.engine.scopedScorer
	o.engine.mu.RUnlock()
	if scopedScorer != nil {
		scopedScorer.UnwatchScope(key)
	}
}

// --- DebugView implementation ---

// StateView returns a read-only window into engine state.
// Implements DebugView.
func (o *observerImpl) StateView() StateView {
	return o.engine.StateView()
}

// CatalogEntries returns the list of all registered components with their metadata.
// Implements DebugView.
func (o *observerImpl) CatalogEntries() []CatalogEntry {
	entries := o.catalog.Entries()
	result := make([]CatalogEntry, len(entries))
	for i, e := range entries {
		result[i] = CatalogEntry{
			Name:           e.name,
			DisplayName:    e.displayName,
			Kind:           kindString(e.kind),
			DefaultEnabled: e.defaultEnabled,
		}
	}
	return result
}

// Flush blocks until all observations currently queued in both dispatch channels
// have been processed by the engine. Implements DebugView.
func (o *observerImpl) Flush() {
	_ = o.flushCtx(context.Background())
}

func (o *observerImpl) flushCtx(ctx context.Context) error {
	done := [2]chan struct{}{make(chan struct{}), make(chan struct{})}
	for i, ch := range [2]chan observation{o.metricsCh, o.logsCh} {
		select {
		case ch <- observation{flush: done[i]}:
		case <-ctx.Done():
			return ctx.Err()
		}
	}
	for _, ack := range done {
		select {
		case <-ack:
		case <-ctx.Done():
			return ctx.Err()
		}
	}
	return nil
}

// Reset clears all engine state and reconfigures with new settings. Implements DebugView.
func (o *observerImpl) Reset(settings ComponentSettings, storageCfg StorageConfig) error {
	o.Flush()
	detectors, correlators, scorer, extractors, components, err := o.catalog.Instantiate(settings)
	if err != nil {
		return err
	}
	// Catalog scorers are unwatched standalone instances. Replay needs the same
	// transition watcher as the live observer so scorer correlation episodes open
	// and close as severity changes; telemetry gauges are optional here.
	if scorer != nil {
		scorerCfg := scorer.config
		if storageCfg.TrackScorerHistory {
			scorerCfg.MaxBuckets = math.MaxInt64
		}
		scorer = newAnomalyScorerWithTelemetry(scorerCfg, scorerGauges{})
		if storageCfg.TrackScorerHistory {
			scorer.enableHistory()
		}
	}
	var scopedScorer *scopedAnomalyScorer
	if settings.ScopedScorer != nil && scorer != nil {
		scopedCfg := *settings.ScopedScorer
		scopedCfg.Scorer = scorer.config
		scopedScorer = newScopedAnomalyScorer(scopedCfg)
	}
	o.replayMu.Lock()
	defer o.replayMu.Unlock()
	o.metricFilter.clearMuted()
	if err := o.engine.resetForReplayWithScoped(detectors, correlators, scorer, scopedScorer, extractors, storageCfg, settings.Baseline); err != nil {
		return err
	}
	if settings.LogCountBuckets != nil {
		o.engine.logCounts = nil
		if settings.LogCountBuckets.Enabled {
			o.engine.logCounts = newMaterializedLogCountBucketizer(*settings.LogCountBuckets)
		}
	}
	o.componentConfigs = snapshotComponentConfigs(components)
	o.publishSeriesCount()
	return nil
}

// baselineEventSink publishes the mute hash set to the shared filter when the
// baseline window ends.
type baselineEventSink struct {
	filter *metricsFilterRules
}

func (s *baselineEventSink) onEngineEvent(evt engineEvent) {
	if evt.kind != eventBaselineCompleted || evt.baselineCompleted == nil {
		return
	}
	if evt.baselineCompleted.snapshotChanged {
		s.filter.publishMutedSnapshot(evt.baselineCompleted.mutedHashes)
	}
}

// Compile-time assertion: observerImpl satisfies the testbench-extended surface.
// testbenchView in the bench package embeds DebugView and adds this method;
// the assertion ensures it is never silently dropped from observerImpl.
var _ interface{ DebugSubscribeBaselineCompleted(func(int64, []string)) } = (*observerImpl)(nil)

// GetEffectiveConfig builds the resolved, post-normalization observer
// configuration currently active in the engine. Implements DebugView.
func (o *observerImpl) GetEffectiveConfig() (EffectiveObserverConfig, error) {
	o.replayMu.Lock()
	defer o.replayMu.Unlock()
	o.engine.mu.RLock()
	defer o.engine.mu.RUnlock()
	return buildEffectiveObserverConfig(o.componentConfigs, o.engine, o.metricFilter)
}

// DebugSubscribeBaselineCompleted registers a callback invoked whenever a
// detector's baseline qualification window closes. Testbench-only — never
// called by the live agent. The callback receives the completion timestamp
// (Unix seconds) and the sorted cumulative "namespace/metricName" group keys
// muted so far in the current run, resolved from storage while series are still
// alive (before reclaim).
func (o *observerImpl) DebugSubscribeBaselineCompleted(callback func(endSec int64, mutedGroups []string)) {
	if o.engine.baseline == nil {
		return
	}
	o.engine.Subscribe(&baselineCompletedCallbackSink{
		engine:   o.engine,
		callback: callback,
	})
}

// DebugBaselineStatus returns the per-detector baseline state for the
// testbench. It is deliberately outside DebugView's production contract.
func (o *observerImpl) DebugBaselineStatus() BaselineDebugStatus {
	// This method is testbench-only. Serializing it with direct replay and the
	// dispatch loop avoids reading the controller's maps concurrently without
	// adding synchronization or allocations to the live agent's ingest path.
	o.replayMu.Lock()
	defer o.replayMu.Unlock()
	if o.engine.baseline == nil {
		return BaselineDebugStatus{}
	}
	status := o.engine.baseline.debugStatus()
	o.engine.mu.RLock()
	status.AnalyzedThroughSec = o.engine.lastAnalyzedDataTime
	o.engine.mu.RUnlock()
	return status
}

type baselineCompletedCallbackSink struct {
	engine       *engine
	callback     func(int64, []string)
	lastBaseline *baselineController
	mutedGroups  map[string]struct{}
}

func (s *baselineCompletedCallbackSink) onEngineEvent(evt engineEvent) {
	if evt.kind != eventBaselineCompleted || evt.baselineCompleted == nil {
		return
	}
	if s.mutedGroups == nil || s.lastBaseline != s.engine.baseline {
		s.lastBaseline = s.engine.baseline
		s.mutedGroups = make(map[string]struct{})
	}
	for _, ref := range evt.baselineCompleted.mutedRefs {
		meta := s.engine.storage.GetSeriesMeta(ref)
		if meta == nil {
			continue
		}
		key := meta.Namespace + "/" + meta.Name
		s.mutedGroups[key] = struct{}{}
	}
	groups := make([]string, 0, len(s.mutedGroups))
	for group := range s.mutedGroups {
		groups = append(groups, group)
	}
	sort.Strings(groups)
	s.callback(evt.timestamp, groups)
	if evt.baselineCompleted.allComplete {
		// The sink is retained across testbench replays. Release this run's groups
		// once every registered detector has finished.
		s.mutedGroups = nil
	}
}

// GetReplayProgress returns lock-free replay progress counters. Implements DebugView.
func (o *observerImpl) GetReplayProgress() ReplayProgress {
	return o.engine.GetReplayProgress()
}

// SetReplayPhase updates the replay phase string. Implements DebugView.
func (o *observerImpl) SetReplayPhase(phase string) {
	o.engine.SetReplayPhase(phase)
}

// ExtractorCount returns the number of extractors active in the engine. Implements DebugView.
func (o *observerImpl) ExtractorCount() int {
	return o.engine.ExtractorCount()
}

// AddTelemetry writes a data point into the telemetry namespace. Implements DebugView.
func (o *observerImpl) AddTelemetry(name string, value float64, timestamp int64, tags []string, metricType metrics.MetricType) {
	key := storageKeyForIdentity(observerdef.TelemetryNamespace, name, "", tags)
	_ = o.engine.storage.AddWithKeyAndHostComposite(observerdef.TelemetryNamespace, name, "", value, timestamp, tagset.CompositeTagsFromSlice(copyTags(tags)), key, metricType)
}

// ReplayStoredData resets analysis state (preserving extractor context) then
// replays all stored data through the scheduler in chronological order.
// Implements DebugView.
func (o *observerImpl) ReplayStoredData() error {
	// resetAnalysisState resets detectors/correlators and tracking state but
	// preserves extractor state so enrichAnomaly can still attach log pattern
	// context (stored on seriesStats) during replay.
	o.replayMu.Lock()
	defer o.replayMu.Unlock()
	if err := o.engine.resetAnalysisState(); err != nil {
		return err
	}
	o.engine.ReplayStoredData()
	o.telemetry.flushEngine()
	o.publishSeriesCount()
	return nil
}

// StorageReader returns a read-only view of the engine's time-series storage.
// Used by the testbench to compute windowed log rates in change messages.
// Implements DebugView.
func (o *observerImpl) StorageReader() observerdef.StorageReader {
	return o.engine.storage
}

// IngestLogForReplay feeds a log directly into the engine without driving any
// scheduler-triggered advances. Implements DebugView. Used while pre-loading
// retained data so that extractor state is built up
// and log metrics are written to storage, but detector/correlator advances are
// deferred to the subsequent ReplayStoredData call.
func (o *observerImpl) IngestLogForReplay(source string, msg observerdef.LogView) {
	if !o.logFilter.allowsLogView(msg) {
		if o.telemetry != nil {
			o.telemetry.recordFilteredLogDirect()
		}
		return
	}
	lo := logObsFromView(msg)
	o.replayMu.Lock()
	// Advance requests are intentionally discarded.
	_ = o.engine.IngestLog(source, lo)
	o.engine.storage.RecordObservationTime(lo.timestampMs / 1000)
	if o.telemetry != nil {
		o.telemetry.recordLogAcceptedDirect(classifyLogSource(source, lo.tags), len(lo.content))
	}
	o.replayMu.Unlock()
}

// IngestLogAndAdvance feeds a log directly into the engine and executes any
// scheduler-triggered advances before returning. Implements DebugView.
func (o *observerImpl) IngestLogAndAdvance(source string, msg observerdef.LogView) {
	if !o.logFilter.allowsLogView(msg) {
		if o.telemetry != nil {
			o.telemetry.recordFilteredLogDirect()
		}
		return
	}
	lo := logObsFromView(msg)
	o.replayMu.Lock()
	requests := o.engine.IngestLog(source, lo)
	for _, req := range requests {
		_ = o.engine.advanceWithReason(req.upToSec, req.reason)
		o.engine.replayAdvances.Add(1)
	}
	o.engine.replayAnomalies.Store(int64(o.engine.TotalAnomalyCount()))
	if o.telemetry != nil {
		o.telemetry.recordLogAcceptedDirect(classifyLogSource(source, lo.tags), len(lo.content))
	}
	if len(requests) > 0 {
		o.publishSeriesCount()
	}
	o.replayMu.Unlock()
}

// FinishReplayStream flushes the scheduler at end-of-input without resetting
// the analysis state accumulated by synchronous ingestion. Implements DebugView.
func (o *observerImpl) FinishReplayStream() {
	o.replayMu.Lock()
	o.engine.FinishReplayStream()
	o.telemetry.flushEngine()
	o.publishSeriesCount()
	o.replayMu.Unlock()
}

func logObsFromView(msg observerdef.LogView) *logObs {
	return &logObs{
		source:      msg.GetSource(),
		service:     msg.GetService(),
		content:     msg.GetContent(),
		status:      msg.GetStatus(),
		tags:        copyTags(msg.Tags()),
		hostname:    msg.GetHostname(),
		timestampMs: msg.GetTimestampUnixMilli(),
	}
}

func normalizeMetricSource(name, source string) string {
	if strings.HasPrefix(name, "datadog.") {
		return observerdef.AgentNamespace
	}
	return source
}

type metricIngestDecision struct {
	source string
	metric *metricObs
}

func prepareMetricIngest(source string, contextKey uint64, sample observerdef.MetricView, filter *metricsFilterRules) metricIngestDecision {
	name := sample.GetName()
	normalizedSource := normalizeMetricSource(name, source)
	metricType := sample.GetMetricType()
	if !filter.isMetricTypeAllowed(metricType) {
		return metricIngestDecision{source: normalizedSource}
	}
	host := sample.GetHost()
	var seriesKey uint64
	if contextKey != 0 {
		seriesKey = storageKeyForContextKey(normalizedSource, contextKey)
	}
	var resolvedTags tagset.CompositeTags
	var hasTags bool
	if snap := filter.loadSnapshot(); snap != nil {
		var allowed bool
		allowed, resolvedTags, hasTags = snap.evaluate(normalizedSource, name, host, sample, seriesKey, contextKey != 0)
		if !allowed {
			return metricIngestDecision{source: normalizedSource}
		}
	}
	if !hasTags {
		resolvedTags = sample.GetTags()
	}
	return prepareMetricObservation(
		normalizedSource,
		name,
		sample.GetValue(),
		metricType,
		host,
		resolvedTags,
		sample.GetTimestampUnix(),
		contextKey,
		seriesKey,
		nil, // Synchronous replay supplies its own context key.
		filter,
	)
}

func prepareMetricHandoff(normalizedSource string, sample metricHandoff, filter *metricsFilterRules, keyGenerator *SliceKeyGenerator) metricIngestDecision {
	return prepareMetricObservation(
		normalizedSource,
		sample.name,
		sample.value,
		sample.metricType,
		sample.host,
		sample.tags,
		sample.timestamp,
		sample.contextKey,
		sample.seriesKey,
		keyGenerator,
		filter,
	)
}

func prepareMetricObservation(
	source string,
	name string,
	value float64,
	metricType metrics.MetricType,
	host string,
	resolvedTags tagset.CompositeTags,
	timestamp int64,
	contextKey uint64,
	seriesKey uint64,
	keyGenerator *SliceKeyGenerator,
	filter *metricsFilterRules,
) metricIngestDecision {
	if contextKey == 0 {
		// No pipeline key: derive it from the resolved metric identity.
		if keyGenerator == nil {
			keyGenerator = NewSliceKeyGenerator()
		}
		contextKey = uint64(keyGenerator.GenerateComposite(name, host, resolvedTags))
		seriesKey = storageKeyForContextKey(source, contextKey)
		if filter.isMutedWithKey(source, seriesKey) {
			return metricIngestDecision{source: source}
		}
	} else if seriesKey == 0 {
		seriesKey = storageKeyForContextKey(source, contextKey)
	}
	if timestamp == 0 {
		timestamp = time.Now().Unix()
	}

	return metricIngestDecision{
		source: source,
		metric: &metricObs{
			name:       name,
			value:      value,
			metricType: metricType,
			host:       host,
			tags:       resolvedTags,
			timestamp:  timestamp,
			storageKey: seriesKey,
		},
	}
}

// IngestMetricSync feeds a metric directly into the engine,
// bypassing the dispatch channel. Implements DebugView.
func (o *observerImpl) IngestMetricSync(source string, sample observerdef.MetricView, contextKey uint64) {
	decision := prepareMetricIngest(source, contextKey, sample, o.metricFilter)
	if decision.metric == nil {
		if o.telemetry != nil && decision.source != "" {
			o.telemetry.recordFilteredMetricDirect(decision.source)
		}
		return
	}
	o.replayMu.Lock()
	requests := o.engine.IngestMetric(decision.source, decision.metric)
	if o.engine.normalizeCounters && isCumulativeNormalizedType(decision.metric.metricType) {
		// Seeds and resets have no increment point, but still advance replay time.
		// This history belongs to the debug replay path, never live ingestion.
		o.engine.storage.RecordObservationTime(decision.metric.timestamp)
	}
	for _, req := range requests {
		_ = o.engine.advanceWithReason(req.upToSec, req.reason)
		o.engine.replayAdvances.Add(1)
	}
	o.engine.replayAnomalies.Store(int64(o.engine.TotalAnomalyCount()))
	if o.telemetry != nil {
		o.telemetry.recordMetricAcceptedDirect(decision.source)
	}
	if len(requests) > 0 {
		o.publishSeriesCount()
	}
	o.replayMu.Unlock()
}

// handle is the lightweight observation interface passed to other components.
// Each handle is owned by a single caller goroutine and maintains its own
// non-atomic decision cache for service, rule, and baseline-mute filtering.
type handle struct {
	metricsCh  chan<- observation
	logsCh     chan<- observation
	source     string
	sourceHash uint64
	dropCount  atomic.Int64 // per-handle drop counter, collected by engine at advance time
	telemetry  *observerTelemetry
	filter     *metricsFilterRules
	logFilter  *logAdmissionFilter
	cache      handleDecisionCache

	filteredSource       *shardedAtomicCounter
	droppedMetricsSource *shardedAtomicCounter

	heartbeatMu          sync.Mutex
	errorCountHeartbeats errorCountHeartbeatThrottle
}

const telemetryFlushInterval = time.Second

func (h *handle) initTelemetryHandles() {
	if h.telemetry == nil || h.telemetry.batch == nil {
		return
	}
	tel := h.telemetry
	source := h.source
	h.filteredSource = newShardedAtomicCounter(tel.batch, func() telemetry.SimpleCounter {
		return tel.filteredMetrics.WithValues(source)
	})
	h.droppedMetricsSource = newShardedAtomicCounter(tel.batch, func() telemetry.SimpleCounter {
		return tel.observationsDropped.WithValues("metrics", source)
	})
}

// ObserveMetric observes a metric with its metrics-pipeline context key, or
// requests key derivation on the preprocessing goroutine when contextKey is zero.
func (h *handle) ObserveMetric(sample observerdef.MetricView, contextKey uint64) {
	_ = h.observeMetricAndReportDrop(sample, contextKey)
}

// ObserveMetricAndReportDrop forwards once and reports a backpressure drop.
func (h *handle) ObserveMetricAndReportDrop(sample observerdef.MetricView, contextKey uint64) bool {
	return h.observeMetricAndReportDrop(sample, contextKey)
}

// observeMetricAndReportDrop reports whether this call was dropped by observer
// backpressure. Type, service, processing-rule, and cached baseline-mute checks
// run before enqueueing.
func (h *handle) observeMetricAndReportDrop(sample observerdef.MetricView, contextKey uint64) bool {
	if !h.filter.isMetricTypeAllowed(sample.GetMetricType()) {
		if h.telemetry != nil {
			source := normalizeMetricSource(sample.GetName(), h.source)
			h.recordFilteredMetric(source, contextKey)
		}
		return false
	}
	name := sample.GetName()
	source := normalizeMetricSource(name, h.source)
	var seriesKey uint64
	var host string
	hasHost := false
	var resolvedTags tagset.CompositeTags
	hasTags := false
	snap := h.filter.loadSnapshot()
	if snap != nil {
		if snap.blockAll {
			if h.telemetry != nil {
				h.recordFilteredMetric(source, contextKey)
			}
			return false
		}
		if contextKey != 0 && snap.useCache {
			h.cache.syncSnapshot(snap)
			if allowed, hit := h.cache.lookup(contextKey); hit {
				if !allowed {
					if h.telemetry != nil {
						h.recordFilteredMetric(source, contextKey)
					}
					return false
				}
				seriesKey = h.seriesKeyForSource(source, contextKey)
			} else {
				seriesKey = h.seriesKeyForSource(source, contextKey)
				host = sample.GetHost()
				hasHost = true
				allowed, resolvedTags, hasTags = snap.evaluate(source, name, host, sample, seriesKey, true)
				h.cache.store(contextKey, allowed)
				if !allowed {
					if h.telemetry != nil {
						h.recordFilteredMetric(source, contextKey)
					}
					return false
				}
			}
		} else {
			h.cache.syncSnapshot(snap)
			if contextKey != 0 {
				seriesKey = h.seriesKeyForSource(source, contextKey)
			}
			host = sample.GetHost()
			hasHost = true
			var allowed bool
			allowed, resolvedTags, hasTags = snap.evaluate(source, name, host, sample, seriesKey, contextKey != 0)
			if !allowed {
				if h.telemetry != nil {
					h.recordFilteredMetric(source, contextKey)
				}
				return false
			}
		}
	} else {
		h.cache.syncSnapshot(nil)
		if contextKey != 0 {
			seriesKey = h.seriesKeyForSource(source, contextKey)
		}
	}
	if !hasHost {
		host = sample.GetHost()
	}

	metric := newMetricHandoff(sample, name, host, resolvedTags, hasTags, contextKey, seriesKey)
	obs := observation{
		source:    source,
		metric:    metric,
		hasMetric: true,
	}

	// Non-blocking send - drop if channel is full.
	select {
	case h.metricsCh <- obs:
		return false
	default:
		h.dropCount.Add(1)
		h.recordDroppedMetric(source, contextKey)
		return true
	}
}

func (h *handle) seriesKeyForSource(source string, contextKey uint64) uint64 {
	if source == observerdef.AgentNamespace {
		return storageKeyForContextKeyHash(agentNamespaceHash, contextKey)
	}
	if source == h.source && h.sourceHash != 0 {
		return storageKeyForContextKeyHash(h.sourceHash, contextKey)
	}
	return storageKeyForContextKey(source, contextKey)
}
func (h *handle) recordFilteredMetric(source string, contextKey uint64) {
	if source == observerdef.AgentNamespace {
		if h.telemetry != nil && h.telemetry.filteredAgentSharded != nil {
			h.telemetry.filteredAgentSharded.Add(contextKey, 1)
		}
		return
	}
	if h.filteredSource != nil {
		h.filteredSource.Add(contextKey, 1)
	}
}

func (h *handle) recordDroppedMetric(source string, contextKey uint64) {
	if source == observerdef.AgentNamespace {
		if h.telemetry != nil && h.telemetry.droppedMetricsAgentSharded != nil {
			h.telemetry.droppedMetricsAgentSharded.Add(contextKey, 1)
		}
		return
	}
	if h.droppedMetricsSource != nil {
		h.droppedMetricsSource.Add(contextKey, 1)
	}
}

func (h *handle) recordDroppedLog(logSource string, shardKey uint64) {
	if h.telemetry == nil {
		return
	}
	switch logSource {
	case "internal":
		if h.telemetry.droppedLogsInternal != nil {
			h.telemetry.droppedLogsInternal.Add(shardKey, 1)
		}
	case "kubelet":
		if h.telemetry.droppedLogsKubelet != nil {
			h.telemetry.droppedLogsKubelet.Add(shardKey, 1)
		}
	default:
		if h.telemetry.droppedLogsContainers != nil {
			h.telemetry.droppedLogsContainers.Add(shardKey, 1)
		}
	}
}

// ObserveLog observes a log message.
func (h *handle) ObserveLog(msg observerdef.LogView) {
	var rawTags []string
	hasRawTags := false
	var service string
	hasService := false

	if filter := h.logFilter.activeServiceFilter(); filter != nil {
		if filter.BlocksAll() {
			if h.telemetry != nil && h.telemetry.filteredLogsSharded != nil {
				h.telemetry.filteredLogsSharded.Add(0, 1)
			}
			return
		}
		service = msg.GetService()
		hasService = true
		if service != "" {
			if !filter.AllowsService(service) {
				if h.telemetry != nil && h.telemetry.filteredLogsSharded != nil {
					h.telemetry.filteredLogsSharded.Add(fnv64aString(service), 1)
				}
				return
			}
		} else {
			rawTags = msg.Tags()
			hasRawTags = true
			if !filter.AllowsTags(rawTags) {
				if h.telemetry != nil && h.telemetry.filteredLogsSharded != nil {
					h.telemetry.filteredLogsSharded.Add(0, 1)
				}
				return
			}
		}
	}

	rawSource := msg.GetSource()
	if h.logFilter != nil && !h.logFilter.mayAllowSource(rawSource) {
		if h.telemetry != nil && h.telemetry.filteredLogsSharded != nil {
			h.telemetry.filteredLogsSharded.Add(fnv64aString(rawSource), 1)
		}
		return
	}

	status := msg.GetStatus()
	bucket := logsfilter.BucketForStatus(status)
	logSource := classifyLogSourceByOrigin(h.source, rawSource)
	if logSource == "" {
		if h.logFilter != nil && h.logFilter.kubelet.minBucket == h.logFilter.containers.minBucket && bucket < h.logFilter.containers.minBucket {
			if status, bucket = h.declaredErrorStatus(msg, status, bucket); bucket < h.logFilter.containers.minBucket {
				h.maybeSendErrorCountHeartbeat(msg, rawSource, service, hasService, rawTags, hasRawTags)
				return
			}
		}
		if !hasRawTags {
			rawTags = msg.Tags()
			hasRawTags = true
		}
		logSource = classifyLogSource(h.source, rawTags)
	}
	if h.logFilter != nil && bucket < h.logFilter.minBucketForSource(logSource) {
		if status, bucket = h.declaredErrorStatus(msg, status, bucket); bucket < h.logFilter.minBucketForSource(logSource) {
			h.maybeSendErrorCountHeartbeat(msg, rawSource, service, hasService, rawTags, hasRawTags)
			return
		}
	}
	if !hasRawTags {
		rawTags = msg.Tags()
	}

	admissionTime := time.Now()
	// Use provided timestampMs if available, otherwise use current time
	timestampMs := msg.GetTimestampUnixMilli()
	if timestampMs == 0 {
		timestampMs = admissionTime.UnixMilli()
	}
	content := msg.GetContent()
	if h.telemetry != nil {
		// Increment before enqueue to avoid a race where the consumer dequeues and
		// decrements to zero before this producer increments.
		h.telemetry.incrementLogsInFlight(logSource)
	}

	if !hasService {
		service = msg.GetService()
	}

	obs := observation{
		source: h.source,
		log: &logObs{
			source:        rawSource,
			service:       service,
			logSource:     logSource,
			content:       content,
			status:        status,
			tags:          rawTags,
			hostname:      msg.GetHostname(),
			timestampMs:   timestampMs,
			admissionTime: admissionTime,
		},
	}

	// Non-blocking send - drop if channel is full.
	select {
	case h.logsCh <- obs:
	default:
		h.dropCount.Add(1)
		if h.telemetry != nil {
			// Roll back pre-enqueue in-flight increment for dropped logs.
			h.telemetry.decrementLogsInFlight(logSource)
			h.recordDroppedLog(logSource, uint64(timestampMs))
		}
	}
}

// maybeSendErrorCountHeartbeat forwards at most one zero-count heartbeat per
// five-second bucket per (host, service) when a below-minimum log is dropped
// by min_severity while error-count extraction is active.
func (h *handle) maybeSendErrorCountHeartbeat(msg observerdef.LogView, rawSource, service string, hasService bool, rawTags []string, hasRawTags bool) {
	if h.logFilter == nil || !h.logFilter.admitDeclaredErrors {
		return
	}
	if !hasService {
		service = msg.GetService()
	}
	scopeService := service
	if scopeService == "" {
		if !hasRawTags {
			rawTags = msg.Tags()
			hasRawTags = true
		}
		scopeService = extractErrorCountService("", rawTags)
	}
	host := msg.GetHostname()
	ts := msg.GetTimestampUnixMilli() / 1000
	if ts == 0 {
		ts = time.Now().Unix()
	}
	bucket := ts / defaultLogCountBucketSeconds
	key := errorCountKey{host: host, service: scopeService}

	h.heartbeatMu.Lock()
	allowed := h.errorCountHeartbeats.allow(key, bucket)
	if allowed && h.logFilter.rules == nil {
		h.errorCountHeartbeats.record(key, bucket)
	}
	h.heartbeatMu.Unlock()
	if !allowed {
		return
	}
	if h.logFilter.rules != nil {
		if !hasRawTags {
			rawTags = msg.Tags()
		}
		if !h.logFilter.rules.IsAllowed(rawSource, rawTags) {
			return
		}
		h.heartbeatMu.Lock()
		if !h.errorCountHeartbeats.allow(key, bucket) {
			h.heartbeatMu.Unlock()
			return
		}
		h.errorCountHeartbeats.record(key, bucket)
		h.heartbeatMu.Unlock()
	}

	select {
	case h.logsCh <- observation{
		source: h.source,
		errorHeartbeat: &errorCountHeartbeat{
			host:      host,
			service:   scopeService,
			timestamp: ts,
		},
	}:
	default:
	}
}
