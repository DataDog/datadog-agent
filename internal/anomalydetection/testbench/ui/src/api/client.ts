// API client for the observer test bench

const API_BASE = '/api';

export type SeriesID = string & { readonly __seriesIdBrand: unique symbol };
export type MetricName = string & { readonly __metricNameBrand: unique symbol };

export interface ServerConfig {
  components: Record<string, boolean>;
  useMetricPipeline?: boolean;
  /** When true, scenarios load log rows only (no parquet metrics / trace stats). */
  logsOnly?: boolean;
}

export interface EpisodePhase {
  start: string;
  end: string;
}

export interface EpisodeScenario {
  app_name: string;
  description: string;
  long_description: string;
}

export interface NoFaultEvaluation {
  mode: 'no_faults';
  false_positives: number;
  evaluation_window: EpisodePhase;
  episodes: { pattern: string; period_start: number; period_end: number }[];
}

export interface EpisodeInfo {
  mode?: string;
  expectation?: string;
  evaluation_window?: EpisodePhase;
  episode: string;
  name?: string;
  status?: string;
  cycle: number;
  scenario: EpisodeScenario;
  environment: string;
  execution_id: string;
  success: boolean;
  start_time: string;
  end_time: string;
  warmup?: EpisodePhase;
  baseline?: EpisodePhase;
  disruption?: EpisodePhase;
  cooldown?: EpisodePhase;
}

export interface StatusResponse {
  ready: boolean;
  noFaultEvaluation?: NoFaultEvaluation;
  evaluationError?: string;
  scenario: string | null;
  seriesCount: number;
  anomalyCount: number;
  logAnomalyCount: number;
  componentCount: number;
  correlatorsProcessing: boolean;
  scenarioStart?: number;
  scenarioEnd?: number;
  episodeInfo?: EpisodeInfo;
  serverConfig: ServerConfig;
  baseline?: {
    enabled: boolean;
    durationSec: number;
    muteNoisyMetrics: boolean;
    started: boolean;
    startSec?: number;
    analyzedThroughSec?: number;
    allComplete: boolean;
    mutedCount: number;
    active: boolean;
    windowEndSec?: number;
    mutedSeries?: string[];
    detectors?: BaselineDetectorStatus[];
  };
}

export interface BaselineDetectorStatus {
  name: string;
  ready: boolean;
  warmupEndSec?: number;
  baselineEndSec?: number;
  completed: boolean;
  mutedCount: number;
}

export interface ScenarioInfo {
  name: string;
  path: string;
  hasParquet: boolean;
  hasLogs: boolean;
  hasEvents: boolean;
}

export interface ComponentInfo {
  name: string;
  displayName: string;
  category: 'detector' | 'correlator' | 'processing';
  enabled: boolean;
  /** Active hyperparameter values, present when the component has a typed config. */
  config?: Record<string, unknown>;
}

export interface SeriesInfo {
	id: SeriesID;
	namespace: string;
	name: string;
	host?: string;
	tags: string[];
  pointCount: number;
  /** True when the series lives in an extractor storage namespace (log-derived metrics). */
  virtual?: boolean;
  /** Telemetry metrics: counter deltas use :sum and cumulative display; gauges use the selected aggregation. */
  metricKind?: 'gauge' | 'counter';
  /** Recorded input metric types for this series, when available. */
  metricTypes?: string[];
}

export interface Point {
  timestamp: number;
  value: number;
}

export interface AnomalyMarker {
  timestamp: number;
  detectorName: string;
  detectorComponent?: string;
  sourceSeriesId?: SeriesID;
  title: string;
}

export interface SeriesData {
	id: SeriesID;
	namespace: string;
	name: string;
	host?: string;
	tags: string[];
  points: Point[];
  anomalies: AnomalyMarker[];
}

export interface AnomalyDebugInfo {
  baselineStart: number;
  baselineEnd: number;
  baselineMean?: number;
  baselineMedian?: number;
  baselineStddev?: number;
  baselineMAD?: number;
  threshold: number;
  currentValue: number;
  deviationSigma: number;
}

