// Unless explicitly stated otherwise all files in this repository are licensed
// under the Apache License Version 2.0.
// This product includes software developed at Datadog (https://www.datadoghq.com/).
// Copyright 2016-present Datadog, Inc.

package decoder

import (
	"fmt"
	"math"
	"regexp"
	"slices"
	"sync"
	"time"

	anomalydetectionconfig "github.com/DataDog/datadog-agent/comp/anomalydetection/config"
	severityeventsdef "github.com/DataDog/datadog-agent/comp/anomalydetection/severityevents/def"
	"github.com/DataDog/datadog-agent/comp/logs/agent/config"
	severityprovider "github.com/DataDog/datadog-agent/comp/logs/severityprovider/def"
	pkgconfigsetup "github.com/DataDog/datadog-agent/pkg/config/setup"
	"github.com/DataDog/datadog-agent/pkg/config/structure"
	configutils "github.com/DataDog/datadog-agent/pkg/config/utils"
	"github.com/DataDog/datadog-agent/pkg/logs/internal/decoder/preprocessor"
	"github.com/DataDog/datadog-agent/pkg/logs/internal/framer"
	"github.com/DataDog/datadog-agent/pkg/logs/internal/parsers"
	"github.com/DataDog/datadog-agent/pkg/logs/internal/parsers/noop"
	"github.com/DataDog/datadog-agent/pkg/logs/message"
	"github.com/DataDog/datadog-agent/pkg/logs/sources"
	status "github.com/DataDog/datadog-agent/pkg/logs/status/utils"
	"github.com/DataDog/datadog-agent/pkg/util/log"
)

// NewInput returns a new decoder input.
// A decoder input is an unstructured message of raw bytes as the content.
// Some of the tailers using this are the file tailers and socket tailers
// as these logs don't have any structure, they're just raw bytes log.
// See message.Message / message.MessageContent comment for more information.
func NewInput(content []byte) *message.Message {
	return message.NewMessage(content, nil, "", time.Now().UnixNano())
}

// Decoder translates a sequence of byte buffers (such as from a file or a
// network socket) into log messages.
//
// Decoder is structured as an actor receiving messages on `InputChan` and
// writing its output in `OutputChan`
//
// The Decoder's run() takes data from InputChan, uses a Framer to break it into frames.
// The Framer passes that data to a LineParser, which uses a Parser to parse it and
// to pass it to the LineHander.
//
// The LineHandler processes the messages it as necessary (as single lines,
// multiple lines, or auto-detecting the two), and sends the result to the
// Decoder's output channel.
type Decoder interface {
	Start()
	Stop()
	GetLineCount() int64
	GetDetectedPattern() *regexp.Regexp
	InputChan() chan *message.Message
	OutputChan() chan *message.Message
}

// decoderImpl is the default implementation of the Decoder interface
type decoderImpl struct {
	inputChan  chan *message.Message
	outputChan chan *message.Message

	framer      *framer.Framer
	lineParser  LineParser
	lineHandler LineHandler

	// The decoder holds on to an instace of DetectedPattern which is a thread safe container used to
	// pass a multiline pattern up from the line handler in order to surface it to the tailer.
	// The tailer uses this to determine if a pattern should be reused when a file rotates.
	detectedPattern *DetectedPattern
	onStart         func() func()
	onStop          func()
}

func (d *decoderImpl) InputChan() chan *message.Message {
	return d.inputChan
}

func (d *decoderImpl) OutputChan() chan *message.Message {
	return d.outputChan
}

// InitializeDecoder returns a properly initialized Decoder
func InitializeDecoder(source *sources.ReplaceableSource, parser parsers.Parser, tailerInfo *status.InfoRegistry) Decoder {
	return NewDecoderWithFraming(source, parser, framer.UTF8Newline, nil, tailerInfo)
}

// multiLineCountable is implemented by any handler or aggregator that tracks multiline match
// and lines-combined counters, allowing them to be shared across multiple tailers for the same source.
type multiLineCountable interface {
	CountInfo() *status.CountInfo
	SetCountInfo(*status.CountInfo)
	LinesCombinedInfo() *status.CountInfo
	SetLinesCombinedInfo(*status.CountInfo)
}

// syncSourceInfo ensures that multiple decoders for the same source share the same status counters,
// so the status page displays a single combined count rather than per-tailer counts.
func syncSourceInfo(source *sources.ReplaceableSource, c multiLineCountable) {
	if existingInfo, ok := source.GetInfo(c.CountInfo().InfoKey()).(*status.CountInfo); ok {
		c.SetCountInfo(existingInfo)
	} else {
		source.RegisterInfo(c.CountInfo())
	}
	if existingInfo, ok := source.GetInfo(c.LinesCombinedInfo().InfoKey()).(*status.CountInfo); ok {
		c.SetLinesCombinedInfo(existingInfo)
	} else {
		source.RegisterInfo(c.LinesCombinedInfo())
	}
}

// NewNoopDecoder initializes a decoder with all dependent components in passthrough mode.
func NewNoopDecoder() Decoder {
	inputChan := make(chan *message.Message)
	outputChan := make(chan *message.Message)
	detectedPattern := &DetectedPattern{}
	maxMessageSize := config.MaxMessageSizeBytes(pkgconfigsetup.Datadog())

	lineHandler := NewNoopLineHandler(outputChan)
	lineParser := NewSingleLineParser(lineHandler, noop.New())
	framer := framer.NewFramer(lineParser.process, framer.NoFraming, maxMessageSize)

	return New(inputChan, outputChan, framer, lineParser, lineHandler, detectedPattern)
}

// NewDecoderWithFraming initialize a decoder with given endline strategy.
func NewDecoderWithFraming(source *sources.ReplaceableSource, parser parsers.Parser, framing framer.Framing, multiLinePattern *regexp.Regexp, tailerInfo *status.InfoRegistry) Decoder {
	maxMessageSize := source.Config().GetMaxMessageSizeBytes(pkgconfigsetup.Datadog())
	inputChan := make(chan *message.Message)
	outputChan := make(chan *message.Message)
	detectedPattern := &DetectedPattern{}

	var sourceCategory []string
	if sc := source.Config().SourceCategory; sc != "" {
		sourceCategory = []string{"sourcecategory:" + sc}
	}
	baseBytes := message.TagMetadataBytes(source.Config().Tags, sourceCategory)
	tokenizerMaxInputBytes, labelerMaxBytes := resolveTokenizerAndLabelerMaxInputBytes(source.Config().AutoMultiLineOptions, source.Config().ExperimentalAdaptiveSampling, source.Config().ExperimentalNoisyLogDetection, source.Config().ExperimentalNoisyLogDetectionShadowEnabled)
	tok := preprocessor.NewTokenizer(tokenizerMaxInputBytes)
	lineHandler, acquireScope := buildLineHandler(source, multiLinePattern, tailerInfo, outputChan, detectedPattern, tok, labelerMaxBytes, baseBytes)

	var lineParser LineParser
	if parser.SupportsPartialLine() {
		lineParser = NewMultiLineParser(lineHandler, config.AggregationTimeout(pkgconfigsetup.Datadog()), parser, maxMessageSize)
	} else {
		lineParser = NewSingleLineParser(lineHandler, parser)
	}

	framer := framer.NewFramer(lineParser.process, framing, maxMessageSize)

	dec := New(inputChan, outputChan, framer, lineParser, lineHandler, detectedPattern).(*decoderImpl)
	dec.onStart = acquireScope
	return dec
}

