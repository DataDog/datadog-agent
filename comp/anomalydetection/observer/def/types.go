// Unless explicitly stated otherwise all files in this repository are licensed
// under the Apache License Version 2.0.
// This product includes software developed at Datadog (https://www.datadoghq.com/).
// Copyright 2016-present Datadog, Inc.

// Package observer provides a component for observing data flowing through the agent.
//
// The observer component allows other components to report metrics, logs, and other
// signals for sampling and analysis. It provides lightweight handles that can be
// passed to data pipelines without adding significant overhead.
package observer

import (
	"strconv"
	"strings"

	severityeventsdef "github.com/DataDog/datadog-agent/comp/anomalydetection/severityevents/def"
	"github.com/DataDog/datadog-agent/pkg/metrics"
	"github.com/DataDog/datadog-agent/pkg/tagset"
)

// UnknownType represents a metric whose type is unavailable during replay.
const UnknownType metrics.MetricType = -1

// Handle is the lightweight observation interface passed to other components.
type Handle interface {
	// ObserveMetric observes a metric with the metrics pipeline's resolved
	// aggregation identity. A zero contextKey asks the observer to derive it
	// from the resolved name, host, and tags after tag-dependent rules and
	// before key-dependent filtering and storage.
	ObserveMetric(sample MetricView, contextKey uint64)

	// ObserveLog observes a log message.
	ObserveLog(msg LogView)
}

// HandleFunc is a function that returns a handle for a named source.
type HandleFunc func(name string) Handle

// MetricView provides read-only access to a metric sample.
//
// MetricView is valid only for the duration of ObserveMetric. Implementations
// must copy values they need before returning, except for GetTags, whose
// backing-storage lifetime is documented below.
type MetricView interface {
	GetName() string
	GetValue() float64
	// GetTags returns the final tags used by the metrics pipeline for this sample.
	// Its backing slices must remain immutable and valid after ObserveMetric returns.
	GetTags() tagset.CompositeTags
	// GetHost returns the host dimension carried separately from metric tags.
	GetHost() string
	// GetTimestampUnix returns the sample timestamp in Unix seconds.
	GetTimestampUnix() int64
	GetSampleRate() float64
	GetMetricType() metrics.MetricType
}

// LogView provides read-only access to a log message.
//
// This interface exists to prevent data races. Implementations must not store
// the LogView itself. Snapshot needed values synchronously; Tags may be retained.
type LogView interface {
	// GetSource returns the original log source (for example "containerd",
	// "nginx", "kubelet", or "datadog-agent") used by log processing rules.
	// This is distinct from the observer handle namespace (such as "logs").
	GetSource() string
	// GetService returns the resolved log service name, or empty if unset.
	GetService() string
	GetContent() string
	GetStatus() string
	// Tags returns tags that remain immutable and valid after ObserveLog returns.
	Tags() []string
	GetHostname() string
	// GetTimestampUnixMilli returns the agent ingestion timestamp in Unix milliseconds.
	// This is not the log's own timestamp — it reflects when the agent received the log,
	// and is used for internal pipeline latency tracking.
	GetTimestampUnixMilli() int64
}

// LogMetricsExtractor transforms observed logs into metrics.
// Implementations should be fast since they run synchronously on every observed
// log. Extractors may keep lightweight internal state when needed for pattern
// tracking or context enrichment.
type LogMetricsExtractor interface {
	// Name returns the extractor name for debugging and logging.
	Name() string
	// ProcessLog examines a log and returns any derived metrics.
	ProcessLog(log LogView) LogMetricsExtractorOutput
}

// LogObserver is an optional interface that Detectors can implement to
// receive log observations. This allows detectors to incorporate log signals
// without going through the metrics extraction path.
type LogObserver interface {
	Detector
	ProcessLog(log LogView)
}

// MetricOutput is a timeseries value derived from log analysis.
// The storage keeps sum/count summaries so aggregation is specified at read
// time, not write time.
type MetricOutput struct {
	MetricType metrics.MetricType
	Name       string
	Value      float64
	Host       string
	// Tags is an immutable view retained by the observer storage.
	Tags       tagset.CompositeTags
	Context    MetricContext // stored on the series when HasContext is true
	HasContext bool
}

// LogMetricsExtractorOutput is what we obtain when we process a log with a log metrics extractor.
type LogMetricsExtractorOutput struct {
	Metrics []MetricOutput
	// EvictedMetricNames lists metric names whose series should be removed from
	// storage (e.g. after extractor LRU eviction or garbage collection).
	EvictedMetricNames []string
}

