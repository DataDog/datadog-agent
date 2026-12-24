// Unless explicitly stated otherwise all files in this repository are licensed
// under the Apache License Version 2.0.
// This product includes software developed at Datadog (https://www.datadoghq.com/).
// Copyright 2016-present Datadog, Inc.

// Package bench provides the observer test bench controller. It manages scenarios,
// components, and analysis results by using the public DebugView API of the observer
// component rather than accessing private engine types.
package bench

import (
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"sort"
	"strconv"
	"strings"
	"sync"
	"time"

	observerdef "github.com/DataDog/datadog-agent/comp/anomalydetection/observer/def"
	observerimpl "github.com/DataDog/datadog-agent/comp/anomalydetection/observer/impl"
	recorderdef "github.com/DataDog/datadog-agent/comp/anomalydetection/recorder/def"
	reporterimpl "github.com/DataDog/datadog-agent/comp/anomalydetection/reporter/impl"
	testbenchimpl "github.com/DataDog/datadog-agent/comp/anomalydetection/reporter/impl-testbench"
	severityeventsdef "github.com/DataDog/datadog-agent/comp/anomalydetection/severityevents/def"
	config "github.com/DataDog/datadog-agent/comp/core/config"
	log "github.com/DataDog/datadog-agent/comp/core/log/def"
	"github.com/DataDog/datadog-agent/internal/anomalydetection/scorer/scoring"
	"github.com/DataDog/datadog-agent/pkg/metrics"
	"github.com/DataDog/datadog-agent/pkg/tagset"
)

// logDataView wraps a recorderdef.LogData and implements observerdef.LogView.
type logDataView struct {
	data *recorderdef.LogData
}

// Ensure logDataView implements observerdef.LogView.
var _ observerdef.LogView = (*logDataView)(nil)

func (v *logDataView) GetSource() string            { return "" }
func (v *logDataView) GetService() string           { return v.data.Service }
func (v *logDataView) GetContent() string           { return string(v.data.Content) }
func (v *logDataView) GetStatus() string            { return v.data.Status }
func (v *logDataView) GetHostname() string          { return v.data.Hostname }
func (v *logDataView) Tags() []string               { return v.data.Tags }
func (v *logDataView) GetTimestampUnixMilli() int64 { return v.data.TimestampMs }

// EpisodePhase represents a time phase within an episode (baseline, disruption, cooldown, warmup).
type EpisodePhase struct {
	Start string `json:"start"`
	End   string `json:"end"`
}

// EpisodeScenario describes the scenario context within an episode.
type EpisodeScenario struct {
	AppName         string `json:"app_name"`
	Description     string `json:"description"`
	LongDescription string `json:"long_description"`
}

// UnmarshalJSON also accepts the scenario name used by recording metadata.
func (scenario *EpisodeScenario) UnmarshalJSON(data []byte) error {
	if len(data) > 0 && data[0] == '"' {
		return json.Unmarshal(data, &scenario.AppName)
	}
	type plain EpisodeScenario
	return json.Unmarshal(data, (*plain)(scenario))
}

// EpisodeInfo holds the parsed episode.json metadata for a scenario run.
type EpisodeInfo struct {
	scoring.HealthyEpisode
	Name        string          `json:"name,omitempty"`
	Status      string          `json:"status,omitempty"`
	Episode     string          `json:"episode,omitempty"`
	Cycle       int             `json:"cycle,omitempty"`
	Scenario    EpisodeScenario `json:"scenario,omitempty"`
	Environment string          `json:"environment,omitempty"`
	ExecutionID string          `json:"execution_id,omitempty"`
	Success     bool            `json:"success,omitempty"`
	StartTime   string          `json:"start_time,omitempty"`
	EndTime     string          `json:"end_time,omitempty"`
	Warmup      *EpisodePhase   `json:"warmup,omitempty"`
	Baseline    *EpisodePhase   `json:"baseline,omitempty"`
	Disruption  *EpisodePhase   `json:"disruption,omitempty"`
	Cooldown    *EpisodePhase   `json:"cooldown,omitempty"`
}

// UnmarshalJSON preserves the raw disruption for healthy-label validation, alongside
// the typed phase used to display fault scenarios.
func (info *EpisodeInfo) UnmarshalJSON(data []byte) error {
	type plain EpisodeInfo
	if err := json.Unmarshal(data, (*plain)(info)); err != nil {
		return err
	}
	return json.Unmarshal(data, &info.HealthyEpisode)
}

// Config configures the Bench.
type Config struct {
	ScenariosDir string
	HTTPAddr     string
	Cfg          config.Component
	Logger       log.Component

	// ComponentSettings provides per-component configuration and enabled state.
	ComponentSettings observerimpl.ComponentSettings

	// StorageOverride applies optional per-field storage JSON overrides from
	// --config on top of the active replay mode's default storage policy.
	StorageOverride json.RawMessage

	// SkipDroppedMetrics filters out metrics marked as dropped during parquet load.
	SkipDroppedMetrics bool

	// LogsOnly skips metric samples and trace stats; only log rows are loaded.
	LogsOnly bool

	// ParquetFormat selects the parquet layout. Empty string = auto-detect.
	ParquetFormat ParquetFormat

	// StreamParquet ingests globally ordered parquet data without retaining raw rows.
	// It is intended for one-shot headless runs, which do not need interactive reruns.
	StreamParquet bool
	// IncludeDetectorAnomalies retains every detector return value before downstream
	// filtering so headless output can compare detector behavior directly.
	IncludeDetectorAnomalies bool

	// TrackScorerHistory retains the original-run scorer timeline for the
	// interactive UI. Leave it off for headless and production runs.
	TrackScorerHistory bool

	// ScopedScorer enables the replay scoped anomaly scorer and scoped_output capture.
	ScopedScorer          bool
	ScopedHostAndWorkload bool
	ScopedHostMaxSeverity string
}

// ScenarioInfo describes an available scenario.
type ScenarioInfo struct {
	Name       string `json:"name"`
	Path       string `json:"path"`
	HasParquet bool   `json:"hasParquet"`
	HasLogs    bool   `json:"hasLogs"`
	HasEvents  bool   `json:"hasEvents"`
}

// ComponentInfo describes a registered component.
type ComponentInfo struct {
	Name        string         `json:"name"`
	DisplayName string         `json:"displayName"`
	Category    string         `json:"category"` // "detector", "correlator", "processing"
	Enabled     bool           `json:"enabled"`
	Config      map[string]any `json:"config,omitempty"`
}

// testbenchView extends DebugView with debug-only hooks that the live agent never
// calls. Methods prefixed with Debug are implemented by observerImpl but intentionally
// excluded from DebugView to keep the production interface free of testbench concerns.
type testbenchView interface {
	observerimpl.DebugView
	DebugSubscribeBaselineCompleted(func(endSec int64, mutedGroups []string))
	DebugBaselineStatus() observerimpl.BaselineDebugStatus
}

// BaselineInfo is the baseline analysis window state exposed to the testbench UI.
type BaselineInfo struct {
	Enabled            bool                                       `json:"enabled"`
	DurationSec        int64                                      `json:"durationSec"`
	MuteNoisyMetrics   bool                                       `json:"muteNoisyMetrics"`
	Started            bool                                       `json:"started"`
	StartSec           int64                                      `json:"startSec"`
	AnalyzedThroughSec int64                                      `json:"analyzedThroughSec,omitempty"`
	AllComplete        bool                                       `json:"allComplete"`
	MutedCount         int                                        `json:"mutedCount"`
	Active             bool                                       `json:"active"`
	WindowEndSec       int64                                      `json:"windowEndSec,omitempty"`
	MutedSeries        []string                                   `json:"mutedSeries,omitempty"`
	Detectors          []observerimpl.BaselineDetectorDebugStatus `json:"detectors,omitempty"`
}

// StatusResponse is the response for /api/status.
type StatusResponse struct {
	NoFaultEvaluation     *scoring.NoFaultResult `json:"noFaultEvaluation,omitempty"`
	EvaluationError       string                 `json:"evaluationError,omitempty"`
	Ready                 bool                   `json:"ready"`
	Scenario              string                 `json:"scenario,omitempty"`
	SeriesCount           int                    `json:"seriesCount"`
	AnomalyCount          int                    `json:"anomalyCount"`
	LogAnomalyCount       int                    `json:"logAnomalyCount"`
	ComponentCount        int                    `json:"componentCount"`
	CorrelatorsProcessing bool                   `json:"correlatorsProcessing"`
	ScenarioStart         *int64                 `json:"scenarioStart,omitempty"`
	ScenarioEnd           *int64                 `json:"scenarioEnd,omitempty"`
	EpisodeInfo           *EpisodeInfo           `json:"episodeInfo,omitempty"`
	ServerConfig          ServerConfig           `json:"serverConfig"`
	Baseline              *BaselineInfo          `json:"baseline,omitempty"`
}

// ServerConfig exposes server-side configuration to the UI.
type ServerConfig struct {
	UseMetricPipeline bool            `json:"useMetricPipeline"`
	Components        map[string]bool `json:"components"`
	LogsOnly          bool            `json:"logsOnly"`
}