// resolveTokenizerAndLabelerMaxInputBytes computes the tokenizer and labeler byte windows.
// The labeler uses the effective auto-multiline tokenizer window (global, optionally overridden per source).
// The tokenizer can be widened beyond that when a sampler mode is enabled,
// so the sampler can observe more context without changing labeler behavior.
func resolveTokenizerAndLabelerMaxInputBytes(sourceAutoMLSettings *config.SourceAutoMultiLineOptions, sourceAdaptiveSampling *config.SourceAdaptiveSamplingOptions, sourceNoisyLogDetection *bool, sourceShadowEnabled *bool) (tokenizerMaxInputBytes int, labelerMaxBytes int) {
	labelerMaxBytes = pkgconfigsetup.Datadog().GetInt("logs_config.auto_multi_line.tokenizer_max_input_bytes")
	if sourceAutoMLSettings != nil && sourceAutoMLSettings.TokenizerMaxInputBytes != nil {
		labelerMaxBytes = *sourceAutoMLSettings.TokenizerMaxInputBytes
	}

	tokenizerMaxInputBytes = labelerMaxBytes
	mode := resolveSamplerMode(sourceAdaptiveSampling, sourceNoisyLogDetection, sourceShadowEnabled)
	if mode != samplerDisabled {
		samplerMin := pkgconfigsetup.Datadog().GetInt("logs_config.experimental_adaptive_sampling.tokenizer_max_input_bytes")
		if sourceAdaptiveSampling != nil && sourceAdaptiveSampling.TokenizerMaxInputBytes != nil {
			samplerMin = *sourceAdaptiveSampling.TokenizerMaxInputBytes
		}
		// Shadow mode preserves an unlimited labeler window.
		if (mode != samplerShadow || labelerMaxBytes > 0) && samplerMin > tokenizerMaxInputBytes {
			tokenizerMaxInputBytes = samplerMin
		}
	}

	return tokenizerMaxInputBytes, labelerMaxBytes
}

func resolveAdaptiveSamplerEnabled(sourceAdaptiveSampling *config.SourceAdaptiveSamplingOptions) bool {
	if sourceAdaptiveSampling != nil && sourceAdaptiveSampling.Enabled != nil {
		return *sourceAdaptiveSampling.Enabled
	}

	return pkgconfigsetup.Datadog().GetBool("logs_config.experimental_adaptive_sampling.enabled")
}

func resolveNoisyLogDetectionEnabled(sourceNoisyLogDetection *bool) bool {
	if sourceNoisyLogDetection != nil {
		return *sourceNoisyLogDetection
	}

	return pkgconfigsetup.Datadog().GetBool("logs_config.experimental_noisy_log_detection")
}

const disabledSourcesConfigKey = "logs_config.experimental_adaptive_sampling.disabled_sources"

const (
	smartSeverityProfilesEnabledConfigKey           = "logs_config.experimental_adaptive_sampling.smart_severity_profiles.enabled"
	smartSeverityProfilesAllowServicesConfigKey     = "logs_config.experimental_adaptive_sampling.smart_severity_profiles.allow_services"
	smartSeverityProfilesBlockServicesConfigKey     = "logs_config.experimental_adaptive_sampling.smart_severity_profiles.block_services"
	smartSeverityProfilesMediumPassThroughConfigKey = "logs_config.experimental_adaptive_sampling.smart_severity_profiles.medium.pass_through"
	smartSeverityProfilesMediumRateLimitConfigKey   = "logs_config.experimental_adaptive_sampling.smart_severity_profiles.medium.rate_limit"
	smartSeverityProfilesMediumBurstSizeConfigKey   = "logs_config.experimental_adaptive_sampling.smart_severity_profiles.medium.burst_size"
	smartSeverityProfilesHighPassThroughConfigKey   = "logs_config.experimental_adaptive_sampling.smart_severity_profiles.high.pass_through"
	smartSeverityProfilesHighRateLimitConfigKey     = "logs_config.experimental_adaptive_sampling.smart_severity_profiles.high.rate_limit"
	smartSeverityProfilesHighBurstSizeConfigKey     = "logs_config.experimental_adaptive_sampling.smart_severity_profiles.high.burst_size"
)

// resolveSmartSeverityProfiles builds the Low/Medium/High profile triple with field-level overrides and Low -> Medium -> High cascade.
func resolveSmartSeverityProfiles(low preprocessor.SamplerProfile, sourceOverrides *config.SourceSmartSeverityProfilesOptions) [severityeventsdef.NumSeverityLevels]preprocessor.SamplerProfile {
	cfg := pkgconfigsetup.Datadog()

	profiles := [severityeventsdef.NumSeverityLevels]preprocessor.SamplerProfile{
		severityeventsdef.SeverityLow:    low,
		severityeventsdef.SeverityMedium: low,
		severityeventsdef.SeverityHigh:   low,
	}

	if cfg.IsConfigured(smartSeverityProfilesMediumRateLimitConfigKey) {
		profiles[severityeventsdef.SeverityMedium].RateLimit = cfg.GetFloat64(smartSeverityProfilesMediumRateLimitConfigKey)
	}
	if cfg.IsConfigured(smartSeverityProfilesMediumBurstSizeConfigKey) {
		profiles[severityeventsdef.SeverityMedium].BurstSize = clampBurstSize(cfg.GetFloat64(smartSeverityProfilesMediumBurstSizeConfigKey))
	}
	if cfg.IsConfigured(smartSeverityProfilesMediumPassThroughConfigKey) {
		profiles[severityeventsdef.SeverityMedium].PassThrough = cfg.GetBool(smartSeverityProfilesMediumPassThroughConfigKey)
	}
	if sourceOverrides != nil {
		applySourceSmartSeverityProfile(&profiles[severityeventsdef.SeverityMedium], sourceOverrides.Medium)
	}

	// High starts from Medium's already-resolved profile, then applies its own
	// overrides per field.
	profiles[severityeventsdef.SeverityHigh] = profiles[severityeventsdef.SeverityMedium]
	if cfg.IsConfigured(smartSeverityProfilesHighRateLimitConfigKey) {
		profiles[severityeventsdef.SeverityHigh].RateLimit = cfg.GetFloat64(smartSeverityProfilesHighRateLimitConfigKey)
	}
	if cfg.IsConfigured(smartSeverityProfilesHighBurstSizeConfigKey) {
		profiles[severityeventsdef.SeverityHigh].BurstSize = clampBurstSize(cfg.GetFloat64(smartSeverityProfilesHighBurstSizeConfigKey))
	}
	if cfg.IsConfigured(smartSeverityProfilesHighPassThroughConfigKey) {
		profiles[severityeventsdef.SeverityHigh].PassThrough = cfg.GetBool(smartSeverityProfilesHighPassThroughConfigKey)
	}
	if sourceOverrides != nil {
		applySourceSmartSeverityProfile(&profiles[severityeventsdef.SeverityHigh], sourceOverrides.High)
	}

	return profiles
}

