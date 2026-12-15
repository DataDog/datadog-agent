// Unless explicitly stated otherwise all files in this repository are licensed
// under the Apache License Version 2.0.
// This product includes software developed at Datadog (https://www.datadoghq.com/).
// Copyright 2016-present Datadog, Inc.

package bench

import (
	"context"
	"encoding/json"
	"fmt"
	stdlog "log"
	"math"
	"net/http"
	"net/http/pprof"
	"net/url"
	"sort"
	"strconv"
	"strings"
	"time"

	observerdef "github.com/DataDog/datadog-agent/comp/anomalydetection/observer/def"
	observerimpl "github.com/DataDog/datadog-agent/comp/anomalydetection/observer/impl"
	testbenchimpl "github.com/DataDog/datadog-agent/comp/anomalydetection/reporter/impl-testbench"
	severityeventsdef "github.com/DataDog/datadog-agent/comp/anomalydetection/severityevents/def"
	"github.com/DataDog/datadog-agent/pkg/metrics"
	"github.com/DataDog/datadog-agent/pkg/tagset"
)

// BenchAPI handles HTTP API requests for the bench.
type BenchAPI struct {
	tb     *Bench
	server *http.Server
}

// NewBenchAPI creates a new API handler.
func NewBenchAPI(tb *Bench) *BenchAPI {
	return &BenchAPI{tb: tb}
}

// Start starts the HTTP server.
func (api *BenchAPI) Start(addr string) error {
	mux := http.NewServeMux()

	mux.HandleFunc("/api/events", api.handleSSE)
	mux.HandleFunc("/api/progress", api.cors(api.handleProgress))
	mux.HandleFunc("/api/status", api.cors(api.handleStatus))
	mux.HandleFunc("/api/scenarios", api.cors(api.handleScenarios))
	mux.HandleFunc("/api/scenarios/", api.cors(api.handleScenarioAction))
	mux.HandleFunc("/api/components", api.cors(api.handleComponents))
	mux.HandleFunc("/api/series", api.cors(api.handleSeriesList))
	mux.HandleFunc("/api/series/id/", api.cors(api.handleSeriesDataByID))
	mux.HandleFunc("/api/series/", api.cors(api.handleSeriesData))
	mux.HandleFunc("/api/anomalies", api.cors(api.handleAnomalies))
	mux.HandleFunc("/api/logs/summary", api.cors(api.handleLogsSummary))
	mux.HandleFunc("/api/logs", api.cors(api.handleLogs))
	mux.HandleFunc("/api/log-anomalies", api.cors(api.handleLogAnomalies))
	mux.HandleFunc("/api/log-patterns", api.cors(api.handleLogPatterns))
	mux.HandleFunc("/api/correlations", api.cors(api.handleCorrelations))
	mux.HandleFunc("/api/reports", api.cors(api.handleReports))
	mux.HandleFunc("/api/reports/send", api.cors(api.handleSendReport))
	mux.HandleFunc("/api/stats", api.cors(api.handleStats))
	mux.HandleFunc("/api/benchmark", api.cors(api.handleBenchmark))
	mux.HandleFunc("/api/components/", api.cors(api.handleComponentAction))
	mux.HandleFunc("/api/correlations/compressed", api.cors(api.handleCompressedCorrelations))
	mux.HandleFunc("/api/scores", api.cors(api.handleScores))
	mux.HandleFunc("/api/scores/config", api.cors(api.handleScoresConfig))
	mux.HandleFunc("/api/scores/replay", api.cors(api.handleScoresReplay))
	mux.HandleFunc("/api/scores/scoped", api.cors(api.handleScoresScoped))

	mux.HandleFunc("/debug/pprof/", pprof.Index)
	mux.HandleFunc("/debug/pprof/cmdline", pprof.Cmdline)
	mux.HandleFunc("/debug/pprof/profile", pprof.Profile)
	mux.HandleFunc("/debug/pprof/symbol", pprof.Symbol)
	mux.HandleFunc("/debug/pprof/trace", pprof.Trace)

	api.server = &http.Server{
		Addr:    addr,
		Handler: mux,
	}

	go func() {
		if err := api.server.ListenAndServe(); err != nil && err != http.ErrServerClosed {
			stdlog.Printf("HTTP server error: %v", err)
		}
	}()

	return nil
}

// Stop stops the HTTP server.
func (api *BenchAPI) Stop() error {
	if api.server == nil {
		return nil
	}
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	return api.server.Shutdown(ctx)
}

// cors wraps a handler with CORS headers.
func (api *BenchAPI) cors(handler http.HandlerFunc) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Access-Control-Allow-Origin", "*")
		w.Header().Set("Access-Control-Allow-Methods", "GET, POST, PUT, DELETE, OPTIONS")
		w.Header().Set("Access-Control-Allow-Headers", "Content-Type")

		if r.Method == "OPTIONS" {
			w.WriteHeader(http.StatusOK)
			return
		}

		handler(w, r)
	}
}

type parsedLogTagFilter struct {
	include map[string]map[string]struct{}
	exclude map[string]struct{}
}

type logsQuery struct {
	level       string
	kind        string
	startMs     int64
	endMs       int64
	limit       int
	offset      int
	tagFilter   parsedLogTagFilter
	patternHash string
}

func parseLogsQuery(query url.Values) logsQuery {
	result := logsQuery{
		level:       query.Get("level"),
		kind:        query.Get("kind"),
		limit:       1000,
		tagFilter:   parseLogTagFilter(query.Get("tags")),
		patternHash: query.Get("pattern"),
	}
	if result.kind == "" {
		result.kind = "all"
	}

	if s := query.Get("start"); s != "" {
		if v, err := strconv.ParseInt(s, 10, 64); err == nil {
			result.startMs = v
		}
	}
	if s := query.Get("end"); s != "" {
		if v, err := strconv.ParseInt(s, 10, 64); err == nil {
			result.endMs = v
		}
	}
	if s := query.Get("limit"); s != "" {
		if v, err := strconv.Atoi(s); err == nil && v > 0 {
			result.limit = v
		}
	}
	if result.limit > 5000 {
		result.limit = 5000
	}
	if s := query.Get("offset"); s != "" {
		if v, err := strconv.Atoi(s); err == nil && v >= 0 {
			result.offset = v
		}
	}

	return result
}

func parseLogTagFilter(input string) parsedLogTagFilter {
	filter := parsedLogTagFilter{
		include: make(map[string]map[string]struct{}),
		exclude: make(map[string]struct{}),
	}
	for _, token := range strings.Fields(strings.TrimSpace(input)) {
		if strings.HasPrefix(token, "-") && len(token) > 1 {
			filter.exclude[token[1:]] = struct{}{}
			continue
		}
		idx := strings.Index(token, ":")
		if idx <= 0 || idx == len(token)-1 {
			continue
		}
		key := token[:idx]
		if _, ok := filter.include[key]; !ok {
			filter.include[key] = make(map[string]struct{})
		}
		filter.include[key][token] = struct{}{}
	}
	return filter
}

func effectiveLogTags(logView observerdef.LogView) []string {
	tags := append([]string{}, logView.Tags()...)
	if tags == nil {
		tags = []string{}
	}

	statusTag := "status:" + strings.ToLower(logView.GetStatus())
	hasStatus := false
	for _, tag := range tags {
		if tag == statusTag {
			hasStatus = true
			break
		}
	}
	if !hasStatus {
		tags = append(tags, statusTag)
	}

	if host := logView.GetHostname(); host != "" {
		hostTag := "host:" + host
		hasHost := false
		for _, tag := range tags {
			if tag == hostTag {
				hasHost = true
				break
			}
		}
		if !hasHost {
			tags = append(tags, hostTag)
		}
	}

	return tags
}

func matchesLogTagFilter(tags []string, filter parsedLogTagFilter) bool {
	if len(filter.include) == 0 && len(filter.exclude) == 0 {
		return true
	}

	tagSet := make(map[string]struct{}, len(tags))
	for _, tag := range tags {
		tagSet[tag] = struct{}{}
	}

	for excluded := range filter.exclude {
		if strings.Contains(excluded, ":") {
			if _, ok := tagSet[excluded]; ok {
				return false
			}
			continue
		}
		prefix := excluded + ":"
		for tag := range tagSet {
			if strings.HasPrefix(tag, prefix) {
				return false
			}
		}
	}

	for _, values := range filter.include {
		matched := false
		for value := range values {
			if _, ok := tagSet[value]; ok {
				matched = true
				break
			}
		}
		if !matched {
			return false
		}
	}

	return true
}

func matchesLogsQuery(logView observerdef.LogView, query logsQuery) bool {
	if query.level != "" && logView.GetStatus() != query.level {
		return false
	}
	isTelemetry := false
	for _, tag := range logView.Tags() {
		if tag == "telemetry:true" {
			isTelemetry = true
			break
		}
	}
	switch query.kind {
	case "raw":
		if isTelemetry {
			return false
		}
	case "telemetry":
		if !isTelemetry {
			return false
		}
	}
	ts := logView.GetTimestampUnixMilli()
	if query.startMs != 0 && ts < query.startMs {
		return false
	}
	if query.endMs != 0 && ts > query.endMs {
		return false
	}
	return matchesLogTagFilter(effectiveLogTags(logView), query.tagFilter)
}