// SeriesDescriptor is the fully resolved identity of a time series.
// It carries namespace, metric name, tags, and aggregation — everything
// needed to display, key, and compare series across correlators and API.
type SeriesDescriptor struct {
	// Namespace identifies the component that produced this metric
	// (e.g. an extractor name like "log_metrics_extractor", or "dogstatsd").
	Namespace string
	// Name is the base metric name (e.g. "log.pattern.<hash>.count", "cpu.user").
	Name string
	// Host is the host dimension carried separately from Tags.
	Host string
	// Tags are immutable, unordered series-level tags.
	Tags tagset.CompositeTags
	// Aggregate is the aggregation applied when reading the series.
	Aggregate Aggregate
}

// String returns a human-readable representation (e.g. "cpu.user:avg").
// Namespace and tags are not included — use DisplayName() for that.
func (sd SeriesDescriptor) String() string {
	if sd.Name == "" {
		return ""
	}
	if sd.Aggregate == AggregateNone {
		return sd.Name
	}
	return sd.Name + ":" + AggregateString(sd.Aggregate)
}

// DisplayName returns a display string with tags (e.g. "cpu.user:avg{host:web-1}").
func (sd SeriesDescriptor) DisplayName() string {
	base := sd.String()
	if sd.Tags.Len() == 0 && sd.Host == "" {
		return base
	}
	var b strings.Builder
	b.WriteString(base)
	b.WriteByte('{')
	if sd.Host != "" && !sd.Tags.Find(func(tag string) bool { return tag == "host:"+sd.Host }) {
		b.WriteString("host:")
		b.WriteString(sd.Host)
		if sd.Tags.Len() > 0 {
			b.WriteByte(',')
		}
	}
	b.WriteString(sd.Tags.Join(","))
	b.WriteByte('}')
	return b.String()
}

// Key returns a stable string suitable for use as a map key. Tags are
// unordered, so visit them in lexical order without flattening or copying the
// read-only CompositeTags view. Duplicate tags do not change identity.
// Format: "namespace|name:agg|host|tag1,tag2,...".
func (sd SeriesDescriptor) Key() string {
	var b strings.Builder
	b.WriteString(sd.Namespace)
	b.WriteByte('|')
	b.WriteString(sd.Name)
	b.WriteByte(':')
	b.WriteString(AggregateString(sd.Aggregate))
	b.WriteByte('|')
	b.WriteString(sd.Host)
	b.WriteByte('|')
	var previous string
	havePrevious := false
	for {
		var next string
		found := false
		sd.Tags.ForEach(func(tag string) {
			if (!havePrevious || tag > previous) && (!found || tag < next) {
				next = tag
				found = true
			}
		})
		if !found {
			break
		}
		if havePrevious {
			b.WriteByte(',')
		}
		b.WriteString(next)
		previous = next
		havePrevious = true
	}
	return b.String()
}

// SeriesRef is a compact numeric handle for a stored time series.
// Storage assigns a unique SeriesRef when a series key is first created. The
// ref remains stable while the series is live and is never reused; after
// eviction it is invalid for the remainder of the storage instance lifetime.
type SeriesRef int

// QueryHandle pairs a storage series ref with its aggregate, providing
// enough information to produce the compact ID ("42:avg") that the API
// uses as a join key across endpoints.
type QueryHandle struct {
	Ref       SeriesRef
	Aggregate Aggregate
}

// CompactID returns the compact series identifier (e.g. "42:avg").
func (q QueryHandle) CompactID() string {
	return strconv.Itoa(int(q.Ref)) + ":" + AggregateString(q.Aggregate)
}

// ScorerContributor is one storage-backed metric contributing to a scorer
// episode. The reporter resolves Handle to a display name only when the event
// is rendered.
type ScorerContributor struct {
	Handle       QueryHandle
	Weight       float64
	Share        float64
	DetectorName string  `json:",omitempty"`
	Baseline     float64 `json:",omitempty"`
	Current      float64 `json:",omitempty"`
	IsSlope      bool    `json:",omitempty"`
}

// AnomalyType distinguishes the source type of an anomaly.
type AnomalyType string

const (
	// AnomalyTypeMetric is a metric-based anomaly detected by a detector.
	AnomalyTypeMetric AnomalyType = "metric"
	// AnomalyTypeLog is a log-based anomaly emitted directly by a log observer,
	// bypassing the metrics extraction pipeline.
	AnomalyTypeLog AnomalyType = "log"
)