export interface Anomaly {
  source: MetricName;
  sourceSeriesId?: SeriesID;
  detectorName: string;
  detectorComponent?: string;
  title: string;
	description: string;
	host?: string;
	tags: string[];
  timestamp: number;
  /** Effective scorer second in detection-time mode. */
  scoringSecond?: number;
  arrivalSecond?: number;
  lateAction?: string;
  debugInfo?: AnomalyDebugInfo;
}

// LogEntry is a raw log entry stored in the testbench.
export interface LogEntry {
  timestampMs: number;
  status: string;   // "error", "warn", "info", "debug", etc.
  content: string;
  tags: string[];
}

// LogsResponse is the paginated response from /api/logs.
export interface LogsResponse {
  logs: LogEntry[];
  total: number;
  limit: number;
  offset: number;
}

export type LogKind = 'all' | 'raw' | 'telemetry';

// LogsSummary is the summary response from /api/logs/summary.
export interface LogsSummary {
  totalCount: number;
  countByLevel: Record<string, number>;
  timeRange: { start: number; end: number };
  histogram: { timestampMs: number; count: number }[];
  tagGroups: Record<string, string[]>;
}

// LogPattern describes a detected log pattern cluster with its count metric series.
export interface LogPattern {
  hash: string;
  patternString: string;  // human-readable, e.g. "GET /api/* 200"
  exampleLog: string;
  count: number;
  seriesIDs: string[];    // compact series IDs for the count timeseries
}

// LogAnomaly is an anomaly emitted directly by a log detector (not via metrics detection).
export interface LogAnomaly {
  source: string;
  detectorName: string;
  title: string;
  description: string;
  tags: string[];
  timestamp: number;
  /** Effective scorer second in detection-time mode. */
  scoringSecond?: number;
  arrivalSecond?: number;
  lateAction?: string;
  score?: number;
}

export interface Correlation {
  pattern: string;
  title: string;
  memberSeriesIds: SeriesID[];
  metricNames: MetricName[];
  anomalies: {
    source: MetricName;
    title: string;
    description: string;
    timestamp: number;
    host?: string;
    tags: string[];
  }[];
  firstSeen: number;
  lastUpdated: number;
}

/** Datadog-style incident event (mirrors headless JSON `reports` entries). */
export interface ReportEvent {
  pattern: string;
  title: string;
  message: string;
  tags: string[];
  firstSeen: number;
  lastUpdated: number;
  formattedTime: string;
}



// Compressed group description from trie-based metric compression
export interface MetricPattern {
  pattern: string;
  matched: number;
  universe: number;
  precision: number;
}

export interface CompressedGroup {
  correlator: string;
  groupId: string;
  title: string;
  commonTags: Record<string, string>;
  patterns: MetricPattern[];
  memberSources: SeriesID[];
  seriesCount: number;
  precision: number;
  firstSeen?: number;
  lastUpdated?: number;
}

// Generic component data response
export interface ComponentDataResponse {
  enabled: boolean;
  data: unknown;
}

// Replay progress (lock-free, available during load).
export interface ReplayProgress {
  phase: string; // "", "loading", "detecting", "done"
  timestampsDone: number;
  timestampsTotal: number;
  advances: number;
  anomalies: number;
}

// Stats response from correlators
export interface CorrelatorStats {
  [key: string]: Record<string, unknown>;
}

export interface DetectorProcessingStats {
  name: string;
  kind: 'detector' | 'correlator' | 'extractor' | '';
  count: number;
  avg_ns: number;
  median_ns: number;
  p99_ns: number;
  total_ns: number;
}

export interface ReplayStats {
  detector_stats: Record<string, DetectorProcessingStats>;
  input_metrics_count: number;
  input_metrics_cardinality: number;
  input_logs_count: number;
  input_anomalies_count: number;
}

// ---- Scoring pipeline telemetry (matches observer/def ScoreState in Go) ----

export type LateBehavior = 'clamp' | 'ignore';

export type ScoringAlgorithm = 'max_weight_saturation' | 'mean_saturation';