func cloneCompressedGroups(groups []observerimpl.CompressedGroup) []observerimpl.CompressedGroup {
	cloned := make([]observerimpl.CompressedGroup, len(groups))
	for i, group := range groups {
		cloned[i] = group
		if group.CommonTags != nil {
			cloned[i].CommonTags = make(map[string]string, len(group.CommonTags))
			for key, value := range group.CommonTags {
				cloned[i].CommonTags[key] = value
			}
		}
		cloned[i].Patterns = append([]observerimpl.MetricPattern(nil), group.Patterns...)
		cloned[i].MemberSources = append([]string(nil), group.MemberSources...)
	}
	return cloned
}

// handleSSE serves a Server-Sent Events stream.
func (api *BenchAPI) handleSSE(w http.ResponseWriter, r *http.Request) {
	if api.tb.sseAccess == nil {
		http.Error(w, "SSE not available in headless mode", http.StatusServiceUnavailable)
		return
	}

	flusher, ok := w.(http.Flusher)
	if !ok {
		http.Error(w, "streaming not supported", http.StatusInternalServerError)
		return
	}

	w.Header().Set("Content-Type", "text/event-stream")
	w.Header().Set("Cache-Control", "no-cache")
	w.Header().Set("Connection", "keep-alive")
	w.Header().Set("Access-Control-Allow-Origin", "*")

	client, unsubscribe := api.tb.sseAccess.Subscribe()
	defer unsubscribe()

	ctx := r.Context()
	for {
		select {
		case <-ctx.Done():
			return
		case <-client.StatusNotify:
			data := api.tb.sseAccess.LatestStatus()
			if data != nil {
				fmt.Fprintf(w, "event: status\ndata: %s\n\n", data)
				flusher.Flush()
			}
		case msg := <-client.Events:
			fmt.Fprintf(w, "event: %s\ndata: %s\n\n", msg.Event, msg.Data)
			flusher.Flush()
		}
	}
}

// handleProgress returns replay progress.
func (api *BenchAPI) handleProgress(w http.ResponseWriter, _ *http.Request) {
	api.writeJSON(w, api.tb.debug.GetReplayProgress())
}

// handleStatus returns the current status.
func (api *BenchAPI) handleStatus(w http.ResponseWriter, _ *http.Request) {
	api.writeJSON(w, api.tb.GetStatus())
}

// handleScenarios lists available scenarios.
func (api *BenchAPI) handleScenarios(w http.ResponseWriter, _ *http.Request) {
	scenarios, err := api.tb.ListScenarios()
	if err != nil {
		api.writeError(w, http.StatusInternalServerError, err.Error())
		return
	}
	api.writeJSON(w, scenarios)
}

// handleScenarioAction handles scenario-specific actions.
func (api *BenchAPI) handleScenarioAction(w http.ResponseWriter, r *http.Request) {
	path := strings.TrimPrefix(r.URL.Path, "/api/scenarios/")
	parts := strings.Split(path, "/")

	if len(parts) < 2 {
		api.writeError(w, http.StatusBadRequest, "invalid path")
		return
	}

	scenarioName := parts[0]
	action := parts[1]

	switch action {
	case "load":
		if r.Method != "POST" {
			api.writeError(w, http.StatusMethodNotAllowed, "use POST to load scenario")
			return
		}
		if err := api.tb.LoadScenario(scenarioName); err != nil {
			api.writeError(w, http.StatusInternalServerError, err.Error())
			return
		}
		api.writeJSON(w, map[string]string{"status": "loaded", "scenario": scenarioName})
	default:
		api.writeError(w, http.StatusBadRequest, "unknown action: "+action)
	}
}

// handleComponents returns registered components.
func (api *BenchAPI) handleComponents(w http.ResponseWriter, _ *http.Request) {
	api.writeJSON(w, api.tb.GetComponents())
}

// handleSeriesList returns all available series.
func (api *BenchAPI) handleSeriesList(w http.ResponseWriter, _ *http.Request) {
	sv := api.tb.getStateView()
	if sv == nil {
		api.writeJSON(w, []interface{}{})
		return
	}

	storage := &stateViewStorage{sv: sv}

	type seriesInfo struct {
		ID          string   `json:"id"`
		Namespace   string   `json:"namespace"`
		Name        string   `json:"name"`
		Host        string   `json:"host,omitempty"`
		Tags        []string `json:"tags"`
		PointCount  int      `json:"pointCount"`
		Virtual     bool     `json:"virtual"`
		MetricKind  string   `json:"metricKind,omitempty"`
		MetricTypes []string `json:"metricTypes,omitempty"`
	}

	var allSeries []seriesInfo
	extractorNs := api.tb.extractorNamespaces()
	// MaxTimestamp scans storage, so compute it once for the entire catalog.
	maxTimestamp := sv.MaxTimestamp()

	for _, ns := range storage.listNamespaces() {
		metas := storage.listSeriesForNamespace(ns)
		for _, m := range metas {
			// Aggregations share the same buckets. Count them once per series,
			// rather than materializing the points for every aggregation.
			pointCount := 0
			if s := sv.GetSeriesRange(m.Ref, 0, maxTimestamp, observerdef.AggregateCount); s != nil {
				pointCount = len(s.Points)
			}
			var aggs []observerdef.Aggregate
			if m.Namespace == "telemetry" {
				aggs = []observerdef.Aggregate{observerdef.AggregateSum}
			} else {
				aggs = []observerdef.Aggregate{observerdef.AggregateAverage, observerdef.AggregateCount}
				switch m.MetricType {
				case metrics.CountType, metrics.CounterType, metrics.MonotonicCountType:
					aggs = append(aggs, observerdef.AggregateSum)
				}
			}
			metricTypeName := m.MetricType.String()
			if metricTypeName == "" {
				metricTypeName = "Unknown"
			}
			var metricKind string
			if m.Namespace == "telemetry" {
				metricKind = "gauge"
			}
			for _, agg := range aggs {
				aggStr := aggSuffix(agg)
				nameWithAgg := m.Name + ":" + aggStr
				compactID := strconv.Itoa(int(m.Ref)) + ":" + aggStr
				_, virtual := extractorNs[m.Namespace]

				allSeries = append(allSeries, seriesInfo{
					ID:          compactID,
					Namespace:   m.Namespace,
					Name:        nameWithAgg,
					Host:        m.Host,
					Tags:        m.Tags.UnsafeToReadOnlySliceString(),
					PointCount:  pointCount,
					Virtual:     virtual,
					MetricKind:  metricKind,
					MetricTypes: []string{metricTypeName},
				})
			}
		}
	}

	api.writeJSON(w, allSeries)
}

// handleSeriesDataByID returns data for a specific series by ID.
func (api *BenchAPI) handleSeriesDataByID(w http.ResponseWriter, r *http.Request) {
	encodedID := strings.TrimPrefix(r.URL.Path, "/api/series/id/")
	if encodedID == "" {
		api.writeError(w, http.StatusBadRequest, "path should be /api/series/id/{id}")
		return
	}
	seriesID, err := url.PathUnescape(encodedID)
	if err != nil {
		api.writeError(w, http.StatusBadRequest, "invalid series id encoding")
		return
	}

	if colonIdx := strings.LastIndex(seriesID, ":"); colonIdx > 0 {
		prefix := seriesID[:colonIdx]
		if numericID, parseErr := strconv.Atoi(prefix); parseErr == nil {
			aggStr := seriesID[colonIdx+1:]
			api.handleNumericSeriesData(w, observerdef.SeriesRef(numericID), aggStr, seriesID)
			return
		}
	}

	namespace, nameWithAgg, host, tags, ok := parseSeriesKey(seriesID)
	if !ok {
		api.writeError(w, http.StatusBadRequest, "invalid series id")
		return
	}
	api.handleSeriesDataForSeries(w, namespace, nameWithAgg, host, tags, seriesID)
}

