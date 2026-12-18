// Unless explicitly stated otherwise all files in this repository are licensed
// under the Apache License Version 2.0.
// This product includes software developed at Datadog (https://www.datadoghq.com/).
// Copyright 2016-present Datadog, Inc.

package observerimpl

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"strings"
	"time"

	"github.com/DataDog/datadog-agent/comp/anomalydetection/internal/logging"
	observerdef "github.com/DataDog/datadog-agent/comp/anomalydetection/observer/def"
)

// componentKind distinguishes detectors from correlators and extractors in the catalog.
type componentKind int

const (
	componentDetector componentKind = iota
	componentCorrelator
	componentExtractor
)

// componentEntry describes a registered pipeline component.
//
// Each entry pairs a default config with a factory function. The factory
// accepts the config and returns the constructed component. This separation
// lets consumers provide config from any source (agent config, testbench UI)
// without replacing the factory itself.
type componentEntry struct {
	name           string
	displayName    string
	kind           componentKind
	defaultConfig  any           // typed constructor or catalog config
	factory        func(any) any // accepts the config, returns the component
	defaultEnabled bool

	// readConfig optionally reads component config from the agent config
	// system. When set, settingsFromAgentConfig calls it with a ConfigReader
	// and the key prefix "anomaly_detection.detectors.<name>.". It returns the
	// populated config struct. Only components that need agent-config
	// tuning set this; others leave it nil.
	readConfig func(ConfigReader, string) any

	// parseJSON optionally parses component hyperparameters from a JSON object
	// (the component's sub-object from a --config params file, with "enabled"
	// already stripped). It starts from the provided defaults and overlays JSON
	// values, so unspecified fields keep their default. Returns the populated
	// typed config. Nil means the component has no tunable hyperparameters.
	parseJSON func(defaults any, raw []byte) (any, error)
}

// detectorRegistration binds invocation selection to one detector instance.
type detectorRegistration struct {
	detector observerdef.Detector
	filter   observerdef.DetectionFilter
	timing   *detectorTiming
}

// componentInstance tracks a component entry paired with its runtime instance and enabled state.
type componentInstance struct {
	entry        componentEntry
	instance     any
	enabled      bool
	activeConfig any // config actually passed to factory (nil for parameterless components)
}

// ConfigReader provides read access to a key-value configuration source.
// This is a minimal interface satisfied by the agent's config.Component,
// allowing component configs to read values without depending on the full
// agent config package.
type ConfigReader interface {
	GetBool(key string) bool
	GetInt(key string) int
	GetFloat64(key string) float64
	GetString(key string) string
	GetDuration(key string) time.Duration
	IsConfigured(key string) bool
}

// ComponentSettings holds per-component configuration provided by the consumer.
// Both the live observer and the testbench build this from their respective
// config sources, giving a single path through instantiation.
type ComponentSettings struct {
	// Enabled maps component name to whether it should be active.
	// Components not listed use their catalog default.
	Enabled map[string]bool

	// Baseline controls the baseline analysis window.
	Baseline BaselineConfig

	// LogCountBuckets optionally overrides log time buckets for replay. Nil
	// preserves the current setting across DebugView resets.
	LogCountBuckets *LogCountBucketConfig

	// UseMetricPipeline selects the kind-routed metric workflow. Zero keeps the
	// previous configured detector workflow.
	UseMetricPipeline bool

	// StablePipeline optionally overrides the stable pipeline configuration.
	// Nil selects defaults.
	StablePipeline *StablePipelineConfig
	// LinearPipeline optionally overrides the linear pipeline configuration.
	// Nil selects defaults (linear route disabled).
	LinearPipeline *LinearPipelineConfig
	// MetricPipelineAnomalyCutoff controls whether reactivated-series anomalies
	// are suppressed until a fresh point is observed. Nil uses the enabled default.
	MetricPipelineAnomalyCutoff *bool

	// ScopedScorer optionally enables the per-service scoped anomaly scorer during replay.
	ScopedScorer *ScopedAnomalyScorerConfig

	// configs is populated internally by readConfig functions on catalog
	// entries (e.g. from agent config). It is not exported because the
	// values must match the typed config expected by each component's
	// factory — a wrong type would panic at instantiation time.
	configs map[string]any
}