// Bench is the main controller for the observer test bench.
// It uses the DebugView API to access observer state without depending on
// private engine types.
type Bench struct {
	config Config

	obs       observerdef.Component
	debug     observerimpl.DebugView
	sseAccess testbenchimpl.SSEAccess // nil in headless mode
	settings  observerimpl.ComponentSettings

	mu             sync.RWMutex
	loadedScenario string
	ready          bool
	episodeInfo    *EpisodeInfo

	rawLogs                []observerdef.LogView
	rawMetrics             []*parquetMetricView
	logAnomalies           []observerdef.Anomaly
	logAnomaliesByDetector map[string][]observerdef.Anomaly

	reportedEvents []ReportedEvent

	// Cached compressed correlations.
	compCorrCache      []observerimpl.CompressedGroup
	compCorrThreshold  float64
	compCorrGeneration uint64
	corrGeneration     uint64

	liveAdvanceTimes []int64

	sseStop chan struct{}

	// API server
	api *BenchAPI

	replayStats        *ReplayStats
	replayKeyGenerator *observerimpl.SliceKeyGenerator

	// Immutable run-scoped effective config snapshot captured immediately when
	// the engine is reset for a replay or component toggle rerun.
	runEffectiveConfig *EffectiveConfig

	streamInputMetricsCount int64
	streamInputMetricSeries map[uint64]struct{}
	streamInputLogsCount    int
	streamScenarioStartSec  int64
	streamScenarioEndSec    int64
	hasStreamScenarioBounds bool
	scenarioServices        map[string]struct{}

	scopedMu     sync.Mutex
	scopedSub    *severityeventsdef.ScopedSeverityEventsSubscription
	scopedEvents []severityeventsdef.ScopedSeverityEvent

	// baselineMu protects baseline fields. Separate from tb.mu because the
	// callback fires from the engine run goroutine while tb.mu may already be
	// held by LoadScenario driving ingestion/replay.
	baselineMu           sync.Mutex
	baselineFrozen       bool
	baselineWindowEndSec int64
	baselineMutedSeries  []string
}

// New creates a new Bench instance with the given observer, debug view, SSE access, and config.
// sseAccess may be nil for headless mode.
func New(obs observerdef.Component, debug observerimpl.DebugView, sseAccess testbenchimpl.SSEAccess, cfg Config) (*Bench, error) {
	if _, err := os.Stat(cfg.ScenariosDir); os.IsNotExist(err) {
		if err := os.MkdirAll(cfg.ScenariosDir, 0755); err != nil {
			return nil, fmt.Errorf("failed to create scenarios directory: %w", err)
		}
	}

	if cfg.ScopedScorer && cfg.ComponentSettings.ScopedScorer == nil {
		cfg.ComponentSettings.ScopedScorer = &observerimpl.ScopedAnomalyScorerConfig{
			HostScoringEnabled:     cfg.ScopedHostAndWorkload,
			WorkloadScoringEnabled: cfg.ScopedHostAndWorkload,
		}
	}

	stop := make(chan struct{})

	tb := &Bench{
		config:                 cfg,
		obs:                    obs,
		debug:                  debug,
		sseAccess:              sseAccess,
		settings:               cfg.ComponentSettings,
		logAnomalies:           []observerdef.Anomaly{},
		logAnomaliesByDetector: make(map[string][]observerdef.Anomaly),
		sseStop:                stop,
		replayKeyGenerator:     observerimpl.NewSliceKeyGenerator(),
	}

	if sseAccess != nil {
		// Heartbeat goroutine for SSE clients.
		go func() {
			ticker := time.NewTicker(15 * time.Second)
			defer ticker.Stop()
			for {
				select {
				case <-ticker.C:
					sseAccess.Broadcast(testbenchimpl.SSEEvent{Event: "heartbeat", Data: []byte(`{}`)})
				case <-stop:
					return
				}
			}
		}()
	}

	if cfg.ComponentSettings.Baseline.Enabled {
		if tbv, ok := debug.(testbenchView); ok {
			tbv.DebugSubscribeBaselineCompleted(func(endSec int64, mutedGroups []string) {
				tb.baselineMu.Lock()
				tb.baselineFrozen = true
				tb.baselineWindowEndSec = endSec
				tb.baselineMutedSeries = mutedGroups
				tb.baselineMu.Unlock()
			})
		}
	}

	tb.api = NewBenchAPI(tb)

	// Seed SSE with initial status.
	tb.broadcastStatus()

	return tb, nil
}

// Start starts the test bench HTTP server.
func (tb *Bench) Start() error {
	return tb.api.Start(tb.config.HTTPAddr)
}

// Stop stops the test bench HTTP server and background goroutines.
func (tb *Bench) Stop() error {
	tb.unsubscribeScopedEvents()
	close(tb.sseStop)
	return tb.api.Stop()
}

// broadcastStatus sends the current status to all SSE clients.
func (tb *Bench) broadcastStatus() {
	if tb.sseAccess == nil {
		return
	}
	status := tb.GetStatus()
	data, _ := json.Marshal(status)
	tb.sseAccess.Broadcast(testbenchimpl.SSEEvent{Event: "status", Data: data})
}

// broadcastProgress sends current replay progress to all SSE clients.
func (tb *Bench) broadcastProgress() {
	if tb.sseAccess == nil {
		return
	}
	progress := tb.debug.GetReplayProgress()
	data, _ := json.Marshal(progress)
	tb.sseAccess.Broadcast(testbenchimpl.SSEEvent{Event: "progress", Data: data})
}

// ListScenarios returns all available scenarios.
func (tb *Bench) ListScenarios() ([]ScenarioInfo, error) {
	entries, err := os.ReadDir(tb.config.ScenariosDir)
	if err != nil {
		return nil, fmt.Errorf("failed to read scenarios directory: %w", err)
	}

	scenarios := []ScenarioInfo{}
	for _, entry := range entries {
		if !entry.IsDir() {
			continue
		}

		scenarioPath := filepath.Join(tb.config.ScenariosDir, entry.Name())
		info := ScenarioInfo{
			Name: entry.Name(),
			Path: scenarioPath,
		}

		if _, err := os.Stat(filepath.Join(scenarioPath, "parquet")); err == nil {
			info.HasParquet = true
		}
		if _, err := os.Stat(filepath.Join(scenarioPath, "logs")); err == nil {
			info.HasLogs = true
		}
		if _, err := os.Stat(filepath.Join(scenarioPath, "events")); err == nil {
			info.HasEvents = true
		}

		if !info.HasParquet {
			if files, _ := filepath.Glob(filepath.Join(scenarioPath, "*.parquet")); len(files) > 0 {
				info.HasParquet = true
			}
		}

		scenarios = append(scenarios, info)
	}

	sort.Slice(scenarios, func(i, j int) bool {
		return scenarios[i].Name < scenarios[j].Name
	})

	return scenarios, nil
}

// LoadScenario loads a scenario by name, clearing any previously loaded data.
func (tb *Bench) LoadScenario(name string) error {
	if name == "demo" {
		return tb.loadDemoScenario()
	}

	scenarioPath := filepath.Join(tb.config.ScenariosDir, name)

	if _, err := os.Stat(scenarioPath); os.IsNotExist(err) {
		return fmt.Errorf("scenario not found: %s", name)
	}

	tb.mu.Lock()

	tb.rawLogs = nil
	tb.rawMetrics = nil
	tb.logAnomalies = []observerdef.Anomaly{}
	tb.logAnomaliesByDetector = make(map[string][]observerdef.Anomaly)
	tb.liveAdvanceTimes = nil
	tb.streamInputMetricsCount = 0
	tb.streamInputMetricSeries = nil
	tb.streamInputLogsCount = 0
	tb.streamScenarioStartSec = 0
	tb.streamScenarioEndSec = 0
	tb.hasStreamScenarioBounds = false
	tb.scenarioServices = make(map[string]struct{})
	tb.ready = false
	tb.loadedScenario = name
	tb.debug.SetReplayPhase("loading")

	tb.episodeInfo = nil
	if data, err := os.ReadFile(filepath.Join(scenarioPath, "episode.json")); err == nil {
		var info EpisodeInfo
		if jsonErr := json.Unmarshal(data, &info); jsonErr == nil {
			if info.Mode == "healthy-control" && info.Warmup == nil && info.StartTime != "" && info.EvaluationWindow != nil {
				info.Warmup = &EpisodePhase{Start: info.StartTime, End: info.EvaluationWindow.Start}
			}
			tb.episodeInfo = &info
		}
	}

	if err := tb.resetAllState(); err != nil {
		tb.mu.Unlock()
		return err
	}

	tb.mu.Unlock()
	tb.broadcastStatus()
	tb.mu.Lock()

	progressDone := make(chan struct{})
	go func() {
		ticker := time.NewTicker(250 * time.Millisecond)
		defer ticker.Stop()
		for {
			select {
			case <-ticker.C:
				tb.broadcastProgress()
			case <-progressDone:
				return
			}
		}
	}()

	loadFailed := func(err error) error {
		tb.debug.SetReplayPhase("")
		tb.loadedScenario = ""
		tb.runEffectiveConfig = nil
		close(progressDone)
		tb.mu.Unlock()
		tb.broadcastStatus()
		return err
	}

	scenarioStart := time.Now()
	fmt.Printf("Loading scenario: %s\n", name)

	parquetDir := filepath.Join(scenarioPath, "parquet")
	parquetStart := time.Now()
	if _, err := os.Stat(parquetDir); err == nil {
		if err := tb.loadParquetDir(parquetDir); err != nil {
			return loadFailed(fmt.Errorf("failed to load parquet data: %w", err))
		}
	} else {
		if files, _ := filepath.Glob(filepath.Join(scenarioPath, "*.parquet")); len(files) > 0 {
			if err := tb.loadParquetDir(scenarioPath); err != nil {
				return loadFailed(fmt.Errorf("failed to load parquet data: %w", err))
			}
		}
	}
	fmt.Printf("  Parquet loading took %s\n", time.Since(parquetStart))

	analysisStart := time.Now()
	if tb.config.StreamParquet {
		// Detection advanced while parquet rows were read. Flush the final
		// timestamp without resetting or walking retained storage.
		tb.finishStreamLocked()
	} else {
		if err := tb.rerunDetectorsLocked(); err != nil {
			return loadFailed(err)
		}
	}
	fmt.Printf("  Detector phase took %s\n", time.Since(analysisStart))
	fmt.Printf("  Total scenario load took %s\n", time.Since(scenarioStart))

	sv := tb.debug.StateView()
	rs := tb.replayStats
	fmt.Printf("Scenario loaded: %d metric samples (%d unique series), %d metric anomalies, %d log entries, %d log anomalies\n",
		rs.InputMetricsCount, rs.InputMetricsCardinality, sv.TotalAnomalyCount(), rs.InputLogsCount, len(tb.logAnomalies))

	close(progressDone)
	tb.mu.Unlock()

	tb.broadcastStatus()
	return nil
}