/** Tunable parameters for the anomaly scoring pipeline. */
export interface ScorerConfig {
  alpha: number;
  saturation_k: number;
  low_threshold: number;
  high_threshold: number;
  margin_pct: number;
  /** Bounded reordering window for late evidence; 0 disables replay. */
  anomaly_reordering_window_secs?: number;
  /** How late evidence older than the reordering window is handled. */
  late_anomaly_behavior?: LateBehavior;
  /** Input combination formula used before EWMA smoothing. */
  scoring_algorithm?: ScoringAlgorithm;
  /** Minimum seconds between de-escalation callbacks. Included in /api/scores/config response. */
  cooldown_secs: number;
  /** Per-detector score-to-level thresholds: [low, medium, high, xhigh]. */
  detector_thresholds?: Record<string, [number, number, number, number]>;
}

/** Per-second telemetry bucket from the Go scorer. */
export interface ScoreBucket {
  second: number;
  bins: [number, number, number, number, number]; // [VeryLow, Low, Medium, High, XHigh]
  count: number;
  weight_sum: number;
  ewma: number;
}

/** A severity state-machine transition. */
export interface SeverityEvent {
  timestamp: number;
  /** Corrected historical High crossing, when the transition was delivered late. */
  historical_timestamp?: number;
  from_level: number;
  to_level: number;
}

/** Contributor report captured when the scorer opens an episode. */
export interface ScorerReport {
  timestamp: number;
  contributors: Array<{
    name: string;
    share: number;
  }>;
}

/** An anomaly as consumed by the scorer during the original replay. */
export interface ScorerInput {
  scoringSecond: number;
  arrivalSecond?: number;
  lateAction?: string;
  isLog?: boolean;
  source: string;
  sourceSeriesId?: SeriesID;
  detectorName: string;
  detectorComponent?: string;
  title: string;
  description: string;
  host?: string;
  tags: string[];
  timestamp: number;
}

/** Min/median/max summary for a set of non-negative delays. */
export interface DelayStats {
  count: number;
  late_count: number;
  min_secs: number;
  median_secs: number;
  max_secs: number;
}

/** Full snapshot of the scorer's state — what /api/scores returns. */
export interface ScoreState {
  buckets: ScoreBucket[];
  events: SeverityEvent[];
  reports?: ScorerReport[];
  config: ScorerConfig;
  available?: boolean;
  cooldown_secs?: number;
  inputs?: ScorerInput[];
  mode?: string;
  reorder_window_secs?: number;
  history_available?: boolean;
  input_delay?: DelayStats;
  high_crossing_delay?: DelayStats;
  outside_window_count?: number;
}

export interface ScopedTimelineInterval {
  start: number;
  end: number;
  level: number;
}

export interface ScopedTimelineRow {
  id: string;
  kind: 'host' | 'workload' | 'service';
  label: string;
  anomaly_count: number;
  medium_secs: number;
  high_secs: number;
  max_level: number;
  intervals?: ScopedTimelineInterval[];
  historical_high_timestamps?: number[];
}

export interface ScopedTimelineResponse {
  available: boolean;
  timeline_start: number;
  timeline_end: number;
  rows: ScopedTimelineRow[];
}

class ApiClient {
  private async fetch<T>(path: string, options?: RequestInit): Promise<T> {
    const response = await fetch(`${API_BASE}${path}`, options);
    if (!response.ok) {
      const error = await response.json().catch(() => ({ error: response.statusText }));
      throw new Error(error.error || 'API request failed');
    }
    return response.json();
  }

  async getStatus(): Promise<StatusResponse> {
    return this.fetch('/status');
  }

  async getProgress(): Promise<ReplayProgress> {
    return this.fetch('/progress');
  }

  async getScenarios(): Promise<ScenarioInfo[]> {
    return this.fetch('/scenarios');
  }

  async loadScenario(name: string): Promise<{ status: string; scenario: string }> {
    return this.fetch(`/scenarios/${encodeURIComponent(name)}/load`, {
      method: 'POST',
    });
  }

  async getComponents(): Promise<ComponentInfo[]> {
    return this.fetch('/components');
  }

  async toggleComponent(name: string): Promise<StatusResponse> {
    return this.fetch(`/components/${encodeURIComponent(name)}/toggle`, {
      method: 'POST',
    });
  }

  async getSeries(): Promise<SeriesInfo[]> {
    return this.fetch('/series');
  }

  async getSeriesData(namespace: string, name: string): Promise<SeriesData> {
    return this.fetch(`/series/${encodeURIComponent(namespace)}/${encodeURIComponent(name)}`);
  }