// AnomalyScorerCooldownSecs returns the configured anomaly_scorer CooldownSecs from settings,
// falling back to DefaultAnomalyScorerConfig().CooldownSecs when unset.
func AnomalyScorerCooldownSecs(settings ComponentSettings) int64 {
	if raw, ok := settings.configs["anomaly_scorer"]; ok {
		if cfg, ok := raw.(AnomalyScorerConfig); ok {
			return cfg.CooldownSecs
		}
	}
	return DefaultAnomalyScorerConfig().CooldownSecs
}

// ApplyTestbenchDefaults applies replay-specific defaults used by the offline
// testbench. Production builds ComponentSettings from the agent config and
// never calls this function. Explicit testbench --config component entries
// take precedence over this profile. JSON configs should be loaded with
// ParseTestbenchSettingsFromJSON so omitted fields inherit this profile.
func ApplyTestbenchDefaults(settings ComponentSettings) ComponentSettings {
	if settings.Enabled == nil {
		settings.Enabled = make(map[string]bool)
	}
	if settings.configs == nil {
		settings.configs = make(map[string]any)
	}
	if settings.StablePipeline == nil {
		cfg := DefaultStablePipelineConfig()
		settings.StablePipeline = &cfg
	}
	if settings.LinearPipeline == nil {
		cfg := DefaultLinearPipelineConfig()
		settings.LinearPipeline = &cfg
	}
	if settings.MetricPipelineAnomalyCutoff == nil {
		enabled := true
		settings.MetricPipelineAnomalyCutoff = &enabled
	}

	bocpd := DefaultBOCPDConfig()
	bocpd.WarmupPoints = 20
	holt := DefaultHoltResidualConfig()
	holt.WarmupPoints = 15
	holt.ResidualWindow = 25
	tukey := DefaultTukeyBiweightConfig()
	tukey.WindowSize = 40
	tukey.MinPoints = 20

	for name, cfg := range map[string]any{
		"bocpd":          bocpd,
		"holt_residual":  holt,
		"tukey_biweight": tukey,
	} {
		if _, explicitlyConfigured := settings.configs[name]; !explicitlyConfigured {
			settings.configs[name] = cfg
		}
	}

	// Evals should score the scorer's correlation episodes. Preserve explicit
	// component choices in --config, which are used for ablations and manual
	// comparisons.
	if _, explicitlyEnabled := settings.Enabled["anomaly_scorer"]; !explicitlyEnabled {
		settings.Enabled["anomaly_scorer"] = true
	}
	if _, explicitlyConfigured := settings.configs["anomaly_scorer"]; !explicitlyConfigured {
		scorer := DefaultAnomalyScorerConfig()
		scorer.CorrelationEvents = true
		// Replay evaluation should recover late evidence: 10m reordering with
		// clamping. Production defaults remain 0s + clamp.
		scorer.ReorderingWindowSecs = 600
		scorer.LateAnomalyBehavior = "clamp"
		// Keep the live cooldown default; set cooldown_secs: 0 in --config
		// when inspecting severity transitions without the de-escalation hold.
		settings.configs["anomaly_scorer"] = scorer
	}
	return settings
}

// componentCatalog is the shared registry of all available pipeline components.
// Both the live observer and the testbench use this to discover and instantiate
// detectors, correlators, and extractors.
//
// Usage:
//
//	catalog := defaultCatalog()
//	settings := ComponentSettings{ ... } // from agent config, testbench UI, etc.
//	detectors, correlators, scorer, extractors, components, err := catalog.Instantiate(settings)
type componentCatalog struct {
	entries []componentEntry
}