// handleNumericSeriesData resolves a compact numeric ID to series data.
func (api *BenchAPI) handleNumericSeriesData(w http.ResponseWriter, numericID observerdef.SeriesRef, aggStr string, originalID string) {
	var agg observerdef.Aggregate
	switch aggStr {
	case "avg":
		agg = observerdef.AggregateAverage
	case "count":
		agg = observerdef.AggregateCount
	case "sum":
		agg = observerdef.AggregateSum
	default:
		api.writeError(w, http.StatusBadRequest, "invalid aggregation suffix")
		return
	}

	sv := api.tb.getStateView()
	if sv == nil {
		api.writeError(w, http.StatusServiceUnavailable, "no data loaded")
		return
	}
	storage := &stateViewStorage{sv: sv}

	series := storage.getSeriesByNumericID(numericID, agg)
	if series == nil {
		api.writeError(w, http.StatusNotFound, "series not found")
		return
	}

	meta := storage.getSeriesMeta(numericID)
	if meta == nil {
		api.writeError(w, http.StatusNotFound, "series metadata not found")
		return
	}

	nameWithAgg := series.Name + ":" + aggStr

	sd := observerdef.SeriesDescriptor{
		Namespace: meta.Namespace,
		Name:      series.Name,
		Host:      meta.Host,
		Tags:      series.Tags,
		Aggregate: agg,
	}
	anomalies := api.tb.GetMetricsAnomaliesForSource(sd)

	type anomalyMarker struct {
		Timestamp         int64  `json:"timestamp"`
		DetectorName      string `json:"detectorName"`
		DetectorComponent string `json:"detectorComponent"`
		SourceSeriesID    string `json:"sourceSeriesId"`
		Title             string `json:"title"`
	}

	var markers []anomalyMarker
	detectorComponentMap := api.tb.GetDetectorComponentMap()
	for _, a := range anomalies {
		if a.DetectorName == "" || a.Timestamp == 0 {
			continue
		}
		title, _ := observerdef.FormatAnomaly(a)
		markers = append(markers, anomalyMarker{
			Timestamp:         a.Timestamp,
			DetectorName:      a.DetectorName,
			DetectorComponent: detectorComponentMap[a.DetectorName],
			SourceSeriesID:    originalID,
			Title:             title,
		})
	}

	type pointOutput struct {
		Timestamp int64   `json:"timestamp"`
		Value     float64 `json:"value"`
	}

	type seriesResponse struct {
		ID        string          `json:"id"`
		Namespace string          `json:"namespace"`
		Name      string          `json:"name"`
		Host      string          `json:"host,omitempty"`
		Tags      []string        `json:"tags"`
		Points    []pointOutput   `json:"points"`
		Anomalies []anomalyMarker `json:"anomalies"`
	}

	resp := seriesResponse{
		ID:        originalID,
		Namespace: meta.Namespace,
		Name:      nameWithAgg,
		Host:      meta.Host,
		Tags:      series.Tags.UnsafeToReadOnlySliceString(),
		Points:    make([]pointOutput, len(series.Points)),
		Anomalies: markers,
	}

	for i, p := range series.Points {
		value := p.Value
		if math.IsInf(value, 0) || math.IsNaN(value) {
			value = 0
		}
		resp.Points[i] = pointOutput{Timestamp: p.Timestamp, Value: value}
	}

	api.writeJSON(w, resp)
}

// handleSeriesData returns data for a specific series by namespace/name path.
func (api *BenchAPI) handleSeriesData(w http.ResponseWriter, r *http.Request) {
	path := strings.TrimPrefix(r.URL.Path, "/api/series/")
	parts := strings.SplitN(path, "/", 2)

	if len(parts) < 2 {
		api.writeError(w, http.StatusBadRequest, "path should be /api/series/{namespace}/{name}")
		return
	}

	namespace := parts[0]
	nameWithAgg := parts[1]
	api.handleSeriesDataForSeries(w, namespace, nameWithAgg, "", nil, "")
}

func (api *BenchAPI) handleSeriesDataForSeries(w http.ResponseWriter, namespace, nameWithAgg, host string, tags []string, requestedID string) {
	seriesID := requestedID

	name := nameWithAgg
	agg := observerdef.AggregateAverage
	if idx := strings.LastIndex(nameWithAgg, ":"); idx != -1 {
		suffix := nameWithAgg[idx+1:]
		switch suffix {
		case "avg":
			agg = observerdef.AggregateAverage
		case "count":
			agg = observerdef.AggregateCount
		case "sum":
			agg = observerdef.AggregateSum
		default:
			// The colon may be part of the metric name rather than an aggregate
			// suffix. Keep the full name and the default Average aggregate.
			idx = -1
		}
		if idx != -1 {
			name = nameWithAgg[:idx]
		}
	}

	sv := api.tb.getStateView()
	if sv == nil {
		api.writeError(w, http.StatusServiceUnavailable, "no data loaded")
		return
	}
	storage := &stateViewStorage{sv: sv}

	// Find the series by namespace+name+tags.
	metas := storage.listSeriesForNamespace(namespace)
	var foundMeta *observerdef.SeriesMeta
	for i := range metas {
		m := &metas[i]
		if m.Name != name {
			continue
		}
		if (requestedID == "" || m.Host == host) && (tags == nil || compositeTagsMatch(m.Tags, tags)) {
			foundMeta = m
			break
		}
	}

	if foundMeta == nil {
		api.writeError(w, http.StatusNotFound, "series not found")
		return
	}

	series := storage.getSeriesByNumericID(foundMeta.Ref, agg)
	if series == nil {
		api.writeError(w, http.StatusNotFound, "series not found")
		return
	}

	if seriesID == "" {
		seriesID = strconv.Itoa(int(foundMeta.Ref)) + ":" + aggSuffix(agg)
	}

	type anomalyMarker struct {
		Timestamp         int64  `json:"timestamp"`
		DetectorName      string `json:"detectorName"`
		DetectorComponent string `json:"detectorComponent"`
		SourceSeriesID    string `json:"sourceSeriesId"`
		Title             string `json:"title"`
	}

	var markers []anomalyMarker
	sd := observerdef.SeriesDescriptor{
		Namespace: namespace,
		Name:      name,
		Host:      foundMeta.Host,
		Tags:      foundMeta.Tags,
		Aggregate: agg,
	}
	anomalies := api.tb.GetMetricsAnomaliesForSource(sd)
	detectorComponentMap := api.tb.GetDetectorComponentMap()
	for _, a := range anomalies {
		if a.DetectorName == "" || a.Timestamp == 0 {
			stdlog.Printf("skipping malformed anomaly marker for series %q: detector=%q ts=%d",
				seriesID, a.DetectorName, a.Timestamp)
			continue
		}
		title, _ := observerdef.FormatAnomaly(a)
		markers = append(markers, anomalyMarker{
			Timestamp:         a.Timestamp,
			DetectorName:      a.DetectorName,
			DetectorComponent: detectorComponentMap[a.DetectorName],
			SourceSeriesID:    seriesID,
			Title:             title,
		})
	}

	type pointOutput struct {
		Timestamp int64   `json:"timestamp"`
		Value     float64 `json:"value"`
	}

	type seriesResponse struct {
		ID        string          `json:"id"`
		Namespace string          `json:"namespace"`
		Name      string          `json:"name"`
		Host      string          `json:"host,omitempty"`
		Tags      []string        `json:"tags"`
		Points    []pointOutput   `json:"points"`
		Anomalies []anomalyMarker `json:"anomalies"`
	}

	resp := seriesResponse{
		ID:        seriesID,
		Namespace: namespace,
		Name:      nameWithAgg,
		Host:      foundMeta.Host,
		Tags:      foundMeta.Tags.UnsafeToReadOnlySliceString(),
		Points:    make([]pointOutput, len(series.Points)),
		Anomalies: markers,
	}

	for i, p := range series.Points {
		value := p.Value
		if math.IsInf(value, 0) || math.IsNaN(value) {
			value = 0
		}
		resp.Points[i] = pointOutput{Timestamp: p.Timestamp, Value: value}
	}

	api.writeJSON(w, resp)
}

// handleAnomalies returns all detected anomalies.
func (api *BenchAPI) handleAnomalies(w http.ResponseWriter, r *http.Request) {
	detectorFilter := r.URL.Query().Get("detector")

	type debugInfoResponse struct {
		BaselineStart  int64   `json:"baselineStart"`
		BaselineEnd    int64   `json:"baselineEnd"`
		BaselineMean   float64 `json:"baselineMean,omitempty"`
		BaselineMedian float64 `json:"baselineMedian,omitempty"`
		BaselineStddev float64 `json:"baselineStddev,omitempty"`
		BaselineMAD    float64 `json:"baselineMAD,omitempty"`
		Threshold      float64 `json:"threshold"`
		CurrentValue   float64 `json:"currentValue"`
		DeviationSigma float64 `json:"deviationSigma"`
	}

	type anomalyResponse struct {
		Source            string             `json:"source"`
		SourceSeriesID    string             `json:"sourceSeriesId"`
		DetectorName      string             `json:"detectorName"`
		DetectorComponent string             `json:"detectorComponent"`
		Title             string             `json:"title"`
		Description       string             `json:"description"`
		Host              string             `json:"host,omitempty"`
		Tags              []string           `json:"tags"`
		Timestamp         int64              `json:"timestamp"`
		DebugInfo         *debugInfoResponse `json:"debugInfo,omitempty"`
	}

	detectorComponentMap := api.tb.GetDetectorComponentMap()

	toResponse := func(a observerdef.Anomaly) anomalyResponse {
		title, description := observerdef.FormatAnomaly(a)
		resp := anomalyResponse{
			Source:            a.Source.String(),
			SourceSeriesID:    a.SourceRef.CompactID(),
			DetectorName:      a.DetectorName,
			DetectorComponent: detectorComponentMap[a.DetectorName],
			Title:             title,
			Description:       description,
			Host:              a.Source.Host,
			Tags:              a.Source.Tags.UnsafeToReadOnlySliceString(),
			Timestamp:         a.Timestamp,
		}
		if a.DebugInfo != nil {
			resp.DebugInfo = &debugInfoResponse{
				BaselineStart:  a.DebugInfo.BaselineStart,
				BaselineEnd:    a.DebugInfo.BaselineEnd,
				BaselineMean:   a.DebugInfo.BaselineMean,
				BaselineMedian: a.DebugInfo.BaselineMedian,
				BaselineStddev: a.DebugInfo.BaselineStddev,
				BaselineMAD:    a.DebugInfo.BaselineMAD,
				Threshold:      a.DebugInfo.Threshold,
				CurrentValue:   a.DebugInfo.CurrentValue,
				DeviationSigma: a.DebugInfo.DeviationSigma,
			}
		}
		return resp
	}

	var response []anomalyResponse

	if detectorFilter != "" {
		byDetector := api.tb.GetMetricsAnomaliesByDetector()
		if anomalies, ok := byDetector[detectorFilter]; ok {
			for _, a := range anomalies {
				if a.DetectorName == "" || a.Timestamp == 0 {
					continue
				}
				response = append(response, toResponse(a))
			}
		}
	} else {
		anomalies := api.tb.GetMetricsAnomalies()
		for _, a := range anomalies {
			if a.DetectorName == "" || a.Timestamp == 0 {
				continue
			}
			response = append(response, toResponse(a))
		}
	}

	api.writeJSON(w, response)
}

