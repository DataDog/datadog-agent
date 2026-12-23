import { useEffect, useMemo, useState } from 'react';
import type { ScopedTimelineResponse, ScopedTimelineRow } from '../api/client';
import type { PhaseMarker, TimeRange } from './ChartWithAnomalyDetails';

const LABEL_COL_W = 220;
const ROW_H = 24;
const AXIS_H = 22;

function formatUTC(ts: number): string {
  return new Date(ts * 1000).toISOString().slice(11, 19);
}

function formatDur(secs: number): string {
  if (secs < 60) return `${secs}s`;
  const m = Math.floor(secs / 60);
  const s = secs % 60;
  return s > 0 ? `${m}m${s}s` : `${m}m`;
}

export function ScopedSeverityTimeline({
  data,
  loading,
  selectedScope,
  onSelectScope,
  phaseMarkers = [],
  timeRange,
}: {
  data: ScopedTimelineResponse | null;
  loading: boolean;
  selectedScope: string;
  onSelectScope: (scope: string) => void;
  phaseMarkers?: PhaseMarker[];
  timeRange?: TimeRange | null;
}) {
  const [containerEl, setContainerEl] = useState<HTMLDivElement | null>(null);
  const [totalW, setTotalW] = useState(800);
  const [hoverInfo, setHoverInfo] = useState<{
    row: ScopedTimelineRow;
    kind: 'interval' | 'historical_high';
    level?: number;
    start: number;
    end: number;
    x: number;
    y: number;
  } | null>(null);

  useEffect(() => {
    if (!containerEl) return;
    const ro = new ResizeObserver(() => {
      if (containerEl.clientWidth > 0) setTotalW(containerEl.clientWidth);
    });
    ro.observe(containerEl);
    if (containerEl.clientWidth > 0) setTotalW(containerEl.clientWidth);
    return () => ro.disconnect();
  }, [containerEl]);

  const chartW = Math.max(200, totalW - LABEL_COL_W);
  const tStart = timeRange ? timeRange.start : data?.timeline_start ?? 0;
  const tEnd = timeRange ? timeRange.end : data?.timeline_end ?? 0;
  const tSpan = Math.max(1, tEnd - tStart);

  const tsToX = (ts: number) => ((ts - tStart) / tSpan) * chartW;

  const rows = data?.rows ?? [];

  const ticks = useMemo(() => {
    if (tEnd <= tStart) return [];
    const count = Math.max(2, Math.min(8, Math.floor(chartW / 110)));
    const out: { ts: number; x: number; label: string }[] = [];
    for (let i = 0; i <= count; i++) {
      const ts = Math.round(tStart + (tSpan * i) / count);
      out.push({ ts, x: tsToX(ts), label: formatUTC(ts) });
    }
    return out;
  }, [tStart, tEnd, tSpan, chartW]);

  if (!data && !loading) return null;

  return (
    <div className="bg-slate-800 rounded-lg border border-slate-700 p-4">
      <div className="flex items-center justify-between mb-3">
        <div>
          <h3 className="text-sm font-semibold text-white">
            Scoped &amp; Host/Workload Severity Timeline
          </h3>
          <div className="text-xs text-slate-400 mt-0.5">
            {loading
              ? 'Computing per-scope severities…'
              : !data?.available
              ? 'Scoped timeline unavailable for this run'
              : `${rows.length} scopes (host and workload first, then services by severity) · click a row to inspect`}
          </div>
        </div>
        <div className="flex items-center gap-3 text-[11px] text-slate-300">
          <span className="inline-flex items-center gap-1.5">
            <span className="w-3 h-2.5 rounded-sm bg-orange-500 inline-block" />
            Medium
          </span>
          <span className="inline-flex items-center gap-1.5">
            <span className="w-3 h-2.5 rounded-sm bg-red-500 inline-block" />
            High
          </span>
          <span className="inline-flex items-center gap-1.5">
            <span className="w-2.5 h-2.5 rotate-45 bg-red-500 border border-white/80 inline-block" />
            Historical High onset
          </span>
        </div>
      </div>

      {data?.available && rows.length > 0 && (
        <div className="relative select-none overflow-x-hidden">
          {hoverInfo && (
            <div
              className="pointer-events-none absolute z-20 bg-slate-900/95 border border-slate-600 rounded px-2 py-1 text-[11px] text-slate-200 shadow-lg"
              style={{
                left: Math.min(totalW - 220, Math.max(LABEL_COL_W, hoverInfo.x + 10)),
                top: Math.max(0, hoverInfo.y - 36),
              }}
            >
              <div className="font-medium text-white">{hoverInfo.row.label}</div>
              {hoverInfo.kind === 'historical_high' ? (
                <div className="text-red-400">
                  Historical High onset · {formatUTC(hoverInfo.start)}
                </div>
              ) : (
                <div className={hoverInfo.level === 2 ? 'text-red-400' : 'text-orange-400'}>
                  {hoverInfo.level === 2 ? 'High' : 'Medium'} · {formatUTC(hoverInfo.start)} – {formatUTC(hoverInfo.end)} ({formatDur(hoverInfo.end - hoverInfo.start)})
                </div>
              )}
            </div>
          )}

          <div ref={setContainerEl} className="max-h-72 overflow-y-auto overflow-x-hidden border border-slate-700/70 rounded">
            {rows.map((row) => {
              const isSelected = selectedScope === row.id;
              const badgeClass =
                row.kind === 'host'
                  ? 'bg-sky-900/70 text-sky-300 border-sky-700/60'
                  : row.kind === 'workload'
                  ? 'bg-purple-900/70 text-purple-300 border-purple-700/60'
                  : 'bg-slate-700 text-slate-300 border-slate-600';
              const badgeText =
                row.kind === 'host' ? 'HOST' : row.kind === 'workload' ? 'WORKLOAD' : 'SVC';

              return (
                <div
                  key={row.id}
                  onClick={() => onSelectScope(row.id)}
                  className={`flex items-center border-b border-slate-700/50 last:border-b-0 cursor-pointer transition-colors ${
                    isSelected ? 'bg-cyan-950/50' : 'hover:bg-slate-700/35'
                  }`}
                  style={{ height: ROW_H }}
                >
                  <div
                    className="shrink-0 px-2 flex items-center justify-between gap-1.5 text-xs overflow-hidden border-r border-slate-700/70 h-full"
                    style={{ width: LABEL_COL_W }}
                    title={`${row.label} (${row.anomaly_count} anomalies, Med ${formatDur(row.medium_secs)}, High ${formatDur(row.high_secs)})`}
                  >
                    <div className="flex items-center gap-1.5 min-w-0">
                      <span className={`px-1 py-0.2 rounded text-[9px] font-semibold border shrink-0 ${badgeClass}`}>
                        {badgeText}
                      </span>
                      <span className={`truncate ${isSelected ? 'text-cyan-300 font-medium' : 'text-slate-200'}`}>
                        {row.label}
                      </span>
                    </div>
                    <span className="text-[10px] font-mono text-slate-400 shrink-0">
                      {row.anomaly_count}
                    </span>
                  </div>

                  <svg width={chartW} height={ROW_H} className="block min-w-0">
                    <rect x={0} y={4} width={chartW} height={ROW_H - 8} rx={2} fill="#0f172a" opacity={0.6} />
                    {(row.intervals ?? []).map((iv, idx) => {
                      const x1 = Math.max(0, tsToX(iv.start));
                      const x2 = Math.min(chartW, tsToX(iv.end));
                      if (x2 <= x1) return null;
                      const w = Math.max(2, x2 - x1);
                      const fill = iv.level >= 2 ? '#ef4444' : '#f97316';
                      return (
                        <rect
                          key={idx}
                          x={x1}
                          y={4}
                          width={w}
                          height={ROW_H - 8}
                          rx={2}
                          fill={fill}
                          opacity={0.9}
                          onMouseEnter={() =>
                            setHoverInfo({
                              row,
                              kind: 'interval',
                              level: iv.level,
                              start: iv.start,
                              end: iv.end,
                              x: LABEL_COL_W + (x1 + x2) / 2,
                              y: ROW_H,
                            })
                          }
                          onMouseLeave={() => setHoverInfo(null)}
                        />
                      );
                    })}
                    {(row.historical_high_timestamps ?? []).map((histTs, idx) => {
                      const hx = tsToX(histTs);
                      if (hx < 0 || hx > chartW) return null;
                      const cy = ROW_H / 2;
                      return (
                        <g
                          key={`hist-${idx}`}
                          onMouseEnter={() =>
                            setHoverInfo({
                              row,
                              kind: 'historical_high',
                              start: histTs,
                              end: histTs,
                              x: LABEL_COL_W + hx,
                              y: ROW_H,
                            })
                          }
                          onMouseLeave={() => setHoverInfo(null)}
                        >
                          <line x1={hx} y1={2} x2={hx} y2={ROW_H - 2} stroke="#ef4444" strokeWidth={1.5} opacity={0.95} />
                          <polygon
                            points={`${hx},${cy - 4} ${hx + 4},${cy} ${hx},${cy + 4} ${hx - 4},${cy}`}
                            fill="#ef4444"
                            stroke="#ffffff"
                            strokeWidth={1}
                          />
                        </g>
                      );
                    })}
                    {phaseMarkers.map((marker) => {
                      const x = tsToX(marker.timestamp);
                      if (x < 0 || x > chartW) return null;
                      return (
                        <line
                          key={marker.key}
                          x1={x}
                          y1={0}
                          x2={x}
                          y2={ROW_H}
                          stroke={marker.color}
                          strokeWidth={1}
                          strokeDasharray="3,2"
                          opacity={0.7}
                          style={{ pointerEvents: 'none' }}
                        />
                      );
                    })}
                  </svg>
                </div>
              );
            })}
          </div>

          <div className="flex">
            <div style={{ width: LABEL_COL_W }} className="shrink-0" />
            <svg width={chartW} height={AXIS_H} className="block">
              {ticks.map((t, idx) => (
                <g key={idx}>
                  <line x1={t.x} y1={0} x2={t.x} y2={4} stroke="#475569" strokeWidth={1} />
                  <text
                    x={idx === 0 ? t.x + 2 : idx === ticks.length - 1 ? t.x - 2 : t.x}
                    y={15}
                    fontSize={10}
                    fill="#94a3b8"
                    fontFamily="monospace"
                    textAnchor={idx === 0 ? 'start' : idx === ticks.length - 1 ? 'end' : 'middle'}
                  >
                    {t.label}
                  </text>
                </g>
              ))}
            </svg>
          </div>
        </div>
      )}
    </div>
  );
}