func applySourceSmartSeverityProfile(profile *preprocessor.SamplerProfile, override *config.SourceSmartSeverityProfileOptions) {
	if override == nil {
		return
	}
	if override.RateLimit != nil {
		profile.RateLimit = *override.RateLimit
	}
	if override.BurstSize != nil {
		profile.BurstSize = clampBurstSize(*override.BurstSize)
	}
	if override.PassThrough != nil {
		profile.PassThrough = *override.PassThrough
	}
}

// smartSeverityProfileWarningRegistry separates global validation from
// source-specific validation. Global configuration is reported once at logs-agent
// startup, while each distinct source override discrepancy is reported once.
type smartSeverityProfileWarningRegistry struct {
	globalOnce sync.Once
	mu         sync.Mutex
	sources    map[smartSeveritySourceProfileKey]struct{}
}

type smartSeveritySourceProfileKey struct {
	lowRateLimit    float64
	lowBurstSize    float64
	mediumRateLimit float64
	mediumBurstSize float64
	highRateLimit   float64
	highBurstSize   float64
}

func newSmartSeverityProfileWarningRegistry() *smartSeverityProfileWarningRegistry {
	return &smartSeverityProfileWarningRegistry{sources: make(map[smartSeveritySourceProfileKey]struct{})}
}