// EvidenceKind describes the meaning of a detection; it is not its confidence.
type EvidenceKind string

// EvidenceFailure marks an observed failure, such as repeated application
// errors, rather than a statistical deviation.
const EvidenceFailure EvidenceKind = "failure"

// Anomaly is a detected anomaly event.
// Anomalies represent a point in time where something anomalous was detected.
type Anomaly struct {
	// Type distinguishes log-based anomalies from metric-based ones.
	// Defaults to AnomalyTypeMetric if not set.
	Type AnomalyType
	// Source is the fully resolved series identity (namespace, name, tags, aggregate).
	Source SeriesDescriptor
	// SourceRef is the storage handle for this anomaly's series, enabling
	// direct compact ID lookups without string-key reconstruction. Nil for
	// standalone scorer inputs without storage. Detector outputs must set it.
	SourceRef *QueryHandle
	// DetectorName identifies which detector produced this anomaly.
	DetectorName string
	MetricKind   MetricKind // Registration kind; legacy detectors leave UNSET.
	// Evidence marks qualified failure evidence independently of statistical confidence.
	Evidence EvidenceKind
	// FailureWeight is the minimum scorer weight while this failure evidence is
	// fresh. Failure detectors set it from their own configuration; zero leaves
	// the ordinary contribution.
	FailureWeight float64
	// Context carries optional enrichment about the originating signal, such as
	// a synthesized pattern and example source data.
	Context   *MetricContext
	Timestamp int64    // when the anomaly was detected (unix seconds)
	Score     *float64 // confidence/severity score (nil if not available)
	// SamplingIntervalSec is the median interval between consecutive data points
	// for the source series, in seconds. Set by scan detectors (ScanMW, ScanWelch)
	// at detection time from the actual point buffer. Zero if unknown.
	// Correlators use this to dynamically scale proximity windows so that
	// slow-sampling series (e.g. 15s redis check) can join clusters formed
	// by faster-sampling series (e.g. 10s trace stats).
	SamplingIntervalSec int64
	// DebugInfo contains detector-specific debug information explaining the detection.
	DebugInfo *AnomalyDebugInfo
	// LevelChange carries before/after levels of a detected change. Internal
	// detection evidence, not a reporter payload.
	LevelChange *LevelChangeEvidence `json:"-"`
}

func (a Anomaly) DetectorAlgorithm() string {
	names := strings.Split(a.DetectorName, ":")
	return names[len(names)-1]
}

// LevelChangeEvidence holds the two levels of a detected change, in source
// series units. Scan detectors set both to the medians around their split.
type LevelChangeEvidence struct {
	// BeforeMedian is the level of the pre-change segment.
	BeforeMedian float64
	// AfterMedian is the level of the post-change segment.
	AfterMedian float64
}

// AnomalyDebugInfo provides detailed information about why an anomaly was detected.
type AnomalyDebugInfo struct {
	// Failure rule identity and window, captured for output formatting.
	FailureRule          string `json:"-"`
	FailureWindowSeconds int64  `json:"-"`
	FailureMinIntervals  int    `json:"-"`
	// Baseline statistics
	BaselineStart  int64   // timestamp of baseline period start
	BaselineEnd    int64   // timestamp of baseline period end
	BaselineMean   float64 // mean of baseline
	BaselineMedian float64 // median of baseline
	BaselineStddev float64 // stddev of baseline
	BaselineMAD    float64 // MAD of baseline

	// Detection parameters
	Threshold      float64 // threshold that was crossed
	CurrentValue   float64 // value at detection time
	DeviationSigma float64 // how many sigmas from baseline

	// Change-point test details. ScanMW and ScanWelch retain these values so
	// output formatters can explain a detected change without detector state.
	PValue        float64 `json:"-"`
	EffectSize    float64 `json:"-"`
	TestStatistic float64 `json:"-"` // ScanWelch's absolute Welch t statistic
	// IsSlope is true when BaselineMedian, CurrentValue, and BaselineMAD
	// represent per-second slopes (change per second) rather than raw values.
	IsSlope bool `json:"-"`

	// BOCPD retains both trigger measurements because either one can open an
	// alert. BOCPDTrigger identifies which threshold caused this anomaly.
	BOCPDTrigger         BOCPDTrigger `json:"-"`
	BOCPDChangePointProb float64      `json:"-"`
	BOCPDShortRunMass    float64      `json:"-"`
	BOCPDShortRunLength  int          `json:"-"`

	// Holt residual model values captured before detector state is updated.
	Forecast  float64 `json:"-"`
	Residual  float64 `json:"-"`
	HoltLevel float64 `json:"-"`
	HoltTrend float64 `json:"-"`
	ValueMADs float64 `json:"-"`

	// TukeyBiweightSampleCount is the baseline window size used by the Tukey
	// biweight detector.
	TukeyBiweightSampleCount int     `json:"-"`
	TukeyBiweightZScore      float64 `json:"-"`
}

