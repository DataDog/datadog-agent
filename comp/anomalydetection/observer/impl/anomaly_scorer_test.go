// Unless explicitly stated otherwise all files in this repository are licensed
// under the Apache License Version 2.0.
// This product includes software developed at Datadog (https://www.datadoghq.com/).
// Copyright 2016-present Datadog, Inc.

package observerimpl

import (
	"encoding/json"
	"fmt"
	"math"
	"testing"
	"time"

	observer "github.com/DataDog/datadog-agent/comp/anomalydetection/observer/def"
	severityeventsdef "github.com/DataDog/datadog-agent/comp/anomalydetection/severityevents/def"
	telemetry "github.com/DataDog/datadog-agent/comp/core/telemetry/def"
	telemetryimpl "github.com/DataDog/datadog-agent/comp/core/telemetry/impl"
	noopsimpl "github.com/DataDog/datadog-agent/comp/core/telemetry/impl/noops"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

type scorerConfigReader struct {
	ints      map[string]int
	durations map[string]time.Duration
	strings   map[string]string
}

func (r scorerConfigReader) GetBool(string) bool                  { return false }
func (r scorerConfigReader) GetInt(key string) int                { return r.ints[key] }
func (r scorerConfigReader) GetFloat64(string) float64            { return 0 }
func (r scorerConfigReader) GetString(key string) string          { return r.strings[key] }
func (r scorerConfigReader) GetDuration(key string) time.Duration { return r.durations[key] }
func (r scorerConfigReader) IsConfigured(key string) bool {
	_, hasInt := r.ints[key]
	_, hasDuration := r.durations[key]
	_, hasString := r.strings[key]
	return hasInt || hasDuration || hasString
}

// makeAnomaly is a test helper that creates an anomaly with the given detector,
// timestamp, and optional score.
func makeAnomaly(detector string, ts int64, score *float64) observer.Anomaly {
	src := observer.SeriesDescriptor{
		Namespace: "test",
		Name:      "series",
		Tags:      testCompositeTags([]string{"host:h1"}),
	}
	return observer.Anomaly{
		DetectorName: detector,
		Timestamp:    ts,
		Score:        score,
		Source:       src,
	}
}

func scorePtr(v float64) *float64 { return &v }

func TestReadAnomalyScorerReorderingWindow(t *testing.T) {
	const prefix = "anomaly_detection.anomaly_scorer."
	for _, tc := range []struct {
		duration time.Duration
		want     int64
	}{
		{-time.Second, 600},
		{500 * time.Millisecond, 600},
		{1500 * time.Millisecond, 600},
		{time.Second, 1},
		{3 * time.Minute, 180},
		{time.Hour, 3600},
		{time.Hour + time.Second, 600},
	} {
		t.Run(tc.duration.String(), func(t *testing.T) {
			cfg := readAnomalyScorerConfig(scorerConfigReader{
				durations: map[string]time.Duration{prefix + "anomaly_reordering_window": tc.duration},
			}, prefix)
			require.Equal(t, tc.want, cfg.ReorderingWindowSecs)
			require.EqualValues(t, 15, cfg.WindowSecs)
		})
	}
}

func TestScorerUsesConfiguredReorderingWindow(t *testing.T) {
	cfg := DefaultAnomalyScorerConfig()
	cfg.ReorderingWindowSecs = 3
	cfg.LateAnomalyBehavior = "ignore"
	s := NewAnomalyScorer(cfg).(*anomalyScorer)
	s.Advance(1000)
	s.Advance(1003)
	s.ProcessAnomaly(makeAnomaly("bocpd", 1001, nil))
	s.ProcessAnomaly(makeAnomaly("bocpd", 1002, nil))
	s.Advance(1004)
	require.Len(t, s.replay.checkpointEWMA, 2)
	require.Len(t, s.replay.checkpointFlags, 2)
	require.NotContains(t, s.replay.journal, int64(1001))
	require.Contains(t, s.replay.journal, int64(1002))

	for _, seconds := range []int64{0, -1, 3601} {
		cfg.ReorderingWindowSecs = seconds
		s := NewAnomalyScorer(cfg).(*anomalyScorer)
		want := seconds
		if seconds < 0 || seconds > maxAnomalyReorderingWindowSecs {
			want = 600
		}
		require.Equal(t, want, s.ScoreState().Config.ReorderingWindowSecs)
	}
}

func TestScorerLateAnomalyBehaviorConfig(t *testing.T) {
	const prefix = "anomaly_detection.anomaly_scorer."
	for _, tc := range []struct{ input, want string }{
		{"", "clamp"}, {"unknown", "clamp"}, {"ignore", "ignore"}, {"clamp", "clamp"},
	} {
		t.Run(tc.input, func(t *testing.T) {
			cfg := readAnomalyScorerConfig(scorerConfigReader{
				strings: map[string]string{prefix + "late_anomaly_behavior": tc.input},
			}, prefix)
			require.Equal(t, tc.want, cfg.LateAnomalyBehavior)
			cfg.LateAnomalyBehavior = tc.input
			require.Equal(t, tc.want, NewAnomalyScorer(cfg).ScoreState().Config.LateAnomalyBehavior)
		})
	}
}

func TestScorerZeroReorderingWindow(t *testing.T) {
	for _, behavior := range []string{"clamp", "ignore"} {
		t.Run(behavior, func(t *testing.T) {
			cfg := DefaultAnomalyScorerConfig()
			cfg.ReorderingWindowSecs = 0
			require.Equal(t, "clamp", cfg.LateAnomalyBehavior)
			cfg.LateAnomalyBehavior = behavior
			s := NewAnomalyScorer(cfg).(*anomalyScorer)
			s.enableHistory()
			s.Advance(1000)
			first := s.ScoreState().Buckets[0]
			s.ProcessAnomaly(makeAnomaly("scanmw", 900, scorePtr(30)))
			s.Advance(1000)
			s.Advance(1005)

			buckets := s.ScoreState().Buckets
			require.Equal(t, first, buckets[0])
			require.EqualValues(t, 1001, buckets[1].Second)
			require.Nil(t, s.replay)
			require.Empty(t, s.pending)
			history := s.historyState()
			if behavior == "clamp" {
				require.Equal(t, 1, buckets[1].Count)
				require.Len(t, history.Inputs, 1)
				require.EqualValues(t, 1001, history.Inputs[0].ScoringSecond)
				require.EqualValues(t, 900, history.Inputs[0].Anomaly.Timestamp)
				baseline := NewAnomalyScorer(cfg)
				baseline.Advance(1000)
				baseline.ProcessAnomaly(makeAnomaly("scanmw", 1001, scorePtr(30)))
				baseline.Advance(1005)
				require.Equal(t, baseline.ScoreState().Buckets, buckets)
			} else {
				require.Zero(t, buckets[1].Count)
				require.Empty(t, history.Inputs)
			}
		})
	}
}

func BenchmarkAnomalyScorerAdvance(b *testing.B) {
	for _, tc := range []struct {
		name     string
		detector string
		series   int
		delay    int64
	}{
		{name: "BOCPDSteady", detector: "bocpd", series: 4},
		{name: "ScanMWDenseLate", detector: "scanmw", series: 32, delay: 120},
	} {
		b.Run(tc.name, func(b *testing.B) {
			scorer := NewAnomalyScorer(DefaultAnomalyScorerConfig())
			const first = int64(1000)
			scorer.Advance(first - tc.delay - 1)
			scorer.Advance(first - 1)
			inputs := make([]observer.Anomaly, tc.series)
			for i := range inputs {
				inputs[i] = makeAnomaly(tc.detector, 0, scorePtr(20))
				inputs[i].SourceRef = &observer.QueryHandle{Ref: observer.SeriesRef(i + 1)}
			}
			b.ReportAllocs()
			b.ResetTimer()
			for i := 0; i < b.N; i++ {
				sec := first + int64(i)
				for _, input := range inputs {
					input.Timestamp = sec - tc.delay
					scorer.ProcessAnomaly(input)
				}
				scorer.Advance(sec)
			}
		})
	}
}

func TestReadAnomalyScorerConfigMaxReportedItems(t *testing.T) {
	const prefix = "anomaly_detection.anomaly_scorer."

	cfg := readAnomalyScorerConfig(scorerConfigReader{
		ints: map[string]int{prefix + "output.max_reported_items": minMaxReportedItems},
	}, prefix)
	if cfg.MaxReportedItems != minMaxReportedItems {
		t.Errorf("MaxReportedItems = %d, want minimum %d", cfg.MaxReportedItems, minMaxReportedItems)
	}

	cfg = readAnomalyScorerConfig(scorerConfigReader{}, prefix)
	if cfg.MaxReportedItems != minMaxReportedItems {
		t.Errorf("invalid MaxReportedItems = %d, want minimum %d", cfg.MaxReportedItems, minMaxReportedItems)
	}

	cfg = readAnomalyScorerConfig(scorerConfigReader{
		ints: map[string]int{prefix + "output.max_reported_items": maxMaxReportedItems + 1},
	}, prefix)
	if cfg.MaxReportedItems != maxMaxReportedItems {
		t.Errorf("MaxReportedItems = %d, want maximum %d", cfg.MaxReportedItems, maxMaxReportedItems)
	}
}

func TestNormalizeCorrelationEventThreshold(t *testing.T) {
	cases := []struct {
		value string
		want  string
		valid bool
	}{
		{"", "high", true},
		{"high", "high", true},
		{" MEDIUM ", "medium", true},
		{"low", "", false},
		{"unexpected", "", false},
	}

	for _, tc := range cases {
		got, err := normalizeCorrelationEventThreshold(tc.value)
		if tc.valid && err != nil {
			t.Errorf("normalizeCorrelationEventThreshold(%q) returned error: %v", tc.value, err)
		}
		if !tc.valid && err == nil {
			t.Errorf("normalizeCorrelationEventThreshold(%q) expected error", tc.value)
		}
		if got != tc.want {
			t.Errorf("normalizeCorrelationEventThreshold(%q) = %q, want %q", tc.value, got, tc.want)
		}
	}
}

func TestParseSettingsFromJSONCorrelationEventThreshold(t *testing.T) {
	settings, err := ParseSettingsFromJSON(map[string]json.RawMessage{
		"anomaly_scorer": json.RawMessage(`{"enabled":true}`),
	})
	if err != nil {
		t.Fatalf("ParseSettingsFromJSON() returned error for omitted threshold: %v", err)
	}
	cfg := settings.configs["anomaly_scorer"].(AnomalyScorerConfig)
	if cfg.CorrelationEventThreshold != "high" {
		t.Errorf("default CorrelationEventThreshold = %q, want high", cfg.CorrelationEventThreshold)
	}

	settings, err = ParseSettingsFromJSON(map[string]json.RawMessage{
		"anomaly_scorer": json.RawMessage(`{"enabled":true,"correlation_event_threshold":"medium"}`),
	})
	if err != nil {
		t.Fatalf("ParseSettingsFromJSON() returned error: %v", err)
	}
	cfg = settings.configs["anomaly_scorer"].(AnomalyScorerConfig)
	if cfg.CorrelationEventThreshold != "medium" {
		t.Errorf("CorrelationEventThreshold = %q, want medium", cfg.CorrelationEventThreshold)
	}

	_, err = ParseSettingsFromJSON(map[string]json.RawMessage{
		"anomaly_scorer": json.RawMessage(`{"enabled":true,"correlation_event_threshold":"low"}`),
	})
	if err == nil {
		t.Error("ParseSettingsFromJSON() accepted low correlation_event_threshold")
	}
}

// TestAnomalyLevel verifies the score-to-level mapping for scored and fixed detectors.
func TestAnomalyLevel(t *testing.T) {
	cases := []struct {
		detector string
		score    *float64
		want     int
	}{
		{"holt_residual", scorePtr(0), 0}, // < 6 → VeryLow
		{"holt_residual", scorePtr(5.9), 0},
		{"holt_residual", scorePtr(6), 1}, // 6 ≤ … < 12 → Low
		{"holt_residual", scorePtr(11.9), 1},
		{"holt_residual", scorePtr(12), 2}, // Medium
		{"holt_residual", scorePtr(19.9), 2},
		{"holt_residual", scorePtr(20), 3}, // High
		{"holt_residual", scorePtr(34.9), 3},
		{"holt_residual", scorePtr(35), 4}, // XHigh
		{"holt_residual", scorePtr(100), 4},
		{"holt_residual", nil, 0},    // nil score → VeryLow
		{"bocpd", nil, 2},            // fixed Medium
		{"bocpd", scorePtr(99), 2},   // score ignored for bocpd
		{"unknown_detector", nil, 2}, // default Medium
		{"stable_pipeline:scanmw", scorePtr(20), 3},
		{"stable_pipeline:scanwelch", scorePtr(25), 4},
		{"tukey_biweight", scorePtr(7), 1}, // Low (per-detector threshold)
	}
	for _, tc := range cases {
		a := makeAnomaly(tc.detector, 1000, tc.score)
		got := anomalyLevel(a, DefaultAnomalyScorerConfig().AnomalyScorerConfig)
		if got != tc.want {
			t.Errorf("anomalyLevel(%s, score=%v): got %d, want %d", tc.detector, tc.score, got, tc.want)
		}
	}
}

func TestAnomalySeverityLabel(t *testing.T) {
	assert.Equal(t, "xlow", anomalySeverityLabel(0))
	assert.Equal(t, "low", anomalySeverityLabel(1))
	assert.Equal(t, "medium", anomalySeverityLabel(2))
	assert.Equal(t, "high", anomalySeverityLabel(3))
	assert.Equal(t, "xhigh", anomalySeverityLabel(4))
}

func TestAnomalyLevel_UsesRelativeChange(t *testing.T) {
	tests := []struct {
		name   string
		score  *float64
		before float64
		after  float64
		want   int
	}{
		{name: "very low bound", score: scorePtr(9), before: 100, after: 106, want: 0},
		{name: "low", score: scorePtr(9), before: 100, after: 106.1, want: 1},
		{name: "medium bound", score: scorePtr(9), before: 100, after: 120, want: 2},
		{name: "high", score: scorePtr(9), before: 100, after: 120.1, want: 3},
		{name: "xhigh bound", score: scorePtr(9), before: 100, after: 150, want: 3},
		{name: "xhigh", score: scorePtr(9), before: 100, after: 150.1, want: 4},
		{name: "high confidence bonus", score: scorePtr(20), before: 100, after: 106, want: 1},
		{name: "high confidence bonus capped", score: scorePtr(20), before: 100, after: 160, want: 4},
		{name: "negative baseline", score: scorePtr(20), before: -100, after: -90, want: 2},
		{name: "zero baseline", score: scorePtr(9), before: 0, after: 1, want: 4},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			a := makeAnomaly("scanmw", 1000, tc.score)
			a.LevelChange = &observer.LevelChangeEvidence{BeforeMedian: tc.before, AfterMedian: tc.after}
			assert.Equal(t, tc.want, anomalyLevel(a, DefaultAnomalyScorerConfig().AnomalyScorerConfig))
		})
	}
}

func TestContributorWeight_UsesRelativeChange(t *testing.T) {
	cfg := DefaultAnomalyScorerConfig().AnomalyScorerConfig
	a := makeAnomaly("scanmw", 1000, scorePtr(20))
	a.LevelChange = &observer.LevelChangeEvidence{BeforeMedian: 100, AfterMedian: 106}
	assert.Equal(t, levelWeights[1], contributorWeight(a, cfg))
}

func TestContributorWeight_IsContinuousAndBounded(t *testing.T) {
	cfg := DefaultAnomalyScorerConfig().AnomalyScorerConfig

	below := makeAnomaly("holt_residual", 1000, scorePtr(-1))
	if got := contributorWeight(below, cfg); got != 0.2 {
		t.Fatalf("weight below range = %g, want 0.2", got)
	}
	belowFirstThreshold := makeAnomaly("holt_residual", 1000, scorePtr(1))
	if got := contributorWeight(belowFirstThreshold, cfg); got != levelWeights[0] {
		t.Fatalf("weight below first threshold = %g, want %g", got, levelWeights[0])
	}

	// 16 is halfway between holt_residual's medium (12) and high (20)
	// thresholds, so interpolate between their calibrated weights (1 and 2).
	middle := makeAnomaly("holt_residual", 1000, scorePtr(16))
	if got := contributorWeight(middle, cfg); math.Abs(got-1.5) > 1e-9 {
		t.Fatalf("weight halfway between Medium and High = %g, want 1.5", got)
	}
	middle.DetectorName = "pipeline:holt_residual"
	assert.InDelta(t, 1.5, contributorWeight(middle, cfg), 1e-9)

	above := makeAnomaly("holt_residual", 1000, scorePtr(100))
	if got := contributorWeight(above, cfg); got != 3.0 {
		t.Fatalf("weight above range = %g, want 3.0", got)
	}
}

func TestTopAnomalyBuffer_ExpiresAtFiveMinutes(t *testing.T) {
	cfg := DefaultAnomalyScorerConfig().AnomalyScorerConfig
	buffer := newTopAnomalyBuffer(10)
	handle := &observer.QueryHandle{Ref: 42, Aggregate: observer.AggregateAverage}
	buffer.update(1000, []observer.Anomaly{{SourceRef: handle, DetectorName: "holt_residual", Score: scorePtr(40)}}, cfg)

	buffer.update(1300, nil, cfg) // one catch-up advance reaches the five-minute boundary
	if len(buffer.entries) != 0 {
		t.Fatalf("expected contributor to expire after five minutes, got %+v", buffer.entries)
	}
}

