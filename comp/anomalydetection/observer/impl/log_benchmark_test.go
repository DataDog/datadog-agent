// Unless explicitly stated otherwise all files in this repository are licensed
// under the Apache License Version 2.0.
// This product includes software developed at Datadog (https://www.datadoghq.com/).
// Copyright 2026-present Datadog, Inc.

package observerimpl

import (
	"fmt"
	"testing"

	"github.com/DataDog/datadog-agent/comp/anomalydetection/internal/logsfilter"
	observer "github.com/DataDog/datadog-agent/comp/anomalydetection/observer/def"
	"github.com/stretchr/testify/require"
)

// bytesBenchLogView mirrors logssource's messageLogView (caching GetContent and
// implementing ContentBytes for synchronous zero-copy admission checks).
type bytesBenchLogView struct {
	source        string
	service       string
	status        string
	raw           []byte
	content       string
	contentCached bool
	getCalls      int
	tags          []string
	timestampMs   int64
}

func (v *bytesBenchLogView) GetSource() string  { return v.source }
func (v *bytesBenchLogView) GetService() string { return v.service }
func (v *bytesBenchLogView) GetContent() string {
	v.getCalls++
	if !v.contentCached {
		v.content = string(v.raw)
		v.contentCached = true
	}
	return v.content
}
func (v *bytesBenchLogView) ContentBytes() []byte         { return v.raw }
func (v *bytesBenchLogView) GetStatus() string            { return v.status }
func (v *bytesBenchLogView) Tags() []string               { return v.tags }
func (v *bytesBenchLogView) GetHostname() string          { return "host-1" }
func (v *bytesBenchLogView) GetTimestampUnixMilli() int64 { return v.timestampMs }

func TestDeclaredErrorStatusContentBytesZeroCopy(t *testing.T) {
	h := &handle{
		source: "logs",
		logFilter: &logAdmissionFilter{
			admitDeclaredErrors: true,
		},
	}

	// Rejected plain-text INFO log must never allocate via GetContent().
	rejectedInfo := &bytesBenchLogView{
		source: "containerd",
		status: "info",
		raw:    []byte("2026-12-18T11:00:00Z INFO request completed status=200 latency_ms=12"),
	}
	st, bucket, _, _, computed := h.declaredErrorStatus(rejectedInfo, "info", logsfilter.InfoPriority)
	require.Equal(t, "info", st)
	require.Equal(t, logsfilter.InfoPriority, bucket)
	require.False(t, computed)
	require.Equal(t, 0, rejectedInfo.getCalls, "rejected log should not call GetContent()")

	// Rejected JSON INFO log must also never call GetContent().
	rejectedJSON := &bytesBenchLogView{
		source: "containerd",
		status: "info",
		raw:    []byte(`{"ts":"2026-12-18T11:00:00Z","level":30,"msg":"handled request","path":"/api/v1/items"}`),
	}
	st, bucket, _, _, _ = h.declaredErrorStatus(rejectedJSON, "info", logsfilter.InfoPriority)
	require.Equal(t, "info", st)
	require.Equal(t, logsfilter.InfoPriority, bucket)
	require.Equal(t, 0, rejectedJSON.getCalls, "rejected JSON log should not call GetContent()")

	// Admitted JSON numeric error log raises severity without calling GetContent().
	admittedJSON := &bytesBenchLogView{
		source: "containerd",
		status: "info",
		raw:    []byte(`{"ts":"2026-12-18T11:00:00Z","level":50,"msg":"database connection failed"}`),
	}
	st, bucket, sev, known, computed := h.declaredErrorStatus(admittedJSON, "info", logsfilter.InfoPriority)
	require.Equal(t, "error", st)
	require.Equal(t, logsfilter.ErrorPriority, bucket)
	require.Equal(t, "error", sev)
	require.True(t, known)
	require.True(t, computed)
	require.Equal(t, 0, admittedJSON.getCalls, "declaredErrorStatus itself should inspect ContentBytes without calling GetContent()")
}