  async getSeriesDataByID(id: string): Promise<SeriesData> {
    return this.fetch(`/series/id/${encodeURIComponent(id)}`);
  }

  async getAnomalies(detector?: string): Promise<Anomaly[]> {
    const params = detector ? `?detector=${encodeURIComponent(detector)}` : '';
    return this.fetch(`/anomalies${params}`);
  }

  async getLogPatterns(): Promise<LogPattern[]> {
    return this.fetch('/log-patterns');
  }

  async getLogs(params?: { kind?: LogKind; level?: string; start?: number; end?: number; limit?: number; offset?: number; tags?: string; pattern?: string }): Promise<LogsResponse> {
    const searchParams = new URLSearchParams();
    if (params?.kind) searchParams.set('kind', params.kind);
    if (params?.level) searchParams.set('level', params.level);
    if (params?.start !== undefined) searchParams.set('start', String(params.start));
    if (params?.end !== undefined) searchParams.set('end', String(params.end));
    if (params?.limit !== undefined) searchParams.set('limit', String(params.limit));
    if (params?.offset !== undefined) searchParams.set('offset', String(params.offset));
    if (params?.tags) searchParams.set('tags', params.tags);
    if (params?.pattern) searchParams.set('pattern', params.pattern);
    const qs = searchParams.toString();
    return this.fetch(`/logs${qs ? '?' + qs : ''}`);
  }

  async getLogsSummary(params?: { kind?: LogKind; level?: string; start?: number; end?: number; tags?: string; pattern?: string }): Promise<LogsSummary> {
    const searchParams = new URLSearchParams();
    if (params?.kind) searchParams.set('kind', params.kind);
    if (params?.level) searchParams.set('level', params.level);
    if (params?.start !== undefined) searchParams.set('start', String(params.start));
    if (params?.end !== undefined) searchParams.set('end', String(params.end));
    if (params?.tags) searchParams.set('tags', params.tags);
    if (params?.pattern) searchParams.set('pattern', params.pattern);
    const qs = searchParams.toString();
    return this.fetch(`/logs/summary${qs ? '?' + qs : ''}`);
  }

  async getLogAnomalies(detector?: string): Promise<LogAnomaly[]> {
    const params = detector ? `?detector=${encodeURIComponent(detector)}` : '';
    return this.fetch(`/log-anomalies${params}`);
  }

  async getCorrelations(): Promise<Correlation[]> {
    return this.fetch('/correlations');
  }

  async getReports(): Promise<ReportEvent[]> {
    return this.fetch('/reports');
  }

  async sendReport(pattern: string, firstSeen: number): Promise<void> {
    await this.fetch('/reports/send', {
      method: 'POST',
      headers: { 'Content-Type': 'application/json' },
      body: JSON.stringify({ pattern, firstSeen }),
    });
  }

  async getComponentData(name: string): Promise<ComponentDataResponse> {
    return this.fetch(`/components/${encodeURIComponent(name)}/data`);
  }

  async getCompressedCorrelations(threshold?: number): Promise<CompressedGroup[]> {
    const params = threshold !== undefined ? `?threshold=${threshold}` : '';
    return this.fetch(`/correlations/compressed${params}`);
  }

  async getStats(): Promise<CorrelatorStats> {
    return this.fetch('/stats');
  }

  async getBenchmarkStats(): Promise<ReplayStats> {
    return this.fetch('/benchmark');
  }

  async getScores(): Promise<ScoreState> {
    return this.fetch('/scores');
  }

  async getScoresConfig(): Promise<ScorerConfig> {
    return this.fetch('/scores/config');
  }

  async replayScores(config: ScorerConfig, mode?: string, scope?: string): Promise<ScoreState> {
    return this.fetch('/scores/replay', {
      method: 'POST',
      headers: { 'Content-Type': 'application/json' },
      body: JSON.stringify({ ...config, mode, scope }),
    });
  }

  async getScopedTimeline(config: ScorerConfig, mode?: string): Promise<ScopedTimelineResponse> {
    return this.fetch('/scores/scoped', {
      method: 'POST',
      headers: { 'Content-Type': 'application/json' },
      body: JSON.stringify({ ...config, mode }),
    });
  }

}

export const api = new ApiClient();