// defaultCatalog returns the component catalog with all known components and
// their default configs. This is the single starting point for both the live
// observer and the testbench — they diverge only in what ComponentSettings
// they pass to Instantiate.
func defaultCatalog() *componentCatalog {
	return &componentCatalog{
		entries: []componentEntry{
			{
				name: LogFailureDetectorName, displayName: "Log Failure", kind: componentDetector,
				defaultConfig: DefaultLogFailureConfig(), defaultEnabled: false,
				factory:    func(cfg any) any { return newLogFailureDetector(cfg.(LogFailureConfig)) },
				readConfig: readLogFailureConfig,
				parseJSON: func(defaults any, raw []byte) (any, error) {
					return parseLogFailureConfig(defaults.(LogFailureConfig), raw)
				},
			},
			// ---- Extractors ----
			{
				// Not independently toggleable: Instantiate enables it exactly
				// when log_failure is enabled.
				name:           LogErrorCountExtractorName,
				displayName:    "Log Error Count Extractor",
				kind:           componentExtractor,
				factory:        func(any) any { return &LogErrorCountExtractor{} },
				defaultEnabled: false,
			},
			{
				name:           "log_metrics_extractor",
				displayName:    "Log Metrics Extractor",
				kind:           componentExtractor,
				defaultConfig:  DefaultLogMetricsExtractorConfig(),
				factory:        func(cfg any) any { return NewLogMetricsExtractor(cfg.(LogMetricsExtractorConfig)) },
				defaultEnabled: true,
				readConfig: func(reader ConfigReader, prefix string) any {
					cfg := DefaultLogMetricsExtractorConfig()
					cfg.MinTokenMatchRatio = reader.GetFloat64(prefix + "min_token_match_ratio")
					return resolveLogMetricsExtractorConfig(cfg)
				},
				parseJSON: func(defaults any, raw []byte) (any, error) {
					cfg := defaults.(LogMetricsExtractorConfig)
					var rawFields map[string]json.RawMessage
					if err := json.Unmarshal(raw, &rawFields); err != nil {
						return nil, fmt.Errorf("log_metrics_extractor: failed to parse JSON config: %w", err)
					}
					if hasJSONField(rawFields, "include_fields") {
						cfg.IncludeFields = nil
					}
					if hasJSONField(rawFields, "exclude_fields") {
						cfg.ExcludeFields = nil
					}
					if err := json.Unmarshal(raw, &cfg); err != nil {
						return nil, fmt.Errorf("log_metrics_extractor: failed to parse JSON config: %w", err)
					}
					return cfg, nil
				},
			},
			{
				name:           "connection_error_extractor",
				displayName:    "Connection Error Extractor",
				kind:           componentExtractor,
				defaultConfig:  DefaultConnectionErrorExtractorConfig(),
				factory:        func(any) any { return &ConnectionErrorExtractor{} },
				defaultEnabled: false,
			},
			{
				name:           "log_pattern_extractor",
				displayName:    "Log Pattern Extractor",
				kind:           componentExtractor,
				defaultConfig:  DefaultLogPatternExtractorConfig(),
				factory:        func(cfg any) any { return NewLogPatternExtractor(cfg.(LogPatternExtractorConfig)) },
				defaultEnabled: true,
				readConfig: func(reader ConfigReader, prefix string) any {
					cfg := DefaultLogPatternExtractorConfig()
					if key := prefix + "max_patterns"; reader.IsConfigured(key) {
						if value := reader.GetInt(key); value > 0 {
							cfg.MaxPatterns = value
						}
					}
					return cfg
				},
				parseJSON: func(defaults any, raw []byte) (any, error) {
					cfg := defaults.(LogPatternExtractorConfig)
					if err := json.Unmarshal(raw, &cfg); err != nil {
						return nil, fmt.Errorf("log_pattern_extractor: failed to parse JSON config: %w", err)
					}
					return cfg, nil
				},
			},
			// ---- Detectors ----
			{
				name:           "bocpd",
				displayName:    "BOCPD",
				kind:           componentDetector,
				defaultConfig:  DefaultBOCPDConfig(),
				factory:        func(cfg any) any { return NewBOCPDDetector(cfg.(BOCPDConfig)) },
				defaultEnabled: true,
				readConfig: func(reader ConfigReader, prefix string) any {
					cfg := DefaultBOCPDConfig()
					if key := prefix + "warmup_points"; reader.IsConfigured(key) {
						cfg.WarmupPoints = reader.GetInt(key)
					}
					if key := prefix + "max_run_length"; reader.IsConfigured(key) {
						cfg.MaxRunLength = reader.GetInt(key)
					}
					return cfg
				},
				parseJSON: func(defaults any, raw []byte) (any, error) {
					cfg := defaults.(BOCPDConfig)
					if err := json.Unmarshal(raw, &cfg); err != nil {
						return nil, fmt.Errorf("bocpd: failed to parse JSON config: %w", err)
					}
					return cfg, nil
				},
			},
			{
				name:        "scanmw",
				displayName: "ScanMW",
				kind:        componentDetector,
				factory: func(cfg any) any {
					return NewScanMWDetector(cfg.(ScanMWConfig))
				},
				parseJSON: func(defaults any, raw []byte) (any, error) {
					cfg := defaults.(ScanMWConfig)
					if err := json.Unmarshal(raw, &cfg); err != nil {
						return nil, fmt.Errorf("scanmw: failed to parse JSON config: %w", err)
					}
					return cfg, nil
				},
				defaultEnabled: false,
				defaultConfig:  DefaultScanMWConfig(),
				readConfig: func(reader ConfigReader, prefix string) any {
					cfg := DefaultScanMWConfig()
					if k := prefix + "min_points"; reader.IsConfigured(k) {
						cfg.MinPoints = reader.GetInt(k)
					}
					if k := prefix + "max_points"; reader.IsConfigured(k) {
						cfg.MaxPoints = reader.GetInt(k)
					}
					return cfg
				},
			},
			{
				name:           "scanwelch",
				displayName:    "ScanWelch",
				kind:           componentDetector,
				factory:        func(cfg any) any { return NewScanWelchDetector(cfg.(ScanWelchConfig)) },
				defaultEnabled: false,
				defaultConfig:  DefaultScanWelchConfig(),
				readConfig: func(reader ConfigReader, prefix string) any {
					cfg := DefaultScanWelchConfig()
					if k := prefix + "min_points"; reader.IsConfigured(k) {
						cfg.MinPoints = reader.GetInt(k)
					}
					if k := prefix + "max_points"; reader.IsConfigured(k) {
						cfg.MaxPoints = reader.GetInt(k)
					}
					return cfg
				},
				parseJSON: func(defaults any, raw []byte) (any, error) {
					cfg := defaults.(ScanWelchConfig)
					if err := json.Unmarshal(raw, &cfg); err != nil {
						return nil, fmt.Errorf("scanwelch: failed to parse JSON config: %w", err)
					}
					return cfg, nil
				},
			},
			{
				name:           "holt_residual",
				displayName:    "HoltResidual",
				kind:           componentDetector,
				defaultConfig:  DefaultHoltResidualConfig(),
				factory:        func(cfg any) any { return NewHoltResidualDetector(cfg.(HoltResidualConfig)) },
				defaultEnabled: false,
				readConfig: func(reader ConfigReader, prefix string) any {
					cfg := DefaultHoltResidualConfig()
					if key := prefix + "warmup_points"; reader.IsConfigured(key) {
						cfg.WarmupPoints = reader.GetInt(key)
					}
					if key := prefix + "residual_window"; reader.IsConfigured(key) {
						cfg.ResidualWindow = reader.GetInt(key)
					}
					return cfg
				},
				parseJSON: func(defaults any, raw []byte) (any, error) {
					cfg := defaults.(HoltResidualConfig)
					if err := json.Unmarshal(raw, &cfg); err != nil {
						return nil, err
					}
					return cfg, nil
				},
			},
			{
				name:          "tukey_biweight",
				displayName:   "TukeyBiweight",
				kind:          componentDetector,
				defaultConfig: DefaultTukeyBiweightConfig(),
				factory: func(cfg any) any {
					return NewTukeyBiweightDetector(cfg.(TukeyBiweightConfig))
				},
				defaultEnabled: false,
				readConfig: func(reader ConfigReader, prefix string) any {
					cfg := DefaultTukeyBiweightConfig()
					if key := prefix + "min_points"; reader.IsConfigured(key) {
						cfg.MinPoints = reader.GetInt(key)
					}
					if key := prefix + "window_size"; reader.IsConfigured(key) {
						cfg.WindowSize = reader.GetInt(key)
					}
					return cfg
				},
				parseJSON: func(defaults any, raw []byte) (any, error) {
					cfg := defaults.(TukeyBiweightConfig)
					if err := json.Unmarshal(raw, &cfg); err != nil {
						return nil, err
					}
					return cfg, nil
				},
			},
			// ---- Correlators ----
			{
				name:           "time_cluster",
				displayName:    "TimeCluster",
				kind:           componentCorrelator,
				defaultConfig:  DefaultTimeClusterConfig(),
				factory:        func(cfg any) any { return NewTimeClusterCorrelator(cfg.(TimeClusterConfig)) },
				defaultEnabled: false,
				readConfig:     readTimeClusterConfig,
				parseJSON: func(defaults any, raw []byte) (any, error) {
					cfg := defaults.(TimeClusterConfig)
					if err := json.Unmarshal(raw, &cfg); err != nil {
						return nil, fmt.Errorf("time_cluster: failed to parse JSON config: %w", err)
					}
					return cfg, nil
				},
			},
			// ---- Anomaly Scorer (treated as a Correlator by the engine) ----
			{
				name:           "anomaly_scorer",
				displayName:    "AnomalyScorer",
				kind:           componentCorrelator,
				defaultConfig:  DefaultAnomalyScorerConfig(),
				factory:        func(cfg any) any { return NewAnomalyScorer(cfg.(AnomalyScorerConfig)) },
				defaultEnabled: false,
				parseJSON: func(defaults any, raw []byte) (any, error) {
					cfg := defaults.(AnomalyScorerConfig)
					var rawFields map[string]json.RawMessage
					if err := json.Unmarshal(raw, &rawFields); err != nil {
						return nil, fmt.Errorf("anomaly_scorer: failed to parse JSON config: %w", err)
					}
					if hasJSONField(rawFields, "detector_thresholds") {
						cfg.DetectorThresholds = nil
					}
					if err := json.Unmarshal(raw, &cfg); err != nil {
						return nil, fmt.Errorf("anomaly_scorer: failed to parse JSON config: %w", err)
					}
					threshold, err := normalizeCorrelationEventThreshold(cfg.CorrelationEventThreshold)
					if err != nil {
						return nil, fmt.Errorf("anomaly_scorer: invalid correlation_event_threshold: %w", err)
					}
					cfg.CorrelationEventThreshold = threshold
					if !validReorderingWindow(cfg.ReorderingWindowSecs) {
						return nil, fmt.Errorf("anomaly_scorer: invalid anomaly_reordering_window_secs: %d", cfg.ReorderingWindowSecs)
					}
					if !validLateAnomalyBehavior(cfg.LateAnomalyBehavior) {
						return nil, fmt.Errorf("anomaly_scorer: invalid late_anomaly_behavior: %q", cfg.LateAnomalyBehavior)
					}
					if !ValidScoringAlgorithm(cfg.ScoringAlgorithm) {
						return nil, fmt.Errorf("anomaly_scorer: invalid scoring_algorithm: %q", cfg.ScoringAlgorithm)
					}
					return cfg, nil
				},
			},
		},
	}
}