func TestLogFailureDetectorListSeriesIntoReuse(t *testing.T) {
	store := newTimeSeriesStorageWith(DefaultStorageConfig())
	for i := 0; i < 20; i++ {
		store.Add("other_ns", fmt.Sprintf("metric.%d", i), float64(i), 100, nil)
	}
	store.Add(LogErrorCountExtractorName, logErrorCountMetric, 5, 100, []string{"service:api"})

	d := newLogFailureDetector(DefaultLogFailureConfig())
	_ = d.Detect(store, 100, observer.DetectionFilter{})
	require.True(t, d.cacheValid)
	require.Len(t, d.cachedSeries, 1)

	// Churn generation by adding an unrelated series; Detect refreshes in place.
	store.Add("other_ns", "metric.new", 1, 105, nil)
	_ = d.Detect(store, 105, observer.DetectionFilter{})
	require.True(t, d.cacheValid)
	require.Len(t, d.cachedSeries, 1)

	// RemoveSeries clears elements and invalidates cache.
	d.RemoveSeries([]observer.SeriesRef{d.cachedSeries[0].Ref})
	require.False(t, d.cacheValid)
	require.Empty(t, d.cachedSeries)

	// Subsequent Detect repopulates cache.
	_ = d.Detect(store, 110, observer.DetectionFilter{})
	require.True(t, d.cacheValid)
	require.Len(t, d.cachedSeries, 1)
}

func BenchmarkDeclaredErrorStatus(b *testing.B) {
	h := &handle{
		source: "logs",
		logFilter: &logAdmissionFilter{
			admitDeclaredErrors: true,
		},
	}

	cases := []struct {
		name string
		raw  []byte
	}{
		{
			name: "RejectedPlainInfo",
			raw:  []byte("2026-12-18T11:00:00Z INFO request completed method=GET path=/api/v1/health status=200 latency_ms=4"),
		},
		{
			name: "RejectedJSONInfo",
			raw:  []byte(`{"ts":"2026-12-18T11:00:00Z","level":"info","service":"checkout","msg":"order validated","user_id":"u-12345","latency_ms":14}`),
		},
		{
			name: "AdmittedPlainError",
			raw:  []byte("2026-12-18T11:00:00Z ERROR failed to connect to upstream redis timeout=500ms"),
		},
		{
			name: "AdmittedJSONNumericError",
			raw:  []byte(`{"ts":"2026-12-18T11:00:00Z","level":50,"service":"checkout","msg":"payment gateway timeout"}`),
		},
	}

	for _, tc := range cases {
		b.Run(tc.name, func(b *testing.B) {
			view := &bytesBenchLogView{
				source: "containerd",
				status: "info",
				raw:    tc.raw,
			}
			b.ResetTimer()
			b.ReportAllocs()
			for i := 0; i < b.N; i++ {
				view.contentCached = false
				view.content = ""
				_, _, _, _, _ = h.declaredErrorStatus(view, "info", logsfilter.InfoPriority)
			}
		})
	}
}

func BenchmarkLogErrorExtractorProcessLog_Uncached(b *testing.B) {
	obs := &logObs{
		content: "level=error Something bad happened here",
	}

	extractor := &LogErrorCountExtractor{}
	b.ResetTimer()
	b.ReportAllocs()

	for i := 0; i < b.N; i++ {
		_ = extractor.ProcessLog(obs)
	}
}

func BenchmarkLogErrorExtractorProcessLog_Cached(b *testing.B) {
	obs := &logObs{
		content:             "level=error Something bad happened here",
		appSeverity:         "error",
		appSeverityKnown:    true,
		appSeverityComputed: true,
	}

	extractor := &LogErrorCountExtractor{}
	b.ResetTimer()
	b.ReportAllocs()

	for i := 0; i < b.N; i++ {
		_ = extractor.ProcessLog(obs)
	}
}

func BenchmarkLogFailureDetectorDetect_SeriesChurn(b *testing.B) {
	cfg := DefaultStorageConfig()
	cfg.MaxSeries = 2000
	store := newTimeSeriesStorageWith(cfg)
	for i := 0; i < 1000; i++ {
		store.Add("log_metrics_extractor", fmt.Sprintf("pattern.%d", i), 1, 100, nil)
	}
	for i := 0; i < 5; i++ {
		store.Add(LogErrorCountExtractorName, logErrorCountMetric, 2, 100, []string{fmt.Sprintf("service:svc-%d", i)})
	}

	d := newLogFailureDetector(DefaultLogFailureConfig())
	filter := observer.DetectionFilter{}

	b.ResetTimer()
	b.ReportAllocs()
	for i := 0; i < b.N; i++ {
		// Force cache refresh on every tick (simulating series generation churn).
		d.cachedGen = 0
		_ = d.Detect(store, 100, filter)
	}
}