// loadParquetDir loads all parquet files from a directory.
func (tb *Bench) loadParquetDir(dir string) error {
	format := tb.config.ParquetFormat
	if format == FormatAuto {
		format = detectParquetFormat(dir)
	}
	fmt.Printf("  Parquet format: %s\n", format)
	if tb.config.StreamParquet {
		return tb.streamParquetObservations(dir, format)
	}

	if tb.config.LogsOnly {
		fmt.Printf("  Logs-only mode: skipping parquet metrics and trace stats\n")
	} else {
		var metrics []recorderdef.MetricData
		var err error
		if format == FormatV2 {
			metrics, err = readAllMetricsV2(dir)
		} else {
			metrics, err = readAllMetrics(dir)
		}
		if err != nil {
			return fmt.Errorf("reading parquet metrics: %w", err)
		}

		fmt.Printf("  Loading %d samples from parquet files\n", len(metrics))

		var droppedCount int
		for _, m := range metrics {
			if strings.HasPrefix(m.Name, "datadog.") {
				continue
			}
			if tb.config.SkipDroppedMetrics && m.Dropped {
				droppedCount++
				continue
			}
			view := newParquetMetricView(m.Name, m.Value, m.Tags, m.Timestamp, m.MetricType, m.SampleRate)
			tb.recordServiceTagsLocked(view.tags)
			tb.rawMetrics = append(tb.rawMetrics, &view)
		}
		if droppedCount > 0 {
			fmt.Printf("  Skipped %d dropped observations from parquet\n", droppedCount)
		}

	}

	var (
		parquetLogs []recorderdef.LogData
		logsErr     error
	)
	if format == FormatV2 {
		parquetLogs, logsErr = readAllLogsV2(dir)
	} else {
		parquetLogs, logsErr = readAllLogs(dir)
	}
	if logsErr != nil {
		return fmt.Errorf("failed to read parquet logs: %w", logsErr)
	}

	for _, logEntry := range parquetLogs {
		logCopy := logEntry
		tb.recordLogServicesLocked(&logCopy)
		tb.rawLogs = append(tb.rawLogs, &logDataView{data: &logCopy})
	}

	return nil
}

func (tb *Bench) streamParquetObservations(dir string, format ParquetFormat) error {
	fmt.Printf("  Streaming timestamp-ordered parquet observations\n")
	tb.debug.SetReplayPhase("detecting")
	tb.streamInputMetricSeries = make(map[uint64]struct{})

	_, _, err := streamOrderedObservations(dir, format, tb.config.LogsOnly, func(observation parquetObservation) error {
		if observation.metric != nil {
			metric := observation.metric
			if strings.HasPrefix(metric.Name, "datadog.") {
				return nil
			}
			if tb.config.SkipDroppedMetrics && metric.Dropped {
				return nil
			}

			view := newParquetMetricView(metric.Name, metric.Value, metric.Tags, metric.Timestamp, metric.MetricType, metric.SampleRate)
			sort.Strings(view.tags)
			tb.streamInputMetricSeries[metricSeriesHash(view.name, view.host, view.tags)] = struct{}{}
			tb.streamInputMetricsCount++
			tb.recordServiceTagsLocked(view.tags)
			tb.extendStreamBounds(metric.Timestamp, metric.Timestamp)

			tb.debug.IngestMetricSync("parquet", &view, tb.parquetMetricContextKey(&view))
			return nil
		}

		tb.streamInputLogsCount++
		tb.recordLogServicesLocked(observation.log)
		tb.extendStreamBounds(observation.log.TimestampMs/1000, observation.log.TimestampMs/1000)
		view := logDataView{data: observation.log}
		tb.debug.IngestLogAndAdvance("parquet", &view)
		return nil
	})
	if err != nil {
		return err
	}

	fmt.Printf("  Streamed %d metric rows and %d log rows\n", tb.streamInputMetricsCount, tb.streamInputLogsCount)
	return nil
}

func (tb *Bench) extendStreamBounds(startSec, endSec int64) {
	if !tb.hasStreamScenarioBounds {
		tb.streamScenarioStartSec = startSec
		tb.streamScenarioEndSec = endSec
		tb.hasStreamScenarioBounds = true
		return
	}
	if startSec < tb.streamScenarioStartSec {
		tb.streamScenarioStartSec = startSec
	}
	if endSec > tb.streamScenarioEndSec {
		tb.streamScenarioEndSec = endSec
	}
}

// addRawMetricTelemetry restores input counters after a retained replay.
func (tb *Bench) addRawMetricTelemetry() {
	// Re-add per-timestamp telemetry. These counters live in TelemetryNamespace
	// which is also cleared by debug.Reset(), so they must be restored on every
	// retained replay.
	type byTimestampEntry struct {
		Timestamp int64
		Count     int64
	}
	byTimestampCounter := make(map[int64]int64)
	byTimestampCardinality := make(map[int64]map[string]struct{})
	for _, m := range tb.rawMetrics {
		byTimestampCounter[m.timestamp]++
		if _, ok := byTimestampCardinality[m.timestamp]; !ok {
			byTimestampCardinality[m.timestamp] = make(map[string]struct{})
		}
		byTimestampCardinality[m.timestamp][m.name+"|"+strings.Join(m.tags, ",")] = struct{}{}
	}
	countOrdered := make([]byTimestampEntry, 0, len(byTimestampCounter))
	for ts, count := range byTimestampCounter {
		countOrdered = append(countOrdered, byTimestampEntry{ts, count})
	}
	sort.Slice(countOrdered, func(i, j int) bool { return countOrdered[i].Timestamp < countOrdered[j].Timestamp })
	for _, e := range countOrdered {
		tb.debug.AddTelemetry(telemetryTbInputMetricsCount, float64(e.Count), e.Timestamp, nil, metrics.CountType)
	}
	cardOrdered := make([]byTimestampEntry, 0, len(byTimestampCardinality))
	for ts, set := range byTimestampCardinality {
		cardOrdered = append(cardOrdered, byTimestampEntry{ts, int64(len(set))})
	}
	sort.Slice(cardOrdered, func(i, j int) bool { return cardOrdered[i].Timestamp < cardOrdered[j].Timestamp })
	for _, e := range cardOrdered {
		tb.debug.AddTelemetry(telemetryTbInputMetricsCardinality, float64(e.Count), e.Timestamp, nil, metrics.GaugeType)
	}
}

// parquetMetricView wraps a metric record to satisfy observerdef.MetricView.
type parquetMetricView struct {
	name       string
	value      float64
	metricType metrics.MetricType
	host       string
	tags       []string
	timestamp  int64
	sampleRate float64
}

// newParquetMetricView resolves the recorder's legacy host:* tag into the
// separate host dimension. The remaining tags are the final tags from the replay input.
func newParquetMetricView(name string, value float64, tags []string, timestamp int64, metricType string, sampleRate float64) parquetMetricView {
	host, metricTags := resolveParquetMetricHostAndTags(tags)
	return parquetMetricView{name: name, value: value, metricType: parseMetricType(metricType), host: host, tags: metricTags, timestamp: timestamp, sampleRate: sampleRate}
}