// handleLogAnomalies returns anomalies from log detectors.
func (api *BenchAPI) handleLogAnomalies(w http.ResponseWriter, r *http.Request) {
	detectorFilter := r.URL.Query().Get("detector")

	type logAnomalyResponse struct {
		Source       string   `json:"source"`
		DetectorName string   `json:"detectorName"`
		Title        string   `json:"title"`
		Description  string   `json:"description"`
		Tags         []string `json:"tags"`
		Timestamp    int64    `json:"timestamp"`
		Score        *float64 `json:"score,omitempty"`
	}

	var anomalies []observerdef.Anomaly
	if detectorFilter != "" {
		byDetector := api.tb.GetLogAnomaliesByDetector()
		anomalies = byDetector[detectorFilter]
	} else {
		anomalies = api.tb.GetLogAnomalies()
	}

	response := make([]logAnomalyResponse, 0, len(anomalies))
	for _, a := range anomalies {
		title, description := observerdef.FormatAnomaly(a)
		response = append(response, logAnomalyResponse{
			Source:       a.Source.String(),
			DetectorName: a.DetectorName,
			Title:        title,
			Description:  description,
			Tags:         a.Source.Tags.UnsafeToReadOnlySliceString(),
			Timestamp:    a.Timestamp,
			Score:        a.Score,
		})
	}

	api.writeJSON(w, response)
}

// handleLogs returns raw log entries with filtering and pagination.
func (api *BenchAPI) handleLogs(w http.ResponseWriter, r *http.Request) {
	query := parseLogsQuery(r.URL.Query())

	type logEntryResponse struct {
		TimestampMs int64    `json:"timestampMs"`
		Status      string   `json:"status"`
		Content     string   `json:"content"`
		Hostname    string   `json:"hostname"`
		Tags        []string `json:"tags"`
	}

	logs := api.tb.GetRawLogs()

	total := 0
	result := make([]logEntryResponse, 0, query.limit)
	for _, l := range logs {
		if !matchesLogsQuery(l, query) {
			continue
		}
		if total >= query.offset && len(result) < query.limit {
			tags := effectiveLogTags(l)
			ts := l.GetTimestampUnixMilli()
			result = append(result, logEntryResponse{
				TimestampMs: ts,
				Status:      l.GetStatus(),
				Content:     string(l.GetContent()),
				Hostname:    l.GetHostname(),
				Tags:        tags,
			})
		}
		total++
	}

	api.writeJSON(w, map[string]interface{}{
		"logs":   result,
		"total":  total,
		"limit":  query.limit,
		"offset": query.offset,
	})
}

// handleLogPatterns returns the list of log patterns.
func (api *BenchAPI) handleLogPatterns(w http.ResponseWriter, _ *http.Request) {
	api.writeJSON(w, api.tb.GetLogPatterns())
}

// handleLogsSummary returns lightweight summary data about logs.
func (api *BenchAPI) handleLogsSummary(w http.ResponseWriter, r *http.Request) {
	query := parseLogsQuery(r.URL.Query())
	logs := api.tb.GetRawLogs()

	totalCount := 0
	countByLevel := make(map[string]int)
	tagGroups := make(map[string]map[string]struct{})
	var minTs, maxTs int64

	for _, l := range logs {
		if !matchesLogsQuery(l, query) {
			continue
		}
		totalCount++
		countByLevel[l.GetStatus()]++
		ts := l.GetTimestampUnixMilli()
		if minTs == 0 || ts < minTs {
			minTs = ts
		}
		if ts > maxTs {
			maxTs = ts
		}
		for _, tag := range effectiveLogTags(l) {
			if idx := strings.Index(tag, ":"); idx > 0 {
				key := tag[:idx]
				if _, ok := tagGroups[key]; !ok {
					tagGroups[key] = make(map[string]struct{})
				}
				tagGroups[key][tag] = struct{}{}
			}
		}
	}

	const numBuckets = 100
	type histBucket struct {
		TimestampMs int64 `json:"timestampMs"`
		Count       int   `json:"count"`
	}

	histogram := make([]histBucket, 0)
	if totalCount > 0 && maxTs > minTs {
		bucketWidth := (maxTs - minTs + numBuckets) / numBuckets
		histogram = make([]histBucket, numBuckets)
		for i := range histogram {
			histogram[i].TimestampMs = minTs + int64(i)*bucketWidth
		}
		for _, l := range logs {
			if !matchesLogsQuery(l, query) {
				continue
			}
			ts := l.GetTimestampUnixMilli()
			idx := int((ts - minTs) / bucketWidth)
			if idx >= numBuckets {
				idx = numBuckets - 1
			}
			histogram[idx].Count++
		}
	} else if totalCount > 0 {
		histogram = []histBucket{{TimestampMs: minTs, Count: totalCount}}
	}

	sortedTagGroups := make(map[string][]string, len(tagGroups))
	for key, values := range tagGroups {
		group := make([]string, 0, len(values))
		for value := range values {
			group = append(group, value)
		}
		sort.Strings(group)
		sortedTagGroups[key] = group
	}

	api.writeJSON(w, map[string]interface{}{
		"totalCount":   totalCount,
		"countByLevel": countByLevel,
		"timeRange": map[string]int64{
			"start": minTs,
			"end":   maxTs,
		},
		"histogram": histogram,
		"tagGroups": sortedTagGroups,
	})
}

// handleCorrelations returns detected correlations.
func (api *BenchAPI) handleCorrelations(w http.ResponseWriter, _ *http.Request) {
	correlations := api.tb.GetCorrelations()

	type anomalyOutput struct {
		Source      string   `json:"source"`
		Title       string   `json:"title"`
		Description string   `json:"description"`
		Timestamp   int64    `json:"timestamp"`
		Score       *float64 `json:"score,omitempty"`
		Host        string   `json:"host,omitempty"`
		Tags        []string `json:"tags"`
	}

	type correlationResponse struct {
		Pattern         string          `json:"pattern"`
		Title           string          `json:"title"`
		MemberSeriesIDs []string        `json:"memberSeriesIds"`
		MetricNames     []string        `json:"metricNames"`
		Anomalies       []anomalyOutput `json:"anomalies"`
		FirstSeen       int64           `json:"firstSeen"`
		LastUpdated     int64           `json:"lastUpdated"`
	}

	response := make([]correlationResponse, len(correlations))
	for i, c := range correlations {
		anomalies := make([]anomalyOutput, len(c.Anomalies))
		for j, a := range c.Anomalies {
			tgs := a.Source.Tags.UnsafeToReadOnlySliceString()
			if tgs == nil {
				tgs = []string{}
			}
			title, description := observerdef.FormatAnomaly(a)
			anomalies[j] = anomalyOutput{
				Source:      a.Source.String(),
				Title:       title,
				Description: description,
				Timestamp:   a.Timestamp,
				Score:       a.Score,
				Host:        a.Source.Host,
				Tags:        tgs,
			}
		}

		memberIDs := make([]string, len(c.Members))
		for k, m := range c.Members {
			// Find SourceRef for this member.
			for _, a := range c.Anomalies {
				if a.Source.Key() == m.Key() {
					memberIDs[k] = a.SourceRef.CompactID()
					break
				}
			}
			if memberIDs[k] == "" {
				memberIDs[k] = m.Key()
			}
		}

		metricNames := make([]string, len(c.Members))
		for k, m := range c.Members {
			metricNames[k] = m.String()
		}

		response[i] = correlationResponse{
			Pattern:         c.Pattern,
			Title:           c.Title,
			MemberSeriesIDs: memberIDs,
			MetricNames:     metricNames,
			Anomalies:       anomalies,
			FirstSeen:       c.FirstSeen,
			LastUpdated:     c.LastUpdated,
		}
	}

	api.writeJSON(w, response)
}

// handleStats returns correlator statistics.
func (api *BenchAPI) handleStats(w http.ResponseWriter, _ *http.Request) {
	api.writeJSON(w, api.tb.GetCorrelatorStats())
}

// handleReports returns reported events.
func (api *BenchAPI) handleReports(w http.ResponseWriter, _ *http.Request) {
	events := api.tb.GetReportedEvents()
	if events == nil {
		events = []ReportedEvent{}
	}
	api.writeJSON(w, events)
}