// Instantiate creates component instances. Settings provides per-component
// config and enabled values; anything not specified falls back to catalog
// defaults.
//
// scorer is the typed anomaly scorer pointer (may be nil when disabled or absent).
// It is NOT included in correlators — the engine handles that separately so it
// can set the typed engine.scorer pointer at the same time.
func (c *componentCatalog) Instantiate(settings ComponentSettings) (
	detectors []detectorRegistration,
	correlators []observerdef.Correlator,
	scorer *anomalyScorer,
	extractors []observerdef.LogMetricsExtractor,
	components map[string]*componentInstance,
	err error,
) {
	components = make(map[string]*componentInstance, len(c.entries))
	// Error-count extraction exists only to feed log_failure, so it runs exactly
	// when the detector does and any explicit toggle is ignored. Copy the map
	// rather than mutate the caller's settings.
	enabled := make(map[string]bool, len(settings.Enabled)+1)
	for name, value := range settings.Enabled {
		enabled[name] = value
	}
	enabled[LogErrorCountExtractorName] = settings.Enabled[LogFailureDetectorName]
	settings.Enabled = enabled

	if settings.UseMetricPipeline {
		logging.Info("metric pipeline enabled")
		anomalyCutoff := settings.MetricPipelineAnomalyCutoff
		if anomalyCutoff == nil {
			enabled := true
			anomalyCutoff = &enabled
		}
		pipeline, pipelineErr := newDefaultMetricPipeline(settings.StablePipeline, settings.LinearPipeline, *anomalyCutoff)
		if pipelineErr != nil {
			return nil, nil, nil, nil, nil, pipelineErr
		}
		detectors = append(detectors, detectorRegistration{detector: pipeline})
	}

	for _, entry := range c.entries {
		if settings.UseMetricPipeline && entry.kind == componentDetector && entry.name != LogFailureDetectorName {
			continue
		}

		cfg := entry.defaultConfig
		if override, ok := settings.configs[entry.name]; ok {
			cfg = override
		}

		enabled := entry.defaultEnabled
		if override, ok := settings.Enabled[entry.name]; ok {
			enabled = override
		}
		if entry.name == LogFailureDetectorName {
			if err := cfg.(LogFailureConfig).validate(); err != nil {
				return nil, nil, nil, nil, nil, err
			}
		}

		instance := entry.factory(cfg)
		ci := &componentInstance{
			entry:        entry,
			instance:     instance,
			enabled:      enabled,
			activeConfig: cfg,
		}
		components[entry.name] = ci

		if !enabled {
			continue
		}

		switch entry.kind {
		case componentDetector:
			// Detectors register with an empty filter; no configuration feeds them yet.
			if d, ok := instance.(observerdef.Detector); ok {
				detectors = append(detectors, detectorRegistration{detector: d})
			} else if sd, ok := instance.(observerdef.SeriesDetector); ok {
				detectors = append(detectors, detectorRegistration{detector: newSeriesDetectorAdapter(sd)})
			}
		case componentCorrelator:
			// The anomaly_scorer entry is a componentCorrelator but returns an
			// *anomalyScorer, so we capture it separately instead of adding it to
			// correlators here. The engine/observer wires it in with telemetry.
			if sc, ok := instance.(*anomalyScorer); ok {
				scorer = sc
			} else if cor, ok := instance.(observerdef.Correlator); ok {
				correlators = append(correlators, cor)
			}
		case componentExtractor:
			if ext, ok := instance.(observerdef.LogMetricsExtractor); ok {
				extractors = append(extractors, ext)
			}
		}
	}
	return detectors, correlators, scorer, extractors, components, err
}