func parseMetricType(name string) metrics.MetricType {
	mt, err := observerimpl.ParseMetricTypeName(name)
	if err != nil {
		return observerdef.UnknownType
	}
	return mt
}

func resolveParquetMetricHostAndTags(tags []string) (string, []string) {
	var host string
	for _, tag := range tags {
		if strings.HasPrefix(tag, "host:") {
			host = strings.TrimPrefix(tag, "host:")
			break
		}
	}
	if host == "" {
		return "", tags
	}

	metricTags := make([]string, 0, len(tags)-1)
	for _, tag := range tags {
		if !strings.HasPrefix(tag, "host:") {
			metricTags = append(metricTags, tag)
		}
	}
	return host, metricTags
}

func metricSeriesHash(name, host string, sortedTags []string) uint64 {
	const (
		offset64 = 14695981039346656037
		prime64  = 1099511628211
	)
	hash := uint64(offset64)
	add := func(value string) {
		for i := 0; i < len(value); i++ {
			hash ^= uint64(value[i])
			hash *= prime64
		}
		hash ^= 0
		hash *= prime64
	}
	add(name)
	add(host)
	for _, tag := range sortedTags {
		add(tag)
	}
	return hash
}

func (tb *Bench) parquetMetricContextKey(metric *parquetMetricView) uint64 {
	return uint64(tb.replayKeyGenerator.Generate(metric.name, metric.host, metric.tags))
}

func (m *parquetMetricView) GetName() string   { return m.name }
func (m *parquetMetricView) GetValue() float64 { return m.value }
func (m *parquetMetricView) GetTags() tagset.CompositeTags {
	return tagset.CompositeTagsFromSlice(m.tags)
}
func (m *parquetMetricView) GetHost() string                  { return m.host }
func (m *parquetMetricView) GetTimestampUnix() int64          { return m.timestamp }
func (m *parquetMetricView) GetSampleRate() float64           { return m.sampleRate }
func (m parquetMetricView) GetMetricType() metrics.MetricType { return m.metricType }

// unboundedStorageCfg returns a StorageConfig for testbench replay:
// no point-retention or inactivity-eviction window (pre-loaded data stays in memory) and full
// anomaly and correlation history accumulation enabled (disabled in live mode
// because production reporters consume advance-local events directly).
func unboundedStorageCfg(includeDetectorAnomalies, trackScorerHistory bool) observerimpl.StorageConfig {
	cfg := observerimpl.DefaultStorageConfig()
	cfg.PointRetentionSecs = 0
	cfg.InactiveSeriesTTLSeconds = 0
	cfg.InactiveSeriesCheckIntervalSeconds = 0
	cfg.MaxCorrelations = -1           // unlimited — testbench must show all patterns
	cfg.TrackCorrelationHistory = true // accumulate history for replay UI / output
	cfg.TrackAnomalyHistory = true     // retain raw detector output for replay UI / output
	cfg.TrackDetectorOutputHistory = includeDetectorAnomalies
	cfg.TrackScorerHistory = trackScorerHistory
	return cfg
}

// streamingStorageCfg preserves production storage policies for the configured
// detectors. Only output-history capture is enabled for finite replay evaluation.
func streamingStorageCfg(settings observerimpl.ComponentSettings, includeDetectorAnomalies bool) (observerimpl.StorageConfig, error) {
	cfg, err := observerimpl.StorageConfigForComponents(settings)
	if err != nil {
		return observerimpl.StorageConfig{}, err
	}
	cfg.MaxCorrelations = -1
	cfg.TrackCorrelationHistory = true
	cfg.TrackAnomalyHistory = true
	cfg.TrackDetectorOutputHistory = includeDetectorAnomalies
	return cfg, nil
}

// storageConfigForReset computes the StorageConfig for the active replay mode,
// applying any explicit StorageOverride fields from --config.
func (tb *Bench) storageConfigForReset() (observerimpl.StorageConfig, error) {
	storageCfg := unboundedStorageCfg(tb.config.IncludeDetectorAnomalies, tb.config.TrackScorerHistory)
	if tb.config.StreamParquet {
		cfg, err := streamingStorageCfg(tb.settings, tb.config.IncludeDetectorAnomalies)
		if err != nil {
			return observerimpl.StorageConfig{}, err
		}
		storageCfg = cfg
	}
	if err := ApplyStorageOverride(tb.config.StorageOverride, &storageCfg); err != nil {
		return observerimpl.StorageConfig{}, fmt.Errorf("applying storage override: %w", err)
	}
	return storageCfg, nil
}

// captureEffectiveConfigLocked snapshots the active post-reset observer and
// replay configuration. Caller must hold tb.mu.
func (tb *Bench) captureEffectiveConfigLocked() error {
	obsCfg, err := tb.debug.GetEffectiveConfig()
	if err != nil {
		return fmt.Errorf("get effective observer config: %w", err)
	}
	if obsCfg.Components == nil {
		obsCfg.Components = map[string]map[string]any{}
	}
	obsCfg.Components[observerimpl.TestbenchPassthroughComponentName] = map[string]any{
		"enabled": tb.isComponentEnabled(observerimpl.TestbenchPassthroughComponentName),
	}

	eff := EffectiveConfig{
		UseMetricPipeline: obsCfg.UseMetricPipeline,
		AnomalyCutoff:     obsCfg.MetricPipelineAnomalyCutoff,
		Stable:            obsCfg.StablePipeline,
		Linear:            obsCfg.LinearPipeline,
		KindMatcher:       obsCfg.KindMatcher,
		Components:        obsCfg.Components,
		LogTimeBuckets:    obsCfg.LogCountBuckets,
		Baseline:          obsCfg.Baseline,
		Storage:           obsCfg.Storage,
		Replay: EffectiveReplayConfig{
			LogsOnly:           tb.config.LogsOnly,
			SkipDroppedMetrics: tb.config.SkipDroppedMetrics,
			AllowedTypes:       obsCfg.AllowedMetricTypes,
			ParquetFormat:      tb.config.ParquetFormat,
			RetainParquet:      !tb.config.StreamParquet,
		},
	}
	tb.runEffectiveConfig = &eff
	return nil
}

// resetAllState resets engine state via DebugView.Reset.
func (tb *Bench) resetAllState() error {
	tb.runEffectiveConfig = nil
	tb.baselineMu.Lock()
	tb.baselineFrozen = false
	tb.baselineWindowEndSec = 0
	tb.baselineMutedSeries = nil
	tb.baselineMu.Unlock()
	storageCfg, err := tb.storageConfigForReset()
	if err != nil {
		return err
	}
	return tb.resetEngine(storageCfg)
}

func (tb *Bench) unsubscribeScopedEvents() {
	tb.scopedMu.Lock()
	sub := tb.scopedSub
	tb.scopedSub = nil
	tb.scopedEvents = nil
	tb.scopedMu.Unlock()
	if sub != nil {
		sub.Unsubscribe()
	}
}

func (tb *Bench) resetEngine(storageCfg observerimpl.StorageConfig) error {
	tb.unsubscribeScopedEvents()
	if err := tb.debug.Reset(tb.settings, storageCfg); err != nil {
		return err
	}
	if err := tb.captureEffectiveConfigLocked(); err != nil {
		return err
	}
	if tb.settings.ScopedScorer != nil && tb.obs != nil {
		sub, err := tb.obs.SubscribeScopedSeverityEvents(severityeventsdef.SeverityEventsConfiguration{
			CooldownSecs: observerimpl.AnomalyScorerCooldownSecs(tb.settings),
		}, &scopedEventRecorder{tb: tb})
		if err != nil {
			return fmt.Errorf("subscribe scoped severity events: %w", err)
		}
		tb.scopedMu.Lock()
		tb.scopedSub = &sub
		tb.scopedMu.Unlock()
	}
	return nil
}

type scopedEventRecorder struct {
	tb *Bench
}

func (r *scopedEventRecorder) OnScopedSeverityTransition(evt severityeventsdef.ScopedSeverityEvent) {
	r.tb.scopedMu.Lock()
	r.tb.scopedEvents = append(r.tb.scopedEvents, evt)
	r.tb.scopedMu.Unlock()
}

func (tb *Bench) recordServiceTagsLocked(tags []string) {
	if tb.scenarioServices == nil {
		tb.scenarioServices = make(map[string]struct{})
	}
	for _, tag := range tags {
		if strings.HasPrefix(tag, "service:") {
			svc := strings.TrimSpace(strings.TrimPrefix(tag, "service:"))
			if svc != "" {
				tb.scenarioServices[svc] = struct{}{}
			}
		}
	}
}

func (tb *Bench) recordLogServicesLocked(log *recorderdef.LogData) {
	if log == nil {
		return
	}
	if tb.scenarioServices == nil {
		tb.scenarioServices = make(map[string]struct{})
	}
	if svc := strings.TrimSpace(log.Service); svc != "" {
		tb.scenarioServices[svc] = struct{}{}
	}
	tb.recordServiceTagsLocked(log.Tags)
}