// handleSendReport posts a specific ReportedEvent.
func (api *BenchAPI) handleSendReport(w http.ResponseWriter, r *http.Request) {
	if r.Method != "POST" {
		api.writeError(w, http.StatusMethodNotAllowed, "use POST")
		return
	}
	var req struct {
		Pattern   string `json:"pattern"`
		FirstSeen int64  `json:"firstSeen"`
	}
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
		api.writeError(w, http.StatusBadRequest, "invalid JSON: "+err.Error())
		return
	}
	if req.Pattern == "" {
		api.writeError(w, http.StatusBadRequest, "pattern is required")
		return
	}
	if err := api.tb.SendReportedEvent(req.Pattern, req.FirstSeen); err != nil {
		api.writeError(w, http.StatusInternalServerError, err.Error())
		return
	}
	api.writeJSON(w, map[string]string{"status": "sent"})
}

// handleComponentAction handles /api/components/{name}/{action}.
func (api *BenchAPI) handleComponentAction(w http.ResponseWriter, r *http.Request) {
	path := strings.TrimPrefix(r.URL.Path, "/api/components/")
	parts := strings.Split(path, "/")
	if len(parts) < 2 {
		api.writeError(w, http.StatusBadRequest, "expected /api/components/{name}/{action}")
		return
	}

	name := parts[0]
	action := parts[1]

	switch action {
	case "toggle":
		if r.Method != "POST" {
			api.writeError(w, http.StatusMethodNotAllowed, "use POST to toggle")
			return
		}
		if err := api.tb.ToggleComponent(name); err != nil {
			api.writeError(w, http.StatusBadRequest, err.Error())
			return
		}
		api.writeJSON(w, api.tb.GetStatus())
	case "data":
		if r.Method != "GET" {
			api.writeError(w, http.StatusMethodNotAllowed, "use GET for component data")
			return
		}
		data, enabled := api.tb.GetComponentData(name)
		api.writeJSON(w, map[string]interface{}{
			"enabled": enabled,
			"data":    data,
		})
	default:
		api.writeError(w, http.StatusBadRequest, "unknown action: "+action)
	}
}

// handleCompressedCorrelations returns compressed group descriptions.
func (api *BenchAPI) handleCompressedCorrelations(w http.ResponseWriter, r *http.Request) {
	threshold := 0.75
	if t := r.URL.Query().Get("threshold"); t != "" {
		if parsed, err := strconv.ParseFloat(t, 64); err == nil && parsed > 0 && parsed <= 1 {
			threshold = parsed
		}
	}
	groups := cloneCompressedGroups(api.tb.GetCompressedCorrelations(threshold))

	// Translate MemberSources from full keys to compact numeric IDs.
	sv := api.tb.getStateView()
	if sv != nil {
		storage := &stateViewStorage{sv: sv}
		for i := range groups {
			for j, src := range groups[i].MemberSources {
				groups[i].MemberSources[j] = storage.compactSeriesID(src)
			}
		}
	}

	api.writeJSON(w, groups)
}

// handleBenchmark returns replay statistics.
func (api *BenchAPI) handleBenchmark(w http.ResponseWriter, _ *http.Request) {
	stats := api.tb.GetReplayStats()
	if stats == nil {
		api.writeJSON(w, &ReplayStats{DetectorStats: map[string]DetectorProcessingStats{}})
		return
	}
	api.writeJSON(w, stats)
}

type scorerReportContributor struct {
	Name  string  `json:"name"`
	Share float64 `json:"share"`
}

type scorerReport struct {
	Timestamp    int64                     `json:"timestamp"`
	Contributors []scorerReportContributor `json:"contributors"`
}

type scorerInputResponse struct {
	ArrivalSecond     int64    `json:"arrivalSecond,omitempty"`
	LateAction        string   `json:"lateAction,omitempty"`
	ScoringSecond     int64    `json:"scoringSecond"`
	IsLog             bool     `json:"isLog,omitempty"`
	Source            string   `json:"source"`
	SourceSeriesID    string   `json:"sourceSeriesId,omitempty"`
	DetectorName      string   `json:"detectorName"`
	DetectorComponent string   `json:"detectorComponent,omitempty"`
	Title             string   `json:"title"`
	Description       string   `json:"description"`
	Host              string   `json:"host,omitempty"`
	Tags              []string `json:"tags"`
	Timestamp         int64    `json:"timestamp"`
}

// scorerDelayStats summarises a set of non-negative delays in seconds.
type scorerDelayStats struct {
	Count      int   `json:"count"`
	LateCount  int   `json:"late_count"`
	MinSecs    int64 `json:"min_secs"`
	MedianSecs int64 `json:"median_secs"`
	MaxSecs    int64 `json:"max_secs"`
}

type scorerScoreResponse struct {
	observerdef.AnomalyScoreState
	Available          bool                              `json:"available"`
	CooldownSecs       int64                             `json:"cooldown_secs"`
	Events             []severityeventsdef.SeverityEvent `json:"events"`
	Reports            []scorerReport                    `json:"reports"`
	Inputs             []scorerInputResponse             `json:"inputs,omitempty"`
	Mode               string                            `json:"mode,omitempty"`
	ReorderWindowSecs  int64                             `json:"reorder_window_secs,omitempty"`
	HistoryAvailable   bool                              `json:"history_available,omitempty"`
	InputDelay         *scorerDelayStats                 `json:"input_delay,omitempty"`
	HighCrossingDelay  *scorerDelayStats                 `json:"high_crossing_delay,omitempty"`
	OutsideWindowCount int                               `json:"outside_window_count"`
}

// replayRequest is the POST body for /api/scores/replay.
type replayRequest struct {
	observerdef.AnomalyScorerConfig
	CooldownSecs int64  `json:"cooldown_secs"`
	Mode         string `json:"mode,omitempty"`
	Scope        string `json:"scope,omitempty"`
}

type scopedTimelineInterval struct {
	Start int64 `json:"start"`
	End   int64 `json:"end"`
	Level int   `json:"level"`
}

type scopedTimelineRow struct {
	ID                       string                   `json:"id"`
	Kind                     string                   `json:"kind"`
	Label                    string                   `json:"label"`
	AnomalyCount             int                      `json:"anomaly_count"`
	MediumSecs               int64                    `json:"medium_secs"`
	HighSecs                 int64                    `json:"high_secs"`
	MaxLevel                 int                      `json:"max_level"`
	Intervals                []scopedTimelineInterval `json:"intervals"`
	HistoricalHighTimestamps []int64                  `json:"historical_high_timestamps,omitempty"`
}

type scopedTimelineResponse struct {
	Available     bool                `json:"available"`
	TimelineStart int64               `json:"timeline_start"`
	TimelineEnd   int64               `json:"timeline_end"`
	Rows          []scopedTimelineRow `json:"rows"`
}

func matchesReplayScope(a observerdef.Anomaly, scope string) bool {
	if scope == "" || scope == "global" {
		return true
	}
	kind, svc, ignored := observerimpl.ClassifyAnomalyScope(a, true)
	if ignored {
		return false
	}
	switch scope {
	case "host":
		return kind == severityeventsdef.ScopeKindHost
	case "workload":
		return kind == severityeventsdef.ScopeKindWorkload
	case "services":
		return kind == severityeventsdef.ScopeKindService
	default:
		target := strings.TrimPrefix(scope, "service:")
		return kind == severityeventsdef.ScopeKindService && svc == target
	}
}

func scopeUsesMetricDedup(scope string) bool {
	return scope == "host"
}

// Scorer replay modes: reordered replays the arrival trace with reordering,
// detection replays it without reordering, and change-point sorts by
// change-point timestamp (the retrospective ideal).
const (
	scorerReplayReordered      = "reordered"
	scorerReplayDetection      = "detection"
	scorerReplayChangePoint    = "change-point"
	testbenchReorderWindowSecs = 600
)

// handleScores returns the scorer history captured during the original replay.
// GET /api/scores
func (api *BenchAPI) handleScores(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodGet {
		api.writeError(w, http.StatusMethodNotAllowed, "use GET")
		return
	}
	api.writeJSON(w, api.tb.scorerSnapshot())
}