func parseLogFailureConfig(defaults LogFailureConfig, raw []byte) (LogFailureConfig, error) {
	var fields map[string]json.RawMessage
	if err := json.Unmarshal(raw, &fields); err != nil {
		return LogFailureConfig{}, fmt.Errorf("log_failure: %w", err)
	}
	if fields == nil {
		return LogFailureConfig{}, errors.New("log_failure config must be an object")
	}
	for name, value := range fields {
		if name != "enabled" && bytes.Equal(bytes.TrimSpace(value), []byte("null")) {
			return LogFailureConfig{}, fmt.Errorf("log_failure %s must be a number", name)
		}
	}
	envelope := struct {
		Enabled *bool `json:"enabled"`
		LogFailureConfig
	}{LogFailureConfig: defaults}
	decoder := json.NewDecoder(bytes.NewReader(raw))
	decoder.DisallowUnknownFields()
	if err := decoder.Decode(&envelope); err != nil {
		return LogFailureConfig{}, fmt.Errorf("log_failure: %w", err)
	}
	return envelope.LogFailureConfig, envelope.LogFailureConfig.validate()
}

// hasJSONField matches encoding/json's case-insensitive key lookup so map
// replacements clear inherited defaults regardless of field casing.
func hasJSONField(fields map[string]json.RawMessage, name string) bool {
	for key := range fields {
		if strings.EqualFold(key, name) {
			return true
		}
	}
	return false
}