func (r *smartSeverityProfileWarningRegistry) markSourceProfile(profiles [severityeventsdef.NumSeverityLevels]preprocessor.SamplerProfile) bool {
	key := smartSeveritySourceProfileKey{
		lowRateLimit:    effectiveProfileLimit(profiles[severityeventsdef.SeverityLow].RateLimit, profiles[severityeventsdef.SeverityLow].PassThrough),
		lowBurstSize:    effectiveProfileLimit(profiles[severityeventsdef.SeverityLow].BurstSize, profiles[severityeventsdef.SeverityLow].PassThrough),
		mediumRateLimit: effectiveProfileLimit(profiles[severityeventsdef.SeverityMedium].RateLimit, profiles[severityeventsdef.SeverityMedium].PassThrough),
		mediumBurstSize: effectiveProfileLimit(profiles[severityeventsdef.SeverityMedium].BurstSize, profiles[severityeventsdef.SeverityMedium].PassThrough),
		highRateLimit:   effectiveProfileLimit(profiles[severityeventsdef.SeverityHigh].RateLimit, profiles[severityeventsdef.SeverityHigh].PassThrough),
		highBurstSize:   effectiveProfileLimit(profiles[severityeventsdef.SeverityHigh].BurstSize, profiles[severityeventsdef.SeverityHigh].PassThrough),
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	if _, found := r.sources[key]; found {
		return false
	}
	r.sources[key] = struct{}{}
	return true
}

var smartSeverityProfileWarnings = newSmartSeverityProfileWarningRegistry()

// WarnGlobalSmartSeverityProfileDiscrepancies validates the global adaptive
// sampling profile before log sources are started. It is safe to call repeatedly.
func WarnGlobalSmartSeverityProfileDiscrepancies() {
	if !pkgconfigsetup.Datadog().GetBool(smartSeverityProfilesEnabledConfigKey) {
		return
	}

	low := preprocessor.SamplerProfile{
		RateLimit: pkgconfigsetup.Datadog().GetFloat64("logs_config.experimental_adaptive_sampling.rate_limit"),
		BurstSize: pkgconfigsetup.Datadog().GetFloat64("logs_config.experimental_adaptive_sampling.burst_size"),
	}
	profiles := resolveSmartSeverityProfiles(low, nil)
	smartSeverityProfileWarnings.warnGlobal(profiles, func(discrepancy string) {
		log.Warnf("config adaptive sampler smart severity profiles: %s", discrepancy)
	})
}

func (r *smartSeverityProfileWarningRegistry) warnGlobal(profiles [severityeventsdef.NumSeverityLevels]preprocessor.SamplerProfile, warn func(string)) {
	r.globalOnce.Do(func() {
		for _, discrepancy := range smartSeverityProfileDiscrepancies(profiles) {
			warn(discrepancy)
		}
		if len(sourceSmartSeverityProfileDiscrepancies(profiles)) > 0 {
			r.markSourceProfile(profiles)
		}
	})
}

func warnSourceSmartSeverityProfileDiscrepancies(profiles [severityeventsdef.NumSeverityLevels]preprocessor.SamplerProfile, sourceAdaptiveSampling *config.SourceAdaptiveSamplingOptions, sourceDetails string) {
	if sourceAdaptiveSampling == nil {
		return
	}
	hasProfileOverrides := sourceAdaptiveSampling.SmartSeverityProfiles != nil &&
		(sourceAdaptiveSampling.SmartSeverityProfiles.Medium != nil || sourceAdaptiveSampling.SmartSeverityProfiles.High != nil)
	if sourceAdaptiveSampling.RateLimit == nil && sourceAdaptiveSampling.BurstSize == nil && !hasProfileOverrides {
		return
	}

	var discrepancies []string
	if hasProfileOverrides {
		discrepancies = sourceFullSmartSeverityProfileDiscrepancies(profiles)
	} else {
		discrepancies = sourceSmartSeverityProfileDiscrepancies(profiles)
	}
	if len(discrepancies) == 0 || !smartSeverityProfileWarnings.markSourceProfile(profiles) {
		return
	}
	for _, discrepancy := range discrepancies {
		log.Warnf("config adaptive sampler smart severity profiles for source-specific experimental_adaptive_sampling (%s): %s", sourceDetails, discrepancy)
	}
}

func adaptiveSamplingSourceDetails(source *sources.LogSource) string {
	if source == nil || source.Config == nil {
		return "unknown source"
	}
	if source.Config.IntegrationSource != "" {
		return fmt.Sprintf("log source %q, integration config %q (index %d)", source.Name, source.Config.IntegrationSource, source.Config.IntegrationSourceIndex)
	}
	return fmt.Sprintf("log source %q, type %q", source.Name, source.Config.Type)
}

func smartSeverityProfileDiscrepancies(profiles [severityeventsdef.NumSeverityLevels]preprocessor.SamplerProfile) []string {
	return profileDiscrepancies(
		profiles,
		"rate limits within logs_config.experimental_adaptive_sampling",
		"burst sizes within logs_config.experimental_adaptive_sampling",
		fmt.Sprintf("%s enabled but not %s", smartSeverityProfilesMediumPassThroughConfigKey, smartSeverityProfilesHighPassThroughConfigKey),
	)
}

func sourceFullSmartSeverityProfileDiscrepancies(profiles [severityeventsdef.NumSeverityLevels]preprocessor.SamplerProfile) []string {
	return profileDiscrepancies(
		profiles,
		"rate limits",
		"burst sizes",
		"smart_severity_profiles.medium.pass_through enabled without smart_severity_profiles.high.pass_through",
	)
}

func profileDiscrepancies(profiles [severityeventsdef.NumSeverityLevels]preprocessor.SamplerProfile, rateLimitPrefix, burstSizePrefix, passThroughDiscrepancy string) []string {
	low := profiles[severityeventsdef.SeverityLow]
	medium := profiles[severityeventsdef.SeverityMedium]
	high := profiles[severityeventsdef.SeverityHigh]

	var discrepancies []string
	lowRateLimit := effectiveProfileLimit(low.RateLimit, low.PassThrough)
	mediumRateLimit := effectiveProfileLimit(medium.RateLimit, medium.PassThrough)
	highRateLimit := effectiveProfileLimit(high.RateLimit, high.PassThrough)
	if lowRateLimit > mediumRateLimit || mediumRateLimit > highRateLimit {
		discrepancies = append(discrepancies, fmt.Sprintf("%s should be non-decreasing (low=%g, medium=%g, high=%g)", rateLimitPrefix, lowRateLimit, mediumRateLimit, highRateLimit))
	}
	lowBurstSize := effectiveProfileLimit(low.BurstSize, low.PassThrough)
	mediumBurstSize := effectiveProfileLimit(medium.BurstSize, medium.PassThrough)
	highBurstSize := effectiveProfileLimit(high.BurstSize, high.PassThrough)
	if lowBurstSize > mediumBurstSize || mediumBurstSize > highBurstSize {
		discrepancies = append(discrepancies, fmt.Sprintf("%s should be non-decreasing (low=%g, medium=%g, high=%g)", burstSizePrefix, lowBurstSize, mediumBurstSize, highBurstSize))
	}
	if medium.PassThrough && !high.PassThrough {
		discrepancies = append(discrepancies, passThroughDiscrepancy)
	}
	return discrepancies
}

// sourceSmartSeverityProfileDiscrepancies only checks the low-to-medium boundary:
// medium and high are global settings and are checked during startup validation.
func sourceSmartSeverityProfileDiscrepancies(profiles [severityeventsdef.NumSeverityLevels]preprocessor.SamplerProfile) []string {
	low := profiles[severityeventsdef.SeverityLow]
	medium := profiles[severityeventsdef.SeverityMedium]

	var discrepancies []string
	lowRateLimit := effectiveProfileLimit(low.RateLimit, low.PassThrough)
	mediumRateLimit := effectiveProfileLimit(medium.RateLimit, medium.PassThrough)
	if lowRateLimit > mediumRateLimit {
		discrepancies = append(discrepancies, fmt.Sprintf("rate limits should be non-decreasing (low=%g, medium=%g)", lowRateLimit, mediumRateLimit))
	}
	lowBurstSize := effectiveProfileLimit(low.BurstSize, low.PassThrough)
	mediumBurstSize := effectiveProfileLimit(medium.BurstSize, medium.PassThrough)
	if lowBurstSize > mediumBurstSize {
		discrepancies = append(discrepancies, fmt.Sprintf("burst sizes should be non-decreasing (low=%g, medium=%g)", lowBurstSize, mediumBurstSize))
	}
	return discrepancies
}

func effectiveProfileLimit(value float64, passThrough bool) float64 {
	if passThrough {
		return math.Inf(1)
	}
	return value
}

func newDisabledSet() map[string]struct{} {
	entries := pkgconfigsetup.Datadog().GetStringSlice(disabledSourcesConfigKey)
	m := make(map[string]struct{}, len(entries))
	for _, s := range entries {
		m[s] = struct{}{}
	}
	return m
}

// buildIsSourceDisabled builds a closure that checks whether the current source
// is in the disabled_sources set. The set is built once at init; the source name
// is read per-message through ReplaceableSource to track source swaps.
// When Remote Config support is added, the set can be rebuilt via a callback
// (e.g. using atomic.Pointer for lock-free reads) without changing the caller.
func buildIsSourceDisabled(source *sources.ReplaceableSource) func() bool {
	disabledSet := newDisabledSet()
	if len(disabledSet) == 0 {
		return nil
	}
	return func() bool {
		_, disabled := disabledSet[source.Config().Source]
		return disabled
	}
}

// buildSourceTag builds a closure resolving the low-cardinality `log_source`
// telemetry tag for the adaptive sampler.
//
// This deliberately reads Config.Source rather than LogSource.Name: Name is a
// per-tailer identifier (e.g. "<namespace>/<pod>/<container>" for Kubernetes pod
// files) whose cardinality is unbounded, while Config.Source is the same value the
// agent ships as ddsource — see message.Origin.Source().
//
// Origin.Source() resolves three tiers; only Config.Source is reachable here:
//   - mappedSource (remap_source rule) is applied in the processor, downstream of
//     the tailer, so logs remapped by that rule are attributed to their pre-remap
//     source in sampler telemetry.
//   - the parser-derived source is only ever set by the journald tailer, which runs
//     a noop decoder and therefore never has a sampler.
//
// The value is read per-message through ReplaceableSource so a source swap (e.g. on
// file rotation) is picked up.
func buildSourceTag(source *sources.ReplaceableSource) func() string {
	return func() string {
		return source.Config().Source
	}
}

type samplerMode int

const (
	samplerDisabled samplerMode = iota
	samplerAdaptiveSampling
	samplerNoisyLogDetection
	samplerShadow
)

func resolveSamplerMode(sourceAdaptiveSampling *config.SourceAdaptiveSamplingOptions, sourceNoisyLogDetection *bool, sourceShadowEnabled *bool) samplerMode {
	if resolveAdaptiveSamplerEnabled(sourceAdaptiveSampling) {
		return samplerAdaptiveSampling
	}
	if resolveNoisyLogDetectionEnabled(sourceNoisyLogDetection) {
		return samplerNoisyLogDetection
	}
	if resolveShadowEnabled(sourceNoisyLogDetection, sourceShadowEnabled) {
		return samplerShadow
	}
	return samplerDisabled
}

func resolveShadowEnabled(sourceNoisyLogDetection, sourceShadowEnabled *bool) bool {
	cfg := pkgconfigsetup.Datadog()
	if !configutils.IsAgentTelemetryEnabled(cfg) {
		return false
	}
	// Preserve explicit tagging opt-outs; absent settings inherit defaults.
	if sourceNoisyLogDetection != nil && !*sourceNoisyLogDetection {
		return false
	}
	if sourceShadowEnabled != nil {
		return *sourceShadowEnabled
	}
	if cfg.IsConfigured("logs_config.experimental_noisy_log_detection") &&
		!cfg.GetBool("logs_config.experimental_noisy_log_detection") {
		return false
	}
	return cfg.GetBool("logs_config.experimental_noisy_log_detection_shadow_enabled")
}

// buildIsShadowDisabled stops observation when an active tailer is reassigned
// to a source that does not use shadow mode. The decoder goroutine owns this
// cache, so mode resolution only happens when the source changes.
func buildIsShadowDisabled(source *sources.ReplaceableSource, initialSource *sources.LogSource) func() bool {
	lastSource := initialSource
	disabled := false
	return func() bool {
		current := source.UnderlyingSource()
		if current != lastSource {
			c := current.Config
			disabled = resolveSamplerMode(c.ExperimentalAdaptiveSampling, c.ExperimentalNoisyLogDetection, c.ExperimentalNoisyLogDetectionShadowEnabled) != samplerShadow
			lastSource = current
		}
		return disabled
	}
}

func resolveAdaptiveSamplerConfig(sourceAdaptiveSampling *config.SourceAdaptiveSamplingOptions, tok *preprocessor.Tokenizer, sourceDetails ...string) preprocessor.AdaptiveSamplerConfig {
	return resolveAdaptiveSamplerConfigForService(sourceAdaptiveSampling, tok, "", sourceDetails...)
}

func isServiceInConfigList(key, service string) bool {
	if service == "" {
		return false
	}
	return slices.Contains(pkgconfigsetup.Datadog().GetStringSlice(key), service)
}

func resolveAdaptiveSamplerConfigForService(sourceAdaptiveSampling *config.SourceAdaptiveSamplingOptions, tok *preprocessor.Tokenizer, service string, sourceDetails ...string) preprocessor.AdaptiveSamplerConfig {
	includeFilters, includeConfigured := resolveGlobalAdaptiveSamplerFilters("logs_config.experimental_adaptive_sampling.include", tok)
	excludeFilters, _ := resolveGlobalAdaptiveSamplerFilters("logs_config.experimental_adaptive_sampling.exclude", tok)

	c := preprocessor.AdaptiveSamplerConfig{
		MaxPatterns:          pkgconfigsetup.Datadog().GetInt("logs_config.experimental_adaptive_sampling.max_patterns"),
		RateLimit:            pkgconfigsetup.Datadog().GetFloat64("logs_config.experimental_adaptive_sampling.rate_limit"),
		BurstSize:            pkgconfigsetup.Datadog().GetFloat64("logs_config.experimental_adaptive_sampling.burst_size"),
		MatchThreshold:       pkgconfigsetup.Datadog().GetFloat64("logs_config.experimental_adaptive_sampling.match_threshold"),
		ProtectImportantLogs: pkgconfigsetup.Datadog().GetBool("logs_config.experimental_adaptive_sampling.protect_important_logs"),
		TagPatternHash:       pkgconfigsetup.Datadog().GetBool("logs_config.experimental_adaptive_sampling.tag_pattern_hash"),
		Include:              includeFilters,
		IncludeConfigured:    includeConfigured,
		Exclude:              excludeFilters,
	}

	if sourceAdaptiveSampling != nil {
		if sourceAdaptiveSampling.MaxPatterns != nil {
			c.MaxPatterns = *sourceAdaptiveSampling.MaxPatterns
		}
		if sourceAdaptiveSampling.RateLimit != nil {
			c.RateLimit = *sourceAdaptiveSampling.RateLimit
		}
		if sourceAdaptiveSampling.BurstSize != nil {
			c.BurstSize = *sourceAdaptiveSampling.BurstSize
		}
		if sourceAdaptiveSampling.MatchThreshold != nil {
			c.MatchThreshold = *sourceAdaptiveSampling.MatchThreshold
		}
		if sourceAdaptiveSampling.ProtectImportantLogs != nil {
			c.ProtectImportantLogs = *sourceAdaptiveSampling.ProtectImportantLogs
		}
		if sourceAdaptiveSampling.TagPatternHash != nil {
			c.TagPatternHash = *sourceAdaptiveSampling.TagPatternHash
		}
		if sourceAdaptiveSampling.Include != nil {
			c.Include = resolveAdaptiveSamplerFilters(sourceAdaptiveSampling.Include, tok)
			c.IncludeConfigured = true
		}
		if sourceAdaptiveSampling.Exclude != nil {
			c.Exclude = resolveAdaptiveSamplerFilters(sourceAdaptiveSampling.Exclude, tok)
		}
	}

	c = validateAdaptiveSamplerConfig(c)

	details := "unknown source"
	if len(sourceDetails) > 0 {
		details = sourceDetails[0]
	}

	state, _ := resolveSmartSeverityForConfig(&config.LogsConfig{
		Service:                      service,
		ExperimentalAdaptiveSampling: sourceAdaptiveSampling,
	}, details, true)
	if state.Enabled {
		c.SmartSeverityProfilesEnabled = true
		c.Profiles = state.Profiles
		c.SeverityProvider = severityprovider.Current
	}

	return c
}

func resolveNoisyLogDetectionConfig(sourceAdaptiveSampling *config.SourceAdaptiveSamplingOptions, tok *preprocessor.Tokenizer) preprocessor.AdaptiveSamplerConfig {
	return resolveNoisyLogDetectionConfigForService(sourceAdaptiveSampling, tok, "")
}

func resolveNoisyLogDetectionConfigForService(sourceAdaptiveSampling *config.SourceAdaptiveSamplingOptions, tok *preprocessor.Tokenizer, service string, sourceDetails ...string) preprocessor.AdaptiveSamplerConfig {
	c := resolveAdaptiveSamplerConfigForService(sourceAdaptiveSampling, tok, service, sourceDetails...)
	c.DetectionOnly = true
	return c
}

func resolveGlobalAdaptiveSamplerFilters(key string, tok *preprocessor.Tokenizer) ([]preprocessor.AdaptiveSamplerFilter, bool) {
	cfg := pkgconfigsetup.Datadog()
	if !cfg.IsConfigured(key) {
		return nil, false
	}

	var rules []*config.AdaptiveSamplingRule
	if err := structure.UnmarshalKey(cfg, key, &rules, structure.EnableStringUnmarshal); err != nil {
		log.Warnf("Failed to unmarshal adaptive sampler filters from %s, skipping: %v", key, err)
		return nil, true
	}

	return resolveAdaptiveSamplerFilters(rules, tok), true
}

func resolveAdaptiveSamplerFilters(rules []*config.AdaptiveSamplingRule, tok *preprocessor.Tokenizer) []preprocessor.AdaptiveSamplerFilter {
	if len(rules) == 0 {
		return nil
	}
	if tok == nil {
		tok = preprocessor.NewTokenizer(0)
	}

	filters := make([]preprocessor.AdaptiveSamplerFilter, 0, len(rules))
	for _, rule := range rules {
		if rule == nil {
			continue
		}

		filter := preprocessor.AdaptiveSamplerFilter{}
		if rule.Regex != "" {
			compiled, err := regexp.Compile(rule.Regex)
			if err != nil {
				log.Warnf("Invalid adaptive sampler filter regex %q, skipping rule: %v", rule.Regex, err)
				continue
			}
			filter.Regex = compiled
		}
		if rule.Sample != "" {
			filter.SampleTokens, _ = tok.Tokenize([]byte(rule.Sample))
		}
		if filter.Regex == nil && len(filter.SampleTokens) == 0 {
			log.Warn("Adaptive sampler filter rule is empty, skipping")
			continue
		}

		filters = append(filters, filter)
	}
	return filters
}

func resolveSmartSeverityForSource(src *sources.LogSource, emitWarnings bool) (preprocessor.SmartSeverityState, severityeventsdef.ScopeKey) {
	var sourceCfg *config.LogsConfig
	if src != nil {
		sourceCfg = src.Config
	}
	return resolveSmartSeverityForConfig(sourceCfg, adaptiveSamplingSourceDetails(src), emitWarnings)
}

func resolveSmartSeverityForConfig(sourceCfg *config.LogsConfig, sourceDetails string, emitWarnings bool) (preprocessor.SmartSeverityState, severityeventsdef.ScopeKey) {
	low := preprocessor.SamplerProfile{
		RateLimit: pkgconfigsetup.Datadog().GetFloat64("logs_config.experimental_adaptive_sampling.rate_limit"),
		BurstSize: clampBurstSize(pkgconfigsetup.Datadog().GetFloat64("logs_config.experimental_adaptive_sampling.burst_size")),
	}

	var sourceAdaptiveSampling *config.SourceAdaptiveSamplingOptions
	var service string
	if sourceCfg != nil {
		sourceAdaptiveSampling = sourceCfg.ExperimentalAdaptiveSampling
		service = sourceCfg.Service
	}
	if sourceAdaptiveSampling != nil {
		if sourceAdaptiveSampling.RateLimit != nil {
			low.RateLimit = *sourceAdaptiveSampling.RateLimit
		}
		if sourceAdaptiveSampling.BurstSize != nil {
			low.BurstSize = clampBurstSize(*sourceAdaptiveSampling.BurstSize)
		}
	}

	baseState := preprocessor.SmartSeverityState{
		Profiles: [severityeventsdef.NumSeverityLevels]preprocessor.SamplerProfile{
			severityeventsdef.SeverityLow:    low,
			severityeventsdef.SeverityMedium: low,
			severityeventsdef.SeverityHigh:   low,
		},
	}

	var sourceOverrides *config.SourceSmartSeverityProfilesOptions
	if sourceAdaptiveSampling != nil {
		sourceOverrides = sourceAdaptiveSampling.SmartSeverityProfiles
	}

	if !pkgconfigsetup.Datadog().GetBool(smartSeverityProfilesEnabledConfigKey) {
		if emitWarnings && sourceOverrides != nil && (sourceOverrides.Enabled == nil || *sourceOverrides.Enabled) &&
			((sourceOverrides.Enabled != nil && *sourceOverrides.Enabled) || sourceOverrides.Medium != nil || sourceOverrides.High != nil) {
			log.Warnf("config adaptive sampler smart severity profiles for source-specific experimental_adaptive_sampling (%s): smart_severity_profiles overrides ignored because %s is false", sourceDetails, smartSeverityProfilesEnabledConfigKey)
		}
		return baseState, 0
	}

	optInOnly := anomalydetectionconfig.SmartSeverityProfilesOptInOnly(pkgconfigsetup.Datadog())
	var smartSeverityEnabled bool
	if optInOnly {
		if sourceOverrides != nil && sourceOverrides.Enabled != nil {
			smartSeverityEnabled = *sourceOverrides.Enabled
		} else {
			smartSeverityEnabled = isServiceInConfigList(smartSeverityProfilesAllowServicesConfigKey, service)
		}
		if !smartSeverityEnabled {
			if emitWarnings && sourceOverrides != nil && sourceOverrides.Enabled == nil && (sourceOverrides.Medium != nil || sourceOverrides.High != nil) {
				log.Warnf("config adaptive sampler smart severity profiles for source-specific experimental_adaptive_sampling (%s): profile overrides ignored because smart_severity_profiles.enabled is not true and service is not in allow_services while %s is true", sourceDetails, anomalydetectionconfig.SmartSeverityProfilesOptInOnlyConfigKey)
			}
			return baseState, 0
		}
	} else {
		if sourceOverrides != nil && sourceOverrides.Enabled != nil {
			smartSeverityEnabled = *sourceOverrides.Enabled
		} else {
			smartSeverityEnabled = !isServiceInConfigList(smartSeverityProfilesBlockServicesConfigKey, service)
		}
		if !smartSeverityEnabled {
			return baseState, 0
		}
	}

	var key severityeventsdef.ScopeKey
	if optInOnly {
		key = severityeventsdef.ScopeKeyForService(service)
		if key == 0 {
			if emitWarnings {
				log.Warnf("config adaptive sampler smart severity profiles for source-specific experimental_adaptive_sampling (%s): skipped in opt_in_only mode because service is empty", sourceDetails)
			}
			return baseState, 0
		}
	}

	if emitWarnings {
		WarnGlobalSmartSeverityProfileDiscrepancies()
	}
	profiles := resolveSmartSeverityProfiles(low, sourceOverrides)
	if emitWarnings {
		warnSourceSmartSeverityProfileDiscrepancies(profiles, sourceAdaptiveSampling, sourceDetails)
	}
	return preprocessor.SmartSeverityState{
		Enabled:  true,
		Profiles: profiles,
	}, key
}

// buildSmartSeverityCallbacks returns zero-alloc SeverityProvider and SmartSeverityResolver closures sharing the decoder-goroutine lastSource snapshot.
func buildSmartSeverityCallbacks(source *sources.ReplaceableSource, initialSource *sources.LogSource) (func() (severityeventsdef.SeverityLevel, bool), func() (preprocessor.SmartSeverityState, bool)) {
	lastSource := initialSource
	getScope := func() severityeventsdef.ScopeKey {
		if lastSource == nil || lastSource.Config == nil {
			return 0
		}
		return severityeventsdef.ScopeKeyForService(lastSource.Config.Service)
	}
	provider := func() (severityeventsdef.SeverityLevel, bool) {
		return severityprovider.CurrentForScope(getScope)
	}
	resolver := func() (preprocessor.SmartSeverityState, bool) {
		if source == nil {
			return preprocessor.SmartSeverityState{}, false
		}
		current := source.UnderlyingSource()
		if current == lastSource {
			return preprocessor.SmartSeverityState{}, false
		}
		lastSource = current
		state, _ := resolveSmartSeverityForSource(current, true)
		return state, true
	}
	return provider, resolver
}

type optInScopeLease struct {
	mu      sync.Mutex
	source  *sources.ReplaceableSource
	active  bool
	key     severityeventsdef.ScopeKey
	release func()
	unsub   func()
}

func (l *optInScopeLease) syncLocked() {
	var newKey severityeventsdef.ScopeKey
	if l.source != nil {
		_, newKey = resolveSmartSeverityForSource(l.source.UnderlyingSource(), false)
	}
	if newKey == l.key {
		return
	}
	if l.release != nil {
		l.release()
		l.release = nil
	}
	l.key = newKey
	if newKey != 0 {
		l.release = severityprovider.AcquireScope(newKey)
	}
}

func (l *optInScopeLease) start() func() {
	var unsub func()
	if l.source != nil {
		unsub = l.source.OnReplace(l.onReplace)
	}
	l.mu.Lock()
	l.active = true
	l.unsub = unsub
	l.syncLocked()
	l.mu.Unlock()
	return l.stop
}

func (l *optInScopeLease) onReplace() {
	l.mu.Lock()
	if l.active {
		l.syncLocked()
	}
	l.mu.Unlock()
}

func (l *optInScopeLease) stop() {
	l.mu.Lock()
	l.active = false
	unsub := l.unsub
	l.unsub = nil
	if l.release != nil {
		l.release()
		l.release = nil
	}
	l.key = 0
	l.mu.Unlock()
	if unsub != nil {
		unsub()
	}
}

func configureAdaptiveSamplerSeverity(cfg *preprocessor.AdaptiveSamplerConfig, source *sources.ReplaceableSource, initialSource *sources.LogSource) func() func() {
	if !pkgconfigsetup.Datadog().GetBool(smartSeverityProfilesEnabledConfigKey) {
		return nil
	}
	cfg.SeverityProvider, cfg.SmartSeverityResolver = buildSmartSeverityCallbacks(source, initialSource)
	if anomalydetectionconfig.SmartSeverityProfilesOptInOnly(pkgconfigsetup.Datadog()) {
		return (&optInScopeLease{source: source}).start
	}
	return nil
}

func buildLineHandler(source *sources.ReplaceableSource, multiLinePattern *regexp.Regexp, tailerInfo *status.InfoRegistry, outputChan chan *message.Message, detectedPattern *DetectedPattern, tok *preprocessor.Tokenizer, labelerMaxBytes int, baseBytesEstimate int) (LineHandler, func() func()) {
	maxContentSize := config.MaxMessageSizeBytes(pkgconfigsetup.Datadog())
	flushTimeout := config.AggregationTimeout(pkgconfigsetup.Datadog())

	// directOutputFn is used by legacy handlers that bypass the Preprocessor.
	directOutputFn := func(msg *message.Message) { outputChan <- msg }

	initialSource := source.UnderlyingSource()
	sourceConfig := initialSource.Config
	hasMultiLineRule := false
	for _, rule := range sourceConfig.ProcessingRules {
		if rule.Type == config.MultiLine {
			hasMultiLineRule = true
			break
		}
	}
	if !hasMultiLineRule && sourceConfig.LegacyAutoMultiLineEnabled(pkgconfigsetup.Datadog()) {
		return getLegacyAutoMultilineHandler(directOutputFn, multiLinePattern, maxContentSize, source, detectedPattern, tailerInfo), nil
	}

	var sampler preprocessor.Sampler
	var acquireScope func() func()
	mode := resolveSamplerMode(sourceConfig.ExperimentalAdaptiveSampling, sourceConfig.ExperimentalNoisyLogDetection, sourceConfig.ExperimentalNoisyLogDetectionShadowEnabled)
	switch mode {
	case samplerAdaptiveSampling, samplerShadow:
		cfg := resolveAdaptiveSamplerConfigForService(sourceConfig.ExperimentalAdaptiveSampling, tok, sourceConfig.Service, adaptiveSamplingSourceDetails(initialSource))
		cfg.Shadow = mode == samplerShadow
		if cfg.Shadow {
			cfg.IsShadowDisabled = buildIsShadowDisabled(source, initialSource)
		}
		cfg.IsSourceDisabled = buildIsSourceDisabled(source)
		acquireScope = configureAdaptiveSamplerSeverity(&cfg, source, initialSource)
		sampler = preprocessor.NewAdaptiveSampler(cfg, buildSourceTag(source), baseBytesEstimate)
	case samplerNoisyLogDetection:
		cfg := resolveNoisyLogDetectionConfigForService(sourceConfig.ExperimentalAdaptiveSampling, tok, sourceConfig.Service, adaptiveSamplingSourceDetails(initialSource))
		cfg.IsSourceDisabled = buildIsSourceDisabled(source)
		acquireScope = configureAdaptiveSamplerSeverity(&cfg, source, initialSource)
		sampler = preprocessor.NewAdaptiveSampler(cfg, buildSourceTag(source), baseBytesEstimate)
	default:
		sampler = preprocessor.NewNoopSampler()
	}

	// User-configured multiline regex — each line is matched against the regex to detect group
	// boundaries; completed groups are emitted as a single combined message.
	var lineHandler LineHandler
	for _, rule := range source.Config().ProcessingRules {
		if rule.Type == config.MultiLine {
			regexAggregator := preprocessor.NewRegexAggregator(rule.Regex, maxContentSize, false, tailerInfo, "multi_line")
			syncSourceInfo(source, regexAggregator)
			lineHandler = newPreprocessorHandler(regexAggregator, tok, preprocessor.NewNoopLabeler(), sampler, outputChan, preprocessor.NewNoopJSONAggregator(), preprocessor.NewNoopStackTraceAggregator(), flushTimeout, 0)
		}
	}

	if lineHandler != nil {
		return lineHandler, acquireScope
	}

	// Priority order when no user-configured regex rule was set:
	// 1. Auto multiline with aggregation — combines detected groups into one message
	// 2. Pass-through — tokenizes and samples every line individually
	if source.Config().AutoMultiLineEnabled(pkgconfigsetup.Datadog()) {
		labeler := buildAutoMultilineLabeler(source.Config().AutoMultiLineOptions, source.Config().AutoMultiLineSamples, tailerInfo)
		combiningAggregator := preprocessor.NewCombiningAggregator(maxContentSize,
			pkgconfigsetup.Datadog().GetBool("logs_config.tag_truncated_logs"),
			pkgconfigsetup.Datadog().GetBool("logs_config.tag_multi_line_logs"),
			tailerInfo)
		enableJSON := pkgconfigsetup.Datadog().GetBool("logs_config.auto_multi_line.enable_json_aggregation")
		if source.Config().AutoMultiLineOptions != nil && source.Config().AutoMultiLineOptions.EnableJSONAggregation != nil {
			enableJSON = *source.Config().AutoMultiLineOptions.EnableJSONAggregation
		}
		var jsonAgg preprocessor.JSONAggregator = preprocessor.NewNoopJSONAggregator()
		if enableJSON {
			jsonAgg = preprocessor.NewJSONAggregator(pkgconfigsetup.Datadog().GetBool("logs_config.auto_multi_line.tag_aggregated_json"), maxContentSize)
		}
		stackTraceParsers := resolveStackTraceParsers(source)
		stackTraceAgg := preprocessor.NewStackTraceAggregatorFromNames(stackTraceParsers, maxContentSize,
			pkgconfigsetup.Datadog().GetBool("logs_config.tag_multi_line_logs"))
		return newPreprocessorHandler(combiningAggregator, tok, labeler, sampler, outputChan, jsonAgg, stackTraceAgg, flushTimeout, labelerMaxBytes), acquireScope
	}
	return newPreprocessorHandler(preprocessor.NewPassThroughAggregator(maxContentSize), tok, preprocessor.NewNoopLabeler(), sampler, outputChan, preprocessor.NewNoopJSONAggregator(), preprocessor.NewNoopStackTraceAggregator(), flushTimeout, 0), acquireScope
}

// resolveStackTraceParsers returns the list of enabled stack trace parser
// names for the given source, respecting per-source overrides.
func resolveStackTraceParsers(source *sources.ReplaceableSource) []string {
	opts := source.Config().AutoMultiLineOptions
	if opts != nil && opts.StackTraceParsers != nil {
		return *opts.StackTraceParsers
	}
	return pkgconfigsetup.Datadog().GetStringSlice("logs_config.auto_multi_line.stack_trace_parsers")
}

func validateAdaptiveSamplerConfig(c preprocessor.AdaptiveSamplerConfig) preprocessor.AdaptiveSamplerConfig {
	if c.MaxPatterns <= 0 {
		c.MaxPatterns = 1
	}

	c.BurstSize = clampBurstSize(c.BurstSize)

	return c
}

// clampBurstSize floors burstSize at 1, avoiding negative starting credits.
func clampBurstSize(burstSize float64) float64 {
	if burstSize <= 0 {
		return 1
	}
	return burstSize
}

func getLegacyAutoMultilineHandler(outputFn func(*message.Message), multiLinePattern *regexp.Regexp, maxContentSize int, source *sources.ReplaceableSource, detectedPattern *DetectedPattern, tailerInfo *status.InfoRegistry) LineHandler {

	if multiLinePattern != nil {
		log.Info("Found a previously detected pattern - using multiline handler")

		// Save the pattern again for the next rotation
		detectedPattern.Set(multiLinePattern)

		lh := NewMultiLineHandler(outputFn, multiLinePattern, config.AggregationTimeout(pkgconfigsetup.Datadog()), maxContentSize, true, tailerInfo, "legacy_auto_multi_line")
		syncSourceInfo(source, lh)
		return lh
	}
	return buildLegacyAutoMultilineHandlerFromConfig(outputFn, maxContentSize, source, detectedPattern, tailerInfo)
}

func buildLegacyAutoMultilineHandlerFromConfig(outputFn func(*message.Message), maxContentSize int, source *sources.ReplaceableSource, detectedPattern *DetectedPattern, tailerInfo *status.InfoRegistry) *LegacyAutoMultilineHandler {
	linesToSample := source.Config().AutoMultiLineSampleSize
	if linesToSample <= 0 {
		linesToSample = pkgconfigsetup.Datadog().GetInt("logs_config.auto_multi_line_default_sample_size")
	}
	matchThreshold := source.Config().AutoMultiLineMatchThreshold
	if matchThreshold == 0 {
		matchThreshold = pkgconfigsetup.Datadog().GetFloat64("logs_config.auto_multi_line_default_match_threshold")
	}
	additionalPatterns := pkgconfigsetup.Datadog().GetStringSlice("logs_config.auto_multi_line_extra_patterns")
	additionalPatternsCompiled := []*regexp.Regexp{}

	for _, p := range additionalPatterns {
		compiled, err := regexp.Compile("^" + p)
		if err != nil {
			log.Warn("logs_config.auto_multi_line_extra_patterns containing value: ", p, " is not a valid regular expression")
			continue
		}
		additionalPatternsCompiled = append(additionalPatternsCompiled, compiled)
	}

	matchTimeout := time.Second * pkgconfigsetup.Datadog().GetDuration("logs_config.auto_multi_line_default_match_timeout")
	return NewLegacyAutoMultilineHandler(
		outputFn,
		maxContentSize,
		linesToSample,
		matchThreshold,
		matchTimeout,
		config.AggregationTimeout(pkgconfigsetup.Datadog()),
		source,
		additionalPatternsCompiled,
		detectedPattern,
		tailerInfo,
	)
}

// New returns an initialized Decoder
func New(InputChan chan *message.Message, OutputChan chan *message.Message, framer *framer.Framer, lineParser LineParser, lineHandler LineHandler, detectedPattern *DetectedPattern) Decoder {
	return &decoderImpl{
		inputChan:       InputChan,
		outputChan:      OutputChan,
		framer:          framer,
		lineParser:      lineParser,
		lineHandler:     lineHandler,
		detectedPattern: detectedPattern,
	}
}

// Start starts the Decoder
func (d *decoderImpl) Start() {
	if d.onStart != nil {
		d.onStop = d.onStart()
		d.onStart = nil
	}
	go d.run()
}

// Stop stops the Decoder
func (d *decoderImpl) Stop() {
	// stop the entire decoder by closing the input.  This will "bubble" through the
	// components and eventually cause run() to finish, closing OutputChan.
	close(d.InputChan())
}

func (d *decoderImpl) run() {
	defer func() {
		// Flush any remaining output in component order, and then close the
		// output channel. The framer flush gives the FrameMatcher a chance to
		// emit buffered data that was waiting for a delimiter that never
		// arrived (e.g. non-transparent syslog without a trailing LF).
		d.framer.Flush()
		d.lineParser.flush()
		d.lineHandler.flush()
		if d.onStop != nil {
			d.onStop()
		}
		close(d.outputChan)
	}()
	for {
		select {
		case msg, isOpen := <-d.InputChan():
			if !isOpen {
				// InputChan has been closed, no more lines are expected
				return
			}

			d.framer.Process(msg)

		case <-d.lineParser.flushChan():
			log.Debug("Flushing line parser because the flush timeout has been reached.")
			d.lineParser.flushTimedOut()

		case <-d.lineHandler.flushChan():
			log.Debug("Flushing line handler because the flush timeout has been reached.")
			d.lineHandler.flush()
		}
	}
}

// GetLineCount returns the number of decoded lines
func (d *decoderImpl) GetLineCount() int64 {
	// for the moment, this counts _frames_, which aren't quite the same but
	// close enough for logging purposes
	return d.framer.GetFrameCount()
}

// GetDetectedPattern returns a detected pattern (if any)
func (d *decoderImpl) GetDetectedPattern() *regexp.Regexp {
	if d.detectedPattern == nil {
		return nil
	}
	return d.detectedPattern.Get()
}