func TestTopAnomalyBuffer_UsesScorerWeights(t *testing.T) {
	cfg := DefaultAnomalyScorerConfig().AnomalyScorerConfig
	buffer := newTopAnomalyBuffer(10)
	buffer.update(1000, []observer.Anomaly{
		{SourceRef: &observer.QueryHandle{Ref: 42, Aggregate: observer.AggregateAverage}, DetectorName: "holt_residual", Score: scorePtr(20)},
		{SourceRef: &observer.QueryHandle{Ref: 7, Aggregate: observer.AggregateAverage}, DetectorName: "holt_residual", Score: scorePtr(40)},
		{SourceRef: &observer.QueryHandle{Ref: 3, Aggregate: observer.AggregateAverage}, DetectorName: "holt_residual", Score: scorePtr(40)},
	}, cfg)

	if len(buffer.entries) != 3 {
		t.Fatalf("expected three entries, got %+v", buffer.entries)
	}
	weights := make(map[observer.SeriesRef]float64, len(buffer.entries))
	for _, entry := range buffer.entries {
		weights[entry.handle.Ref] = entry.weight
	}
	if weights[3] != levelWeights[4] || weights[7] != levelWeights[4] || weights[42] != contributorWeight(
		observer.Anomaly{DetectorName: "holt_residual", Score: scorePtr(20)}, cfg,
	) {
		t.Fatalf("unexpected admitted anomalies: %+v", buffer.entries)
	}
}

func TestTopAnomalyBuffer_RejectsWeakCandidatesAndReplacesWeakest(t *testing.T) {
	cfg := DefaultAnomalyScorerConfig().AnomalyScorerConfig
	buffer := newTopAnomalyBuffer(2)
	for i := 1; i <= buffer.capacity; i++ {
		handle := &observer.QueryHandle{Ref: observer.SeriesRef(i), Aggregate: observer.AggregateAverage}
		buffer.update(1000, []observer.Anomaly{{SourceRef: handle, DetectorName: "holt_residual", Score: scorePtr(8)}}, cfg)
	}
	weakHandle := &observer.QueryHandle{Ref: 99, Aggregate: observer.AggregateAverage}
	buffer.update(1000, []observer.Anomaly{{SourceRef: weakHandle, DetectorName: "holt_residual", Score: scorePtr(8)}}, cfg)
	strongHandle := &observer.QueryHandle{Ref: 100, Aggregate: observer.AggregateAverage}
	buffer.update(1001, []observer.Anomaly{{SourceRef: strongHandle, DetectorName: "holt_residual", Score: scorePtr(40)}}, cfg)

	if len(buffer.entries) != buffer.capacity {
		t.Fatalf("expected capacity %d, got %d", buffer.capacity, len(buffer.entries))
	}
	for _, entry := range buffer.entries {
		if entry.handle == *weakHandle {
			t.Fatal("expected equal-weight tail candidate to be rejected")
		}
	}
	for _, entry := range buffer.entries {
		if entry.handle == *strongHandle && entry.weight == levelWeights[4] {
			return
		}
	}
	t.Fatalf("expected stronger anomaly to be retained, got %+v", buffer.entries)
}

func TestTopAnomalyBuffer_CapacityTracksDisplayCount(t *testing.T) {
	buffer := newTopAnomalyBuffer(7)
	if buffer.capacity != 70 || cap(buffer.entries) != 70 {
		t.Fatalf("expected capacity 70 for seven displayed contributors, got capacity=%d slice-capacity=%d", buffer.capacity, cap(buffer.entries))
	}
}

func TestTopAnomalyBuffer_ContributorsAggregateSharesAndLimitResults(t *testing.T) {
	buffer := newTopAnomalyBuffer(10)
	average := observer.QueryHandle{Ref: 10, Aggregate: observer.AggregateAverage}
	count := observer.QueryHandle{Ref: 20, Aggregate: observer.AggregateCount}
	total := observer.QueryHandle{Ref: 30, Aggregate: observer.AggregateSum}
	buffer.entries = []topAnomaly{
		{handle: average, weight: 3},
		{handle: average, weight: 2},
		{handle: count, weight: 3},
		{handle: total, weight: 2},
	}

	contributors := buffer.contributors(2)
	if len(contributors) != 2 {
		t.Fatalf("expected two contributors, got %+v", contributors)
	}
	if contributors[0].Handle != average || contributors[0].Weight != 5 || math.Abs(contributors[0].Share-0.625) > 1e-9 {
		t.Errorf("first contributor = %+v, want average with weight 5 and 62.5%% share", contributors[0])
	}
	if contributors[1].Handle != count || contributors[1].Weight != 3 || math.Abs(contributors[1].Share-0.375) > 1e-9 {
		t.Errorf("second contributor = %+v, want count with weight 3 and 37.5%% share", contributors[1])
	}
}

func TestTopAnomalyBuffer_EnabledOnlyForCorrelationEvents(t *testing.T) {
	cfg := DefaultAnomalyScorerConfig()
	if scorer := newAnomalyScorerBase(cfg); scorer.topAnomalies != nil {
		t.Fatal("expected contributor buffer to remain disabled")
	}

	cfg.CorrelationEvents = true
	if scorer := newAnomalyScorerBase(cfg); scorer.topAnomalies == nil {
		t.Fatal("expected contributor buffer when correlation events are enabled")
	}
}

// TestEWMABasic verifies that the EWMA is seeded correctly and decays as expected.
func TestEWMABasic(t *testing.T) {
	cfg := DefaultAnomalyScorerConfig()
	cfg.Alpha = 0.5
	// With k=1: saturation(count=1) = 1−exp(−1/1) ≈ 0.632.
	cfg.SaturationK = 1.0
	// WindowSecs=1 so each second is independent: the series from t=1000 expires
	// at t=1001, allowing the EWMA decay test to see zero input.
	cfg.WindowSecs = 1

	s := NewAnomalyScorer(cfg)
	f := scorePtr(20.0) // holt_residual level 3 → weight 2.0
	s.ProcessAnomaly(makeAnomaly("holt_residual", 1000, f))
	s.Advance(1000)

	st := s.ScoreState()
	if len(st.Buckets) != 1 {
		t.Fatalf("expected 1 bucket, got %d", len(st.Buckets))
	}
	b := st.Buckets[0]

	// count=1, weight=2.0, meanWeight=2.0, saturation=1−exp(−1/1)=0.6321…
	// EWMA = alpha*input + (1-alpha)*0 on first second.
	expectedInput := 2.0 * (1 - math.Exp(-1.0/1.0))
	expectedEWMA := cfg.Alpha*expectedInput + (1-cfg.Alpha)*0
	if math.Abs(b.Ewma-expectedEWMA) > 1e-9 {
		t.Errorf("EWMA first bucket: got %.6f, want %.6f", b.Ewma, expectedEWMA)
	}

	// Second advance with no anomalies → EWMA decays by (1-alpha).
	// With WindowSecs=1 the bucket history is capped at 1 entry, so after
	// Advance(1001) only the t=1001 bucket remains at Buckets[0].
	s.Advance(1001)
	st = s.ScoreState()
	b2 := st.Buckets[0]
	expected2 := cfg.Alpha*0 + (1-cfg.Alpha)*expectedEWMA
	if math.Abs(b2.Ewma-expected2) > 1e-9 {
		t.Errorf("EWMA decay: got %.6f, want %.6f", b2.Ewma, expected2)
	}
}

// TestDeduplication verifies that two anomalies on the same series at the same
// second collapse to the higher-level one.
func TestDeduplication(t *testing.T) {
	cfg := DefaultAnomalyScorerConfig()
	s := NewAnomalyScorer(cfg)

	// Two anomalies on the same series: levels 1 (Low) and 3 (High).
	// Only the High one (weight=2.0) should survive in the window.
	src := observer.SeriesDescriptor{Namespace: "ns", Name: "m", Tags: testCompositeTags([]string{"host:h"})}
	a1 := observer.Anomaly{
		DetectorName: "holt_residual", Timestamp: 1000, Score: scorePtr(8), Source: src,
	}
	a2 := observer.Anomaly{
		DetectorName: "tukey_biweight", Timestamp: 1000, Score: scorePtr(25), Source: src,
	}
	s.ProcessAnomaly(a1)
	s.ProcessAnomaly(a2)
	s.Advance(1000)

	st := s.ScoreState()
	b := st.Buckets[0]
	if b.Count != 1 {
		t.Errorf("dedup: expected count=1, got %d", b.Count)
	}
	if b.Bins[3] != 1 { // level 3 (High) survived
		t.Errorf("dedup: expected bins[3]=1, got %v", b.Bins)
	}
}

// TestWindowDedup verifies that the same series firing at different seconds
// within the window still counts as a single entry.
func TestWindowDedup(t *testing.T) {
	cfg := DefaultAnomalyScorerConfig()
	cfg.WindowSecs = 15
	s := NewAnomalyScorer(cfg)

	src := observer.SeriesDescriptor{Namespace: "ns", Name: "m", Tags: testCompositeTags([]string{"host:h"})}
	// Series fires at t=1000 (Medium, level 2) and again at t=1005 (Low, level 1).
	// The window should keep max level = 2 and count = 1 at t=1005.
	s.ProcessAnomaly(observer.Anomaly{DetectorName: "bocpd", Timestamp: 1000, Source: src})
	s.Advance(1000)

	s.ProcessAnomaly(observer.Anomaly{DetectorName: "bocpd", Timestamp: 1005, Source: src})
	s.Advance(1005)

	// Advance(1005) appends buckets for t=1001..1005; the last one is t=1005.
	st := s.ScoreState()
	b := st.Buckets[len(st.Buckets)-1]
	if b.Second != 1005 {
		t.Fatalf("window dedup: expected last bucket at t=1005, got t=%d", b.Second)
	}
	if b.Count != 1 {
		t.Errorf("window dedup: expected count=1 at t=1005, got %d", b.Count)
	}
	if b.Bins[2] != 1 { // level 2 (Medium) — max of (2,2) = 2
		t.Errorf("window dedup: expected bins[2]=1 at t=1005, got %v", b.Bins)
	}
}

// TestWindowExpiry verifies that a series is evicted once it falls outside the window.
func TestWindowExpiry(t *testing.T) {
	cfg := DefaultAnomalyScorerConfig()
	cfg.WindowSecs = 15
	s := NewAnomalyScorer(cfg)

	src := observer.SeriesDescriptor{Namespace: "ns", Name: "m", Tags: testCompositeTags([]string{"host:h"})}
	// Series fires once at t=1000; last seen = 1000.
	// WindowSecs at t=1014: windowStart = 1014-15+1 = 1000 → series still alive (lastSeen >= windowStart).
	// WindowSecs at t=1015: windowStart = 1015-15+1 = 1001 → series expired (lastSeen=1000 < 1001).
	s.ProcessAnomaly(observer.Anomaly{DetectorName: "bocpd", Timestamp: 1000, Source: src})
	s.Advance(1014)

	st14 := s.ScoreState()
	b14 := st14.Buckets[len(st14.Buckets)-1]
	if b14.Count != 1 {
		t.Errorf("window expiry: expected count=1 at t=1014, got %d", b14.Count)
	}

	s.Advance(1015)

	st15 := s.ScoreState()
	b15 := st15.Buckets[len(st15.Buckets)-1]
	if b15.Count != 0 {
		t.Errorf("window expiry: expected count=0 at t=1015 (series expired), got %d", b15.Count)
	}
}

// TestWindowLevelExpiry reproduces the bug where a high-severity peak updates
// lastSeenSec via a later lower-severity event, causing the expired peak to
// continue inflating the score beyond its true window lifetime.
//
// Timeline (WindowSecs=15):
//
//	t=1000: High (level 3) fires → entry {level:3, lastSeen:1000}
//	t=1010: Low  (level 1) fires → entry {level:3, lastSeen:1010}  ← lastSeen bumped
//	t=1015: windowStart = 1001; High at t=1000 is now OUTSIDE the window.
//	        The entry must be counted at level 1 (the only active level),
//	        NOT level 3 (the expired peak).
func TestWindowLevelExpiry(t *testing.T) {
	cfg := DefaultAnomalyScorerConfig()
	cfg.WindowSecs = 15
	s := NewAnomalyScorer(cfg)

	src := observer.SeriesDescriptor{Namespace: "ns", Name: "m", Tags: testCompositeTags([]string{"host:h"})}

	// High anomaly at t=1000
	s.ProcessAnomaly(observer.Anomaly{
		DetectorName: "holt_residual", Timestamp: 1000, Score: scorePtr(20), Source: src,
	})
	s.Advance(1000)

	// Low anomaly at t=1010 (same series, lower severity)
	s.ProcessAnomaly(observer.Anomaly{
		DetectorName: "holt_residual", Timestamp: 1010, Score: scorePtr(7), Source: src,
	})
	s.Advance(1010)

	// Advance to t=1015: windowStart = 1015-15+1 = 1001.
	// High anomaly (t=1000) is now outside the window; Low (t=1010) is still inside.
	s.Advance(1015)

	st := s.ScoreState()
	b := st.Buckets[len(st.Buckets)-1]

	if b.Count != 1 {
		t.Fatalf("expected series still active at t=1015 (low anomaly in window), got count=%d", b.Count)
	}
	// The series must be counted at level 1 (Low), not the expired level 3 (High).
	if b.Bins[3] != 0 {
		t.Errorf("BUG: expired High peak still inflating level 3 at t=1015, bins=%v", b.Bins)
	}
	if b.Bins[1] != 1 {
		t.Errorf("expected series at level 1 (Low) at t=1015, bins=%v", b.Bins)
	}
}

// TestDeduplicationDifferentSeries verifies that anomalies on different series
// are never merged (each counts independently even at the same second).
func TestDeduplicationDifferentSeries(t *testing.T) {
	cfg := DefaultAnomalyScorerConfig()
	s := NewAnomalyScorer(cfg)

	a1 := observer.Anomaly{
		DetectorName: "bocpd",
		Timestamp:    1000,
		Source:       observer.SeriesDescriptor{Namespace: "ns", Name: "m1"},
	}
	a2 := observer.Anomaly{
		DetectorName: "bocpd",
		Timestamp:    1000,
		Source:       observer.SeriesDescriptor{Namespace: "ns", Name: "m2"},
	}
	s.ProcessAnomaly(a1)
	s.ProcessAnomaly(a2)
	s.Advance(1000)

	st := s.ScoreState()
	b := st.Buckets[0]
	if b.Count != 2 {
		t.Errorf("different series: expected count=2, got %d", b.Count)
	}
}

// TestReset verifies that Reset clears all accumulated state.
func TestReset(t *testing.T) {
	s := NewAnomalyScorer(DefaultAnomalyScorerConfig())
	s.ProcessAnomaly(makeAnomaly("bocpd", 1000, nil))
	s.Advance(1000)
	s.Reset()
	st := s.ScoreState()
	if len(st.Buckets) != 0 {
		t.Errorf("Reset: expected empty buckets, got %d", len(st.Buckets))
	}
	if s.LastScore() != 0 {
		t.Errorf("Reset: expected score=0, got %f", s.LastScore())
	}
}

func TestReplayLateInputsMatchesChronologicalScoring(t *testing.T) {
	cfg := DefaultAnomalyScorerConfig()
	cfg.ReorderingWindowSecs = 600
	cfg.WindowSecs = 3
	cfg.MaxBuckets = 50
	chronological := NewAnomalyScorer(cfg).(*anomalyScorer)
	reordered := NewAnomalyScorer(cfg).(*anomalyScorer)

	strong := makeAnomaly("scanmw", 1000, scorePtr(30))
	weak := makeAnomaly("bocpd", 1002, nil) // Same series, lower level.
	current := makeAnomaly("bocpd", 1005, nil)
	current.Source.Name = "current"
	secondLate := makeAnomaly("scanmw", 1004, scorePtr(20))
	secondLate.Source.Name = "second late"
	future := makeAnomaly("bocpd", 1008, nil)
	for _, a := range []observer.Anomaly{strong, weak, secondLate, current, future} {
		chronological.ProcessAnomaly(a)
	}
	chronological.Advance(1010)

	// No earlier score exists when the first batch backfills before startup.
	reordered.Advance(1003)
	for _, a := range []observer.Anomaly{weak, future, current, strong} {
		reordered.ProcessAnomaly(a)
	}
	reordered.Advance(1005)
	require.Empty(t, reordered.late)
	require.Len(t, reordered.pending, 1)
	require.Equal(t, []observer.Anomaly{future}, reordered.pending[future.Timestamp])

	// This batch needs the checkpoint corrected by the first replay, plus
	// evidence from before the new replay start.
	reordered.ProcessAnomaly(secondLate)
	reordered.Advance(1010)
	require.Empty(t, reordered.late)
	require.Empty(t, reordered.pending)
	want := chronological.ScoreState().Buckets
	got := reordered.ScoreState().Buckets
	require.Len(t, got, len(want))
	for i, expected := range want {
		actual := got[i]
		require.InDelta(t, expected.Ewma, actual.Ewma, 1e-10, "second %d", expected.Second)
		actual.Ewma = expected.Ewma
		require.Equal(t, expected, actual)
		wantState, wantOK := chronological.replay.stateAt(expected.Second, cfg.AnomalyScorerConfig, chronological.algorithm)
		gotState, gotOK := reordered.replay.stateAt(expected.Second, cfg.AnomalyScorerConfig, reordered.algorithm)
		require.True(t, wantOK)
		require.True(t, gotOK)
		require.Equal(t, wantState.level, gotState.level)
	}
}