// BOCPDTrigger identifies the BOCPD condition that opened an anomaly.
type BOCPDTrigger uint8

const (
	BOCPDTriggerUnknown BOCPDTrigger = iota
	BOCPDTriggerChangePointProbability
	BOCPDTriggerShortRunMass
)

// ReportOutput is the output model passed to reporters after each advance cycle.
// It carries enough data for reporters to act without reaching back into engine internals.
type ReportOutput struct {
	// AdvancedToSec is the data time the engine advanced to.
	AdvancedToSec int64
	// NewAnomalies are anomalies detected in this advance cycle.
	NewAnomalies []Anomaly
	// ActiveCorrelations are the current correlation patterns across all correlators.
	ActiveCorrelations []ActiveCorrelation
}

// Series is a time series with simple timestamp/value points.
// This is the simplified view passed to SeriesDetector.
type Series struct {
	Namespace string
	Name      string
	Host      string
	Tags      tagset.CompositeTags
	Points    []Point
}

// Point is a single timestamp/value pair.
type Point struct {
	Timestamp int64
	Value     float64
}

// DetectionResult contains outputs from anomaly detection.
type DetectionResult struct {
	Anomalies []Anomaly
}

// SeriesDetector analyzes a time series for anomalies.
// Implementations should be stateless and just do math on the points.
type SeriesDetector interface {
	// Name returns the analysis name for debugging.
	Name() string
	// Ready reports whether at least one series has reached the detector's
	// actual scoring condition. It is monotonic until Reset.
	Ready() bool
	// Detect examines a series and returns any detected anomalies.
	Detect(series Series) DetectionResult
}

// CorrelatorEventKind identifies the type of a correlator lifecycle event.
type CorrelatorEventKind int

const (
	// CorrelatorEventEpisodeStarted fires when the scorer enters its configured episode threshold.
	CorrelatorEventEpisodeStarted CorrelatorEventKind = iota + 1
	// CorrelatorEventEpisodeEnded fires when the scorer leaves its configured episode threshold.
	CorrelatorEventEpisodeEnded
	// CorrelatorEventCorrelationDetected fires when a correlator observes a
	// pattern for the first time (or after it has gone inactive and recurred).
	CorrelatorEventCorrelationDetected
)

// CorrelatorEvent is a typed lifecycle event produced by a correlator during Advance.
// Reporters receive these via ReportOutput.CorrelatorEvents and can emit backend
// notifications without relying on the one-shot dedup logic in ActiveCorrelations.
// Correlators own recurrence detection and produce CorrelationDetected events via
// a shared emitter; scorer-type correlators produce EpisodeStarted/EpisodeEnded.
type CorrelatorEvent struct {
	Kind CorrelatorEventKind
	// CorrelatorName identifies the correlator that produced this event.
	CorrelatorName string
	// Timestamp is the data time (unix seconds) when the event occurred.
	Timestamp int64
	// HistoricalTimestamp is the Medium or High crossing for a scorer
	// EpisodeStarted. It equals Timestamp for live events and is earlier for
	// replayed evidence. Timestamp remains the start of the delivered episode.
	HistoricalTimestamp int64
	// Correlation is the pattern associated with this event.
	// For EpisodeStarted: the newly opened episode (no end time yet).
	// For EpisodeEnded: the closed episode with the final LastUpdated.
	// For CorrelationDetected: the full active correlation at first-seen time.
	Correlation ActiveCorrelation
	// FromLevel and ToLevel carry the scorer severity transition.
	// Populated only for EpisodeStarted/EpisodeEnded; zero for CorrelationDetected.
	FromLevel severityeventsdef.SeverityLevel
	ToLevel   severityeventsdef.SeverityLevel
	// Contributors is the scorer's short-lived contributor snapshot. It is
	// populated only for EpisodeStarted events.
	Contributors []ScorerContributor
	// EWMA carries the scorer EWMA at episode start, or the peak EWMA observed
	// during the episode for EpisodeEnded.
	EWMA float64
	// Threshold is the scorer threshold configured for the episode transition.
	Threshold float64
	// ActiveSeriesCount is the number of unique anomalous series retained in
	// the scorer's contributor window at EpisodeStarted.
	ActiveSeriesCount int
}