func (tb *Bench) scorerSnapshot() scorerScoreResponse {
	tb.mu.RLock()
	defer tb.mu.RUnlock()

	sv := tb.debug.StateView()
	if sv == nil {
		return scorerScoreResponse{}
	}
	history := sv.ScorerHistory()
	if !history.Available {
		return scorerScoreResponse{}
	}

	storage := tb.debug.StorageReader()
	reports := make([]scorerReport, 0, len(history.Reports))
	for _, report := range history.Reports {
		reports = append(reports, buildScorerReport(report.Timestamp, report.Contributors, storage))
	}

	detectorComponents := make(map[string]string)
	for _, detector := range sv.ListDetectors() {
		detectorComponents[detector.Name] = detector.Name
	}
	inputs := make([]scorerInputResponse, 0, len(history.Inputs))
	for _, input := range history.Inputs {
		anomaly := input.Anomaly
		title, description := observerdef.FormatAnomaly(anomaly)
		sourceSeriesID := ""
		if anomaly.SourceRef != nil {
			sourceSeriesID = anomaly.SourceRef.CompactID()
		}
		inputs = append(inputs, scorerInputResponse{
			ScoringSecond:     input.ScoringSecond,
			IsLog:             anomaly.Type == observerdef.AnomalyTypeLog,
			Source:            anomaly.Source.String(),
			SourceSeriesID:    sourceSeriesID,
			DetectorName:      anomaly.DetectorName,
			DetectorComponent: detectorComponents[anomaly.DetectorName],
			Title:             title,
			Description:       description,
			Host:              anomaly.Source.Host,
			Tags:              anomaly.Source.Tags.UnsafeToReadOnlySliceString(),
			Timestamp:         anomaly.Timestamp,
		})
	}

	return scorerScoreResponse{
		AnomalyScoreState: observerdef.AnomalyScoreState{
			Buckets: history.Buckets,
			Config:  history.Config,
		},
		Available:    true,
		CooldownSecs: history.CooldownSecs,
		Events:       history.Events,
		Reports:      reports,
		Inputs:       inputs,
	}
}

// handleScoresConfig returns the server-side default AnomalyScorerConfig so the UI
// never needs to hardcode threshold values. The response also includes
// cooldown so the Scorer tab can initialise its replay form correctly.
// GET /api/scores/config
func (api *BenchAPI) handleScoresConfig(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodGet {
		api.writeError(w, http.StatusMethodNotAllowed, "use GET")
		return
	}
	api.writeJSON(w, observerimpl.DefaultAnomalyScorerConfig())
}

// handleScoresReplay re-runs the scorer over the full retained raw-anomaly set
// using a config provided in the POST body. This lets the UI inspect scorer
// output without re-running detectors.
//
// POST /api/scores/replay   body: { ..., "cooldown": N, "mode": "reordered" }
func (api *BenchAPI) handleScoresReplay(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost {
		api.writeError(w, http.StatusMethodNotAllowed, "use POST")
		return
	}

	defaults := observerimpl.DefaultAnomalyScorerConfig()
	req := replayRequest{AnomalyScorerConfig: defaults.AnomalyScorerConfig, CooldownSecs: defaults.CooldownSecs}
	req.ReorderingWindowSecs = testbenchReorderWindowSecs
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
		api.writeError(w, http.StatusBadRequest, "invalid config: "+err.Error())
		return
	}
	if req.ScoringAlgorithm == "" {
		req.ScoringAlgorithm = defaults.ScoringAlgorithm
	} else if !observerimpl.ValidScoringAlgorithm(req.ScoringAlgorithm) {
		api.writeError(w, http.StatusBadRequest, fmt.Sprintf("invalid scoring_algorithm: %q", req.ScoringAlgorithm))
		return
	}
	// Replay always keeps all buckets so the UI can render the full time range.
	// math.MaxInt64 signals "unlimited" to the trim logic (which defaults to WindowSecs when 0).
	req.AnomalyScorerConfig.MaxBuckets = math.MaxInt64
	mode := req.Mode
	if mode != scorerReplayReordered && mode != scorerReplayDetection {
		mode = scorerReplayChangePoint
	}
	if mode != scorerReplayReordered {
		req.ReorderingWindowSecs = 0
		req.LateAnomalyBehavior = "clamp"
	}

	sv := api.tb.getStateView()
	if sv == nil {
		api.writeJSON(w, scorerScoreResponse{})
		return
	}

	// Include all anomalies with a valid timestamp, matching live-agent behaviour.
	// Log anomalies have no entry in DetectorThresholds and fall through to the
	// default level (Medium) — the same as any metric detector without explicit
	// thresholds. Filtering them out would diverge from production.
	raw := sv.Anomalies()
	anomalies := make([]observerdef.Anomaly, 0, len(raw))
	for _, a := range raw {
		if a.Timestamp == 0 {
			continue
		}
		anomalies = append(anomalies, a)
	}
	if len(anomalies) == 0 && (req.Scope == "" || req.Scope == "global") {
		api.writeJSON(w, scorerScoreResponse{
			AnomalyScoreState: observerdef.AnomalyScoreState{Config: req.AnomalyScorerConfig},
			Available:         true,
			CooldownSecs:      req.CooldownSecs,
			Mode:              mode,
		})
		return
	}

	if mode != scorerReplayChangePoint {
		history := sv.ScorerHistory()
		if !history.Available || len(history.Advances) == 0 {
			api.writeJSON(w, scorerScoreResponse{
				AnomalyScoreState: observerdef.AnomalyScoreState{Config: req.AnomalyScorerConfig},
				Available:         false,
				CooldownSecs:      req.CooldownSecs,
				Mode:              mode,
			})
			return
		}
		api.writeJSON(w, api.replayScoresFromArrivals(req, history, mode))
		return
	}

	// Change-point replay ignores arrival order.
	history := sv.ScorerHistory()
	var first, lastAnalyzed int64
	if len(anomalies) > 0 {
		sort.Slice(anomalies, func(i, j int) bool {
			return anomalies[i].Timestamp < anomalies[j].Timestamp
		})
		first = anomalies[0].Timestamp
		lastAnalyzed = anomalies[len(anomalies)-1].Timestamp
	}
	if history.Available {
		if len(history.Buckets) > 0 && (first == 0 || history.Buckets[0].Second < first) {
			first = history.Buckets[0].Second
		}
		if len(history.Advances) > 0 {
			lastAnalyzed = history.Advances[len(history.Advances)-1].DataTime
		}
	}

	filtered := anomalies[:0]
	for _, a := range anomalies {
		if matchesReplayScope(a, req.Scope) {
			filtered = append(filtered, a)
		}
	}
	anomalies = filtered
	if first == 0 && lastAnalyzed == 0 {
		api.writeJSON(w, scorerScoreResponse{
			AnomalyScoreState: observerdef.AnomalyScoreState{Config: req.AnomalyScorerConfig},
			Available:         true,
			CooldownSecs:      req.CooldownSecs,
			Mode:              mode,
		})
		return
	}

	scorerCfg := observerimpl.DefaultAnomalyScorerConfig()
	scorerCfg.AnomalyScorerConfig = req.AnomalyScorerConfig
	scorerCfg.CorrelationEvents = true
	scorerCfg.CooldownSecs = req.CooldownSecs
	scorer := observerimpl.NewAnomalyScorer(scorerCfg)
	scorer.SetDeduplicateByMetricName(scopeUsesMetricDedup(req.Scope))
	last := lastAnalyzed

	collector := &scorerEventCollector{}
	subscription, err := scorer.SubscribeSeverityEvents(severityeventsdef.SeverityEventsConfiguration{
		CooldownSecs: req.CooldownSecs,
	}, collector)
	if err != nil {
		api.writeError(w, http.StatusInternalServerError, "subscribe severity events: "+err.Error())
		return
	}
	defer subscription.Unsubscribe()

	ai := 0
	var reports []scorerReport
	storage := api.tb.debug.StorageReader()
	for sec := first; sec <= last; sec++ {
		for ai < len(anomalies) && anomalies[ai].Timestamp == sec {
			scorer.ProcessAnomaly(anomalies[ai])
			ai++
		}
		scorer.Advance(sec)
		for _, event := range scorer.PendingEvents() {
			if event.Kind != observerdef.CorrelatorEventEpisodeStarted {
				continue
			}
			reports = append(reports, buildScorerReport(event.Timestamp, event.Contributors, storage))
		}
	}

	// Return a wrapper that adds the collected events alongside the state snapshot.
	state := scorer.ScoreState()
	api.writeJSON(w, scorerScoreResponse{
		AnomalyScoreState: state,
		Available:         true,
		CooldownSecs:      req.CooldownSecs,
		Events:            collector.events,
		Reports:           reports,
		Mode:              mode,
	})
}