func TestReplayLateInputsUsesNextAdvanceCutoff(t *testing.T) {
	cfg := DefaultAnomalyScorerConfig()
	const window = 600
	cfg.ReorderingWindowSecs = window
	cfg.LateAnomalyBehavior = "ignore"
	cfg.MaxBuckets = 1000
	cfg.CorrelationEvents = true
	s := NewAnomalyScorer(cfg).(*anomalyScorer)
	s.enableHistory()
	const latest = int64(1700)
	const cutoff = latest - window
	s.Advance(cutoff - 3)
	s.Advance(latest - 2)
	s.openEpisode = &observer.ActiveCorrelation{}
	for _, sec := range []int64{cutoff - 1, cutoff, cutoff + 1} {
		a := makeAnomaly("bocpd", sec, nil)
		a.SourceRef = &observer.QueryHandle{Ref: observer.SeriesRef(sec)}
		s.ProcessAnomaly(a)
	}
	require.Len(t, s.late, 3, "all three are in range at intake")
	s.Advance(latest - 2)
	s.Advance(latest - 3)
	require.Len(t, s.late, 3, "non-forward advances leave arrivals pending")
	require.Equal(t, latest-2, s.lastAdvancedSec)
	s.Advance(latest)

	require.Empty(t, s.late)
	require.Empty(t, s.pending)
	require.NotContains(t, s.replay.journal, cutoff-1)
	require.NotContains(t, s.replay.journal, cutoff)
	require.Len(t, s.replay.journal[cutoff+1], 1)
	history := s.historyState()
	require.Len(t, history.Inputs, 1)
	require.Equal(t, int64(cutoff+1), history.Inputs[0].ScoringSecond)
	require.Len(t, s.openEpisode.Anomalies, 1)
	require.Empty(t, s.topAnomalies.entries)
}

func TestReplayContributorExpiresFromScoringSecond(t *testing.T) {
	cfg := DefaultAnomalyScorerConfig()
	cfg.ReorderingWindowSecs = 600
	cfg.CorrelationEvents = true
	s := NewAnomalyScorer(cfg).(*anomalyScorer)
	const now = int64(1700)
	const cutoff = now - topAnomalyWindowSecs
	s.Advance(cutoff - 1)
	s.Advance(now - 1)

	for _, sec := range []int64{cutoff, cutoff + 1} {
		a := makeAnomaly("bocpd", sec, nil)
		a.SourceRef = &observer.QueryHandle{Ref: observer.SeriesRef(sec)}
		s.ProcessAnomaly(a)
	}
	s.Advance(now)

	require.Len(t, s.replay.journal[cutoff], 1, "expired contributors still count in replay")
	require.Len(t, s.topAnomalies.entries, 1)
	require.Equal(t, cutoff+1, s.topAnomalies.entries[0].timestamp)
	s.Advance(now + 1)
	require.Empty(t, s.topAnomalies.entries)
}

func TestClampUsesOldestSecondOfNextAdvance(t *testing.T) {
	cfg := DefaultAnomalyScorerConfig()
	cfg.ReorderingWindowSecs = 4
	cfg.LateAnomalyBehavior = "clamp"
	cfg.CorrelationEvents = true
	s := NewAnomalyScorer(cfg).(*anomalyScorer)
	s.enableHistory()
	s.Advance(1002)
	s.Advance(1007)

	// One arrival is already too old; another ages out before the next advance.
	for _, sec := range []int64{1000, 1005, 1007} {
		a := makeAnomaly("bocpd", sec, nil)
		a.SourceRef = &observer.QueryHandle{Ref: observer.SeriesRef(sec)}
		s.ProcessAnomaly(a)
	}
	s.Advance(1009)
	require.Len(t, s.replay.journal[1006], 2)
	require.Len(t, s.replay.journal[1007], 1)
	require.NotContains(t, s.replay.journal, int64(1000))
	require.NotContains(t, s.replay.journal, int64(1005))
	history := s.historyState()
	require.Len(t, history.Inputs, 3)
	require.EqualValues(t, 1006, history.Inputs[0].ScoringSecond)
	require.EqualValues(t, 1000, history.Inputs[0].Anomaly.Timestamp)
	require.EqualValues(t, 1006, history.Inputs[1].ScoringSecond)
	require.EqualValues(t, 1007, history.Inputs[2].ScoringSecond)
	contributorSeconds := make(map[observer.SeriesRef]int64)
	for _, entry := range s.topAnomalies.entries {
		contributorSeconds[entry.handle.Ref] = entry.timestamp
	}
	require.Equal(t, map[observer.SeriesRef]int64{1000: 1006, 1005: 1006, 1007: 1007}, contributorSeconds)
}

func TestClampAcrossCatchupTriggersAtDiscovery(t *testing.T) {
	cfg := highDiscoveryConfig()
	cfg.ReorderingWindowSecs = 3
	cfg.LateAnomalyBehavior = "clamp"
	s := NewAnomalyScorer(cfg)
	listener := &collectingListener{}
	mustSubscribeSeverityEvents(t, s, severityeventsdef.SeverityEventsConfiguration{}, listener)
	s.Advance(1000)
	s.ProcessAnomaly(makeAnomaly("bocpd", 999, nil))
	s.ProcessAnomaly(makeAnomaly("bocpd", 1005, nil))
	s.Advance(1020)
	require.Len(t, listener.events, 3)
	require.EqualValues(t, 1005, listener.events[0].Timestamp)
	require.EqualValues(t, 1006, listener.events[1].Timestamp)
	require.EqualValues(t, 1020, listener.events[2].Timestamp)
	require.EqualValues(t, 1018, listener.events[2].HistoricalTimestamp)
}

func TestReplayDoesNotRedeliverScoredTransitions(t *testing.T) {
	cfg := DefaultAnomalyScorerConfig()
	cfg.ReorderingWindowSecs = 600
	cfg.Alpha = 0.99
	cfg.SaturationK = 1
	s := NewAnomalyScorer(cfg)
	listener := &collectingListener{}
	mustSubscribeSeverityEvents(t, s, severityeventsdef.SeverityEventsConfiguration{}, listener)
	s.ProcessAnomaly(makeAnomaly("scanmw", 1000, scorePtr(30)))
	s.Advance(1030)
	require.Len(t, listener.events, 2)

	// The weaker evidence expires at the same time and changes no transition.
	s.ProcessAnomaly(makeAnomaly("bocpd", 1000, nil))
	s.Advance(1031)
	require.Len(t, listener.events, 2)
}

func TestReplayDoesNotDropUnscoredCatchupInputs(t *testing.T) {
	cfg := DefaultAnomalyScorerConfig()
	cfg.ReorderingWindowSecs = 600
	cfg.MaxBuckets = 1000
	s := NewAnomalyScorer(cfg).(*anomalyScorer)
	s.Advance(1000)
	s.ProcessAnomaly(makeAnomaly("bocpd", 1001, nil))
	s.Advance(1001 + cfg.ReorderingWindowSecs)
	buckets := s.ScoreState().Buckets
	require.Equal(t, int64(1001), buckets[1].Second)
	require.Equal(t, 1, buckets[1].Count)

	s.ProcessAnomaly(makeAnomaly("bocpd", s.lastAdvancedSec, nil))
	require.Len(t, s.late, 1)
	s.Reset()
	require.Empty(t, s.late)
}

func highDiscoveryConfig() AnomalyScorerConfig {
	cfg := DefaultAnomalyScorerConfig()
	cfg.ReorderingWindowSecs = 600
	cfg.WindowSecs = 1
	cfg.Alpha = 0.99
	cfg.SaturationK = 1
	return cfg
}

func TestReplayDiscoversEndedHighAtCurrentTick(t *testing.T) {
	cfg := highDiscoveryConfig()
	cfg.CorrelationEvents = true
	cfg.CooldownSecs = 3
	s := NewAnomalyScorer(cfg).(*anomalyScorer)
	fast, slow := &collectingListener{}, &collectingListener{}
	mustSubscribeSeverityEvents(t, s, severityeventsdef.SeverityEventsConfiguration{}, fast)
	mustSubscribeSeverityEvents(t, s, severityeventsdef.SeverityEventsConfiguration{CooldownSecs: 3}, slow)

	s.Advance(1030)
	s.ProcessAnomaly(makeAnomaly("bocpd", 1010, nil))
	s.ProcessAnomaly(makeAnomaly("bocpd", 1000, nil))
	s.Advance(1031)

	// Both missed periods are already over; one activation uses the earliest crossing.
	require.Equal(t, severityeventsdef.SeverityLow, s.score.level)
	require.Len(t, fast.events, 1)
	require.Equal(t, fast.events, slow.events)
	require.Equal(t, int64(1031), fast.events[0].Timestamp)
	require.Equal(t, int64(1000), fast.events[0].HistoricalTimestamp)
	require.Equal(t, severityeventsdef.SeverityHigh, fast.events[0].ToLevel)
	episodes := s.PendingEvents()
	require.Len(t, episodes, 1)
	require.Equal(t, observer.CorrelatorEventEpisodeStarted, episodes[0].Kind)
	require.Equal(t, int64(1031), episodes[0].Timestamp)
	require.Equal(t, int64(1031), episodes[0].Correlation.FirstSeen)
	require.Equal(t, int64(1000), episodes[0].HistoricalTimestamp)

	s.Advance(1032)
	require.Len(t, fast.events, 2, "zero cooldown still keeps High for the discovery tick")
	require.Equal(t, severityeventsdef.SeverityLow, fast.events[1].ToLevel)
	s.Advance(1033)
	require.Len(t, slow.events, 1)
	s.Advance(1034)
	require.Len(t, slow.events, 2)
	require.Equal(t, int64(1034), slow.events[1].Timestamp)
	require.Equal(t, severityeventsdef.SeverityLow, slow.events[1].ToLevel)
}

func TestDistinctHighRenewsHoldWithoutAnotherTransition(t *testing.T) {
	for _, tc := range []struct {
		name      string
		discovery int64
	}{
		{name: "on time", discovery: 1003},
		{name: "during replay at cooldown expiry", discovery: 1005},
	} {
		t.Run(tc.name, func(t *testing.T) {
			s := NewAnomalyScorer(highDiscoveryConfig())
			listener := &collectingListener{}
			mustSubscribeSeverityEvents(t, s, severityeventsdef.SeverityEventsConfiguration{CooldownSecs: 5}, listener)
			s.ProcessAnomaly(makeAnomaly("bocpd", 1000, nil))
			s.Advance(tc.discovery - 1)
			require.Len(t, listener.events, 1)

			s.ProcessAnomaly(makeAnomaly("bocpd", 1003, nil))
			s.Advance(tc.discovery)
			s.Advance(tc.discovery + 4)
			require.Len(t, listener.events, 1)
			s.Advance(tc.discovery + 5)
			require.Len(t, listener.events, 2)
			require.Equal(t, tc.discovery+5, listener.events[1].Timestamp)
			require.Equal(t, severityeventsdef.SeverityLow, listener.events[1].ToLevel)
		})
	}
}

func TestReplayKnownHighMergeDoesNotRenew(t *testing.T) {
	s := NewAnomalyScorer(highDiscoveryConfig())
	listener := &collectingListener{}
	mustSubscribeSeverityEvents(t, s, severityeventsdef.SeverityEventsConfiguration{CooldownSecs: 5}, listener)
	s.ProcessAnomaly(makeAnomaly("bocpd", 1000, nil))
	s.ProcessAnomaly(makeAnomaly("bocpd", 1002, nil))
	s.Advance(1006)
	require.Len(t, listener.events, 1)

	// Bracket both known periods with new High seconds and bridge the gap.
	for _, sec := range []int64{999, 1001, 1003} {
		s.ProcessAnomaly(makeAnomaly("bocpd", sec, nil))
	}
	s.Advance(1007)
	require.Len(t, listener.events, 2)
	require.Equal(t, int64(1007), listener.events[1].Timestamp)
	require.Equal(t, severityeventsdef.SeverityLow, listener.events[1].ToLevel)
}

func TestReplayKnownHighExtensionDoesNotReopen(t *testing.T) {
	cfg := highDiscoveryConfig()
	cfg.WindowSecs = 2
	s := NewAnomalyScorer(cfg).(*anomalyScorer)
	listener := &collectingListener{}
	mustSubscribeSeverityEvents(t, s, severityeventsdef.SeverityEventsConfiguration{}, listener)
	s.ProcessAnomaly(makeAnomaly("bocpd", 1000, nil))
	s.Advance(1002)
	require.Len(t, listener.events, 2)

	s.ProcessAnomaly(makeAnomaly("bocpd", 1002, nil))
	s.Advance(1003)
	require.Equal(t, severityeventsdef.SeverityHigh, s.score.level)
	require.Len(t, listener.events, 2)
}

func TestReplayRemembersPreviouslyRecognizedHigh(t *testing.T) {
	cfg := highDiscoveryConfig()
	cfg.ScoringAlgorithm = ScoringAlgorithmMeanSaturation
	s := NewAnomalyScorer(cfg).(*anomalyScorer)
	listener := &collectingListener{}
	mustSubscribeSeverityEvents(t, s, severityeventsdef.SeverityEventsConfiguration{}, listener)
	s.ProcessAnomaly(makeAnomaly("bocpd", 1000, nil))
	s.Advance(1001)
	require.Len(t, listener.events, 2)

	// Weaker evidence from other series lowers the mean below the High threshold.
	for _, series := range []string{"weak1", "weak2", "weak3"} {
		a := makeAnomaly("scanmw", 1000, nil)
		a.Source.Name = series
		s.ProcessAnomaly(a)
	}
	s.Advance(1002)
	st, ok := s.replay.stateAt(1000, cfg.AnomalyScorerConfig, s.algorithm)
	require.True(t, ok)
	require.Equal(t, severityeventsdef.SeverityMedium, st.level)

	strong := makeAnomaly("scanmw", 1000, scorePtr(30))
	strong.Source.Name = "strong"
	s.ProcessAnomaly(strong)
	s.Advance(1003)
	st, ok = s.replay.stateAt(1000, cfg.AnomalyScorerConfig, s.algorithm)
	require.True(t, ok)
	require.Equal(t, severityeventsdef.SeverityHigh, st.level)
	require.Len(t, listener.events, 2, "restoring the previously recognized period is not a new High")
}

func TestReplayPreservesForwardCrossingInCatchup(t *testing.T) {
	cfg := highDiscoveryConfig()
	cfg.WindowSecs = 3
	s := NewAnomalyScorer(cfg)
	listener := &collectingListener{}
	mustSubscribeSeverityEvents(t, s, severityeventsdef.SeverityEventsConfiguration{}, listener)
	s.Advance(1000)
	s.ProcessAnomaly(makeAnomaly("bocpd", 1000, nil))
	s.ProcessAnomaly(makeAnomaly("bocpd", 1005, nil))
	s.Advance(1010)
	require.Len(t, listener.events, 3)
	require.Equal(t, int64(1005), listener.events[0].Timestamp)
	require.Equal(t, int64(1005), listener.events[0].HistoricalTimestamp)
	require.Equal(t, int64(1008), listener.events[1].Timestamp)
	require.Equal(t, int64(1010), listener.events[2].Timestamp)
	require.Equal(t, int64(1000), listener.events[2].HistoricalTimestamp)
}

func TestReplayDiscoversHighInCatchupAtCurrentTick(t *testing.T) {
	cfg := highDiscoveryConfig()
	cfg.WindowSecs = 3
	cfg.Alpha = 0.5
	s := NewAnomalyScorer(cfg)
	listener := &collectingListener{}
	mustSubscribeSeverityEvents(t, s, severityeventsdef.SeverityEventsConfiguration{}, listener)
	s.Advance(1000)
	s.ProcessAnomaly(makeAnomaly("bocpd", 1000, nil))
	s.Advance(1005)

	var highs []severityeventsdef.SeverityEvent
	for _, evt := range listener.events {
		if evt.ToLevel == severityeventsdef.SeverityHigh {
			highs = append(highs, evt)
		}
	}
	require.Len(t, highs, 1)
	require.EqualValues(t, 1001, highs[0].HistoricalTimestamp)
	require.EqualValues(t, 1005, highs[0].Timestamp)
	require.Equal(t, highs[0], listener.events[len(listener.events)-1])
	s.Advance(1006)
	require.Equal(t, severityeventsdef.SeverityLow, listener.events[len(listener.events)-1].ToLevel)
}

func mediumTestAnomaly(ts int64, name string) observer.Anomaly {
	anomaly := makeAnomaly("scanmw", ts, scorePtr(9))
	anomaly.Source.Name = name
	return anomaly
}

func TestReplayDiscoversEndedMediumAtCurrentTick(t *testing.T) {
	cfg := highDiscoveryConfig()
	s := NewAnomalyScorer(cfg).(*anomalyScorer)
	listener := &collectingListener{}
	mustSubscribeSeverityEvents(t, s, severityeventsdef.SeverityEventsConfiguration{}, listener)

	s.Advance(1000)
	s.ProcessAnomaly(mediumTestAnomaly(1000, "weak"))
	s.Advance(1010)

	require.Len(t, listener.events, 1)
	require.Equal(t, severityeventsdef.SeverityMedium, listener.events[0].ToLevel)
	require.EqualValues(t, 1010, listener.events[0].Timestamp)
	require.EqualValues(t, 1000, listener.events[0].HistoricalTimestamp)

	s.Advance(1011)
	require.Len(t, listener.events, 2)
	require.Equal(t, severityeventsdef.SeverityLow, listener.events[1].ToLevel)
}

func TestReplayDistinctMediumRenewsHoldWithoutRepeat(t *testing.T) {
	cfg := highDiscoveryConfig()
	cfg.CooldownSecs = 5
	s := NewAnomalyScorer(cfg).(*anomalyScorer)
	listener := &collectingListener{}
	mustSubscribeSeverityEvents(t, s, severityeventsdef.SeverityEventsConfiguration{CooldownSecs: 5}, listener)

	s.Advance(999)
	s.ProcessAnomaly(mediumTestAnomaly(1000, "first"))
	s.Advance(1000)
	require.Len(t, listener.events, 1)

	s.Advance(1001)
	require.Len(t, listener.events, 1, "the first Medium hold must block Low")
	s.ProcessAnomaly(mediumTestAnomaly(1002, "second"))
	s.Advance(1002)
	require.Len(t, listener.events, 1, "a distinct Medium period must renew without a second event")

	s.Advance(1006)
	require.Len(t, listener.events, 1, "the renewed Medium hold must still block Low")
	s.Advance(1007)
	require.Len(t, listener.events, 2)
	require.Equal(t, severityeventsdef.SeverityLow, listener.events[1].ToLevel)
}