// Correlator accumulates anomaly events and produces correlated patterns.
// Correlators are stateful and cluster/filter/summarize anomaly streams.
//
// The lifecycle is: ProcessAnomaly to feed anomalies, Advance to trigger
// time-based maintenance (eviction, window finalization), and
// ActiveCorrelations to read current state.
type Correlator interface {
	// Name returns the correlator name for debugging.
	Name() string
	// ProcessAnomaly receives an anomaly event for accumulation.
	ProcessAnomaly(a Anomaly)
	// Advance performs time-based maintenance (eviction, window finalization)
	// up to the given data time. Callers should invoke this after each
	// detection cycle so correlators can manage their windows.
	Advance(dataTime int64)
	// ActiveCorrelations returns currently detected correlation patterns.
	ActiveCorrelations() []ActiveCorrelation
	// PendingEvents returns and drains typed lifecycle events accumulated during
	// the last Advance call. The caller owns the returned slice; the correlator
	// discards it after this call. Returns nil when no events are pending.
	// Correlators with no lifecycle events (e.g. time-cluster) always return nil.
	PendingEvents() []CorrelatorEvent
	// Reset clears all internal state for reanalysis.
	Reset()
}

// AnomalyScorerConfig holds the tunable parameters for the anomaly scoring pipeline.
type AnomalyScorerConfig struct {
	// Alpha is the EWMA smoothing factor (0 < α ≤ 1). Lower = smoother.
	Alpha float64 `json:"alpha"`
	// SaturationK is the saturation constant k: saturation = 1−exp(−n/k).
	// Calibrated against the window count (unique anomalous series), not per-second count.
	SaturationK float64 `json:"saturation_k"`
	// WindowSecs is the number of seconds a series stays in the active deduplication
	// window. A series seen at time t expires after t+WindowSecs. The saturation
	// function is applied to the number of unique series in the window, not to the
	// per-second event count.
	WindowSecs int64 `json:"window_secs"`
	// ReorderingWindowSecs bounds how far late evidence can revise the score; zero disables replay.
	ReorderingWindowSecs int64 `json:"anomaly_reordering_window_secs"`
	// LateAnomalyBehavior controls late evidence older than the reordering window.
	LateAnomalyBehavior string `json:"late_anomaly_behavior"`
	// ScoringAlgorithm selects how active series weights and counts combine into the EWMA input.
	ScoringAlgorithm string `json:"scoring_algorithm"`
	// LowThreshold is the EWMA level defining the Low/Medium severity boundary.
	LowThreshold float64 `json:"low_threshold"`
	// HighThreshold is the EWMA level defining the Medium/High severity boundary.
	HighThreshold float64 `json:"high_threshold"`
	// MarginPct is the hysteresis margin as a fraction of HighThreshold.
	// effectiveMargin = HighThreshold × MarginPct.
	MarginPct float64 `json:"margin_pct"`
	// DetectorThresholds overrides the default score-to-level boundaries for
	// specific detector names. Each entry is [low, medium, high, xhigh] thresholds.
	// Detectors not in this map default to level 2 (Medium) regardless of their score.
	DetectorThresholds map[string][4]float64 `json:"detector_thresholds,omitempty"`
	// MaxBuckets overrides the number of AnomalyScoreBucket entries retained in
	// ScoreState(). 0 (default) means "cap at WindowSecs", which is the
	// correct behaviour for the live agent. Set to a large positive value
	// (e.g. math.MaxInt64) to keep an unlimited history for offline replay.
	MaxBuckets int64 `json:"max_buckets,omitempty"`
}

// AnomalyScoreBucket is the per-second telemetry unit emitted by the scorer.
// One bucket is produced for every 1-second tick, even if it has no anomalies.
type AnomalyScoreBucket struct {
	// Second is the Unix timestamp (floor) for this bucket.
	Second int64 `json:"second"`
	// Bins[L] is the number of deduplicated anomalies at level L (0=VeryLow … 4=XHigh).
	Bins [5]int `json:"bins"`
	// Count is the total number of anomalies in this bucket (sum of Bins).
	Count int `json:"count"`
	// WeightSum is the sum of level weights for all anomalies in this bucket.
	WeightSum float64 `json:"weight_sum"`
	// Ewma is the EWMA value after processing this bucket.
	Ewma float64 `json:"ewma"`
}