// CatalogEntry is a public view of a catalog component.
type CatalogEntry struct {
	Name           string
	DisplayName    string
	Kind           string // "detector", "correlator", or "extractor"
	DefaultEnabled bool
}

// TestbenchPassthroughComponentName is the testbench-only adapter that converts
// each raw anomaly into an evaluation period. It is deliberately absent from
// the production component catalog.
const TestbenchPassthroughComponentName = "passthrough"

// StorageConfigForComponents returns bounded storage defaults derived from the
// enabled, configured detectors, using the same retention policy as the Agent.
// Replay callers should apply their testbench component defaults first.
func StorageConfigForComponents(settings ComponentSettings) (StorageConfig, error) {
	detectors, _, _, _, _, err := defaultCatalog().Instantiate(settings)
	if err != nil {
		return StorageConfig{}, err
	}
	return storageConfigFromAgentConfig(nil, detectors), nil
}

// ParseSettingsFromJSON builds ComponentSettings from a map of JSON-encoded
// per-component overrides (e.g. from a testbench --config params file). Each
// value may contain an optional "enabled" bool plus component-specific
// hyperparameters. Unknown component names are rejected.
func ParseSettingsFromJSON(overrides map[string]json.RawMessage) (ComponentSettings, error) {
	return parseSettingsFromJSON(overrides, ComponentSettings{
		Enabled: make(map[string]bool),
		configs: make(map[string]any),
	})
}