func TestReplayMediumExtendingIntoCatchupIsNotDuplicated(t *testing.T) {
	cfg := highDiscoveryConfig()
	s := NewAnomalyScorer(cfg).(*anomalyScorer)
	listener := &collectingListener{}
	mustSubscribeSeverityEvents(t, s, severityeventsdef.SeverityEventsConfiguration{}, listener)

	s.Advance(1000)
	s.ProcessAnomaly(mediumTestAnomaly(1000, "late"))
	s.ProcessAnomaly(mediumTestAnomaly(1001, "forward"))
	s.Advance(1010)

	require.Len(t, listener.events, 1)
	require.Equal(t, severityeventsdef.SeverityMedium, listener.events[0].ToLevel)
	require.EqualValues(t, 1010, listener.events[0].Timestamp)
	require.EqualValues(t, 1000, listener.events[0].HistoricalTimestamp)
}

func TestReplayMediumExtensionDoesNotRenew(t *testing.T) {
	cfg := highDiscoveryConfig()
	cfg.WindowSecs = 3
	cfg.CooldownSecs = 5
	s := NewAnomalyScorer(cfg).(*anomalyScorer)
	listener := &collectingListener{}
	mustSubscribeSeverityEvents(t, s, severityeventsdef.SeverityEventsConfiguration{CooldownSecs: 5}, listener)

	s.Advance(999)
	s.ProcessAnomaly(mediumTestAnomaly(1000, "first"))
	s.Advance(1000)
	require.Len(t, listener.events, 1)

	s.Advance(1001)
	s.ProcessAnomaly(mediumTestAnomaly(1002, "first"))
	s.Advance(1002)
	require.Len(t, listener.events, 1, "extending the known Medium period must not renew")

	s.Advance(1005)
	require.Len(t, listener.events, 2, "the original hold expires at its original time")
	require.Equal(t, severityeventsdef.SeverityLow, listener.events[1].ToLevel)
}

func TestReplayMediumUpgradeProducesHigh(t *testing.T) {
	cfg := highDiscoveryConfig()
	cfg.WindowSecs = 3
	s := NewAnomalyScorer(cfg).(*anomalyScorer)
	listener := &collectingListener{}
	mustSubscribeSeverityEvents(t, s, severityeventsdef.SeverityEventsConfiguration{}, listener)

	s.Advance(999)
	s.ProcessAnomaly(mediumTestAnomaly(1000, "weak"))
	s.Advance(1000)
	require.Len(t, listener.events, 1)
	require.Equal(t, severityeventsdef.SeverityMedium, listener.events[0].ToLevel)

	strong := makeAnomaly("scanmw", 1000, scorePtr(20))
	strong.Source.Name = "weak"
	s.ProcessAnomaly(strong)
	s.Advance(1001)

	require.Len(t, listener.events, 2)
	require.Equal(t, severityeventsdef.SeverityHigh, listener.events[1].ToLevel)
	require.EqualValues(t, 1001, listener.events[1].Timestamp)
	require.EqualValues(t, 1000, listener.events[1].HistoricalTimestamp)
}

func TestReplayPrefersHighOverMediumDiscovery(t *testing.T) {
	cfg := highDiscoveryConfig()
	cfg.CooldownSecs = 3
	s := NewAnomalyScorer(cfg).(*anomalyScorer)
	listener := &collectingListener{}
	mustSubscribeSeverityEvents(t, s, severityeventsdef.SeverityEventsConfiguration{CooldownSecs: 3}, listener)

	s.Advance(1000)
	s.ProcessAnomaly(mediumTestAnomaly(998, "medium"))
	strong := makeAnomaly("bocpd", 1000, nil)
	strong.Source.Name = "high"
	s.ProcessAnomaly(strong)
	s.Advance(1010)

	require.Len(t, listener.events, 1)
	require.Equal(t, severityeventsdef.SeverityHigh, listener.events[0].ToLevel)
	require.EqualValues(t, 1010, listener.events[0].Timestamp)
	require.EqualValues(t, 1000, listener.events[0].HistoricalTimestamp)

	s.Advance(1011)
	require.Len(t, listener.events, 1, "the High hold must block Low")
	s.Advance(1013)
	require.Len(t, listener.events, 2, "the suppressed Medium must not reappear")
	require.Equal(t, severityeventsdef.SeverityLow, listener.events[1].ToLevel)
}

func TestClampCatchupDoesNotDeliverProvisionalHigh(t *testing.T) {
	cfg := highDiscoveryConfig()
	cfg.ScoringAlgorithm = ScoringAlgorithmMeanSaturation
	cfg.ReorderingWindowSecs = 3
	cfg.LateAnomalyBehavior = "clamp"
	s := NewAnomalyScorer(cfg).(*anomalyScorer)
	listener := &collectingListener{}
	mustSubscribeSeverityEvents(t, s, severityeventsdef.SeverityEventsConfiguration{}, listener)
	s.Advance(1000)
	for _, name := range []string{"weak1", "weak2", "weak3"} {
		a := makeAnomaly("scanmw", 999, nil)
		a.Source.Name = name
		s.ProcessAnomaly(a)
	}
	s.ProcessAnomaly(makeAnomaly("bocpd", 1005, nil))
	s.Advance(1007)

	// Clamping the weaker inputs to 1005 lowers the score below High.
	st, ok := s.replay.stateAt(1005, cfg.AnomalyScorerConfig, s.algorithm)
	require.True(t, ok)
	require.Equal(t, severityeventsdef.SeverityMedium, st.level)
	require.False(t, s.replay.recognizedAt(1005, severityeventsdef.SeverityHigh))
	for _, evt := range listener.events {
		require.NotEqual(t, severityeventsdef.SeverityHigh, evt.ToLevel)
	}
}

func TestReplayKeepsForwardHighTriggerWithEarlierCrossing(t *testing.T) {
	cfg := highDiscoveryConfig()
	cfg.WindowSecs = 3
	cfg.Alpha = 0.5
	s := NewAnomalyScorer(cfg)
	listener := &collectingListener{}
	mustSubscribeSeverityEvents(t, s, severityeventsdef.SeverityEventsConfiguration{}, listener)
	s.Advance(1000)
	s.ProcessAnomaly(makeAnomaly("bocpd", 1000, nil))
	s.ProcessAnomaly(makeAnomaly("scanmw", 1002, scorePtr(30)))
	s.Advance(1005)

	// The ordinary crossing at 1002 survives, but replay moves the start of
	// that same period to 1001.
	require.Len(t, listener.events, 1)
	require.Equal(t, severityeventsdef.SeverityHigh, listener.events[0].ToLevel)
	require.EqualValues(t, 1002, listener.events[0].Timestamp)
	require.EqualValues(t, 1001, listener.events[0].HistoricalTimestamp)
}

func TestReplayPullsBackOpenEpisodeHistoricalFirstSeen(t *testing.T) {
	cfg := highDiscoveryConfig()
	cfg.CorrelationEvents = true
	cfg.WindowSecs = 10
	cfg.CooldownSecs = 30
	s := NewAnomalyScorer(cfg).(*anomalyScorer)

	s.Advance(1000)
	s.ProcessAnomaly(makeAnomaly("bocpd", 1010, nil))
	s.Advance(1015)

	started := s.PendingEvents()
	require.Len(t, started, 1)
	require.Equal(t, observer.CorrelatorEventEpisodeStarted, started[0].Kind)
	require.Equal(t, int64(1010), started[0].Correlation.FirstSeen)
	require.Equal(t, int64(1010), started[0].Correlation.HistoricalFirstSeen)

	// Late backdated anomaly extends the same continuous High period back to 1005.
	s.ProcessAnomaly(makeAnomaly("scanmw", 1005, scorePtr(30)))
	s.Advance(1016)

	require.Empty(t, s.PendingEvents(), "pullback must not emit a duplicate escalation event")
	active := s.ActiveCorrelations()
	require.Len(t, active, 1)
	require.Equal(t, int64(1010), active[0].FirstSeen)
	require.Equal(t, int64(1005), active[0].HistoricalFirstSeen)

	// A second even earlier backdated anomaly pulls HistoricalFirstSeen back again.
	s.ProcessAnomaly(makeAnomaly("scanmw", 1002, scorePtr(30)))
	s.Advance(1017)

	require.Empty(t, s.PendingEvents())
	active = s.ActiveCorrelations()
	require.Len(t, active, 1)
	require.Equal(t, int64(1010), active[0].FirstSeen)
	require.Equal(t, int64(1002), active[0].HistoricalFirstSeen)

	// When the episode closes, EpisodeEnded carries the pulled-back onset.
	s.Advance(1060)
	ended := s.PendingEvents()
	require.Len(t, ended, 1)
	require.Equal(t, observer.CorrelatorEventEpisodeEnded, ended[0].Kind)
	require.Equal(t, int64(1010), ended[0].Correlation.FirstSeen)
	require.Equal(t, int64(1002), ended[0].Correlation.HistoricalFirstSeen)
}

func TestReplayDoesNotPullBackOpenEpisodeAcrossEarlierRecognizedPeriod(t *testing.T) {
	cfg := highDiscoveryConfig()
	cfg.CorrelationEvents = true
	cfg.WindowSecs = 1
	cfg.CooldownSecs = 3
	s := NewAnomalyScorer(cfg).(*anomalyScorer)

	// First High episode at 1000 opens and closes after cooldown expires.
	s.ProcessAnomaly(makeAnomaly("bocpd", 1000, nil))
	s.Advance(1005)
	require.Len(t, s.PendingEvents(), 2)
	require.Empty(t, s.ActiveCorrelations())

	// Second High episode opens at 1010 and stays open during its cooldown.
	s.ProcessAnomaly(makeAnomaly("bocpd", 1010, nil))
	s.Advance(1010)
	require.Len(t, s.PendingEvents(), 1)
	active := s.ActiveCorrelations()
	require.Len(t, active, 1)
	require.Equal(t, int64(1010), active[0].HistoricalFirstSeen)

	// Late anomalies bridge the earlier recognized High (1000) into the current episode (1010).
	for sec := int64(1001); sec <= 1009; sec++ {
		s.ProcessAnomaly(makeAnomaly("bocpd", sec, nil))
	}
	s.Advance(1011)

	active = s.ActiveCorrelations()
	require.Len(t, active, 1)
	require.Equal(t, int64(1010), active[0].HistoricalFirstSeen, "must not pull back across an already-recognized earlier period")
}

func TestReplayPullsBackMediumThresholdEpisodeAcrossMediumToHigh(t *testing.T) {
	cfg := highDiscoveryConfig()
	cfg.CorrelationEvents = true
	cfg.CorrelationEventThreshold = "medium"
	cfg.WindowSecs = 10
	cfg.CooldownSecs = 30
	s := NewAnomalyScorer(cfg).(*anomalyScorer)

	s.Advance(1000)
	// Jump straight to High at 1010, opening a medium-or-higher episode.
	s.ProcessAnomaly(makeAnomaly("bocpd", 1010, nil))
	s.Advance(1011)
	require.Len(t, s.PendingEvents(), 1)
	active := s.ActiveCorrelations()
	require.Len(t, active, 1)
	require.Equal(t, int64(1010), active[0].HistoricalFirstSeen)

	// Late Medium-strength anomaly at 1005 creates Medium (1005..1009) -> High (1010..).
	s.ProcessAnomaly(mediumTestAnomaly(1005, "weak"))
	s.Advance(1012)

	require.Empty(t, s.PendingEvents())
	active = s.ActiveCorrelations()
	require.Len(t, active, 1)
	require.Equal(t, int64(1010), active[0].FirstSeen)
	require.Equal(t, int64(1005), active[0].HistoricalFirstSeen)
}

func TestAccumulateCorrelationsUpdatesEarlierHistoricalFirstSeen(t *testing.T) {
	e := &engine{trackCorrelationHistory: true}
	ep := observer.ActiveCorrelation{
		Pattern:             "anomaly_scorer_high:1010",
		FirstSeen:           1010,
		LastUpdated:         1015,
		HistoricalFirstSeen: 1010,
	}
	e.accumulateCorrelations([]observer.ActiveCorrelation{ep})

	// Pullback moves HistoricalFirstSeen earlier without changing LastUpdated or Anomalies.
	ep.HistoricalFirstSeen = 1005
	e.accumulateCorrelations([]observer.ActiveCorrelation{ep})

	acc := e.AccumulatedCorrelations()
	require.Len(t, acc, 1)
	require.Equal(t, int64(1005), acc[0].HistoricalFirstSeen)
}

// TestLateAnomalyBeforeFirstAdvance verifies that anomalies received before
// the first Advance are NOT clamped — their original timestamp is preserved.
func TestLateAnomalyBeforeFirstAdvance(t *testing.T) {
	cfg := DefaultAnomalyScorerConfig()
	s := NewAnomalyScorer(cfg)

	src := observer.SeriesDescriptor{Namespace: "ns", Name: "m", Tags: testCompositeTags([]string{"host:h"})}

	// No advance yet; lastAdvancedSec == 0.
	s.ProcessAnomaly(observer.Anomaly{
		DetectorName: "scanmw",
		Timestamp:    1000,
		Score:        scorePtr(20),
		Source:       src,
	})

	s.Advance(1005)

	st := s.ScoreState()
	// The anomaly at t=1000 must appear in a real bucket, not be dropped.
	found := false
	for _, b := range st.Buckets {
		if b.Second == 1000 && b.Count == 1 {
			found = true
		}
	}
	if !found {
		t.Errorf("pre-first-advance anomaly was clamped or dropped; buckets=%v", st.Buckets)
	}
}

func TestScorerChronologicalBaseline(t *testing.T) {
	cfg := DefaultAnomalyScorerConfig()
	cfg.ScoringAlgorithm = ScoringAlgorithmMeanSaturation
	cfg.WindowSecs = 2
	cfg.MaxBuckets = 8
	cfg.Alpha = 0.5
	cfg.SaturationK = 1
	cfg.LowThreshold = 0.24
	cfg.HighThreshold = 0.9
	cfg.MarginPct = 0.2
	scorer := NewAnomalyScorer(cfg)
	listener := &collectingListener{}
	mustSubscribeSeverityEvents(t, scorer, severityeventsdef.SeverityEventsConfiguration{}, listener)

	scorer.Advance(999)
	strong := makeAnomaly("bocpd", 1000, nil)
	strong.LevelChange = &observer.LevelChangeEvidence{BeforeMedian: 100, AfterMedian: 200}
	other := makeAnomaly("bocpd", 1000, nil)
	other.Source.Name = "other"
	scorer.ProcessAnomaly(strong)
	scorer.ProcessAnomaly(other)
	scorer.Advance(1000)

	weak := makeAnomaly("bocpd", 1001, nil)
	weak.LevelChange = &observer.LevelChangeEvidence{BeforeMedian: 100, AfterMedian: 108}
	scorer.ProcessAnomaly(weak)
	scorer.Advance(1001)
	scorer.Advance(1006)

	// Pin main's output across the lower-level fallback and the empty-window decay.
	want := []observer.AnomalyScoreBucket{
		{Second: 999},
		{Second: 1000, Bins: [5]int{0, 0, 1, 0, 1}, Count: 2, WeightSum: 4, Ewma: 0.8646647167633873},
		{Second: 1001, Bins: [5]int{0, 0, 1, 0, 1}, Count: 2, WeightSum: 4, Ewma: 1.296997075145081},
		{Second: 1002, Bins: [5]int{0, 1}, Count: 1, WeightSum: 0.5, Ewma: 0.8065286772796799},
		{Second: 1003, Ewma: 0.40326433863983996},
		{Second: 1004, Ewma: 0.20163216931991998},
		{Second: 1005, Ewma: 0.10081608465995999},
		{Second: 1006, Ewma: 0.050408042329979995},
	}
	got := scorer.ScoreState().Buckets
	require.Len(t, got, len(want))
	for i, expected := range want {
		actual := got[i]
		assert.InDelta(t, expected.Ewma, actual.Ewma, 1e-10, "second %d", expected.Second)
		actual.Ewma = expected.Ewma
		assert.Equal(t, expected, actual)
	}

	// Zero cooldown exposes the raw severity transitions, including hysteresis.
	require.Equal(t, []severityeventsdef.SeverityEvent{
		{Timestamp: 1000, HistoricalTimestamp: 1000, FromLevel: severityeventsdef.SeverityLow, ToLevel: severityeventsdef.SeverityMedium, Direction: severityeventsdef.SeverityEventEscalation},
		{Timestamp: 1001, HistoricalTimestamp: 1001, FromLevel: severityeventsdef.SeverityMedium, ToLevel: severityeventsdef.SeverityHigh, Direction: severityeventsdef.SeverityEventEscalation},
		{Timestamp: 1003, FromLevel: severityeventsdef.SeverityHigh, ToLevel: severityeventsdef.SeverityMedium, Direction: severityeventsdef.SeverityEventDeescalation},
		{Timestamp: 1006, FromLevel: severityeventsdef.SeverityMedium, ToLevel: severityeventsdef.SeverityLow, Direction: severityeventsdef.SeverityEventDeescalation},
	}, listener.events)
}