func (tb *Bench) collectScenarioServicesLocked(sv observerimpl.StateView) []string {
	set := make(map[string]struct{}, len(tb.scenarioServices))
	for svc := range tb.scenarioServices {
		set[svc] = struct{}{}
	}
	if len(set) == 0 && sv != nil {
		for _, ref := range sv.ListSeries(observerdef.SeriesFilter{}) {
			if ref.Namespace == observerdef.TelemetryNamespace || strings.HasPrefix(ref.Name, "datadog.") {
				continue
			}
			ref.Tags.ForEach(func(tag string) {
				if strings.HasPrefix(tag, "service:") {
					if svc := strings.TrimSpace(strings.TrimPrefix(tag, "service:")); svc != "" {
						set[svc] = struct{}{}
					}
				}
			})
		}
	}
	services := make([]string, 0, len(set))
	for svc := range set {
		services = append(services, svc)
	}
	sort.Strings(services)
	return services
}

// catalogEntries includes testbench-only adapters in addition to production
// observer components.
func (tb *Bench) catalogEntries() []observerimpl.CatalogEntry {
	entries := observerimpl.TestbenchCatalogEntries()
	filtered := make([]observerimpl.CatalogEntry, 0, len(entries))
	for _, entry := range entries {
		if entry.Kind != "detector" || entry.Name == observerimpl.LogFailureDetectorName {
			filtered = append(filtered, entry)
		}
	}
	return filtered
}

// correlationsLocked returns production correlations plus testbench-only
// passthrough periods when requested. Caller must hold tb.mu.
func (tb *Bench) correlationsLocked(sv observerimpl.StateView) []observerdef.ActiveCorrelation {
	correlations := append([]observerdef.ActiveCorrelation(nil), sv.CorrelationHistory()...)
	if tb.isComponentEnabled(observerimpl.TestbenchPassthroughComponentName) {
		correlations = append(correlations, passthroughCorrelations(sv.Anomalies())...)
	}
	return correlations
}

// GetStatus returns the current status.
func (tb *Bench) GetStatus() StatusResponse {
	tb.mu.RLock()
	defer tb.mu.RUnlock()

	sv := tb.debug.StateView()

	compMap := make(map[string]bool)
	for _, e := range tb.catalogEntries() {
		compMap[e.Name] = tb.isComponentEnabled(e.Name)
	}

	scenarioStart, scenarioEnd, hasBounds := sv.ScenarioBounds()

	// Extend bounds to include log timestamps
	for _, l := range tb.rawLogs {
		ts := l.GetTimestampUnixMilli()
		if ts == 0 {
			continue
		}
		if !hasBounds {
			scenarioStart = ts / 1000
			scenarioEnd = ts / 1000
			hasBounds = true
		} else {
			if ts/1000 < scenarioStart {
				scenarioStart = ts / 1000
			}
			if (ts+999)/1000 > scenarioEnd {
				scenarioEnd = (ts + 999) / 1000
			}
		}
	}
	var scenarioStartPtr *int64
	var scenarioEndPtr *int64
	if hasBounds {
		scenarioStartPtr = &scenarioStart
		scenarioEndPtr = &scenarioEnd
	}

	componentCount := tb.debug.ExtractorCount() + len(tb.catalogEntries())

	var baselineInfo *BaselineInfo
	if tb.settings.Baseline.Enabled {
		status := observerimpl.BaselineDebugStatus{}
		if debugBaseline, ok := tb.obs.(interface {
			DebugBaselineStatus() observerimpl.BaselineDebugStatus
		}); ok {
			status = debugBaseline.DebugBaselineStatus()
		}
		tb.baselineMu.Lock()
		frozen := tb.baselineFrozen
		windowEndSec := tb.baselineWindowEndSec
		mutedSeries := tb.baselineMutedSeries
		tb.baselineMu.Unlock()
		baselineInfo = &BaselineInfo{
			Enabled:            true,
			DurationSec:        tb.settings.Baseline.DurationSec,
			MuteNoisyMetrics:   tb.settings.Baseline.MuteNoisyMetrics,
			Started:            status.Started,
			StartSec:           status.StartSec,
			AnalyzedThroughSec: status.AnalyzedThroughSec,
			AllComplete:        status.AllComplete,
			MutedCount:         status.MutedCount,
			Active:             baselineWindowActive(status, frozen),
			WindowEndSec:       windowEndSec,
			MutedSeries:        mutedSeries,
			Detectors:          status.Detectors,
		}
	}

	var noFaultEvaluation *scoring.NoFaultResult
	var evaluationError string
	if tb.ready && tb.episodeInfo != nil && (tb.episodeInfo.Mode == "healthy-control" || tb.episodeInfo.Expectation == "healthy") {
		if tb.replayStats == nil || tb.replayStats.InputLogsCount+int(tb.replayStats.InputMetricsCount) == 0 {
			evaluationError = "Replay consumed no input"
		} else if !tb.isComponentEnabled("anomaly_scorer") {
			evaluationError = "No-fault evaluation requires the anomaly scorer to be enabled"
		} else {
			periods := []scoring.Period{}
			for _, corr := range tb.correlationsLocked(sv) {
				start := corr.HistoricalFirstSeen
				if start == 0 {
					start = corr.FirstSeen
				}
				periods = append(periods, scoring.Period{Pattern: corr.Pattern, Start: float64(start), End: float64(corr.LastUpdated)})
			}
			var err error
			noFaultEvaluation, err = scoring.ScoreNoFaults(periods, tb.episodeInfo.HealthyEpisode, "historical")
			if err != nil {
				evaluationError = err.Error()
			}
		}
	}
	return StatusResponse{
		NoFaultEvaluation:     noFaultEvaluation,
		EvaluationError:       evaluationError,
		Ready:                 tb.ready,
		Scenario:              tb.loadedScenario,
		SeriesCount:           sv.TotalSeriesCount(),
		AnomalyCount:          sv.TotalAnomalyCount(),
		LogAnomalyCount:       len(tb.logAnomalies),
		ComponentCount:        componentCount,
		CorrelatorsProcessing: false,
		ScenarioStart:         scenarioStartPtr,
		ScenarioEnd:           scenarioEndPtr,
		EpisodeInfo:           tb.episodeInfo,
		ServerConfig: ServerConfig{
			Components:        compMap,
			UseMetricPipeline: tb.settings.UseMetricPipeline,
			LogsOnly:          tb.config.LogsOnly,
		},
		Baseline: baselineInfo,
	}
}

// baselineWindowActive reports whether a qualification window is currently
// running. Dormant detectors that have not become ready do not hold the status
// open once another route has completed, but any detector that later becomes
// ready reactivates the window until its own qualification finishes.
func baselineWindowActive(status observerimpl.BaselineDebugStatus, frozen bool) bool {
	if !status.Started {
		return false
	}
	if len(status.Detectors) == 0 {
		return !status.AllComplete && !frozen
	}
	anyCompleted := false
	for _, detector := range status.Detectors {
		if detector.Ready && !detector.Completed {
			return true
		}
		if detector.Completed {
			anyCompleted = true
		}
	}
	return !anyCompleted && !frozen
}

// isComponentEnabled returns whether the named component is currently enabled.
// Caller must hold tb.mu (at least read lock).
func (tb *Bench) isComponentEnabled(name string) bool {
	if v, ok := tb.settings.Enabled[name]; ok {
		return v
	}
	// Fall back to catalog default.
	for _, e := range tb.catalogEntries() {
		if e.Name == name {
			return e.DefaultEnabled
		}
	}
	return false
}

// rerunDetectorsLocked re-runs all detectors and correlators on current data.
// Caller must hold lock.
func (tb *Bench) rerunDetectorsLocked() error {
	tb.runEffectiveConfig = nil
	// Reset engine with current settings (clears all storage).
	storageCfg, err := tb.storageConfigForReset()
	if err != nil {
		return err
	}
	if err := tb.resetEngine(storageCfg); err != nil {
		return err
	}

	tb.feedRawObservations()
	tb.addRawMetricTelemetry()
	tb.finishStreamLocked()
	return nil
}

func (tb *Bench) feedRawObservations() {
	// Preserve the same observation order as streaming, including extractor GC
	// and baseline decisions. Pre-extracting all logs can delete earlier series
	// before detectors ever see them.
	sort.SliceStable(tb.rawMetrics, func(i, j int) bool {
		return tb.rawMetrics[i].timestamp < tb.rawMetrics[j].timestamp
	})
	sort.SliceStable(tb.rawLogs, func(i, j int) bool {
		return tb.rawLogs[i].GetTimestampUnixMilli() < tb.rawLogs[j].GetTimestampUnixMilli()
	})
	metricIndex, logIndex := 0, 0
	for metricIndex < len(tb.rawMetrics) || logIndex < len(tb.rawLogs) {
		if metricIndex < len(tb.rawMetrics) && (logIndex == len(tb.rawLogs) ||
			tb.rawMetrics[metricIndex].timestamp <= tb.rawLogs[logIndex].GetTimestampUnixMilli()/1000) {
			tb.debug.IngestMetricSync("parquet", tb.rawMetrics[metricIndex], tb.parquetMetricContextKey(tb.rawMetrics[metricIndex]))
			metricIndex++
		} else {
			entry := tb.rawLogs[logIndex]
			tb.debug.IngestLogAndAdvance("parquet", entry)
			tb.debug.AddTelemetry(telemetryTbInputLogsCount, 1, entry.GetTimestampUnixMilli()/1000, nil, metrics.CountType)
			logIndex++
		}
	}
}