// replayScoresFromArrivals replays the recorded arrival trace through a fresh
// production scorer with the requested reordering settings.
func (api *BenchAPI) replayScoresFromArrivals(
	req replayRequest,
	history observerimpl.ScorerHistory,
	mode string,
) scorerScoreResponse {
	scorerCfg := observerimpl.DefaultAnomalyScorerConfig()
	scorerCfg.AnomalyScorerConfig = req.AnomalyScorerConfig
	scorerCfg.CorrelationEvents = true
	scorerCfg.CooldownSecs = req.CooldownSecs
	scorer := observerimpl.NewAnomalyScorer(scorerCfg)
	scorer.SetDeduplicateByMetricName(scopeUsesMetricDedup(req.Scope))

	collector := &scorerEventCollector{}
	subscription, err := scorer.SubscribeSeverityEvents(severityeventsdef.SeverityEventsConfiguration{
		CooldownSecs: req.CooldownSecs,
	}, collector)
	if err != nil {
		return scorerScoreResponse{Available: false, CooldownSecs: req.CooldownSecs, Mode: mode}
	}
	defer subscription.Unsubscribe()

	windowSecs := req.AnomalyScorerConfig.ReorderingWindowSecs
	behavior := req.AnomalyScorerConfig.LateAnomalyBehavior
	arrivalIdx := 0
	prevDataTime := int64(0)
	var inputs []scorerInputResponse
	var reports []scorerReport
	var inputDelays []int64
	outsideWindow := 0
	storage := api.tb.debug.StorageReader()

	for _, advance := range history.Advances {
		for arrivalIdx < advance.ArrivalEnd && arrivalIdx < len(history.Arrivals) {
			anomaly := history.Arrivals[arrivalIdx]
			if !matchesReplayScope(anomaly, req.Scope) {
				arrivalIdx++
				continue
			}
			scorer.ProcessAnomaly(anomaly)
			scoringSecond, lateAction := effectiveScoringSecond(
				anomaly.Timestamp, prevDataTime, advance.DataTime, windowSecs, behavior,
			)
			delay := max(0, advance.DataTime-anomaly.Timestamp)
			inputDelays = append(inputDelays, delay)
			if windowSecs > 0 && (lateAction == "clamped" || lateAction == "ignored") {
				outsideWindow++
			}
			inputs = append(inputs, buildScorerInput(anomaly, scoringSecond, advance.DataTime, lateAction))
			arrivalIdx++
		}
		scorer.Advance(advance.DataTime)
		for _, event := range scorer.PendingEvents() {
			if event.Kind != observerdef.CorrelatorEventEpisodeStarted {
				continue
			}
			reports = append(reports, buildScorerReport(event.Timestamp, event.Contributors, storage))
		}
		prevDataTime = advance.DataTime
	}

	var highDelays []int64
	for _, event := range collector.events {
		if event.ToLevel == severityeventsdef.SeverityHigh &&
			event.ToLevel > event.FromLevel && event.HistoricalTimestamp > 0 {
			highDelays = append(highDelays, max(0, event.Timestamp-event.HistoricalTimestamp))
		}
	}

	state := scorer.ScoreState()
	return scorerScoreResponse{
		AnomalyScoreState:  state,
		Available:          true,
		CooldownSecs:       req.CooldownSecs,
		Events:             collector.events,
		Reports:            reports,
		Inputs:             inputs,
		Mode:               mode,
		ReorderWindowSecs:  windowSecs,
		HistoryAvailable:   true,
		InputDelay:         newDelayStats(inputDelays),
		HighCrossingDelay:  newDelayStats(highDelays),
		OutsideWindowCount: outsideWindow,
	}
}

// effectiveScoringSecond mirrors the scorer's late-arrival handling.
func effectiveScoringSecond(anomalyTS, prevDataTime, dataTime, windowSecs int64, behavior string) (int64, string) {
	if anomalyTS > prevDataTime {
		return anomalyTS, ""
	}
	if windowSecs <= 0 {
		if behavior == "ignore" {
			return 0, "ignored"
		}
		return prevDataTime + 1, "clamped"
	}
	oldest := dataTime - windowSecs + 1
	if behavior == "ignore" && anomalyTS < oldest {
		return 0, "ignored"
	}
	if anomalyTS < oldest {
		return oldest, "clamped"
	}
	return anomalyTS, "reordered"
}

func buildScorerInput(
	anomaly observerdef.Anomaly,
	scoringSecond, arrivalSecond int64,
	lateAction string,
) scorerInputResponse {
	title, description := observerdef.FormatAnomaly(anomaly)
	sourceSeriesID := ""
	if anomaly.SourceRef != nil {
		sourceSeriesID = anomaly.SourceRef.CompactID()
	}
	return scorerInputResponse{
		ScoringSecond:  scoringSecond,
		ArrivalSecond:  arrivalSecond,
		LateAction:     lateAction,
		IsLog:          anomaly.Type == observerdef.AnomalyTypeLog,
		Source:         anomaly.Source.String(),
		SourceSeriesID: sourceSeriesID,
		DetectorName:   anomaly.DetectorName,
		Title:          title,
		Description:    description,
		Host:           anomaly.Source.Host,
		Tags:           anomaly.Source.Tags.UnsafeToReadOnlySliceString(),
		Timestamp:      anomaly.Timestamp,
	}
}

// newDelayStats builds min/median/max stats from a list of non-negative delays.
func newDelayStats(delays []int64) *scorerDelayStats {
	if len(delays) == 0 {
		return nil
	}
	sorted := append([]int64(nil), delays...)
	sort.Slice(sorted, func(i, j int) bool { return sorted[i] < sorted[j] })
	late := 0
	for _, d := range delays {
		if d > 0 {
			late++
		}
	}
	return &scorerDelayStats{
		Count:      len(delays),
		LateCount:  late,
		MinSecs:    sorted[0],
		MedianSecs: sorted[len(sorted)/2],
		MaxSecs:    sorted[len(sorted)-1],
	}
}

func buildScorerReport(
	timestamp int64,
	contributors []observerdef.ScorerContributor,
	storage observerdef.StorageReader,
) scorerReport {
	report := scorerReport{Timestamp: timestamp}
	if storage == nil {
		return report
	}
	for _, contributor := range contributors {
		meta := storage.GetSeriesMeta(contributor.Handle.Ref)
		if meta == nil {
			continue
		}
		contextValue, hasContext := storage.GetContext(contributor.Handle.Ref)
		var context *observerdef.MetricContext
		if hasContext {
			context = &contextValue
		}
		report.Contributors = append(report.Contributors, scorerReportContributor{
			Name:  scorerReportContributorName(meta, context, contributor.Handle.Aggregate),
			Share: contributor.Share,
		})
	}
	return report
}

// scorerReportContributorName presents log-derived metrics with the same
// readable example/pattern used by reporter events. The scorer UI otherwise
// displays the regular metric descriptor.
func scorerReportContributorName(meta *observerdef.SeriesMeta, context *observerdef.MetricContext, aggregate observerdef.Aggregate) string {
	if context != nil {
		switch meta.Namespace {
		case "log_metrics_extractor":
			if example := strings.TrimSpace(context.Example); example != "" {
				return logReportContributorName(example, meta.Host, meta.Tags)
			}
			if pattern := strings.TrimSpace(context.Pattern); pattern != "" {
				return logReportContributorName(pattern, meta.Host, meta.Tags)
			}
		case "log_pattern_extractor":
			if pattern := strings.TrimSpace(context.Pattern); pattern != "" {
				return logReportContributorName(pattern, meta.Host, meta.Tags)
			}
		}
	}
	return observerdef.SeriesDescriptor{
		Namespace: meta.Namespace,
		Name:      meta.Name,
		Host:      meta.Host,
		Tags:      meta.Tags,
		Aggregate: aggregate,
	}.DisplayName()
}

func logReportContributorName(name, host string, tags tagset.CompositeTags) string {
	name = "log: " + name
	if tags.Len() == 0 && host == "" {
		return name
	}
	var b strings.Builder
	b.WriteString(name)
	b.WriteString(" — {")
	if host != "" && !tags.Find(func(tag string) bool { return tag == "host:"+host }) {
		b.WriteString("host:")
		b.WriteString(host)
		if tags.Len() > 0 {
			b.WriteByte(',')
		}
	}
	b.WriteString(tags.Join(","))
	b.WriteByte('}')
	return b.String()
}

// scorerEventCollector implements severityeventsdef.SeverityEventListener, accumulating
// every severity transition fired by the scorer's per-subscription state machine.
type scorerEventCollector struct {
	events []severityeventsdef.SeverityEvent
}

func (c *scorerEventCollector) OnSeverityTransition(evt severityeventsdef.SeverityEvent) {
	c.events = append(c.events, evt)
}

type scopedTimelineScopeID struct {
	kind severityeventsdef.ScopeKind
	key  severityeventsdef.ScopeKey
}

type scopedTimelineRecorder struct {
	events []severityeventsdef.ScopedSeverityEvent
}

func (r *scopedTimelineRecorder) OnScopedSeverityTransition(evt severityeventsdef.ScopedSeverityEvent) {
	r.events = append(r.events, evt)
}