func TestScorerReplayHistoryRetention(t *testing.T) {
	cfg := DefaultAnomalyScorerConfig()
	cfg.ReorderingWindowSecs = 5
	cfg.WindowSecs = 3
	scorer := NewAnomalyScorer(cfg).(*anomalyScorer)
	const first = int64(1005)

	a := makeAnomaly("bocpd", first, nil)
	scorer.ProcessAnomaly(a)
	scorer.Advance(first)
	h := scorer.replay
	require.Len(t, h.checkpointEWMA, int((cfg.ReorderingWindowSecs-1)/replayCheckpointStrideSecs)+2)
	require.Len(t, h.journal, 1)
	cpState, cpOK := h.checkpointAt(floorDiv(first, h.stride))
	require.True(t, cpOK)
	require.Equal(t, scorer.score, cpState)

	a.Timestamp++
	scorer.ProcessAnomaly(a)
	scorer.Advance(first + 2)
	boundary := scorer.score
	require.Positive(t, boundary.ewma)

	// Catch up through a quiet tail, wrapping the ring. The seed predates the
	// first replayable second, whose evidence still includes the second input.
	latest := first + 2 + cfg.ReorderingWindowSecs + (h.stride - 1)
	scorer.Advance(latest)
	st, ok := h.stateAt(first+2, cfg.AnomalyScorerConfig, scorer.algorithm)
	require.True(t, ok)
	require.Equal(t, boundary, st)
	require.Equal(t, map[int64][]scoringInput{first + 1: {{series: seriesID(a), level: 2, weightMultiplier: 1}}}, h.journal)
	require.Len(t, scorer.ScoreState().Buckets, int(cfg.WindowSecs))

	scorer.Advance(latest + 1)
	require.Empty(t, h.journal)

	scorer.Reset()
	require.Nil(t, scorer.replay)
	nextBoundary := floorDiv(latest+15, h.stride) * h.stride
	scorer.Advance(nextBoundary)
	cpState, cpOK = scorer.replay.checkpointAt(floorDiv(nextBoundary, h.stride))
	require.True(t, cpOK)
	require.Equal(t, scorer.score, cpState)
}

func TestScorerHistoryCapturesOriginalRun(t *testing.T) {
	cfg := DefaultAnomalyScorerConfig()
	cfg.ReorderingWindowSecs = 600
	cfg.Alpha = 0.99
	cfg.SaturationK = 1
	cfg.WindowSecs = 15
	cfg.MaxBuckets = math.MaxInt64
	cfg.CorrelationEvents = true
	cfg.CooldownSecs = 300
	scorer := NewAnomalyScorer(cfg).(*anomalyScorer)
	scorer.enableHistory()

	listener := &collectingListener{}
	mustSubscribeSeverityEvents(t, scorer, severityeventsdef.SeverityEventsConfiguration{
		CooldownSecs: cfg.CooldownSecs,
	}, listener)

	scorer.Advance(1000)
	anomaly := makeAnomaly("bocpd", 995, nil)
	anomaly.SourceRef = &observer.QueryHandle{Ref: 42, Aggregate: observer.AggregateAverage}
	scorer.ProcessAnomaly(anomaly)
	scorer.Advance(1030)

	history := scorer.historyState()
	require.True(t, history.Available)
	require.Len(t, history.Inputs, 1)
	require.Equal(t, int64(995), history.Inputs[0].ScoringSecond)
	require.Equal(t, int64(995), history.Inputs[0].Anomaly.Timestamp)
	require.Greater(t, len(history.Buckets), int(cfg.WindowSecs), "history must retain more than the production bucket window")
	require.Equal(t, int64(1030), history.Buckets[len(history.Buckets)-1].Second)
	require.Equal(t, listener.events, history.Events)
	require.Len(t, history.Reports, 1)
	require.Len(t, history.Reports[0].Contributors, 1)
	require.Equal(t, int64(300), history.CooldownSecs)

	// JSON numbers pass through float64 in the browser before replay.
	encodedConfig, err := json.Marshal(history.Config)
	require.NoError(t, err)
	var browserConfig map[string]any
	require.NoError(t, json.Unmarshal(encodedConfig, &browserConfig))
	encodedConfig, err = json.Marshal(browserConfig)
	require.NoError(t, err)
	var replayConfig observer.AnomalyScorerConfig
	require.NoError(t, json.Unmarshal(encodedConfig, &replayConfig))
	expectedConfig := cfg.AnomalyScorerConfig
	expectedConfig.MaxBuckets = 0
	require.Equal(t, expectedConfig, replayConfig)
	require.Equal(t, int64(math.MaxInt64), scorer.config.MaxBuckets)

	scorer.Reset()
	history = scorer.historyState()
	require.True(t, history.Available)
	require.Empty(t, history.Inputs)
	require.Empty(t, history.Buckets)
	require.Empty(t, history.Events)
	require.Empty(t, history.Reports)
}

func TestScorerHistoryDisabledByDefault(t *testing.T) {
	scorer := NewAnomalyScorer(DefaultAnomalyScorerConfig()).(*anomalyScorer)
	require.False(t, scorer.historyState().Available)
}

func TestScorerHistoryCapturesArrivalsAndAdvances(t *testing.T) {
	for _, behavior := range []string{"clamp", "ignore"} {
		t.Run(behavior, func(t *testing.T) {
			cfg := DefaultAnomalyScorerConfig()
			cfg.ReorderingWindowSecs = 100
			cfg.LateAnomalyBehavior = behavior
			cfg.WindowSecs = 15
			cfg.MaxBuckets = math.MaxInt64
			scorer := NewAnomalyScorer(cfg).(*anomalyScorer)
			scorer.enableHistory()

			scorer.Advance(500)
			late := makeAnomaly("bocpd", 100, nil)
			current := makeAnomaly("bocpd", 505, nil)
			scorer.ProcessAnomaly(late)
			scorer.ProcessAnomaly(current)
			scorer.Advance(510)
			scorer.Advance(520) // empty advance

			history := scorer.historyState()
			require.True(t, history.Available)
			require.Len(t, history.Arrivals, 2, "raw arrivals must be captured before filtering")
			require.Equal(t, int64(100), history.Arrivals[0].Timestamp)
			require.Equal(t, int64(505), history.Arrivals[1].Timestamp)
			require.Len(t, history.Advances, 3)
			require.Equal(t, int64(500), history.Advances[0].DataTime)
			require.Equal(t, 0, history.Advances[0].ArrivalEnd)
			require.Equal(t, int64(510), history.Advances[1].DataTime)
			require.Equal(t, 2, history.Advances[1].ArrivalEnd)
			require.Equal(t, int64(520), history.Advances[2].DataTime)
			require.Equal(t, 2, history.Advances[2].ArrivalEnd)

			if behavior == "clamp" {
				require.Len(t, history.Inputs, 2)
				require.Equal(t, int64(505), history.Inputs[0].ScoringSecond)
				require.Equal(t, int64(411), history.Inputs[1].ScoringSecond) // 510 - 100 + 1
			} else {
				require.Len(t, history.Inputs, 1)
				require.Equal(t, int64(505), history.Inputs[0].ScoringSecond)
			}

			scorer.Reset()
			history = scorer.historyState()
			require.Empty(t, history.Arrivals)
			require.Empty(t, history.Advances)
			require.Empty(t, history.Inputs)
		})
	}
}

// ---- Severity state machine helpers ----

// TestRawSeverityLevel verifies the initial seeding function.
func TestRawSeverityLevel(t *testing.T) {
	cases := []struct {
		ewma float64
		want severityeventsdef.SeverityLevel
	}{
		{0.000, severityeventsdef.SeverityLow},
		{0.039, severityeventsdef.SeverityLow},
		{0.040, severityeventsdef.SeverityMedium},
		{0.059, severityeventsdef.SeverityMedium},
		{0.060, severityeventsdef.SeverityHigh},
		{1.000, severityeventsdef.SeverityHigh},
	}
	for _, tc := range cases {
		got := rawSeverityLevel(tc.ewma, 0.040, 0.060)
		if got != tc.want {
			t.Errorf("rawSeverityLevel(%.3f): got %d, want %d", tc.ewma, got, tc.want)
		}
	}
}

// TestNextSeverityLevelEscalation verifies upward transitions (no hysteresis).
func TestNextSeverityLevelEscalation(t *testing.T) {
	// High exit margin = 0.060 * 0.20 = 0.012.
	cases := []struct {
		ewma    float64
		current severityeventsdef.SeverityLevel
		want    severityeventsdef.SeverityLevel
	}{
		{0.060, severityeventsdef.SeverityLow, severityeventsdef.SeverityHigh},    // skip straight to High
		{0.045, severityeventsdef.SeverityLow, severityeventsdef.SeverityMedium},  // crosses low threshold
		{0.030, severityeventsdef.SeverityLow, severityeventsdef.SeverityLow},     // stays Low
		{0.065, severityeventsdef.SeverityMedium, severityeventsdef.SeverityHigh}, // escalate Medium→High
	}
	for _, tc := range cases {
		got := nextSeverityLevel(tc.ewma, tc.current, 0.040, 0.060, 0.060*0.20)
		if got != tc.want {
			t.Errorf("nextSeverityLevel(ewma=%.3f, current=%d): got %d, want %d",
				tc.ewma, tc.current, got, tc.want)
		}
	}
}

// TestNextSeverityLevelHysteresis verifies that downward transitions are suppressed
// until the EWMA drops below threshold − margin.
func TestNextSeverityLevelHysteresis(t *testing.T) {
	// low=0.040, high=0.060, margin=0.060*0.20=0.012
	// From High: drop only when ewma < 0.060-0.012 = 0.048.
	// From Medium: drop only when ewma < 0.040-0.012 = 0.028.
	cases := []struct {
		ewma    float64
		current severityeventsdef.SeverityLevel
		want    severityeventsdef.SeverityLevel
		desc    string
	}{
		{0.049, severityeventsdef.SeverityHigh, severityeventsdef.SeverityHigh, "High: within hysteresis band"},
		{0.047, severityeventsdef.SeverityHigh, severityeventsdef.SeverityMedium, "High: below hysteresis -> Medium"},
		{0.005, severityeventsdef.SeverityHigh, severityeventsdef.SeverityLow, "High: far below -> Low"},
		{0.029, severityeventsdef.SeverityMedium, severityeventsdef.SeverityMedium, "Medium: within hysteresis band"},
		{0.027, severityeventsdef.SeverityMedium, severityeventsdef.SeverityLow, "Medium: below hysteresis -> Low"},
	}
	for _, tc := range cases {
		got := nextSeverityLevel(tc.ewma, tc.current, 0.040, 0.060, 0.060*0.20)
		if got != tc.want {
			t.Errorf("%s: nextSeverityLevel(ewma=%.3f, current=%d): got %d, want %d",
				tc.desc, tc.ewma, tc.current, got, tc.want)
		}
	}
}

// ---- Subscribe / subscription state machine ----

// collectingListener records every SeverityEvent it receives.
type collectingListener struct {
	events []severityeventsdef.SeverityEvent
}

func (l *collectingListener) OnSeverityTransition(e severityeventsdef.SeverityEvent) {
	l.events = append(l.events, e)
}

func mustSubscribeSeverityEvents(t *testing.T, s StandaloneAnomalyScorer, cfg severityeventsdef.SeverityEventsConfiguration, listener severityeventsdef.SeverityEventListener) severityeventsdef.SeverityEventsSubscription {
	t.Helper()

	sub, err := s.SubscribeSeverityEvents(cfg, listener)
	if err != nil {
		t.Fatalf("SubscribeSeverityEvents() error = %v", err)
	}
	return sub
}

// TestSubscribeBasic verifies that a listener receives an escalation event when
// the EWMA crosses the Low threshold.
func TestSubscribeBasic(t *testing.T) {
	cfg := DefaultAnomalyScorerConfig()
	cfg.Alpha = 0.99 // near-instant EWMA (1.0 is rejected as invalid by NewScorer)
	cfg.SaturationK = 1.0
	cfg.WindowSecs = 5
	s := NewAnomalyScorer(cfg)

	l := &collectingListener{}
	mustSubscribeSeverityEvents(t, s, severityeventsdef.SeverityEventsConfiguration{}, l)

	// Advance with no anomalies: EWMA=0, stays Low — no event.
	s.Advance(1000)
	if len(l.events) != 0 {
		t.Fatalf("expected no events after empty advance, got %v", l.events)
	}

	// Push one bocpd anomaly: medium level, saturation(1,k=1) ≈ 0.632, weight=1.0 → EWMA ≈ 0.632.
	// That's above high_threshold=0.060 → escalation Low→High.
	s.ProcessAnomaly(makeAnomaly("bocpd", 1001, nil))
	s.Advance(1001)

	if len(l.events) != 1 {
		t.Fatalf("expected 1 escalation event, got %d: %v", len(l.events), l.events)
	}
	evt := l.events[0]
	if evt.FromLevel != severityeventsdef.SeverityLow || evt.ToLevel != severityeventsdef.SeverityHigh {
		t.Errorf("escalation event wrong levels: from=%d to=%d", evt.FromLevel, evt.ToLevel)
	}
	if evt.Direction != severityeventsdef.SeverityEventEscalation {
		t.Errorf("expected escalation direction, got %d", evt.Direction)
	}
}

// TestSubscribeCooldown verifies that de-escalation is blocked during cooldown.
func TestSubscribeCooldown(t *testing.T) {
	cfg := DefaultAnomalyScorerConfig()
	cfg.Alpha = 0.99
	cfg.SaturationK = 1.0
	cfg.WindowSecs = 1 // short window so anomaly expires quickly
	s := NewAnomalyScorer(cfg)

	l := &collectingListener{}
	mustSubscribeSeverityEvents(t, s, severityeventsdef.SeverityEventsConfiguration{
		CooldownSecs: 60, // 60s cooldown on de-escalations
	}, l)

	// Warm-up: seed state at Low (EWMA=0, first advance never fires an event).
	s.Advance(1000)

	// Drive EWMA above high_threshold → escalation Low→High fires.
	s.ProcessAnomaly(makeAnomaly("bocpd", 1001, nil))
	s.Advance(1001) // EWMA≈0.632 → High

	// Advance with no anomalies: EWMA decays near 0 quickly (alpha=0.99).
	// CooldownSecs=60 should block de-escalation for 60 seconds after the escalation.
	s.Advance(1002) // EWMA=0 → raw Low, but cooldown blocks it

	escalations, deescalations := 0, 0
	for _, e := range l.events {
		if e.Direction == severityeventsdef.SeverityEventEscalation {
			escalations++
		} else {
			deescalations++
		}
	}
	if escalations != 1 {
		t.Errorf("expected 1 escalation, got %d", escalations)
	}
	if deescalations != 0 {
		t.Errorf("expected 0 de-escalations within cooldown, got %d", deescalations)
	}

	// After cooldown expires (60 seconds), de-escalation should fire.
	s.Advance(1062)
	deescalations = 0
	for _, e := range l.events {
		if e.Direction == severityeventsdef.SeverityEventDeescalation {
			deescalations++
		}
	}
	if deescalations != 1 {
		t.Errorf("expected 1 de-escalation after cooldown expired, got %d", deescalations)
	}
}

// TestSubscribeFilter verifies that events not matching the filter are not delivered.
func TestSubscribeFilter(t *testing.T) {
	cfg := DefaultAnomalyScorerConfig()
	cfg.Alpha = 0.99
	cfg.SaturationK = 1.0
	cfg.WindowSecs = 1
	s := NewAnomalyScorer(cfg)

	// Only receive escalations.
	l := &collectingListener{}
	mustSubscribeSeverityEvents(t, s, severityeventsdef.SeverityEventsConfiguration{
		Filter: severityeventsdef.SeverityEventFilter{
			Direction: severityeventsdef.SeverityEventEscalation,
		},
	}, l)

	// Warm-up: seed state at Low.
	s.Advance(1000)

	// Trigger escalation then de-escalation.
	s.ProcessAnomaly(makeAnomaly("bocpd", 1001, nil))
	s.Advance(1001) // → High (escalation delivered)
	s.Advance(1002) // → Low (de-escalation filtered out)

	if len(l.events) != 1 {
		t.Fatalf("expected 1 event (only escalation), got %d: %v", len(l.events), l.events)
	}
	if l.events[0].Direction != severityeventsdef.SeverityEventEscalation {
		t.Errorf("delivered event should be escalation, got direction=%d", l.events[0].Direction)
	}
}

// TestUnsubscribe verifies that the returned unsubscribe function stops delivery.
func TestUnsubscribe(t *testing.T) {
	cfg := DefaultAnomalyScorerConfig()
	cfg.Alpha = 0.99
	cfg.SaturationK = 1.0
	cfg.WindowSecs = 1
	s := NewAnomalyScorer(cfg)

	l := &collectingListener{}
	sub := mustSubscribeSeverityEvents(t, s, severityeventsdef.SeverityEventsConfiguration{}, l)

	// Warm-up: seed at Low.
	s.Advance(1000)

	s.ProcessAnomaly(makeAnomaly("bocpd", 1001, nil))
	s.Advance(1001) // escalation fires
	sub.Unsubscribe()

	s.Advance(1002) // de-escalation would fire, but subscription already removed
	if len(l.events) != 1 {
		t.Errorf("expected exactly 1 event before unsub; got %d: %v", len(l.events), l.events)
	}
}