// finishStreamLocked flushes the last timestamp and collects output from the
// already-advanced streaming run. Caller must hold tb.mu.
func (tb *Bench) finishStreamLocked() {
	tb.debug.FinishReplayStream()
	tb.collectReplayResultsLocked()
}

func (tb *Bench) collectReplayResultsLocked() {

	sv := tb.debug.StateView()

	// Populate log anomalies.
	tb.logAnomalies = []observerdef.Anomaly{}
	tb.logAnomaliesByDetector = make(map[string][]observerdef.Anomaly)
	for _, a := range sv.Anomalies() {
		if a.Type == observerdef.AnomalyTypeLog || reporterimpl.IsLogDerivedAnomaly(a) {
			tb.logAnomalies = append(tb.logAnomalies, a)
			tb.logAnomaliesByDetector[a.DetectorName] = append(tb.logAnomaliesByDetector[a.DetectorName], a)
		}
	}

	tb.corrGeneration++

	// Build reported events from correlation history.
	storage := tb.debug.StorageReader()
	if tb.config.StreamParquet {
		// Old windows may already have been evicted. BuildChangeMessage has a
		// context-based fallback when storage is nil.
		storage = nil
	}
	tb.reportedEvents = buildReportedEvents(tb.correlationsLocked(sv), storage)

	// Compute replay stats.
	detectorStats := computeDetectorProcessingStatsFromStateView(sv)
	enrichDetectorStatsKind(detectorStats, tb.catalogEntries())
	inputMetricSeries := make(map[uint64]struct{})
	for _, metric := range tb.rawMetrics {
		tags := append([]string(nil), metric.tags...)
		sort.Strings(tags)
		inputMetricSeries[metricSeriesHash(metric.name, metric.host, tags)] = struct{}{}
	}
	replayStats := &ReplayStats{
		DetectorStats:           detectorStats,
		InputMetricsCount:       int64(len(tb.rawMetrics)),
		InputMetricsCardinality: len(inputMetricSeries),
		InputLogsCount:          len(tb.rawLogs),
		InputAnomaliesCount:     len(sv.Anomalies()),
	}
	if tb.config.StreamParquet {
		replayStats.InputMetricsCount = tb.streamInputMetricsCount
		replayStats.InputMetricsCardinality = len(tb.streamInputMetricSeries)
		replayStats.InputLogsCount = tb.streamInputLogsCount
	}
	tb.replayStats = replayStats

	tb.ready = true
}

// GetComponents returns all registered components.
func (tb *Bench) GetComponents() []ComponentInfo {
	tb.mu.RLock()
	defer tb.mu.RUnlock()

	entries := tb.catalogEntries()
	components := make([]ComponentInfo, 0, len(entries))
	for _, e := range entries {
		enabled := tb.isComponentEnabled(e.Name)
		category := e.Kind
		if category == "extractor" {
			category = "processing"
		}
		components = append(components, ComponentInfo{
			Name:        e.Name,
			DisplayName: e.DisplayName,
			Category:    category,
			Enabled:     enabled,
		})
	}
	return components
}

// extractorNamespaces returns storage namespace names used by pipeline extractors.
func (tb *Bench) extractorNamespaces() map[string]struct{} {
	tb.mu.RLock()
	defer tb.mu.RUnlock()
	out := make(map[string]struct{})
	for _, e := range tb.catalogEntries() {
		if e.Kind == "extractor" {
			out[e.Name] = struct{}{}
		}
	}
	return out
}

// getStateView returns the current StateView (for API handlers).
func (tb *Bench) getStateView() observerimpl.StateView {
	tb.mu.RLock()
	defer tb.mu.RUnlock()
	return tb.debug.StateView()
}

// filterMetricAnomalies returns only non-log anomalies from a slice.
func filterMetricAnomalies(anomalies []observerdef.Anomaly) []observerdef.Anomaly {
	result := anomalies[:0:0]
	for _, a := range anomalies {
		if a.Type != observerdef.AnomalyTypeLog {
			result = append(result, a)
		}
	}
	return result
}

// GetMetricsAnomalies returns all metric anomalies detected by TS detectors.
func (tb *Bench) GetMetricsAnomalies() []observerdef.Anomaly {
	tb.mu.RLock()
	defer tb.mu.RUnlock()
	return filterMetricAnomalies(tb.debug.StateView().Anomalies())
}

// GetMetricsAnomaliesByDetector returns metric anomalies grouped by detector name.
func (tb *Bench) GetMetricsAnomaliesByDetector() map[string][]observerdef.Anomaly {
	tb.mu.RLock()
	defer tb.mu.RUnlock()

	byDetector := tb.debug.StateView().AnomaliesByDetector()
	for k, v := range byDetector {
		filtered := filterMetricAnomalies(v)
		if len(filtered) == 0 {
			delete(byDetector, k)
			continue
		}
		byDetector[k] = filtered
	}
	return byDetector
}

// GetMetricsAnomaliesForSource returns metric anomalies for a specific SeriesDescriptor.
func (tb *Bench) GetMetricsAnomaliesForSource(sd observerdef.SeriesDescriptor) []observerdef.Anomaly {
	tb.mu.RLock()
	defer tb.mu.RUnlock()

	targetKey := sd.Key()
	all := filterMetricAnomalies(tb.debug.StateView().Anomalies())
	var result []observerdef.Anomaly
	for _, a := range all {
		if a.Source.Key() == targetKey {
			result = append(result, a)
		}
	}
	return result
}

// GetLogAnomalies returns all anomalies emitted directly by log detectors.
func (tb *Bench) GetLogAnomalies() []observerdef.Anomaly {
	tb.mu.RLock()
	defer tb.mu.RUnlock()

	result := make([]observerdef.Anomaly, len(tb.logAnomalies))
	copy(result, tb.logAnomalies)
	return result
}

// GetLogAnomaliesByDetector returns log anomalies grouped by detector name.
func (tb *Bench) GetLogAnomaliesByDetector() map[string][]observerdef.Anomaly {
	tb.mu.RLock()
	defer tb.mu.RUnlock()

	result := make(map[string][]observerdef.Anomaly)
	for k, v := range tb.logAnomaliesByDetector {
		copied := make([]observerdef.Anomaly, len(v))
		copy(copied, v)
		result[k] = copied
	}
	return result
}

// GetDetectorComponentMap returns a mapping from detector implementation name
// to component registry name.
func (tb *Bench) GetDetectorComponentMap() map[string]string {
	tb.mu.RLock()
	defer tb.mu.RUnlock()

	result := make(map[string]string)
	sv := tb.debug.StateView()

	// Use detector list from StateView (these are the runtime names).
	for _, d := range sv.ListDetectors() {
		result[d.Name] = d.Name
	}
	return result
}

// GetReplayStats returns all statistics computed from the last replay run.
func (tb *Bench) GetReplayStats() *ReplayStats {
	tb.mu.RLock()
	defer tb.mu.RUnlock()
	return tb.replayStats
}

// GetCorrelations returns all correlations detected across the full run.
func (tb *Bench) GetCorrelations() []observerdef.ActiveCorrelation {
	tb.mu.RLock()
	defer tb.mu.RUnlock()
	return tb.correlationsLocked(tb.debug.StateView())
}

// GetCompressedCorrelations returns compressed group descriptions for all correlations.
func (tb *Bench) GetCompressedCorrelations(threshold float64) []observerimpl.CompressedGroup {
	tb.mu.RLock()

	if tb.compCorrCache != nil && tb.compCorrThreshold == threshold && tb.compCorrGeneration == tb.corrGeneration {
		cached := tb.compCorrCache
		tb.mu.RUnlock()
		return cached
	}
	tb.mu.RUnlock()

	tb.mu.Lock()
	defer tb.mu.Unlock()

	if tb.compCorrCache != nil && tb.compCorrThreshold == threshold && tb.compCorrGeneration == tb.corrGeneration {
		return tb.compCorrCache
	}

	sv := tb.debug.StateView()
	correlations := tb.correlationsLocked(sv)

	if len(correlations) == 0 {
		tb.compCorrCache = []observerimpl.CompressedGroup{}
		tb.compCorrThreshold = threshold
		tb.compCorrGeneration = tb.corrGeneration
		return tb.compCorrCache
	}

	var groups []observerimpl.CompressedGroup
	for i, corr := range correlations {
		memberSources := make([]string, 0, len(corr.Anomalies))
		seen := make(map[string]bool)
		for _, a := range corr.Anomalies {
			src := a.Source.Key()
			if a.SourceRef != nil {
				src = strconv.FormatUint(uint64(*a.SourceRef), 10)
			}
			if !seen[src] {
				seen[src] = true
				memberSources = append(memberSources, src)
			}
		}

		groupID := fmt.Sprintf("corr-%d", i)
		cg := observerimpl.CompressedGroup{
			CorrelatorName: corr.Pattern,
			GroupID:        groupID,
			Title:          corr.Title,
			MemberSources:  memberSources,
			SeriesCount:    len(memberSources),
			Precision:      1.0,
			FirstSeen:      corr.FirstSeen,
			LastUpdated:    corr.LastUpdated,
		}
		groups = append(groups, cg)
	}

	tb.compCorrCache = groups
	tb.compCorrThreshold = threshold
	tb.compCorrGeneration = tb.corrGeneration

	return groups
}