// AnomalyScoreState is the accumulated telemetry snapshot from the scorer.
type AnomalyScoreState struct {
	Buckets []AnomalyScoreBucket `json:"buckets"`
	Config  AnomalyScorerConfig  `json:"config"`
}

// Reporter receives reports and displays or delivers them.
type Reporter interface {
	// Name returns the reporter name for debugging.
	Name() string
	// Report delivers a report to its destination (stdout, file, webserver, etc).
	Report(report ReportOutput)
}

// ActiveCorrelation represents a detected correlation pattern.
type ActiveCorrelation struct {
	Pattern string // pattern name, e.g. "kernel_bottleneck"
	Title   string // display title, e.g. "Correlated: Kernel network bottleneck"
	// Members are the fully resolved series descriptors participating in this correlation.
	Members     []SeriesDescriptor
	Anomalies   []Anomaly // the actual anomalies that triggered this correlation
	FirstSeen   int64     // when pattern first matched (unix seconds, from data)
	LastUpdated int64     // most recent contributing signal (unix seconds, from data)
	// HistoricalFirstSeen is the corrected historical onset, when the episode
	// was delivered later than the data time that crossed the threshold. Zero
	// means the delivered FirstSeen is already historical.
	HistoricalFirstSeen int64
}

// RawAnomalyState provides read access to raw anomalies before correlation processing.
// Used by test bench reporters to display individual detector outputs.
type RawAnomalyState interface {
	// RawAnomalies returns retained detector output when replay/debug history is enabled.
	// Live production observers deliberately retain no full anomaly history.
	RawAnomalies() []Anomaly
}

// TelemetryNamespace is the storage namespace used for observer-internal debug
// metrics (e.g. testbench UI charts). Detectors must not treat it as workload data.
const TelemetryNamespace = "telemetry"

// AgentNamespace is the storage namespace used for internal agent telemetry
// while normalizing datadog.* metrics before they are dropped.
const AgentNamespace = "agent"

// SeriesFilter specifies criteria for selecting series.
type SeriesFilter struct {
	MetricType  *metrics.MetricType  // nil means any input type
	MetricTypes []metrics.MetricType // empty means any type; intersects MetricType
	MetricKind  *MetricKind          // nil means any inferred kind, including UNSET
	Namespace   string               // exact match (empty = any)
	Host        string               // exact match (empty = any)
	NamePattern string               // prefix match (empty = any)
	TagMatchers map[string]string    // required tag key=value pairs
	// ExcludeNamespaces skips series whose namespace is in this list. It is only
	// applied when Namespace is empty (list-all mode). An explicit Namespace match
	// ignores ExcludeNamespaces so callers can still list internal series when needed.
	ExcludeNamespaces []string
}

// WorkloadSeriesFilter returns a filter for anomaly detectors: all namespaces
// except TelemetryNamespace.
func WorkloadSeriesFilter() SeriesFilter {
	return SeriesFilter{ExcludeNamespaces: []string{TelemetryNamespace}}
}

// SeriesMeta describes a series discovered via ListSeries.
// The Ref field is a stable numeric identifier for use in hot-path methods.
type SeriesMeta struct {
	// MetricType is the first known input type, shared by all points in the series.
	MetricType metrics.MetricType
	MetricKind MetricKind
	Ref        SeriesRef
	Namespace  string
	Name       string
	Host       string
	Tags       tagset.CompositeTags
}

// MetricKind represents the inferred shape of a metric series.
type MetricKind uint8

const (
	// UNSET indicates the series has not been classified yet (insufficient history).
	UNSET MetricKind = iota
	// UNKNOWN indicates the series has enough history, but no supported shape matches.
	UNKNOWN
	// STABLE indicates the series hovers around a constant level.
	STABLE
	// LINEAR indicates the series follows a sustained linear trend.
	LINEAR
)

// String returns a lowercase label for the metric kind.
func (k MetricKind) String() string {
	switch k {
	case UNSET:
		return "unset"
	case UNKNOWN:
		return "unknown"
	case STABLE:
		return "stable"
	case LINEAR:
		return "linear"
	default:
		return "unknown"
	}
}