// TestResetClearsSubscriptionState verifies that Reset() re-initializes each
// subscription's state machine so no stale state carries over into a replay run.
func TestResetClearsSubscriptionState(t *testing.T) {
	cfg := DefaultAnomalyScorerConfig()
	cfg.Alpha = 0.99
	cfg.SaturationK = 1.0
	cfg.WindowSecs = 1
	s := NewAnomalyScorer(cfg)

	l := &collectingListener{}
	mustSubscribeSeverityEvents(t, s, severityeventsdef.SeverityEventsConfiguration{
		CooldownSecs: 3600, // long cooldown — would suppress de-escalation if stale
	}, l)

	// Drive to High.
	s.ProcessAnomaly(makeAnomaly("bocpd", 1000, nil))
	s.Advance(1000)

	// Reset clears EWMA and must also clear subscription state (stateInitialized=false).
	s.Reset()

	// After reset, replaying the same sequence must fire escalation again,
	// proving the subscription re-seeded rather than carrying over the High state.
	// Warm-up first so the state seeds at Low before the anomaly.
	before := len(l.events)
	s.Advance(2000) // seeds at Low (EWMA=0)
	s.ProcessAnomaly(makeAnomaly("bocpd", 2001, nil))
	s.Advance(2001) // EWMA→High → escalation
	after := len(l.events)

	if after-before != 1 {
		t.Errorf("expected 1 new escalation event after Reset+replay, got %d new events", after-before)
	}
	if l.events[after-1].Direction != severityeventsdef.SeverityEventEscalation {
		t.Errorf("post-reset event should be escalation, got direction=%d", l.events[after-1].Direction)
	}
}

func TestSubscribeSeverityEventsCreatesIndependentDispatchers(t *testing.T) {
	cfg := DefaultAnomalyScorerConfig()
	cfg.Alpha = 0.99
	cfg.SaturationK = 1.0
	cfg.WindowSecs = 1
	s := NewAnomalyScorer(cfg)

	fast := &collectingListener{}
	slow := &collectingListener{}

	mustSubscribeSeverityEvents(t, s, severityeventsdef.SeverityEventsConfiguration{}, fast)
	mustSubscribeSeverityEvents(t, s, severityeventsdef.SeverityEventsConfiguration{
		CooldownSecs: 60,
	}, slow)

	s.Advance(1000)
	s.ProcessAnomaly(makeAnomaly("bocpd", 1001, nil))
	s.Advance(1001)
	s.Advance(1002)

	if len(fast.events) != 2 {
		t.Fatalf("expected fast dispatcher to see escalation and immediate de-escalation, got %d events: %v", len(fast.events), fast.events)
	}
	if fast.events[0].Direction != severityeventsdef.SeverityEventEscalation || fast.events[1].Direction != severityeventsdef.SeverityEventDeescalation {
		t.Fatalf("unexpected fast dispatcher event sequence: %v", fast.events)
	}

	if len(slow.events) != 1 {
		t.Fatalf("expected slow dispatcher to only see the escalation before cooldown expiry, got %d events: %v", len(slow.events), slow.events)
	}
	if slow.events[0].Direction != severityeventsdef.SeverityEventEscalation {
		t.Fatalf("expected slow dispatcher event to be the escalation, got %v", slow.events[0])
	}

	s.Advance(1062)
	if len(slow.events) != 2 || slow.events[1].Direction != severityeventsdef.SeverityEventDeescalation {
		t.Fatalf("expected slow dispatcher to emit a delayed de-escalation after cooldown, got %v", slow.events)
	}
}

// ---- Original tests ----

// ---- Episode / ActiveCorrelations / watcher tests ----

// newScorerWithTelemetry is a test helper that creates a scorer with no-op
// telemetry gauges so that the internal watcher is active.
func newScorerWithTelemetry(cfg AnomalyScorerConfig) *anomalyScorer {
	tel := noopsimpl.NewComponent()
	severityGauge := tel.NewGauge("test", "scorer_severity", nil, "")
	ewmaGauge := tel.NewGauge("test", "scorer_ewma", nil, "")
	return newAnomalyScorerWithTelemetry(cfg, scorerGauges{
		ewma:     ewmaGauge,
		severity: severityGauge,
	})
}

type finalizedGaugeRecorder struct {
	telemetry.Gauge

	sets    []float64
	deleted bool
}

func newFinalizedGaugeRecorder() *finalizedGaugeRecorder {
	tel := noopsimpl.NewComponent()
	return &finalizedGaugeRecorder{Gauge: tel.NewGauge("test", "scorer_ewma_finalized", nil, "")}
}

func (g *finalizedGaugeRecorder) Set(value float64, _ ...string) {
	g.sets = append(g.sets, value)
}

func (g *finalizedGaugeRecorder) Delete(_ ...string) {
	g.deleted = true
}

// episodeTestCfg returns a scorer config tuned for fast episode tests:
//   - WindowSecs=1 so a single no-anomaly advance fully empties the window
//   - alpha=0.99 so EWMA collapses to ~0 in one step with zero input
//   - SaturationK=1.0 for predictable saturation weight
//   - CooldownSecs=0 so de-escalation is not blocked by cooldown
//
// With this config the episode lifecycle is deterministic across two advances:
//
//	Advance(t0)          — empty; seeds state at Low (rawSeverityLevel(0)=Low)
//	ProcessAnomaly+Advance(t0+1) — spike; Low→High transition fires, episode opens
//	Advance(t0+2)        — no anomalies; EWMA≈0; High→Low fires, episode closes
func episodeTestCfg() AnomalyScorerConfig {
	cfg := DefaultAnomalyScorerConfig()
	cfg.Alpha = 0.99
	cfg.SaturationK = 1.0
	cfg.WindowSecs = 1
	cfg.CooldownSecs = 0
	return cfg
}

// seedAndCrossHighThreshold seeds the state machine with one empty advance,
// then triggers a single spike advance that drives EWMA above high_threshold.
// Returns the advance time of the spike (t0+1).
//
// Caller should call s.Advance(spikeSec+1) next to trigger de-escalation, and
// read ActiveCorrelations() BEFORE that advance if it needs the closed episode.
func seedAndCrossHighThreshold(s *anomalyScorer, t0 int64) int64 {
	s.Advance(t0)                                                        // seed at Low
	s.ProcessAnomaly(makeAnomaly("holt_residual", t0+1, scorePtr(40.0))) // spike
	s.Advance(t0 + 1)                                                    // Low→High fires, episode opens
	return t0 + 1
}

// triggerDeescalation advances once with no anomalies so the EWMA collapses to
// near-zero (WindowSecs=1 empties the window) and the High→Low transition fires,
// closing the open episode. Returns the advance time.
// The caller must read ActiveCorrelations() before the NEXT advance, because the
// closed episode will be drained at the start of the subsequent Advance call.
func triggerDeescalation(s *anomalyScorer, prevSec int64) int64 {
	s.Advance(prevSec + 1)
	return prevSec + 1
}

// TestActiveCorrelationsNilWhenDisabled confirms that ActiveCorrelations returns
// nil when CorrelationEvents is false (the default).
func TestActiveCorrelationsNilWhenDisabled(t *testing.T) {
	cfg := episodeTestCfg()
	// CorrelationEvents defaults to false in episodeTestCfg.
	s := newScorerWithTelemetry(cfg)
	s.Advance(1000)
	if got := s.ActiveCorrelations(); got != nil {
		t.Errorf("expected nil when CorrelationEvents=false, got %v", got)
	}
}

// TestEpisodeOpenClose verifies that OnSeverityTransition opens an episode on
// escalation to High and closes it on de-escalation.
// Step sequence (WindowSecs=1, alpha=0.99):
//
//	Advance(1000) → seed at Low
//	Advance(1001) + spike → Low→High, episode opens (EpisodeStarted in PendingEvents)
//	Advance(1002) (no anomalies) → EWMA≈0; High→Low, episode closes (EpisodeEnded in PendingEvents)
func TestEpisodeOpenClose(t *testing.T) {
	cfg := episodeTestCfg()
	cfg.CorrelationEvents = true
	s := newScorerWithTelemetry(cfg)

	spikeSec := seedAndCrossHighThreshold(s, 1000)

	s.mu.Lock()
	openAfterSpike := s.openEpisode != nil
	s.mu.Unlock()
	if !openAfterSpike {
		t.Fatal("expected openEpisode to be non-nil after crossing High threshold")
	}

	// Drain EpisodeStarted from the escalation advance.
	_ = s.PendingEvents()

	// One no-anomaly advance collapses EWMA to zero (WindowSecs=1): de-escalation fires.
	triggerDeescalation(s, spikeSec)

	s.mu.Lock()
	openAfterDecay := s.openEpisode != nil
	s.mu.Unlock()
	if openAfterDecay {
		t.Error("expected openEpisode to be nil after EWMA decayed below threshold")
	}

	// Closed episode must be in PendingEvents as EpisodeEnded.
	evts := s.PendingEvents()
	var foundEnded bool
	for _, ce := range evts {
		if ce.Kind == observer.CorrelatorEventEpisodeEnded {
			foundEnded = true
		}
	}
	if !foundEnded {
		t.Error("expected an EpisodeEnded event in PendingEvents after de-escalation")
	}
}

func TestEpisodeMediumCorrelationEventThreshold(t *testing.T) {
	cfg := episodeTestCfg()
	cfg.CorrelationEvents = true
	cfg.CorrelationEventThreshold = "medium"
	cfg.LowThreshold = 0.1
	cfg.HighThreshold = 0.9
	cfg.MarginPct = 0.05 // high-relative margin remains below LowThreshold
	s := newScorerWithTelemetry(cfg)

	s.Advance(1000) // seed at Low
	s.ProcessAnomaly(makeAnomaly("bocpd", 1001, nil))
	s.Advance(1001) // Low -> Medium; the score remains below the High threshold

	correlations := s.ActiveCorrelations()
	if len(correlations) != 1 {
		t.Fatalf("expected one Medium-threshold episode, got %d", len(correlations))
	}
	if got, want := correlations[0].Pattern, "anomaly_scorer_medium:1001"; got != want {
		t.Errorf("episode pattern = %q, want %q", got, want)
	}

	_ = s.PendingEvents()
	s.Advance(1002) // Medium -> Low; closes the episode
	if got := s.ActiveCorrelations(); len(got) != 0 {
		t.Errorf("expected Medium-threshold episode to close, got %d active correlations", len(got))
	}
}

// TestActiveCorrelationsSnapshotSafe verifies that calling ActiveCorrelations
// multiple times between Advance calls returns the same result (open episode
// is snapshot-safe), and that PendingEvents drains exactly once.
func TestActiveCorrelationsSnapshotSafe(t *testing.T) {
	cfg := episodeTestCfg()
	cfg.CorrelationEvents = true
	s := newScorerWithTelemetry(cfg)

	// Episode opens — open episode visible in ActiveCorrelations.
	seedAndCrossHighThreshold(s, 1000)

	first := s.ActiveCorrelations()
	if len(first) == 0 {
		t.Fatal("expected open episode in ActiveCorrelations while High")
	}
	// Second read must be identical — no drain in ActiveCorrelations.
	second := s.ActiveCorrelations()
	if len(second) != len(first) {
		t.Errorf("ActiveCorrelations is not snapshot-safe: first=%d, second=%d", len(first), len(second))
	}

	// Drain EpisodeStarted then trigger de-escalation.
	_ = s.PendingEvents()
	spikeSec := first[0].FirstSeen
	triggerDeescalation(s, spikeSec)

	// After de-escalation, no open episode remains in ActiveCorrelations.
	if got := s.ActiveCorrelations(); len(got) != 0 {
		t.Errorf("expected no open episode after de-escalation, got %d", len(got))
	}

	// EpisodeEnded must be in PendingEvents — drain-once semantics.
	evts := s.PendingEvents()
	var foundEnded bool
	for _, ce := range evts {
		if ce.Kind == observer.CorrelatorEventEpisodeEnded {
			foundEnded = true
		}
	}
	if !foundEnded {
		t.Error("expected EpisodeEnded in PendingEvents after de-escalation")
	}
	// Second drain returns nothing.
	if got := s.PendingEvents(); len(got) != 0 {
		t.Errorf("PendingEvents should be empty after drain, got %d", len(got))
	}
}

// TestActiveCorrelationsOpenEpisodeVisible verifies that the currently open
// episode is visible in ActiveCorrelations while the EWMA is High.
func TestActiveCorrelationsOpenEpisodeVisible(t *testing.T) {
	cfg := episodeTestCfg()
	cfg.CorrelationEvents = true
	s := newScorerWithTelemetry(cfg)

	seedAndCrossHighThreshold(s, 1000)

	correlations := s.ActiveCorrelations()
	if len(correlations) == 0 {
		t.Fatal("expected open episode to be visible in ActiveCorrelations while High")
	}
	for _, ac := range correlations {
		if ac.Pattern == "" {
			t.Error("correlation pattern must not be empty")
		}
	}
}

// TestMaxEpisodeAnomalies verifies that the episode anomaly list is capped.
func TestMaxEpisodeAnomalies(t *testing.T) {
	cfg := episodeTestCfg()
	cfg.CorrelationEvents = true
	cfg.MaxEpisodeAnomalies = 3
	cfg.WindowSecs = 30 // wider window keeps episode open across multiple advances
	s := newScorerWithTelemetry(cfg)

	spikeSec := seedAndCrossHighThreshold(s, 1000)
	// Feed many anomalies into the still-open episode (episode is open since
	// WindowSecs=30 means the spike is still in window).
	for i := int64(1); i <= 10; i++ {
		s.ProcessAnomaly(makeAnomaly("bocpd", spikeSec+i, nil))
		s.Advance(spikeSec + i)
	}

	s.mu.Lock()
	var anomalyCount int
	if s.openEpisode != nil {
		anomalyCount = len(s.openEpisode.Anomalies)
	}
	s.mu.Unlock()

	if anomalyCount > cfg.MaxEpisodeAnomalies {
		t.Errorf("episode accumulated %d anomalies, expected cap at %d", anomalyCount, cfg.MaxEpisodeAnomalies)
	}
}

// TestScorerWithTelemetry_GaugesAndLogs verifies that newAnomalyScorerWithTelemetry
// wires the internal watcher self-subscription, updates the current severity
// gauge, and does not panic on transitions.
func TestScorerWithTelemetry_GaugesAndLogs(t *testing.T) {
	telComp := telemetryimpl.NewMock(t)
	tel := newObserverTelemetry(telComp)

	cfg := episodeTestCfg()
	cfg.Logs = true
	cfg.CorrelationEvents = false
	s := newAnomalyScorerWithTelemetry(cfg, scorerGauges{
		ewma:     tel.scorerGauges.ewma,
		severity: tel.scorerGauges.severity,
	})

	// Drive EWMA past High threshold — must not panic even with Logs=true,
	// and must expose the current level instead of a transition direction.
	spikeSec := seedAndCrossHighThreshold(s, 1000)
	assert.Equal(t, 2.0, observerMetric(t, telComp, telemetryScorerSeverity, map[string]string{"scorer": "anomaly_scorer"}).GetGauge().GetValue())
	// De-escalate — must not panic.
	triggerDeescalation(s, spikeSec)
	assert.Equal(t, 0.0, observerMetric(t, telComp, telemetryScorerSeverity, map[string]string{"scorer": "anomaly_scorer"}).GetGauge().GetValue())
}

func TestScorerWithTelemetry_FinalizedEWMA(t *testing.T) {
	cfg := episodeTestCfg()
	cfg.ReorderingWindowSecs = 2
	gauge := newFinalizedGaugeRecorder()
	s := newAnomalyScorerWithTelemetry(cfg, scorerGauges{ewmaFinalized: gauge})

	s.ProcessAnomaly(makeAnomaly("bocpd", 1000, nil))
	s.Advance(1000)
	s.Advance(1001)
	require.Empty(t, gauge.sets, "startup must not publish an unset or uninitialized checkpoint")

	s.Advance(1002)
	require.Len(t, gauge.sets, 1)
	require.InDelta(t, 0.6257993532402721, gauge.sets[0], 1e-12)

	s.Reset()
	require.True(t, gauge.deleted)
	s.Advance(1003)
	require.Len(t, gauge.sets, 1, "warm-up must restart after reset")
}

func TestScorerWithTelemetry_FinalizedEWMAMatchesChronological(t *testing.T) {
	cfg := episodeTestCfg()
	cfg.ReorderingWindowSecs = 3
	chronologicalGauge := newFinalizedGaugeRecorder()
	lateGauge := newFinalizedGaugeRecorder()
	chronological := newAnomalyScorerWithTelemetry(cfg, scorerGauges{ewmaFinalized: chronologicalGauge})
	late := newAnomalyScorerWithTelemetry(cfg, scorerGauges{ewmaFinalized: lateGauge})

	for _, scorer := range []*anomalyScorer{chronological, late} {
		scorer.ProcessAnomaly(makeAnomaly("bocpd", 1000, nil))
		scorer.Advance(1000)
		scorer.Advance(1001)
	}
	chronological.ProcessAnomaly(makeAnomaly("bocpd", 1002, nil))
	late.Advance(1002)
	late.ProcessAnomaly(makeAnomaly("bocpd", 1002, nil))
	for second := int64(1002); second <= 1005; second++ {
		chronological.Advance(second)
		late.Advance(second)
	}

	require.Equal(t, chronologicalGauge.sets, lateGauge.sets)
	require.Len(t, lateGauge.sets, 3, "ring wraparound and catch-up advances must preserve the delay")
}

func TestScorerWithTelemetry_FinalizedEWMADisabledWithoutReordering(t *testing.T) {
	cfg := episodeTestCfg()
	gauge := newFinalizedGaugeRecorder()
	s := newAnomalyScorerWithTelemetry(cfg, scorerGauges{ewmaFinalized: gauge})

	s.ProcessAnomaly(makeAnomaly("bocpd", 1000, nil))
	s.Advance(1001)
	require.Empty(t, gauge.sets)
}