// handleScoresScoped replays the retained anomalies through a scopedAnomalyScorer
// and returns per-scope (host, workload, and per-service) severity intervals.
//
// POST /api/scores/scoped
func (api *BenchAPI) handleScoresScoped(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost {
		api.writeError(w, http.StatusMethodNotAllowed, "use POST")
		return
	}

	defaults := observerimpl.DefaultAnomalyScorerConfig()
	req := replayRequest{AnomalyScorerConfig: defaults.AnomalyScorerConfig, CooldownSecs: defaults.CooldownSecs}
	req.ReorderingWindowSecs = testbenchReorderWindowSecs
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
		api.writeError(w, http.StatusBadRequest, "invalid config: "+err.Error())
		return
	}
	mode := req.Mode
	if mode != scorerReplayReordered && mode != scorerReplayDetection {
		mode = scorerReplayChangePoint
	}
	if mode != scorerReplayReordered {
		req.ReorderingWindowSecs = 0
		req.LateAnomalyBehavior = "clamp"
	}

	sv := api.tb.getStateView()
	if sv == nil {
		api.writeJSON(w, scopedTimelineResponse{})
		return
	}

	scorerCfg := observerimpl.DefaultAnomalyScorerConfig()
	scorerCfg.AnomalyScorerConfig = req.AnomalyScorerConfig
	scorerCfg.CooldownSecs = req.CooldownSecs
	scopedScorer := observerimpl.NewScopedAnomalyScorer(observerimpl.ScopedAnomalyScorerConfig{
		Scorer:                 scorerCfg,
		HostScoringEnabled:     true,
		WorkloadScoringEnabled: true,
		MaxScopes:              512,
		IdleEvictionSec:        86400,
	})

	recorder := &scopedTimelineRecorder{}
	sub, err := scopedScorer.SubscribeScopedSeverityEvents(severityeventsdef.SeverityEventsConfiguration{
		CooldownSecs: req.CooldownSecs,
	}, recorder)
	if err != nil {
		api.writeError(w, http.StatusInternalServerError, "subscribe scoped severity events: "+err.Error())
		return
	}
	defer sub.Unsubscribe()

	counts := make(map[scopedTimelineScopeID]int)
	knownServices := make(map[severityeventsdef.ScopeKey]string)
	trackAnomaly := func(a observerdef.Anomaly) {
		kind, svc, ignored := observerimpl.ClassifyAnomalyScope(a, true)
		if ignored {
			return
		}
		switch kind {
		case severityeventsdef.ScopeKindHost:
			counts[scopedTimelineScopeID{kind: severityeventsdef.ScopeKindHost}]++
		case severityeventsdef.ScopeKindWorkload:
			counts[scopedTimelineScopeID{kind: severityeventsdef.ScopeKindWorkload}]++
		case severityeventsdef.ScopeKindService:
			k := severityeventsdef.ScopeKeyForService(svc)
			knownServices[k] = svc
			counts[scopedTimelineScopeID{kind: severityeventsdef.ScopeKindService, key: k}]++
		}
	}

	var timelineStart, timelineEnd int64
	if mode != scorerReplayChangePoint {
		history := sv.ScorerHistory()
		if !history.Available || len(history.Advances) == 0 {
			api.writeJSON(w, scopedTimelineResponse{Available: false})
			return
		}
		timelineStart = history.Advances[0].DataTime
		timelineEnd = history.Advances[len(history.Advances)-1].DataTime
		arrivalIdx := 0
		for _, advance := range history.Advances {
			for arrivalIdx < advance.ArrivalEnd && arrivalIdx < len(history.Arrivals) {
				anomaly := history.Arrivals[arrivalIdx]
				trackAnomaly(anomaly)
				scopedScorer.ProcessAnomaly(anomaly)
				arrivalIdx++
			}
			scopedScorer.Advance(advance.DataTime)
		}
	} else {
		raw := sv.Anomalies()
		anomalies := make([]observerdef.Anomaly, 0, len(raw))
		for _, a := range raw {
			if a.Timestamp > 0 {
				anomalies = append(anomalies, a)
			}
		}
		sort.Slice(anomalies, func(i, j int) bool {
			return anomalies[i].Timestamp < anomalies[j].Timestamp
		})
		history := sv.ScorerHistory()
		if len(anomalies) > 0 {
			timelineStart = anomalies[0].Timestamp
			timelineEnd = anomalies[len(anomalies)-1].Timestamp
		}
		if history.Available {
			if len(history.Buckets) > 0 && (timelineStart == 0 || history.Buckets[0].Second < timelineStart) {
				timelineStart = history.Buckets[0].Second
			}
			if len(history.Advances) > 0 {
				timelineEnd = history.Advances[len(history.Advances)-1].DataTime
			}
		}
		if timelineStart == 0 && timelineEnd == 0 {
			api.writeJSON(w, scopedTimelineResponse{Available: true})
			return
		}
		ai := 0
		for sec := timelineStart; sec <= timelineEnd; sec++ {
			for ai < len(anomalies) && anomalies[ai].Timestamp == sec {
				trackAnomaly(anomalies[ai])
				scopedScorer.ProcessAnomaly(anomalies[ai])
				ai++
			}
			scopedScorer.Advance(sec)
		}
	}

	events := recorder.events
	sort.SliceStable(events, func(i, j int) bool {
		return events[i].Event.Timestamp < events[j].Event.Timestamp
	})

	scopeSet := make(map[scopedTimelineScopeID]struct{})
	scopeSet[scopedTimelineScopeID{kind: severityeventsdef.ScopeKindHost}] = struct{}{}
	scopeSet[scopedTimelineScopeID{kind: severityeventsdef.ScopeKindWorkload}] = struct{}{}
	for id := range counts {
		scopeSet[id] = struct{}{}
	}
	for _, evt := range events {
		scopeSet[scopedTimelineScopeID{kind: evt.ScopeKind, key: evt.ScopeKey}] = struct{}{}
	}

	byScope := make(map[scopedTimelineScopeID][]severityeventsdef.SeverityEvent, len(scopeSet))
	for _, evt := range events {
		id := scopedTimelineScopeID{kind: evt.ScopeKind, key: evt.ScopeKey}
		byScope[id] = append(byScope[id], evt.Event)
	}

	rows := make([]scopedTimelineRow, 0, len(scopeSet))
	for id := range scopeSet {
		var rowID, kindStr, label string
		switch id.kind {
		case severityeventsdef.ScopeKindHost:
			rowID = "host"
			kindStr = "host"
			label = "Host"
		case severityeventsdef.ScopeKindWorkload:
			rowID = "workload"
			kindStr = "workload"
			label = "Workload"
		default:
			svc := knownServices[id.key]
			if svc == "" {
				svc = fmt.Sprintf("scope:%d", id.key)
			}
			rowID = "service:" + svc
			kindStr = "service"
			label = svc
		}

		var intervals []scopedTimelineInterval
		var historicalHighs []int64
		var medSecs, highSecs int64
		var maxLvl int
		curLvl := severityeventsdef.SeverityLow
		curStart := timelineStart
		for _, ev := range byScope[id] {
			if ev.ToLevel == severityeventsdef.SeverityHigh && ev.ToLevel > ev.FromLevel && ev.HistoricalTimestamp > 0 {
				if len(historicalHighs) == 0 || historicalHighs[len(historicalHighs)-1] != ev.HistoricalTimestamp {
					historicalHighs = append(historicalHighs, ev.HistoricalTimestamp)
				}
			}
			ts := max(ev.Timestamp, curStart)
			if curLvl > severityeventsdef.SeverityLow && ts > curStart {
				dt := ts - curStart
				if curLvl == severityeventsdef.SeverityMedium {
					medSecs += dt
				} else if curLvl == severityeventsdef.SeverityHigh {
					highSecs += dt
				}
				intervals = append(intervals, scopedTimelineInterval{
					Start: curStart,
					End:   ts,
					Level: int(curLvl),
				})
			}
			curLvl = ev.ToLevel
			if int(curLvl) > maxLvl {
				maxLvl = int(curLvl)
			}
			curStart = ts
		}
		if curLvl > severityeventsdef.SeverityLow && timelineEnd > curStart {
			dt := timelineEnd - curStart
			if curLvl == severityeventsdef.SeverityMedium {
				medSecs += dt
			} else if curLvl == severityeventsdef.SeverityHigh {
				highSecs += dt
			}
			intervals = append(intervals, scopedTimelineInterval{
				Start: curStart,
				End:   timelineEnd,
				Level: int(curLvl),
			})
		}

		rows = append(rows, scopedTimelineRow{
			ID:                       rowID,
			Kind:                     kindStr,
			Label:                    label,
			AnomalyCount:             counts[id],
			MediumSecs:               medSecs,
			HighSecs:                 highSecs,
			MaxLevel:                 maxLvl,
			Intervals:                intervals,
			HistoricalHighTimestamps: historicalHighs,
		})
	}

	sort.Slice(rows, func(i, j int) bool {
		order := func(k string) int {
			switch k {
			case "host":
				return 0
			case "workload":
				return 1
			default:
				return 2
			}
		}
		oi, oj := order(rows[i].Kind), order(rows[j].Kind)
		if oi != oj {
			return oi < oj
		}
		if rows[i].MaxLevel != rows[j].MaxLevel {
			return rows[i].MaxLevel > rows[j].MaxLevel
		}
		if rows[i].HighSecs != rows[j].HighSecs {
			return rows[i].HighSecs > rows[j].HighSecs
		}
		if rows[i].MediumSecs != rows[j].MediumSecs {
			return rows[i].MediumSecs > rows[j].MediumSecs
		}
		return rows[i].Label < rows[j].Label
	})

	api.writeJSON(w, scopedTimelineResponse{
		Available:     true,
		TimelineStart: timelineStart,
		TimelineEnd:   timelineEnd,
		Rows:          rows,
	})
}

// writeJSON writes a JSON response.
func (api *BenchAPI) writeJSON(w http.ResponseWriter, data interface{}) {
	w.Header().Set("Content-Type", "application/json")
	if err := json.NewEncoder(w).Encode(data); err != nil {
		stdlog.Printf("Failed to encode JSON: %v", err)
		http.Error(w, `{"error":"encoding error"}`, http.StatusInternalServerError)
	}
}

// writeError writes an error response.
func (api *BenchAPI) writeError(w http.ResponseWriter, status int, message string) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(status)
	_ = json.NewEncoder(w).Encode(map[string]string{"error": message})
}

// handleSSE needs the SSEClient struct from testbenchimpl - ensure it uses correct fields.
var _ = (*testbenchimpl.SSEClient)(nil)