// KindTransition describes a confirmed metric kind transition for a series.
type KindTransition struct {
	Ref  SeriesRef
	From MetricKind
	To   MetricKind
}

// MetricKindMatcherConfig configures the metric kind matcher window and transition confirmation threshold.
type MetricKindMatcherConfig struct {
	// MinPoints is the minimum number of visible points before classification runs.
	MinPoints int `json:"min_points"`
	// MaxPoints bounds the history window used for classification.
	MaxPoints int `json:"max_points"`
	// TransitionConfirmations is the number of consecutive fresh-data-backed
	// predictions required to replace an already-assigned kind.
	TransitionConfirmations int `json:"transition_confirmations"`
}

// MetricKindMatcher evaluates series windows and manages transition confirmation state.
// The caller owns the committed kind and applies returned transitions synchronously.
// Matcher methods are called by a single owner, not concurrently.
type MetricKindMatcher interface {
	// Window returns the bounded history requirement for classification.
	Window() DetectorPointWindow

	// Classify evaluates the supplied window without updating per-series state.
	// The caller supplies a complete, chronological, visible window.
	Classify(points []Point) MetricKind

	// Observe evaluates a chronological window of points up to dataTime against
	// the series' current committed kind in storage, returning a confirmed transition
	// when qualified. Points are borrowed and must not be retained by the matcher.
	Observe(ref SeriesRef, currentKind MetricKind, points []Point, dataTime int64) (KindTransition, bool)

	// RemoveSeries clears matcher state for evicted series.
	RemoveSeries(refs []SeriesRef)

	// Reset clears all matcher state.
	Reset()
}

// Aggregate specifies which statistic to extract from summary stats.
type Aggregate int

const (
	AggregateNone Aggregate = iota
	AggregateAverage
	AggregateSum
	AggregateCount
)

// AggregateString returns a short string label for the aggregation type.
func AggregateString(agg Aggregate) string {
	switch agg {
	case AggregateNone:
		return "none"
	case AggregateAverage:
		return "avg"
	case AggregateSum:
		return "sum"
	case AggregateCount:
		return "count"
	default:
		return "unknown"
	}
}

// MetricContext describes the origin of a synthesized metric.
type MetricContext struct {
	// Pattern is the normalized pattern that generated this metric (e.g. a log signature).
	Pattern string
	// Example is a recent raw input that matched the pattern.
	Example string
	// Source identifies the originating component or data stream.
	Source string
	// Service identifies the resolved service (LogView.GetService takes precedence over service: tag fallback).
	Service string
	// SplitTags carries the tag-group key/value pairs (source, service, env, host) that
	// scoped the sub-clusterer which produced this metric. Nil when no split tags apply.
	SplitTags map[string]string
}

// StorageReader provides read access to time series data.
// Detectors use this to pull whatever data they need.
//
// Use ListSeries to discover series and obtain their numeric handles.
// All hot-path methods take a SeriesRef for O(1) lookups.
//
// Reading points: ForEachPoint and GetSeriesRange both read the same data;
// they differ in allocation cost and ownership model.
//
//   - ForEachPoint reuses a pooled buffer internally — effectively zero
//     allocation at steady state. The callback sees each point exactly once
//     and must not retain the *Series pointer. Prefer this for streaming or
//     incremental callers that process points one at a time.
//
//   - GetSeriesRange allocates a fresh []Point each call. The caller owns the
//     returned data and may slice, index, or store it freely. Prefer this when
//     the detector needs random access to the full window (e.g. baseline
//     estimation, cross-series alignment).
//
// Use PointCountUpTo and WriteGeneration to cheaply detect new data before
// reading points.
type StorageReader interface {
	// ListSeries returns metadata for all series matching the filter.
	ListSeries(filter SeriesFilter) []SeriesMeta

	// GetSeriesMeta returns metadata for one series ref, or nil if the series
	// has been evicted.
	GetSeriesMeta(ref SeriesRef) *SeriesMeta

	// GetContext returns a value snapshot of the series context. The boolean is
	// false if the series has been evicted or has no context.
	GetContext(ref SeriesRef) (MetricContext, bool)

	// GetSeriesRange returns points within a time range (start, end].
	// Start is exclusive, end is inclusive. Use start=0 to read from the beginning.
	// Allocates a new []Point slice — see interface doc for when to prefer ForEachPoint.
	GetSeriesRange(handle SeriesRef, start, end int64, agg Aggregate) *Series

	// ForEachPoint calls fn for every point in the time range (start, end].
	// The Series pointer and its contents are valid only for the duration of
	// the callback. Uses a pooled buffer internally so steady-state calls
	// do not allocate. Returns false if the series was not found.
	ForEachPoint(handle SeriesRef, start, end int64, agg Aggregate, fn func(*Series, Point)) bool

	// PointCountUpTo returns the number of retained logical points with timestamp
	// <= endTime, including completed implicit zero buckets for log counts.
	// Returns 0 if the series is not found.
	PointCountUpTo(handle SeriesRef, endTime int64) int

	// SumRange returns the sum of the specified aggregate over all points with
	// timestamp in (start, end] without allocating any intermediate slices.
	// Returns 0 if the series is not found or the range is empty.
	// This is more efficient than ForEachPoint when only the aggregate total
	// is needed (e.g. computing an average rate over a window).
	SumRange(handle SeriesRef, start, end int64, agg Aggregate) float64

	// WriteGeneration returns a per-series counter that increments on every
	// write to that series, including same-bucket merges and completion of
	// implicit zero buckets. Use this to detect
	// updates to an existing series even when its point count does not change.
	// Returns 0 if the series is not found.
	WriteGeneration(handle SeriesRef) int64

	// SeriesGeneration changes when series are admitted/removed or filterable
	// metadata changes (committed kind or unknown-to-known input type).
	// Use it to cache filtered series lists. Ordinary point writes do not change it.
	SeriesGeneration() uint64
}