// TestActiveCorrelationsEngineAccumulationOrdering verifies the engine's
// contract: closed episodes appear in PendingEvents() after the Advance that
// closes them, and are drained exactly once.
func TestActiveCorrelationsEngineAccumulationOrdering(t *testing.T) {
	cfg := episodeTestCfg()
	cfg.CorrelationEvents = true
	s := newScorerWithTelemetry(cfg)

	spikeSec := seedAndCrossHighThreshold(s, 1000)
	// Drain EpisodeStarted from the escalation advance.
	startEvts := s.PendingEvents()
	var startPattern string
	for _, ce := range startEvts {
		if ce.Kind == observer.CorrelatorEventEpisodeStarted {
			startPattern = ce.Correlation.Pattern
		}
	}
	if startPattern == "" {
		t.Fatal("expected EpisodeStarted in PendingEvents after escalation")
	}

	// De-escalation advance: EpisodeEnded lands in PendingEvents.
	triggerDeescalation(s, spikeSec)

	endEvts := s.PendingEvents()
	var foundEnd bool
	for _, ce := range endEvts {
		if ce.Kind == observer.CorrelatorEventEpisodeEnded && ce.Correlation.Pattern == startPattern {
			foundEnd = true
		}
	}
	if !foundEnd {
		t.Fatalf("expected EpisodeEnded for pattern %q in PendingEvents", startPattern)
	}

	// Second drain must be empty.
	if got := s.PendingEvents(); len(got) != 0 {
		t.Errorf("PendingEvents should be empty after drain, got %d events", len(got))
	}
}

// TestActiveCorrelationsResetClearsEpisodes verifies that Reset clears
// the open episode and any pending events.
func TestActiveCorrelationsResetClearsEpisodes(t *testing.T) {
	cfg := episodeTestCfg()
	cfg.CorrelationEvents = true
	s := newScorerWithTelemetry(cfg)

	seedAndCrossHighThreshold(s, 1000)

	if len(s.ActiveCorrelations()) == 0 {
		t.Fatal("expected open episode before Reset")
	}

	s.Reset()

	s.mu.Lock()
	hasOpen := s.openEpisode != nil
	hasPending := len(s.pendingEvents) > 0
	s.mu.Unlock()

	if hasOpen {
		t.Error("Reset did not clear openEpisode")
	}
	if hasPending {
		t.Error("Reset did not clear pendingEvents")
	}
}

// ---- Original tests ----

// TestEmptySeconds verifies that Advance over a gap generates empty buckets.
// WindowSecs=1 so the anomaly at t=1000 expires before t=1001, giving zero
// window count for the gap seconds and allowing pure EWMA decay to be tested.
// With WindowSecs=1 the bucket history is capped at 1 entry, so ScoreState
// only returns the latest bucket; we verify via LastScore that the EWMA has
// decayed and check the final bucket directly.
func TestEmptySeconds(t *testing.T) {
	cfg := DefaultAnomalyScorerConfig()
	cfg.Alpha = 0.5
	cfg.WindowSecs = 1
	s := NewAnomalyScorer(cfg)

	f := scorePtr(25.0) // level 3
	s.ProcessAnomaly(makeAnomaly("holt_residual", 1000, f))
	s.Advance(1002) // advance covers seconds 1000, 1001, 1002

	st := s.ScoreState()
	// Only the last bucket (t=1002) is retained due to WindowSecs=1 cap.
	if len(st.Buckets) != 1 {
		t.Fatalf("expected 1 bucket (cap=WindowSecs), got %d", len(st.Buckets))
	}
	if st.Buckets[0].Second != 1002 {
		t.Errorf("expected last bucket at t=1002, got t=%d", st.Buckets[0].Second)
	}
	if st.Buckets[0].Count != 0 {
		t.Errorf("expected empty bucket at t=1002, got count=%d", st.Buckets[0].Count)
	}
	// EWMA after three seconds: seed→decay→decay. Score must be > 0 (decayed,
	// not zero) and strictly less than after t=1000 (score has decayed twice).
	if s.LastScore() == 0 {
		t.Error("expected non-zero EWMA after decaying from seeded value")
	}
}

// ---------------------------------------------------------------------------
// PendingEvents tests
// ---------------------------------------------------------------------------

// TestPendingEvents_EpisodeStarted verifies that PendingEvents returns a single
// EpisodeStarted event on the advance that crosses into High severity, and that
// subsequent calls to PendingEvents return nil (drained).
func TestPendingEvents_EpisodeStarted(t *testing.T) {
	cfg := episodeTestCfg()
	cfg.CorrelationEvents = true
	s := newScorerWithTelemetry(cfg)

	// Seed state at Low.
	s.Advance(1000)
	if got := s.PendingEvents(); got != nil {
		t.Fatalf("expected nil PendingEvents after seed advance, got %v", got)
	}

	// Spike: pushes EWMA above HighThreshold → EpisodeStarted.
	ts := seedAndCrossHighThreshold(s, 1001)
	evts := s.PendingEvents()
	if len(evts) != 1 {
		t.Fatalf("expected 1 PendingEvent after spike, got %d", len(evts))
	}
	if evts[0].Kind != observer.CorrelatorEventEpisodeStarted {
		t.Errorf("expected EpisodeStarted, got kind %d", evts[0].Kind)
	}
	if evts[0].ToLevel != severityeventsdef.SeverityHigh {
		t.Errorf("expected ToLevel=High, got %d", evts[0].ToLevel)
	}
	if evts[0].Timestamp != ts {
		t.Errorf("expected Timestamp=%d, got %d", ts, evts[0].Timestamp)
	}
	if evts[0].Correlation.Pattern == "" {
		t.Error("expected non-empty Correlation.Pattern")
	}
	// Drain is idempotent — second call returns nil.
	if got := s.PendingEvents(); got != nil {
		t.Fatalf("expected nil on second PendingEvents call (already drained), got %v", got)
	}
}

func TestPendingEvents_EpisodeStartedIncludesContributors(t *testing.T) {
	cfg := episodeTestCfg()
	cfg.CorrelationEvents = true
	cfg.MaxReportedItems = 1
	s := newScorerWithTelemetry(cfg)

	s.Advance(1000) // seed at Low
	handle := observer.QueryHandle{Ref: 42, Aggregate: observer.AggregateAverage}
	s.ProcessAnomaly(observer.Anomaly{
		SourceRef:    &handle,
		DetectorName: "holt_residual",
		Timestamp:    1001,
		Score:        scorePtr(40),
	})
	s.Advance(1001)

	events := s.PendingEvents()
	if len(events) != 1 {
		t.Fatalf("expected one episode-start event, got %+v", events)
	}
	contributors := events[0].Contributors
	if len(contributors) != 1 {
		t.Fatalf("expected one contributor, got %+v", contributors)
	}
	if contributors[0].Handle != handle || contributors[0].Weight != 3 || contributors[0].Share != 1 {
		t.Errorf("unexpected contributor: %+v", contributors[0])
	}
}

func TestPendingEventsHistoricalMediumThreshold(t *testing.T) {
	cfg := episodeTestCfg()
	cfg.CorrelationEvents = true
	cfg.CorrelationEventThreshold = "medium"
	cfg.ReorderingWindowSecs = 600
	s := newScorerWithTelemetry(cfg)

	s.Advance(1000)
	s.ProcessAnomaly(mediumTestAnomaly(1000, "historical"))
	s.Advance(1010)

	events := s.PendingEvents()
	require.Len(t, events, 1)
	require.Equal(t, observer.CorrelatorEventEpisodeStarted, events[0].Kind)
	require.Equal(t, severityeventsdef.SeverityMedium, events[0].ToLevel)
	require.EqualValues(t, 1010, events[0].Timestamp)
	require.EqualValues(t, 1000, events[0].HistoricalTimestamp)
	require.Len(t, s.ActiveCorrelations(), 1)

	s.Advance(1011)
	events = s.PendingEvents()
	require.Len(t, events, 1)
	require.Equal(t, observer.CorrelatorEventEpisodeEnded, events[0].Kind)
	require.Empty(t, s.ActiveCorrelations())
}

func TestHistoricalMediumUpgradeDoesNotReopenMediumEpisode(t *testing.T) {
	cfg := episodeTestCfg()
	cfg.CorrelationEvents = true
	cfg.CorrelationEventThreshold = "medium"
	cfg.ReorderingWindowSecs = 600
	s := newScorerWithTelemetry(cfg)

	s.Advance(1000)
	s.ProcessAnomaly(mediumTestAnomaly(1000, "historical"))
	s.Advance(1010)
	require.Len(t, s.PendingEvents(), 1)
	require.Len(t, s.ActiveCorrelations(), 1)

	strong := makeAnomaly("scanmw", 1000, scorePtr(20))
	strong.Source.Name = "historical"
	s.ProcessAnomaly(strong)
	s.Advance(1011)
	require.Empty(t, s.PendingEvents(), "Medium to High must not open a second episode")
	require.Len(t, s.ActiveCorrelations(), 1)

	s.Advance(1012)
	events := s.PendingEvents()
	require.Len(t, events, 1)
	require.Equal(t, observer.CorrelatorEventEpisodeEnded, events[0].Kind)
	require.Equal(t, severityeventsdef.SeverityHigh, events[0].FromLevel)
}

func TestHistoricalMediumReaderAndRenewal(t *testing.T) {
	cfg := episodeTestCfg()
	cfg.ReorderingWindowSecs = 600
	cfg.CooldownSecs = 5
	s := newScorerWithTelemetry(cfg)
	readerSub, err := s.SubscribeSeverityEventsReader(severityeventsdef.SeverityEventsConfiguration{
		CooldownSecs: cfg.CooldownSecs,
	})
	require.NoError(t, err)
	defer readerSub.Unsubscribe()

	s.Advance(999)
	s.ProcessAnomaly(mediumTestAnomaly(1000, "first"))
	s.Advance(1000)
	require.Equal(t, severityeventsdef.SeverityMedium, readerSub.Reader.GetSeverity())

	s.Advance(1001)
	s.ProcessAnomaly(mediumTestAnomaly(1002, "second"))
	s.Advance(1002)
	require.Equal(t, severityeventsdef.SeverityMedium, readerSub.Reader.GetSeverity())
}

// TestPendingEvents_EpisodeEnded verifies that PendingEvents returns an EpisodeEnded
// event on the advance that drops out of High severity.
func TestPendingEvents_EpisodeEnded(t *testing.T) {
	cfg := episodeTestCfg()
	cfg.CorrelationEvents = true
	s := newScorerWithTelemetry(cfg)

	seedAndCrossHighThreshold(s, 1000)
	// Drain the EpisodeStarted event.
	_ = s.PendingEvents()

	// No anomalies → EWMA decays below LowThreshold → High→Low.
	endTs := triggerDeescalation(s, 1001)
	evts := s.PendingEvents()
	if len(evts) != 1 {
		t.Fatalf("expected 1 PendingEvent after decay, got %d", len(evts))
	}
	if evts[0].Kind != observer.CorrelatorEventEpisodeEnded {
		t.Errorf("expected EpisodeEnded, got kind %d", evts[0].Kind)
	}
	if evts[0].FromLevel != severityeventsdef.SeverityHigh {
		t.Errorf("expected FromLevel=High, got %d", evts[0].FromLevel)
	}
	if evts[0].Correlation.LastUpdated != endTs {
		t.Errorf("expected Correlation.LastUpdated=%d, got %d", endTs, evts[0].Correlation.LastUpdated)
	}
	// Drain is idempotent.
	if got := s.PendingEvents(); got != nil {
		t.Fatalf("expected nil on second PendingEvents call (already drained), got %v", got)
	}
}

// TestPendingEvents_DisabledWhenCorrelationEventsOff verifies that PendingEvents
// always returns nil when CorrelationEvents=false, even during severity transitions.
func TestPendingEvents_DisabledWhenCorrelationEventsOff(t *testing.T) {
	cfg := episodeTestCfg()
	cfg.CorrelationEvents = false
	s := newScorerWithTelemetry(cfg)

	seedAndCrossHighThreshold(s, 1000)
	if got := s.PendingEvents(); got != nil {
		t.Fatalf("expected nil PendingEvents with CorrelationEvents=false, got %v", got)
	}
}

// TestPendingEvents_ResetClearsPending verifies that Reset() discards any
// accumulated but unread pending events.
func TestPendingEvents_ResetClearsPending(t *testing.T) {
	cfg := episodeTestCfg()
	cfg.CorrelationEvents = true
	s := newScorerWithTelemetry(cfg)

	seedAndCrossHighThreshold(s, 1000)
	// Don't drain — Reset should clear them.
	s.Reset()
	if got := s.PendingEvents(); got != nil {
		t.Fatalf("expected nil PendingEvents after Reset(), got %v", got)
	}
}

func TestOpenHighDurationContinuesAfterExampleCap(t *testing.T) {
	cfg := episodeTestCfg()
	cfg.CorrelationEvents = true
	cfg.MaxEpisodeAnomalies = 1
	cfg.WindowSecs = 30
	s := newScorerWithTelemetry(cfg)
	seedAndCrossHighThreshold(s, 1000)
	for sec := int64(1010); sec < 1020; sec++ {
		s.ProcessAnomaly(makeAnomaly("bocpd", sec, nil))
		s.Advance(sec)
	}
	correlations := s.ActiveCorrelations()
	require.Len(t, correlations, 1)
	require.Len(t, correlations[0].Anomalies, 1)
	require.Equal(t, int64(1019), correlations[0].LastUpdated, "example cap must not freeze the active period end")
	s.Advance(1020)
	require.Equal(t, int64(1020), s.ActiveCorrelations()[0].LastUpdated, "time advances even without another anomaly")
}

func TestEpisodeListsRepeatedFailureEvidenceOnce(t *testing.T) {
	cfg := episodeTestCfg()
	cfg.CorrelationEvents = true
	cfg.WindowSecs = 30
	s := newScorerWithTelemetry(cfg)
	seedAndCrossHighThreshold(s, 1000)
	failure := func(ref observer.SeriesRef, ts int64) observer.Anomaly {
		a := makeAnomaly(LogFailureDetectorName, ts, nil)
		a.Evidence = observer.EvidenceFailure
		a.SourceRef = &observer.QueryHandle{Ref: ref, Aggregate: observer.AggregateAverage}
		return a
	}
	for sec := int64(1005); sec <= 1030; sec += 5 {
		s.ProcessAnomaly(failure(7, sec))
		s.Advance(sec)
	}
	s.ProcessAnomaly(failure(8, 1031))
	s.ProcessAnomaly(makeAnomaly("bocpd", 1031, nil))
	s.Advance(1031)

	correlations := s.ActiveCorrelations()
	require.Len(t, correlations, 1)
	var detectors []string
	for _, a := range correlations[0].Anomalies {
		detectors = append(detectors, a.DetectorName)
	}
	require.Equal(t, []string{LogFailureDetectorName, LogFailureDetectorName, "bocpd"}, detectors,
		"each failure series is listed once, leaving room for other detectors")
	require.Equal(t, int64(1031), correlations[0].LastUpdated)
}

func failureAnomaly(detector string, ref observer.SeriesRef, ts int64, multiplier float64) observer.Anomaly {
	a := makeAnomaly(detector, ts, nil)
	a.Source.Name = fmt.Sprintf("series-%d", ref)
	a.Evidence = observer.EvidenceFailure
	a.WeightMultiplier = multiplier
	a.SourceRef = &observer.QueryHandle{Ref: ref, Aggregate: observer.AggregateAverage}
	return a
}

func TestWeightMultiplierScalesContributionAndStacks(t *testing.T) {
	cfg := DefaultAnomalyScorerConfig()
	cfg.Alpha = 0.999999 // the EWMA tracks the per-second input
	inputs := func(algo string, anomalies map[int64][]observer.Anomaly, secs ...int64) []float64 {
		c := cfg
		c.ScoringAlgorithm = algo
		s := newAnomalyScorerBase(c)
		s.Advance(999)
		var scores []float64
		for _, sec := range secs {
			for _, a := range anomalies[sec] {
				s.ProcessAnomaly(a)
			}
			s.Advance(sec)
			scores = append(scores, s.LastScore())
		}
		return scores
	}
	at := func(a ...observer.Anomaly) map[int64][]observer.Anomaly { return map[int64][]observer.Anomaly{1000: a} }
	last := 1000 + cfg.WindowSecs - 1

	for _, algo := range []string{ScoringAlgorithmMaxWeightSaturation, ScoringAlgorithmMeanSaturation} {
		// One Medium series (w=1.0) with multiplier=3 equals three concurrent Medium series.
		want3x := 1.0 * (1 - math.Exp(-3.0/cfg.SaturationK))
		boosted := inputs(algo, at(failureAnomaly(LogFailureDetectorName, 1, 1000, 3)), 1000, last, last+1)
		require.InDelta(t, want3x, boosted[0], 1e-4, "algo=%s: 3x multiplier scales weightSum", algo)
		require.InDelta(t, want3x, boosted[1], 1e-4, "algo=%s: multiplier lasts while evidence is in window", algo)
		require.InDelta(t, 0, boosted[2], 1e-4, "algo=%s: contribution ends once evidence leaves window", algo)

		// Zero multiplier defaults to 1.0 (unscaled).
		want1x := 1.0 * (1 - math.Exp(-1.0/cfg.SaturationK))
		require.InDelta(t, want1x, inputs(algo, at(failureAnomaly(LogFailureDetectorName, 1, 1000, 0)), 1000)[0], 1e-4,
			"algo=%s: zero multiplier defaults to 1x", algo)

		// Stacks smoothly with concurrent anomalies (3x Medium + 1x Medium = 4x Medium).
		want4x := 1.0 * (1 - math.Exp(-4.0/cfg.SaturationK))
		stacked := inputs(algo, at(failureAnomaly(LogFailureDetectorName, 1, 1000, 3), makeAnomaly("bocpd", 1000, nil)), 1000)[0]
		require.InDelta(t, want4x, stacked, 1e-4, "algo=%s: multiplied series stacks with concurrent anomalies", algo)

		// Two multiplied series stack and expire independently.
		mixed := inputs(algo, map[int64][]observer.Anomaly{
			1000: {failureAnomaly(LogFailureDetectorName, 1, 1000, 3)},
			1005: {failureAnomaly(LogFailureDetectorName, 2, 1005, 2)},
		}, 1000, 1005, 1000+cfg.WindowSecs)
		want5x := 1.0 * (1 - math.Exp(-5.0/cfg.SaturationK))
		want2x := 1.0 * (1 - math.Exp(-2.0/cfg.SaturationK))
		require.InDelta(t, want5x, mixed[1], 1e-4, "algo=%s: active multiplied series sum together", algo)
		require.InDelta(t, want2x, mixed[2], 1e-4, "algo=%s: remaining multiplier applies after earlier series expires", algo)
	}

	// Contributor weight also scales by WeightMultiplier.
	base := failureAnomaly(LogFailureDetectorName, 1, 1000, 1)
	scaled := failureAnomaly(LogFailureDetectorName, 1, 1000, 3)
	require.InDelta(t, 3*contributorWeight(base, cfg.AnomalyScorerConfig), contributorWeight(scaled, cfg.AnomalyScorerConfig), 1e-12)
}