// GetCorrelatorStats returns stats from all correlators.
func (tb *Bench) GetCorrelatorStats() map[string]interface{} {
	tb.mu.RLock()
	defer tb.mu.RUnlock()
	// In bench mode we don't have direct access to correlator instances.
	return make(map[string]interface{})
}

// IsCorrelatorsProcessing returns false — correlators run synchronously.
func (tb *Bench) IsCorrelatorsProcessing() bool {
	return false
}

// RunHeadless runs a scenario synchronously without the HTTP server and writes output.
func (tb *Bench) RunHeadless(scenario, outputPath string, verbose bool) error {
	if err := tb.LoadScenario(scenario); err != nil {
		return fmt.Errorf("loading scenario %q: %w", scenario, err)
	}

	tb.printHeadlessRunStats()

	if outputPath != "" {
		if err := tb.WriteObserverOutput(outputPath, verbose); err != nil {
			return fmt.Errorf("writing observer output: %w", err)
		}
		fmt.Printf("Observer output written to %s\n", outputPath)
	}

	return nil
}

// printHeadlessRunStats prints per-detector processing-time statistics.
func (tb *Bench) printHeadlessRunStats() {
	rs := tb.GetReplayStats()
	if rs == nil || len(rs.DetectorStats) == 0 {
		return
	}

	names := make([]string, 0, len(rs.DetectorStats))
	for name := range rs.DetectorStats {
		names = append(names, name)
	}
	sort.Strings(names)

	fmt.Println("\nDetector processing times:")
	for _, name := range names {
		s := rs.DetectorStats[name]
		fmt.Printf("  %-40s  avg=%8.2fµs  median=%8.2fµs  p99=%8.2fµs  total=%s  (%d calls)\n",
			name, s.AvgNs/1e3, s.MedianNs/1e3, s.P99Ns/1e3, formatTotalNs(s.TotalNs), s.Count)
	}

	type perItemRow struct {
		name      string
		kind      string
		nsPerItem float64
		items     int
	}
	perItem := make([]perItemRow, 0, len(rs.DetectorStats))
	for _, name := range names {
		s := rs.DetectorStats[name]
		nItems := replayStatsItemCountForKind(rs, s.Kind)
		if nItems <= 0 {
			continue
		}
		nsPer := s.TotalNs / float64(nItems)
		if nsPer <= 0 {
			continue
		}
		perItem = append(perItem, perItemRow{name: name, kind: s.Kind, nsPerItem: nsPer, items: nItems})
	}
	sort.Slice(perItem, func(i, j int) bool { return perItem[i].nsPerItem > perItem[j].nsPerItem })

	if len(perItem) > 0 {
		fmt.Println("\nProcessing time per item (total ÷ items processed):")
		for _, row := range perItem {
			fmt.Printf("  %-40s  %8s  %-10s (%d items)\n",
				row.name, formatNsAsUsShort(row.nsPerItem), perItemSuffixLabel(row.kind), row.items)
		}
	}
}

func formatTotalNs(ns float64) string {
	us := ns / 1e3
	if us < 1_000 {
		return fmt.Sprintf("%8.1fµs", us)
	}
	ms := us / 1_000
	if ms < 1_000 {
		return fmt.Sprintf("%8.1fms", ms)
	}
	return fmt.Sprintf("%8.3fs ", ms/1_000)
}

func formatNsAsUsShort(ns float64) string {
	us := ns / 1e3
	if us < 10 {
		return fmt.Sprintf("%.2fµs", us)
	}
	if us < 100 {
		return fmt.Sprintf("%.1fµs", us)
	}
	return fmt.Sprintf("%.0fµs", us)
}

func replayStatsItemCountForKind(rs *ReplayStats, kind string) int {
	switch kind {
	case "extractor":
		return rs.InputLogsCount
	case "correlator":
		return rs.InputAnomaliesCount
	default:
		return int(rs.InputMetricsCount)
	}
}

func perItemSuffixLabel(kind string) string {
	switch kind {
	case "extractor":
		return "ns/log"
	case "correlator":
		return "ns/anomaly"
	default:
		return "ns/point"
	}
}

// RunSendAnomalyEvents loads a scenario, then sends one Datadog event per correlation.
func (tb *Bench) RunSendAnomalyEvents(scenario string) error {
	if err := tb.LoadScenario(scenario); err != nil {
		return fmt.Errorf("loading scenario %q: %w", scenario, err)
	}

	tb.mu.RLock()
	events := tb.reportedEvents
	loadedScenario := tb.loadedScenario
	tb.mu.RUnlock()

	extraTags := []string{"scenario:" + loadedScenario}
	if u := os.Getenv("USER"); u != "" {
		extraTags = append(extraTags, "user:"+u)
	} else if h, err := os.Hostname(); err == nil {
		extraTags = append(extraTags, "user:"+h)
	}

	sv := tb.debug.StateView()
	var errs []error
	for _, e := range events {
		if err := sendReportedEventViaAPI(tb.config.Cfg, tb.config.Logger, sv, e, extraTags); err != nil {
			errs = append(errs, err)
		}
	}
	if len(errs) > 0 {
		return fmt.Errorf("send-anomaly-event: %d/%d events failed: %w", len(errs), len(events), errors.Join(errs...))
	}
	fmt.Printf("Sent %d anomaly events for scenario %q\n", len(events), loadedScenario)
	return nil
}

// ToggleComponent toggles a component's enabled state and re-runs analyses.
func (tb *Bench) ToggleComponent(name string) error {
	tb.mu.Lock()

	found := false
	for _, e := range tb.catalogEntries() {
		if e.Name == name {
			found = true
			break
		}
	}
	if !found {
		tb.mu.Unlock()
		return fmt.Errorf("unknown component: %s", name)
	}

	current := tb.isComponentEnabled(name)
	if tb.settings.Enabled == nil {
		tb.settings.Enabled = make(map[string]bool)
	}
	tb.settings.Enabled[name] = !current

	if tb.ready {
		if err := tb.rerunDetectorsLocked(); err != nil {
			tb.mu.Unlock()
			return err
		}
	}

	tb.mu.Unlock()

	tb.broadcastStatus()
	return nil
}

// loadDemoScenario generates synthetic demo data.
func (tb *Bench) loadDemoScenario() error {
	tb.mu.Lock()

	tb.rawLogs = nil
	tb.rawMetrics = nil
	tb.logAnomalies = []observerdef.Anomaly{}
	tb.logAnomaliesByDetector = make(map[string][]observerdef.Anomaly)
	tb.scenarioServices = make(map[string]struct{})
	tb.ready = false
	tb.loadedScenario = "demo"

	if err := tb.resetAllState(); err != nil {
		tb.mu.Unlock()
		return err
	}

	fmt.Println("Generating demo scenario data...")

	baseTimestamp := int64(1000000)
	const totalSeconds = 70

	if !tb.config.LogsOnly {
		for t := 0; t < totalSeconds; t++ {
			elapsed := float64(t)
			timestamp := baseTimestamp + int64(t)

			observations := []struct {
				name  string
				value float64
				tags  []string
			}{
				{"runtime.heap.used_mb", getDemoHeapValue(elapsed), []string{"host:web-1"}},
				{"runtime.gc.pause_ms", getDemoGCPauseValue(elapsed), []string{"host:web-1"}},
				{"system.cpu.user_percent", getDemoCPUValue(elapsed), []string{"host:web-1"}},
				{"app.request.latency_p99_ms", getDemoLatencyValue(elapsed) * 1.2, []string{"service:api"}},
				{"app.request.latency_p99_ms", getDemoLatencyValue(elapsed) * 0.8, []string{"service:worker"}},
				{"app.request.error_rate", getDemoErrorRateValue(elapsed) * 1.5, []string{"service:api"}},
				{"app.request.error_rate", getDemoErrorRateValue(elapsed) * 0.7, []string{"service:worker"}},
				{"app.request.throughput_rps", getDemoThroughputValue(elapsed) * 1.4, []string{"service:api"}},
				{"app.request.throughput_rps", getDemoThroughputValue(elapsed) * 0.6, []string{"service:worker"}},
				{"network.retransmits", getDemoNetworkRetransmitsValue(elapsed), []string{"host:web-1"}},
				{"ebpf.lock_contention_ns", getDemoLockContentionValue(elapsed), []string{"host:web-1"}},
				{"connection.errors", getDemoConnectionErrorsValue(elapsed), []string{"service:api"}},
				{"connection.errors", getDemoConnectionErrorsValue(elapsed) * 0.6, []string{"service:worker"}},
			}
			for _, obs := range observations {
				view := newParquetMetricView(obs.name, obs.value, obs.tags, timestamp, "", 1)
				tb.rawMetrics = append(tb.rawMetrics, &view)
			}
		}
		fmt.Printf("  Generated %d seconds of demo data\n", totalSeconds)
	} else {
		fmt.Printf("  Logs-only mode: skipping demo metric samples\n")
	}

	// Generate demo log entries.
	logMsgIdx := 0
	for t := 0; t < totalSeconds; t++ {
		elapsed := float64(t)
		timestamp := baseTimestamp + int64(t)

		var logInterval int
		switch {
		case elapsed < 25.0:
			logInterval = 5
		case elapsed < 30.0:
			logInterval = 2
		case elapsed < 45.0:
			logInterval = 1
		case elapsed < 50.0:
			logInterval = 2
		default:
			logInterval = 5
		}

		if logInterval > 0 && t%logInterval == 0 {
			content := errorLogMessages[logMsgIdx%len(errorLogMessages)]
			logMsgIdx++

			serviceTag := "service:service_a"
			if t%2 != 0 {
				serviceTag = "service:service_b"
			}
			tb.rawLogs = append(tb.rawLogs, &logDataView{data: &recorderdef.LogData{
				TimestampMs: timestamp * 1000,
				Status:      "error",
				Content:     []byte(content),
				Tags:        []string{serviceTag},
				Hostname:    "host:web-1",
			}})
		}
	}
	fmt.Printf("  Generated %d demo log entries\n", len(tb.rawLogs))

	if err := tb.rerunDetectorsLocked(); err != nil {
		tb.mu.Unlock()
		return err
	}
	sv := tb.debug.StateView()
	rs := tb.replayStats
	fmt.Printf("Demo scenario loaded: %d metric samples (%d unique series), %d metric anomalies, %d log entries, %d log anomalies\n",
		rs.InputMetricsCount, rs.InputMetricsCardinality, sv.TotalAnomalyCount(), len(tb.rawLogs), len(tb.logAnomalies))

	tb.mu.Unlock()
	tb.broadcastStatus()
	return nil
}