// ParseTestbenchSettingsFromJSON overlays explicit JSON fields on the replay
// profile. Enabled-only and partial entries inherit the same defaults as CLI
// toggles. ParseSettingsFromJSON continues to use the core catalog defaults.
func ParseTestbenchSettingsFromJSON(overrides map[string]json.RawMessage) (ComponentSettings, error) {
	return parseSettingsFromJSON(overrides, ApplyTestbenchDefaults(ComponentSettings{}))
}

func parseSettingsFromJSON(overrides map[string]json.RawMessage, settings ComponentSettings) (ComponentSettings, error) {
	cat := defaultCatalog()
	for name, raw := range overrides {
		var wrapper struct {
			Enabled *bool `json:"enabled"`
		}
		if err := json.Unmarshal(raw, &wrapper); err != nil {
			return ComponentSettings{}, fmt.Errorf("parsing enabled for %q: %w", name, err)
		}
		if name == TestbenchPassthroughComponentName {
			if wrapper.Enabled != nil {
				settings.Enabled[name] = *wrapper.Enabled
			}
			continue
		}

		var entry *componentEntry
		for i := range cat.entries {
			if cat.entries[i].name == name {
				entry = &cat.entries[i]
				break
			}
		}
		if entry == nil {
			return ComponentSettings{}, fmt.Errorf("unknown component %q in params file", name)
		}
		if wrapper.Enabled != nil {
			settings.Enabled[name] = *wrapper.Enabled
		}
		if entry.parseJSON != nil {
			defaults := entry.defaultConfig
			if configured, ok := settings.configs[name]; ok {
				defaults = configured
			}
			cfg, err := entry.parseJSON(defaults, raw)
			if err != nil {
				return ComponentSettings{}, fmt.Errorf("parsing config for %q: %w", name, err)
			}
			settings.configs[name] = cfg
		}
	}
	return settings, nil
}