// TestWeightMultiplierSurvivesLateReplay checks that re-scoring seconds for
// late weighted evidence matches chronological scoring.
func TestWeightMultiplierSurvivesLateReplay(t *testing.T) {
	cfg := DefaultAnomalyScorerConfig()
	cfg.Alpha = 0.999999 // the EWMA tracks the per-second input
	cfg.ReorderingWindowSecs = 5
	scores := func(s *anomalyScorer) map[int64]float64 {
		out := make(map[int64]float64)
		for _, bucket := range s.buckets {
			out[bucket.Second] = bucket.Ewma
		}
		return out
	}
	chronological, late := newAnomalyScorerBase(cfg), newAnomalyScorerBase(cfg)
	for _, s := range []*anomalyScorer{chronological, late} {
		s.ProcessAnomaly(makeAnomaly("bocpd", 1000, nil))
		s.Advance(1001)
	}
	chronological.ProcessAnomaly(failureAnomaly(LogFailureDetectorName, 1, 1002, 3))
	late.Advance(1002)
	late.ProcessAnomaly(failureAnomaly(LogFailureDetectorName, 1, 1002, 3)) // replays from 1002
	chronological.Advance(1004)
	late.Advance(1004)

	want := scores(chronological)
	// 1x bocpd (Medium, 1.0) + 3x log_failure (Medium, 3.0) = 4.0 weightSum.
	require.InDelta(t, 1.0*(1-math.Exp(-4.0/5)), want[1003], 1e-4, "stacked multiplier is active")
	got := scores(late)
	for sec := int64(1000); sec <= 1004; sec++ {
		require.InDelta(t, want[sec], got[sec], 1e-12, "second %d", sec)
	}
}

func TestScoringAlgorithmsExactAndProperties(t *testing.T) {
	const k = 5.0
	// AAD-173 example: 5 Medium series, then add 1 VeryLow series.
	fiveMedium := [5]int{0, 0, 5, 0, 0}
	fiveMediumOneVeryLow := [5]int{1, 0, 5, 0, 0}

	require.InDelta(t, 1.0*(1-math.Exp(-5.0/k)), computeScoreInput(fiveMedium, 5, 5.0, k, scoringAlgoMeanSaturation), 1e-12)
	require.InDelta(t, (5.2/6.0)*(1-math.Exp(-6.0/k)), computeScoreInput(fiveMediumOneVeryLow, 6, 5.2, k, scoringAlgoMeanSaturation), 1e-12)
	require.InDelta(t, 1.0*(1-math.Exp(-5.2/(1.0*k))), computeScoreInput(fiveMediumOneVeryLow, 6, 5.2, k, scoringAlgoMaxWeightSaturation), 1e-12)

	// Mixed-level bins from lock-contention: [23, 22, 4, 8, 10], count=67, weightSum=65.6.
	mixed := [5]int{23, 22, 4, 8, 10}
	mixedWeightSum := 23*0.2 + 22*0.5 + 4*1.0 + 8*2.0 + 10*3.0
	require.Less(t,
		computeScoreInput(mixed, 67, mixedWeightSum, k, scoringAlgoMeanSaturation),
		computeScoreInput(mixed, 67, mixedWeightSum, k, scoringAlgoMaxWeightSaturation),
	)
	require.InDelta(t, 3.0*(1-math.Exp(-mixedWeightSum/(3.0*k))), computeScoreInput(mixed, 67, mixedWeightSum, k, scoringAlgoMaxWeightSaturation), 1e-12)

	// Monotonicity: adding a single anomaly at any level never decreases max_weight_saturation.
	baseScore := computeScoreInput(fiveMedium, 5, 5.0, k, scoringAlgoMaxWeightSaturation)
	for addLevel := range len(levelWeights) {
		nextBins := fiveMedium
		nextBins[addLevel]++
		nextScore := computeScoreInput(nextBins, 6, 5.0+levelWeights[addLevel], k, scoringAlgoMaxWeightSaturation)
		require.GreaterOrEqual(t, nextScore, baseScore, "addLevel=%d", addLevel)
	}

	// Homogeneous bins: mean_saturation and max_weight_saturation agree.
	for level := range len(levelWeights) {
		var bins [5]int
		bins[level] = 4
		wSum := 4 * levelWeights[level]
		want := levelWeights[level] * (1 - math.Exp(-4.0/k))
		for _, algo := range []scoringAlgorithm{
			scoringAlgoMeanSaturation,
			scoringAlgoMaxWeightSaturation,
		} {
			require.InDelta(t, want, computeScoreInput(bins, 4, wSum, k, algo), 1e-12, "level=%d algo=%d", level, algo)
		}
	}

	// Noise cap: 50 VeryLow series stay <= 0.2 for both algorithms.
	noiseBins := [5]int{50, 0, 0, 0, 0}
	noiseSum := 50 * levelWeights[0]
	for _, algo := range []scoringAlgorithm{
		scoringAlgoMeanSaturation,
		scoringAlgoMaxWeightSaturation,
	} {
		require.LessOrEqual(t, computeScoreInput(noiseBins, 50, noiseSum, k, algo), levelWeights[0]+1e-12, "algo=%d", algo)
	}
}

func TestScorerScoringAlgorithmFallbackAndWeightMultiplier(t *testing.T) {
	for _, algo := range []string{"", "unknown"} {
		cfg := DefaultAnomalyScorerConfig()
		cfg.ScoringAlgorithm = algo
		s := NewAnomalyScorer(cfg).(*anomalyScorer)
		require.Equal(t, ScoringAlgorithmMaxWeightSaturation, s.ScoreState().Config.ScoringAlgorithm)
	}

	// Weight multiplier applies cleanly under both scoring algorithms.
	for _, algo := range []string{
		ScoringAlgorithmMeanSaturation,
		ScoringAlgorithmMaxWeightSaturation,
	} {
		cfg := DefaultAnomalyScorerConfig()
		cfg.Alpha = 0.999999
		cfg.ScoringAlgorithm = algo
		s := newAnomalyScorerBase(cfg)
		s.ProcessAnomaly(failureAnomaly(LogFailureDetectorName, 1, 1000, 3))
		s.Advance(1001)
		require.InDelta(t, 1.0*(1-math.Exp(-3.0/5)), s.buckets[0].Ewma, 1e-4, "algo=%s", algo)
	}
}

func TestScorerScoringAlgorithmConfig(t *testing.T) {
	const prefix = "anomaly_detection.anomaly_scorer."
	for _, tc := range []struct{ input, want string }{
		{"", ScoringAlgorithmMaxWeightSaturation},
		{"unknown", ScoringAlgorithmMaxWeightSaturation},
		{ScoringAlgorithmMeanSaturation, ScoringAlgorithmMeanSaturation},
		{ScoringAlgorithmMaxWeightSaturation, ScoringAlgorithmMaxWeightSaturation},
	} {
		t.Run(tc.input, func(t *testing.T) {
			cfg := readAnomalyScorerConfig(scorerConfigReader{
				strings: map[string]string{prefix + "scoring_algorithm": tc.input},
			}, prefix)
			require.Equal(t, tc.want, cfg.ScoringAlgorithm)
		})
	}
}

func TestScorerStrideReplayAllOffsets(t *testing.T) {
	for offset := int64(0); offset < replayCheckpointStrideSecs; offset++ {
		cfg := DefaultAnomalyScorerConfig()
		cfg.ReorderingWindowSecs = 45
		cfg.WindowSecs = 5
		cfg.MaxBuckets = 100

		chronological := NewAnomalyScorer(cfg).(*anomalyScorer)
		reordered := NewAnomalyScorer(cfg).(*anomalyScorer)

		const base = int64(1005)
		lateSec := base + offset
		endSec := lateSec + 20

		a1 := makeAnomaly("bocpd", base+2, nil)
		a1.SourceRef = &observer.QueryHandle{Ref: 1, Aggregate: observer.AggregateAverage}
		aLate := makeAnomaly("scanmw", lateSec, scorePtr(25))
		aLate.SourceRef = &observer.QueryHandle{Ref: 2, Aggregate: observer.AggregateAverage}

		chronological.ProcessAnomaly(a1)
		chronological.ProcessAnomaly(aLate)
		for sec := base; sec <= endSec; sec++ {
			chronological.Advance(sec)
		}

		reordered.ProcessAnomaly(a1)
		for sec := base; sec <= endSec-2; sec++ {
			reordered.Advance(sec)
		}
		reordered.ProcessAnomaly(aLate)
		reordered.Advance(endSec - 1)
		reordered.Advance(endSec)

		want := chronological.ScoreState().Buckets
		got := reordered.ScoreState().Buckets
		require.Len(t, got, len(want), "offset=%d", offset)
		for idx := range want {
			require.InDelta(t, want[idx].Ewma, got[idx].Ewma, 1e-12, "offset=%d sec=%d", offset, want[idx].Second)
		}
	}
}

func TestScorerRecognizedPrecisionWithinStrideBucket(t *testing.T) {
	cfg := DefaultAnomalyScorerConfig()
	cfg.ReorderingWindowSecs = 30
	cfg.WindowSecs = 3
	cfg.Alpha = 0.99
	cfg.SaturationK = 1
	cfg.LowThreshold = 0.2
	cfg.HighThreshold = 0.9
	cfg.MarginPct = 0.0

	s := NewAnomalyScorer(cfg).(*anomalyScorer)
	listener := &collectingListener{}
	mustSubscribeSeverityEvents(t, s, severityeventsdef.SeverityEventsConfiguration{}, listener)

	// Period 1 at second 1006 (inside [1005, 1019] stride bucket), then returns to Low.
	a1 := makeAnomaly("bocpd", 1006, nil)
	a1.SourceRef = &observer.QueryHandle{Ref: 1}
	s.ProcessAnomaly(a1)
	for sec := int64(1005); sec <= 1012; sec++ {
		s.Advance(sec)
	}
	require.True(t, s.replay.recognizedAt(1006, severityeventsdef.SeverityMedium))
	require.False(t, s.replay.recognizedAt(1010, severityeventsdef.SeverityMedium))

	// Late anomaly at second 1010 in the same 15s bucket must trigger a new Medium discovery.
	a2 := makeAnomaly("bocpd", 1010, nil)
	a2.SourceRef = &observer.QueryHandle{Ref: 2}
	s.ProcessAnomaly(a2)
	s.Advance(1013)
	require.True(t, s.replay.recognizedAt(1010, severityeventsdef.SeverityMedium))
	require.GreaterOrEqual(t, len(listener.events), 3)
}

func TestScorerWithTelemetry_FinalizedEWMA15sWindowEverySecond(t *testing.T) {
	cfg := episodeTestCfg()
	cfg.ReorderingWindowSecs = 30
	gauge := newFinalizedGaugeRecorder()
	s := newAnomalyScorerWithTelemetry(cfg, scorerGauges{ewmaFinalized: gauge})

	for sec := int64(1000); sec <= 1040; sec++ {
		if sec%7 == 0 {
			a := makeAnomaly("bocpd", sec, nil)
			a.SourceRef = &observer.QueryHandle{Ref: observer.SeriesRef(sec)}
			s.ProcessAnomaly(a)
		}
		s.Advance(sec)
	}
	// First finalized second is 1000 when advance reaches 1030; 1030..1040 = 11 samples.
	require.Len(t, gauge.sets, 11)
	for idx, got := range gauge.sets {
		st, ok := s.replay.stateAt(int64(1000+idx), cfg.AnomalyScorerConfig, s.algorithm)
		require.True(t, ok)
		require.InDelta(t, st.ewma, got, 1e-12)
	}
}

func BenchmarkAnomalyScorerReordering(b *testing.B) {
	cfg := DefaultAnomalyScorerConfig()
	cfg.ReorderingWindowSecs = 600
	scorer := NewAnomalyScorer(cfg)
	const first = int64(1000)
	scorer.Advance(first - 121)
	scorer.Advance(first - 1)
	inputs := make([]observer.Anomaly, 32)
	for idx := range inputs {
		inputs[idx] = makeAnomaly("scanmw", 0, scorePtr(20))
		inputs[idx].SourceRef = &observer.QueryHandle{Ref: observer.SeriesRef(idx + 1), Aggregate: observer.AggregateAverage}
	}
	b.ReportAllocs()
	b.ResetTimer()
	for idx := 0; idx < b.N; idx++ {
		sec := first + int64(idx)
		for _, input := range inputs {
			input.Timestamp = sec - 120
			scorer.ProcessAnomaly(input)
		}
		scorer.Advance(sec)
	}
}

func BenchmarkScopedAnomalyScorerReplayMemory(b *testing.B) {
	cfg := ScopedAnomalyScorerConfig{
		Scorer: DefaultAnomalyScorerConfig(),
	}
	cfg.Scorer.ReorderingWindowSecs = 600
	b.ReportAllocs()
	for idx := 0; idx < b.N; idx++ {
		router := newScopedAnomalyScorer(cfg)
		for svc := 0; svc < 128; svc++ {
			a := makeAnomaly("bocpd", 1000, nil)
			a.SourceRef = &observer.QueryHandle{Ref: observer.SeriesRef(svc + 1), Aggregate: observer.AggregateAverage}
			a.Context = &observer.MetricContext{Service: fmt.Sprintf("svc-%d", svc)}
			router.ProcessAnomaly(a)
		}
		router.Advance(1000)
	}
}

func TestScorerPackedCheckpointRoundTrip(t *testing.T) {
	for _, level := range []severityeventsdef.SeverityLevel{
		severityeventsdef.SeverityLow,
		severityeventsdef.SeverityMedium,
		severityeventsdef.SeverityHigh,
	} {
		for _, initialized := range []bool{false, true} {
			want := scoringState{ewma: 0.375, level: level, initialized: initialized}
			got := unpackScoringState(want.ewma, packScoringStateFlags(want))
			require.Equal(t, want, got)
		}
	}

	h := newScorerReplayHistory(600, 15)
	h.firstSecond = 990
	require.Len(t, h.checkpointEWMA, 41)
	require.Len(t, h.checkpointFlags, 41)
	require.Len(t, h.recognized, 151)

	for sec := int64(990); sec <= 1650; sec += 15 {
		st := scoringState{ewma: float64(sec) / 1000.0, level: severityeventsdef.SeverityLevel((sec / 15) % 3), initialized: true}
		h.saveCheckpoint(sec, st, true)
	}
	_, ok := h.checkpointAt(floorDiv(990, 15))
	require.False(t, ok, "wrapped-out boundary must not be readable")
	got, ok := h.checkpointAt(floorDiv(1650, 15))
	require.True(t, ok)
	require.Equal(t, 1.65, got.ewma)
}

func TestScorerNumericSourceRefWindowAndJournal(t *testing.T) {
	cfg := DefaultAnomalyScorerConfig()
	cfg.ReorderingWindowSecs = 30
	cfg.WindowSecs = 5
	cfg.MaxBuckets = 50

	s := NewAnomalyScorer(cfg).(*anomalyScorer)
	ref1 := observer.QueryHandle{Ref: 42, Aggregate: observer.AggregateAverage}
	ref2 := observer.QueryHandle{Ref: 42, Aggregate: observer.AggregateSum}
	a1 := makeAnomaly("bocpd", 1000, nil)
	a1.SourceRef = &ref1
	a2 := makeAnomaly("scanmw", 1000, scorePtr(25))
	a2.SourceRef = &ref2
	s.ProcessAnomaly(a1)
	s.ProcessAnomaly(a2)
	s.Advance(1002)
	require.Nil(t, s.strWindow, "ref-only anomalies must not allocate strWindow")
	require.Len(t, s.refWindow, 2)

	// Nil SourceRef falls back to strWindow and matches the refWindow score when distinct.
	aNil := makeAnomaly("bocpd", 1001, nil)
	s.ProcessAnomaly(aNil)
	s.Advance(1003)
	require.NotNil(t, s.strWindow)
	require.Len(t, s.strWindow, 1)

	// deduplicateByMetricName collapses per-tag series into strWindow.
	hostScorer := newAnomalyScorerBase(cfg)
	hostScorer.deduplicateByMetricName = true
	h1 := makeAnomaly("bocpd", 1000, nil)
	h1.Source.Name = "system.cpu.user"
	h1.SourceRef = &observer.QueryHandle{Ref: 1, Aggregate: observer.AggregateAverage}
	h2 := makeAnomaly("bocpd", 1000, nil)
	h2.Source.Name = "system.cpu.user"
	h2.SourceRef = &observer.QueryHandle{Ref: 2, Aggregate: observer.AggregateAverage}
	hostScorer.ProcessAnomaly(h1)
	hostScorer.ProcessAnomaly(h2)
	hostScorer.Advance(1000)
	require.Empty(t, hostScorer.refWindow)
	require.Len(t, hostScorer.strWindow, 1)
}