// LogPatternInfo describes a detected log pattern cluster with its associated metric series.
type LogPatternInfo struct {
	Hash          string   `json:"hash"`
	PatternString string   `json:"patternString"`
	ExampleLog    string   `json:"exampleLog"`
	Count         int      `json:"count"`
	SeriesIDs     []string `json:"seriesIDs"`
}

// GetLogPatterns returns the log patterns detected by the LogPatternExtractor.
// In bench mode we use StateView to find log pattern series.
func (tb *Bench) GetLogPatterns() []LogPatternInfo {
	tb.mu.RLock()
	defer tb.mu.RUnlock()

	sv := tb.debug.StateView()
	series := sv.ListSeries(observerdef.SeriesFilter{Namespace: "log_pattern_extractor"})

	type patternKey struct {
		hash string
	}
	patterns := make(map[string]*LogPatternInfo)

	for _, m := range series {
		if !strings.Contains(m.Name, ".count") {
			continue
		}
		// Extract hash from metric name "log.log_pattern_extractor.<hash>.count"
		parts := strings.Split(m.Name, ".")
		if len(parts) < 3 {
			continue
		}
		hash := parts[len(parts)-2]
		info, ok := patterns[hash]
		if !ok {
			info = &LogPatternInfo{
				Hash:      hash,
				SeriesIDs: []string{},
			}
			patterns[hash] = info
		}
		info.SeriesIDs = append(info.SeriesIDs, strconv.FormatUint(uint64(m.Ref), 10))
	}

	result := make([]LogPatternInfo, 0, len(patterns))
	for _, info := range patterns {
		result = append(result, *info)
	}

	return result
}

// GetRawLogs returns all stored raw log entries.
func (tb *Bench) GetRawLogs() []observerdef.LogView {
	tb.mu.RLock()
	defer tb.mu.RUnlock()
	return tb.rawLogs
}

// GetReportedEvents returns the events that would have been sent to the Datadog backend.
func (tb *Bench) GetReportedEvents() []ReportedEvent {
	tb.mu.RLock()
	defer tb.mu.RUnlock()
	return tb.reportedEvents
}

// SendReportedEvent finds the ReportedEvent matching pattern+firstSeen and
// posts it to the Datadog backend.
func (tb *Bench) SendReportedEvent(pattern string, firstSeen int64) error {
	tb.mu.RLock()
	var found *ReportedEvent
	for i := range tb.reportedEvents {
		e := &tb.reportedEvents[i]
		if e.Pattern == pattern && e.FirstSeen == firstSeen {
			found = e
			break
		}
	}
	scenario := tb.loadedScenario
	tb.mu.RUnlock()

	if found == nil {
		return fmt.Errorf("report not found: pattern=%q firstSeen=%d", pattern, firstSeen)
	}

	extraTags := []string{"scenario:" + scenario}
	if u := os.Getenv("USER"); u != "" {
		extraTags = append(extraTags, "user:"+u)
	} else if h, err := os.Hostname(); err == nil {
		extraTags = append(extraTags, "user:"+h)
	}

	return sendReportedEventViaAPI(tb.config.Cfg, tb.config.Logger, tb.debug.StateView(), *found, extraTags)
}

// errorLogMessages contains realistic error messages for the demo scenario.
var errorLogMessages = []string{
	"request timeout: upstream service did not respond within 30s",
	"connection pool exhausted: max connections reached",
	"circuit breaker open: too many recent failures",
	"retry limit exceeded after 3 attempts",
	"memory pressure: request rejected",
	"GC overhead limit exceeded",
}

// Helper functions for demo data generation.

func getDemoHeapValue(elapsed float64) float64 {
	const baseline, peak = 512.0, 900.0
	return getDemoPhaseValue(elapsed, baseline, peak, -3.0)
}

func getDemoGCPauseValue(elapsed float64) float64 {
	const baseline, peak, spikeLevel = 15.0, 150.0, 80.0
	if elapsed >= 10.0 && elapsed < 12.0 {
		mid := 11.0
		if elapsed < mid {
			return baseline + (spikeLevel-baseline)*((elapsed-10.0)/1.0)
		}
		return spikeLevel - (spikeLevel-baseline)*((elapsed-mid)/1.0)
	}
	return getDemoPhaseValue(elapsed, baseline, peak, 0.0)
}

func getDemoLatencyValue(elapsed float64) float64 {
	const baseline, peak, spikeLevel = 45.0, 500.0, 200.0
	if elapsed >= 17.0 && elapsed < 19.0 {
		mid := 18.0
		if elapsed < mid {
			return baseline + (spikeLevel-baseline)*((elapsed-17.0)/1.0)
		}
		return spikeLevel - (spikeLevel-baseline)*((elapsed-mid)/1.0)
	}
	return getDemoPhaseValue(elapsed, baseline, peak, 1.0)
}

func getDemoErrorRateValue(elapsed float64) float64 {
	return getDemoPhaseValue(elapsed, 0.1, 8.0, 2.0)
}

func getDemoCPUValue(elapsed float64) float64 {
	return getDemoPhaseValue(elapsed, 35.0, 75.0, 1.5)
}

func getDemoThroughputValue(elapsed float64) float64 {
	return getDemoPhaseValueInverse(elapsed, 1000.0, 200.0, 1.0)
}

func getDemoNetworkRetransmitsValue(elapsed float64) float64 {
	return getDemoPhaseValue(elapsed, 5.0, 90.0, 1.0)
}

func getDemoLockContentionValue(elapsed float64) float64 {
	return getDemoPhaseValue(elapsed, 800.0, 14000.0, 0.5)
}

func getDemoConnectionErrorsValue(elapsed float64) float64 {
	return getDemoPhaseValue(elapsed, 1.0, 30.0, 2.0)
}

func getDemoPhaseValue(elapsed, baseline, peak, delay float64) float64 {
	adj := func(base float64) float64 { return base + delay }
	switch {
	case elapsed < adj(25.0):
		return baseline
	case elapsed < adj(30.0):
		progress := (elapsed - adj(25.0)) / 5.0
		return baseline + (peak-baseline)*progress
	case elapsed < adj(45.0):
		return peak
	case elapsed < adj(50.0):
		progress := (elapsed - adj(45.0)) / 5.0
		return peak - (peak-baseline)*progress
	default:
		return baseline
	}
}

func getDemoPhaseValueInverse(elapsed, baseline, trough, delay float64) float64 {
	adj := func(base float64) float64 { return base + delay }
	switch {
	case elapsed < adj(25.0):
		return baseline
	case elapsed < adj(30.0):
		progress := (elapsed - adj(25.0)) / 5.0
		return baseline - (baseline-trough)*progress
	case elapsed < adj(45.0):
		return trough
	case elapsed < adj(50.0):
		progress := (elapsed - adj(45.0)) / 5.0
		return trough + (baseline-trough)*progress
	default:
		return baseline
	}
}