// DetectionFilter is borrowed: never mutate or retain it; telemetry is excluded.
type DetectionFilter struct {
	ExcludeNamespaces []string            // immutable exclusions; fixed across calls and resets
	MetricKind        *MetricKind         // nil: any kind; value/nil fixed across calls and resets
	MetricType        *metrics.MetricType // nil: any type; value/nil fixed across calls and resets
	Aggregations      []Aggregate         // Valid unique values in order; empty selects Average.
	// MetricAggregations optionally selects one aggregate per supported input type.
	// This immutable policy is fixed across calls and resets; Aggregations may narrow it.
	MetricAggregations map[metrics.MetricType]Aggregate
}

// Detector analyzes stored series for anomalies.
type Detector interface {
	Name() string

	// Ready reports whether at least one series has reached the detector's
	// actual scoring condition. It is monotonic until Reset.
	Ready() bool

	// Detect is called periodically by the scheduler.
	// The detector queries storage for whatever data it needs. Each returned
	// anomaly must identify its source series and aggregate with SourceRef.
	// dataTime is the current data timestamp (for determinism - only read data <= dataTime).
	// Excluded state is neither advanced nor removed; empty filters preserve defaults.
	Detect(storage StorageReader, dataTime int64, filter DetectionFilter) DetectionResult
}

// DetectorPointWindow bounds a detector's raw-observation history.
type DetectorPointWindow struct {
	// MinPoints is the visible-history threshold for a cold series. On first
	// activation, the detector replays retained points, including earlier ones.
	// Active state continues even if visible history later drops below it.
	MinPoints int
	// MaxPoints limits raw history, not detector-state lifetime. It must be at
	// least MinPoints; storage keeps an additional scheduler pending bucket.
	MaxPoints int
}

// DetectorPointWindowRequirement is an optional Detector capability. The
// observer derives retention from the maximum MaxPoints of enabled detectors.
type DetectorPointWindowRequirement interface {
	DetectorPointWindow() DetectorPointWindow
}

// SeriesRemover is an optional interface that Detector implementations can
// satisfy to receive notifications when storage drops series.
//
// Many detectors maintain per-series state (BOCPD posterior arrays, ScanMW
// segment buffers, ScanWelch posterior, the seriesDetectorAdapter visible
// point count map, etc.) keyed by SeriesRef. Storage frees the series
// payload itself when extractors evict their LRU contexts and the engine
// calls its series-removal methods, but without this hook the detector-side maps
// keep growing unbounded with the cumulative number of series ever
// observed. The engine fans the freed refs out to every detector that
// implements this interface immediately after storage returns them, keeping
// detector state symmetric with storage state.
//
// Implementations should be cheap (a handful of map deletes) and tolerant
// of refs they have never seen — adapters routinely receive refs for
// series they were never asked to detect on (e.g. metric series on a
// log-only detector).
type SeriesRemover interface {
	RemoveSeries(refs []SeriesRef)
}