// TestbenchCatalogEntries returns all component names and kinds from the testbench catalog.
// Used by the CLI to implement --only without hardcoding component lists.
func TestbenchCatalogEntries() []CatalogEntry {
	cat := defaultCatalog()
	result := make([]CatalogEntry, 0, len(cat.entries)+1)
	for _, e := range cat.entries {
		result = append(result, CatalogEntry{
			Name:           e.name,
			DisplayName:    e.displayName,
			Kind:           kindString(e.kind),
			DefaultEnabled: e.defaultEnabled,
		})
	}
	result = append(result, CatalogEntry{
		Name:           TestbenchPassthroughComponentName,
		DisplayName:    "Passthrough",
		Kind:           kindString(componentCorrelator),
		DefaultEnabled: false,
	})
	return result
}

// Entries returns a copy of all catalog entries (for UI/API use).
func (c *componentCatalog) Entries() []componentEntry {
	result := make([]componentEntry, len(c.entries))
	copy(result, c.entries)
	return result
}

func kindString(k componentKind) string {
	switch k {
	case componentDetector:
		return "detector"
	case componentCorrelator:
		return "correlator"
	case componentExtractor:
		return "extractor"
	default:
		return "unknown"
	}
}

// validateDetectorTeardownContract checks that every detector entry in the
// catalog implements observerdef.SeriesRemover so engine eviction fan-out can
// free its per-series state. Returns nil on success and a descriptive error
// on the first violator.
//
// Intended use: a unit test calls this against defaultCatalog() so any new
// detector added to the catalog without a teardown story fails CI before it
// can leak memory in production. SeriesDetector entries are validated against
// the SeriesRemover interface on the wrapping adapter (newSeriesDetectorAdapter
// always returns a *seriesDetectorAdapter, which implements SeriesRemover),
// matching what Instantiate produces at runtime.
func (c *componentCatalog) validateDetectorTeardownContract() error {
	for _, entry := range c.entries {
		if entry.kind != componentDetector {
			continue
		}
		// Build the same instance Instantiate would. We use defaultConfig
		// because the contract under test is structural, not config-dependent.
		instance := entry.factory(entry.defaultConfig)

		// Mirror Instantiate's wrapping logic: SeriesDetector is wrapped
		// in seriesDetectorAdapter, which is a SeriesRemover. A direct
		// Detector implementation must be a SeriesRemover itself.
		if sd, ok := instance.(observerdef.SeriesDetector); ok {
			wrapped := newSeriesDetectorAdapter(sd)
			if _, ok := any(wrapped).(observerdef.SeriesRemover); !ok {
				return &detectorTeardownContractError{name: entry.name, reason: "seriesDetectorAdapter no longer implements SeriesRemover — the wrapping invariant has regressed"}
			}
			continue
		}
		if d, ok := instance.(observerdef.Detector); ok {
			if _, ok := d.(observerdef.SeriesRemover); ok {
				continue
			}
			return &detectorTeardownContractError{name: entry.name, reason: "detector does not implement observerdef.SeriesRemover"}
		}
		return &detectorTeardownContractError{name: entry.name, reason: "factory product is neither observerdef.Detector nor observerdef.SeriesDetector"}
	}
	return nil
}

// detectorTeardownContractError marks a catalog entry that violates the
// SeriesRemover contract.
type detectorTeardownContractError struct {
	name   string
	reason string
}

func (e *detectorTeardownContractError) Error() string {
	return fmt.Sprintf("detector %q violates teardown contract: %s", e.name, e.reason)
}
