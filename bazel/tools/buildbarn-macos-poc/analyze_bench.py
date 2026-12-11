#!/usr/bin/env python3
"""Analyze macOS Buildbarn RBE benchmark runs and verify output digest parity."""

from __future__ import annotations

import argparse
import csv
import gzip
import json
import math
import re
import subprocess
import sys
from dataclasses import dataclass, field
from pathlib import Path
from typing import Any


def _decode_varint(buf: bytes, pos: int) -> tuple[int, int]:
    result = 0
    shift = 0
    while True:
        if pos >= len(buf):
            raise ValueError("Truncated varint in protobuf stream")
        b = buf[pos]
        pos += 1
        result |= (b & 0x7F) << shift
        if not (b & 0x80):
            return result, pos
        shift += 7
        if shift > 64:
            raise ValueError("Varint overflow in protobuf stream")


def _iter_proto_fields(buf: bytes) -> list[tuple[int, int, Any]]:
    """Decode wire fields of a single protobuf message without external deps."""
    fields: list[tuple[int, int, Any]] = []
    pos = 0
    n = len(buf)
    while pos < n:
        tag, pos = _decode_varint(buf, pos)
        field_num = tag >> 3
        wire_type = tag & 0x7
        if wire_type == 0:
            val, pos = _decode_varint(buf, pos)
            fields.append((field_num, wire_type, val))
        elif wire_type == 1:
            fields.append((field_num, wire_type, buf[pos : pos + 8]))
            pos += 8
        elif wire_type == 2:
            length, pos = _decode_varint(buf, pos)
            fields.append((field_num, wire_type, buf[pos : pos + length]))
            pos += length
        elif wire_type == 5:
            fields.append((field_num, wire_type, buf[pos : pos + 4]))
            pos += 4
        else:
            raise ValueError(f"Unsupported protobuf wire type {wire_type}")
    return fields


def _to_signed_int64(v: int) -> int:
    return v - (1 << 64) if v >= (1 << 63) else v


def _parse_duration_ms(buf: bytes) -> float:
    secs = 0
    nanos = 0
    for fnum, wtype, val in _iter_proto_fields(buf):
        if fnum == 1 and wtype == 0:
            secs = _to_signed_int64(val)
        elif fnum == 2 and wtype == 0:
            nanos = _to_signed_int64(val)
    return secs * 1000.0 + nanos / 1_000_000.0


def _parse_timestamp_s(buf: bytes) -> float:
    secs = 0
    nanos = 0
    for fnum, wtype, val in _iter_proto_fields(buf):
        if fnum == 1 and wtype == 0:
            secs = _to_signed_int64(val)
        elif fnum == 2 and wtype == 0:
            nanos = _to_signed_int64(val)
    return secs + nanos / 1_000_000_000.0


def _parse_digest(buf: bytes) -> tuple[str, int]:
    digest_hash = ""
    size_bytes = 0
    for fnum, wtype, val in _iter_proto_fields(buf):
        if fnum == 1 and wtype == 2:
            digest_hash = val.decode("utf-8", errors="replace")
        elif fnum == 2 and wtype == 0:
            size_bytes = _to_signed_int64(val)
    return digest_hash, size_bytes


def _parse_file_entry(buf: bytes) -> tuple[str, str, int]:
    path = ""
    digest_hash = ""
    size_bytes = 0
    for fnum, wtype, val in _iter_proto_fields(buf):
        if fnum == 1 and wtype == 2:
            path = val.decode("utf-8", errors="replace")
        elif fnum == 2 and wtype == 2:
            digest_hash, size_bytes = _parse_digest(val)
    return path, digest_hash, size_bytes


def _parse_directory_entry(buf: bytes) -> tuple[str, list[tuple[str, str, int]]]:
    dir_path = ""
    files: list[tuple[str, str, int]] = []
    for fnum, wtype, val in _iter_proto_fields(buf):
        if fnum == 1 and wtype == 2:
            dir_path = val.decode("utf-8", errors="replace")
        elif fnum == 2 and wtype == 2:
            files.append(_parse_file_entry(val))
    return dir_path, files


@dataclass
class SpawnRecord:
    target_label: str = ""
    mnemonic: str = ""
    runner: str = ""
    cache_hit: bool = False
    exit_code: int = 0
    status: str = ""
    total_ms: float = 0.0
    queue_ms: float = 0.0
    fetch_ms: float = 0.0
    setup_ms: float = 0.0
    upload_ms: float = 0.0
    exec_ms: float = 0.0
    process_outputs_ms: float = 0.0
    start_s: float = 0.0
    outputs: dict[str, str] = field(default_factory=dict)


@dataclass
class ExecLogSummary:
    spawns: list[SpawnRecord] = field(default_factory=list)
    output_digests: dict[str, str] = field(default_factory=dict)
    non_remote_spawns: list[SpawnRecord] = field(default_factory=list)
    max_concurrency_overlap: int = 0


def read_compact_exec_log_bytes(path: Path) -> bytes:
    raw = path.read_bytes()
    # Zstd magic header: 0x28 0xB5 0x2F 0xFD
    if raw[:4] == b"\x28\xb5\x2f\xfd":
        proc = subprocess.run(
            ["zstd", "-dc", str(path)],
            check=True,
            capture_output=True,
        )
        return proc.stdout
    return raw


def parse_compact_exec_log(data: bytes) -> ExecLogSummary:
    """Parse Bazel compact execution log (delimited ExecLogEntry protos)."""
    file_entries: dict[int, tuple[str, str, int]] = {}
    dir_entries: dict[int, tuple[str, list[tuple[str, str, int]]]] = {}
    spawns: list[SpawnRecord] = []

    pos = 0
    n = len(data)
    while pos < n:
        msg_len, pos = _decode_varint(data, pos)
        msg_bytes = data[pos : pos + msg_len]
        pos += msg_len

        entry_id = 0
        for fnum, wtype, val in _iter_proto_fields(msg_bytes):
            if fnum == 1 and wtype == 0:
                entry_id = val
            elif fnum == 3 and wtype == 2:
                file_entries[entry_id] = _parse_file_entry(val)
            elif fnum == 4 and wtype == 2:
                dir_entries[entry_id] = _parse_directory_entry(val)
            elif fnum == 7 and wtype == 2:
                spawns.append(_parse_spawn(val, file_entries, dir_entries))

    summary = ExecLogSummary(spawns=spawns)
    intervals: list[tuple[float, int]] = []
    for sp in spawns:
        for out_path, digest in sp.outputs.items():
            # TestRunner embeds wall-clock timestamps in test.log/test.xml; keep build artifacts strict.
            is_test_metadata = sp.mnemonic == "TestRunner" and (
                out_path.endswith("/test.log")
                or out_path.endswith("/test.xml")
                or out_path.endswith("/test.cache_status")
                or out_path.endswith("test.outputs_manifest__MANIFEST")
                or "/test.attempts/" in out_path
            )
            if not is_test_metadata:
                summary.output_digests[out_path] = digest
        if sp.runner != "remote":
            summary.non_remote_spawns.append(sp)
        if sp.start_s > 0.0 and sp.exec_ms > 0.0:
            intervals.append((sp.start_s, 1))
            intervals.append((sp.start_s + sp.exec_ms / 1000.0, -1))

    # Sweep-line maximum concurrent active spawns.
    intervals.sort(key=lambda item: (item[0], item[1]))
    active = 0
    peak = 0
    for _, delta in intervals:
        active += delta
        if active > peak:
            peak = active
    summary.max_concurrency_overlap = peak
    return summary


def _parse_spawn(
    buf: bytes,
    file_entries: dict[int, tuple[str, str, int]],
    dir_entries: dict[int, tuple[str, list[tuple[str, str, int]]]],
) -> SpawnRecord:
    rec = SpawnRecord()
    output_ids: list[int] = []
    for fnum, wtype, val in _iter_proto_fields(buf):
        if fnum == 6 and wtype == 2:
            for ofnum, owtype, oval in _iter_proto_fields(val):
                if ofnum == 5 and owtype == 0:
                    output_ids.append(oval)
        elif fnum == 7 and wtype == 2:
            rec.target_label = val.decode("utf-8", errors="replace")
        elif fnum == 8 and wtype == 2:
            rec.mnemonic = val.decode("utf-8", errors="replace")
        elif fnum == 9 and wtype == 0:
            rec.exit_code = _to_signed_int64(val)
        elif fnum == 10 and wtype == 2:
            rec.status = val.decode("utf-8", errors="replace")
        elif fnum == 11 and wtype == 2:
            rec.runner = val.decode("utf-8", errors="replace")
        elif fnum == 12 and wtype == 0:
            rec.cache_hit = bool(val)
        elif fnum == 18 and wtype == 2:
            for mfnum, mwtype, mval in _iter_proto_fields(val):
                if mwtype != 2:
                    continue
                if mfnum == 1:
                    rec.total_ms = _parse_duration_ms(mval)
                elif mfnum == 4:
                    rec.fetch_ms = _parse_duration_ms(mval)
                elif mfnum == 5:
                    rec.queue_ms = _parse_duration_ms(mval)
                elif mfnum == 6:
                    rec.setup_ms = _parse_duration_ms(mval)
                elif mfnum == 7:
                    rec.upload_ms = _parse_duration_ms(mval)
                elif mfnum == 8:
                    rec.exec_ms = _parse_duration_ms(mval)
                elif mfnum == 9:
                    rec.process_outputs_ms = _parse_duration_ms(mval)
                elif mfnum == 20:
                    rec.start_s = _parse_timestamp_s(mval)

    for oid in output_ids:
        if oid in file_entries:
            fpath, fhash, fsize = file_entries[oid]
            rec.outputs[fpath] = f"{fhash}/{fsize}" if fhash else f"empty/{fsize}"
        elif oid in dir_entries:
            dpath, dfiles = dir_entries[oid]
            for rel, fhash, fsize in dfiles:
                full = f"{dpath}/{rel}" if dpath else rel
                rec.outputs[full] = f"{fhash}/{fsize}" if fhash else f"empty/{fsize}"
    return rec


def parse_profile_gz(path: Path) -> dict[str, float]:
    """Extract wall-clock span and critical-path duration (ms) from Bazel .profile.gz."""
    with gzip.open(path, "rt", encoding="utf-8") as fh:
        payload = json.load(fh)
    events = payload.get("traceEvents", [])
    min_ts: float | None = None
    max_end: float | None = None
    crit_us = 0.0
    for ev in events:
        if not isinstance(ev, dict):
            continue
        ts = ev.get("ts")
        dur = ev.get("dur", 0)
        if isinstance(ts, int | float) and ts >= 0:
            end = ts + (dur if isinstance(dur, int | float) else 0)
            min_ts = ts if min_ts is None else min(min_ts, ts)
            max_end = end if max_end is None else max(max_end, end)
        if ev.get("cat") == "critical path component" and isinstance(dur, int | float):
            crit_us += dur
    wall_ms = ((max_end - min_ts) / 1000.0) if (min_ts is not None and max_end is not None) else 0.0
    return {
        "profile_wall_ms": round(wall_ms, 2),
        "critical_path_ms": round(crit_us / 1000.0, 2),
    }


def parse_cpu_rss_csv(path: Path) -> dict[str, dict[str, float]]:
    """Aggregate mean/peak CPU% and peak RSS MiB per process category."""
    buckets: dict[str, list[tuple[float, float]]] = {}
    with path.open("r", encoding="utf-8", newline="") as fh:
        reader = csv.DictReader(fh)
        for row in reader:
            proc = row.get("process", "").strip()
            if not proc:
                continue
            cpu = float(row.get("cpu_pct", 0.0))
            rss_kib = float(row.get("rss_kib", 0.0))
            buckets.setdefault(proc, []).append((cpu, rss_kib / 1024.0))

    stats: dict[str, dict[str, float]] = {}
    for proc, vals in buckets.items():
        cpus = [v[0] for v in vals]
        rss = [v[1] for v in vals]
        stats[proc] = {
            "cpu_mean_pct": round(sum(cpus) / len(cpus), 2),
            "cpu_peak_pct": round(max(cpus), 2),
            "rss_peak_mib": round(max(rss), 2),
        }
    return stats


_PROM_LINE_RE = re.compile(
    r"^([a-zA-Z_:][a-zA-Z0-9_:]*)(?:\{([^}]*)\})?\s+([+-]?(?:\d+\.?\d*|\.\d+)(?:[eE][+-]?\d+)?|NaN|[+-]Inf)$"
)
_PROM_LABEL_RE = re.compile(r'([a-zA-Z_][a-zA-Z0-9_]*)="((?:\\.|[^"\\])*)"')


def parse_prometheus_text(text: str) -> dict[tuple[str, tuple[tuple[str, str], ...]], float]:
    metrics: dict[tuple[str, tuple[tuple[str, str], ...]], float] = {}
    for line in text.splitlines():
        line = line.strip()
        if not line or line.startswith("#"):
            continue
        m = _PROM_LINE_RE.match(line)
        if not m:
            continue
        name, label_str, val_str = m.groups()
        labels: list[tuple[str, str]] = []
        if label_str:
            for k, v in _PROM_LABEL_RE.findall(label_str):
                labels.append((k, v))
        labels.sort()
        try:
            val = float(val_str)
        except ValueError:
            continue
        if math.isnan(val):
            continue
        metrics[(name, tuple(labels))] = val
    return metrics


def summarize_upstream_storage_deltas(before_text: str, after_text: str) -> dict[str, float]:
    """Compute gRPC secondary read/write counter deltas from bb_storage Prometheus scrapes."""
    before = parse_prometheus_text(before_text)
    after = parse_prometheus_text(after_text)

    secondary_reads = 0.0
    secondary_find_missing = 0.0
    secondary_writes = 0.0

    for (name, labels), after_val in after.items():
        if name != "buildbarn_blobstore_blob_access_operations_duration_seconds_count":
            continue
        label_map = dict(labels)
        if label_map.get("backend_type") != "grpc":
            continue
        delta = max(0.0, after_val - before.get((name, labels), 0.0))
        op = label_map.get("operation", "")
        if op in ("Get", "GetFromComposite"):
            secondary_reads += delta
        elif op == "FindMissing":
            secondary_find_missing += delta
        elif op == "Put":
            secondary_writes += delta

    return {
        "secondary_reads": secondary_reads,
        "secondary_find_missing": secondary_find_missing,
        "secondary_writes": secondary_writes,
    }


def percentile(values: list[float], pct: float) -> float:
    if not values:
        return 0.0
    ordered = sorted(values)
    idx = (pct / 100.0) * (len(ordered) - 1)
    lo = math.floor(idx)
    hi = math.ceil(idx)
    if lo == hi:
        return ordered[lo]
    return ordered[lo] + (ordered[hi] - ordered[lo]) * (idx - lo)


def median_and_iqr(values: list[float]) -> tuple[float, float]:
    if not values:
        return 0.0, 0.0
    med = percentile(values, 50.0)
    iqr = percentile(values, 75.0) - percentile(values, 25.0)
    return round(med, 2), round(iqr, 2)


def analyze_runs(
    results_dir: Path,
    require_remote: bool = True,
    check_zero_upstream_writes: bool = False,
) -> tuple[dict[str, Any], list[str]]:
    """Analyze all run-*.json records in results_dir and return (report, errors)."""
    run_files = sorted(results_dir.glob("run-*.json"))
    if not run_files:
        return {}, [f"No run-*.json metadata files found in {results_dir}"]

    errors: list[str] = []
    grouped: dict[tuple[str, str], list[dict[str, Any]]] = {}
    digests_by_scenario: dict[str, dict[str, dict[str, str]]] = {}

    for rf in run_files:
        meta = json.loads(rf.read_text(encoding="utf-8"))
        scenario = str(meta["scenario"])
        mode = str(meta["mode"])
        run_idx = int(meta["run"])
        wall_ms = float(meta.get("wall_ms", 0.0))

        exec_log_path = Path(meta["exec_log"])
        if not exec_log_path.is_absolute():
            exec_log_path = results_dir / exec_log_path
        exec_summary = parse_compact_exec_log(read_compact_exec_log_bytes(exec_log_path))

        if require_remote and exec_summary.non_remote_spawns:
            bad = ", ".join(f"{s.mnemonic}:{s.runner}" for s in exec_summary.non_remote_spawns[:5])
            errors.append(f"Non-remote spawn detected in scenario={scenario} mode={mode} run={run_idx}: {bad}")

        profile_stats = {"profile_wall_ms": wall_ms, "critical_path_ms": 0.0}
        if meta.get("profile"):
            profile_path = Path(meta["profile"])
            if not profile_path.is_absolute():
                profile_path = results_dir / profile_path
            if profile_path.is_file():
                profile_stats = parse_profile_gz(profile_path)

        cpu_rss: dict[str, dict[str, float]] = {}
        if meta.get("cpu_rss_csv"):
            csv_path = Path(meta["cpu_rss_csv"])
            if not csv_path.is_absolute():
                csv_path = results_dir / csv_path
            if csv_path.is_file():
                cpu_rss = parse_cpu_rss_csv(csv_path)

        upstream_deltas = {
            "secondary_reads": 0.0,
            "secondary_find_missing": 0.0,
            "secondary_writes": 0.0,
        }
        if meta.get("storage_metrics_before") and meta.get("storage_metrics_after"):
            before_p = Path(meta["storage_metrics_before"])
            after_p = Path(meta["storage_metrics_after"])
            if not before_p.is_absolute():
                before_p = results_dir / before_p
            if not after_p.is_absolute():
                after_p = results_dir / after_p
            if before_p.is_file() and after_p.is_file():
                upstream_deltas = summarize_upstream_storage_deltas(
                    before_p.read_text(encoding="utf-8", errors="replace"),
                    after_p.read_text(encoding="utf-8", errors="replace"),
                )
                if check_zero_upstream_writes and upstream_deltas["secondary_writes"] > 0:
                    errors.append(
                        f"Upstream secondary writes > 0 in scenario={scenario} mode={mode} "
                        f"run={run_idx}: {upstream_deltas['secondary_writes']}"
                    )

        prev = digests_by_scenario.setdefault(scenario, {}).get(mode)
        if prev is None:
            digests_by_scenario[scenario][mode] = exec_summary.output_digests
        elif prev != exec_summary.output_digests:
            errors.append(f"Output digest drift across runs for scenario={scenario} mode={mode} run={run_idx}")

        remote_spawns = [s for s in exec_summary.spawns if s.runner == "remote"]
        entry = {
            "run": run_idx,
            "wall_ms": wall_ms if wall_ms > 0 else profile_stats["profile_wall_ms"],
            "critical_path_ms": profile_stats["critical_path_ms"],
            "spawn_count": len(exec_summary.spawns),
            "remote_spawn_count": len(remote_spawns),
            "max_concurrency_overlap": exec_summary.max_concurrency_overlap,
            "queue_p50_ms": round(percentile([s.queue_ms for s in remote_spawns], 50.0), 2),
            "queue_p95_ms": round(percentile([s.queue_ms for s in remote_spawns], 95.0), 2),
            "fetch_p50_ms": round(percentile([s.fetch_ms + s.setup_ms for s in remote_spawns], 50.0), 2),
            "fetch_p95_ms": round(percentile([s.fetch_ms + s.setup_ms for s in remote_spawns], 95.0), 2),
            "exec_p50_ms": round(percentile([s.exec_ms for s in remote_spawns], 50.0), 2),
            "exec_p95_ms": round(percentile([s.exec_ms for s in remote_spawns], 95.0), 2),
            "upload_p50_ms": round(percentile([s.upload_ms for s in remote_spawns], 50.0), 2),
            "upload_p95_ms": round(percentile([s.upload_ms for s in remote_spawns], 95.0), 2),
            "cpu_rss": cpu_rss,
            "upstream": upstream_deltas,
        }
        grouped.setdefault((scenario, mode), []).append(entry)

    parity_report: dict[str, dict[str, Any]] = {}
    for scenario, mode_digests in sorted(digests_by_scenario.items()):
        modes = sorted(mode_digests.keys())
        baseline_mode = "native-1dir" if "native-1dir" in mode_digests else modes[0]
        baseline = mode_digests[baseline_mode]
        mismatches: list[str] = []
        for mode in modes:
            if mode == baseline_mode:
                continue
            cand = mode_digests[mode]
            all_keys = sorted(set(baseline.keys()) | set(cand.keys()))
            for k in all_keys:
                if baseline.get(k) != cand.get(k):
                    mismatches.append(
                        f"{scenario}: {mode} vs {baseline_mode} path={k} " f"({cand.get(k)} != {baseline.get(k)})"
                    )
        parity_report[scenario] = {
            "baseline_mode": baseline_mode,
            "output_count": len(baseline),
            "parity_ok": len(mismatches) == 0,
            "mismatches": mismatches,
        }
        errors.extend(mismatches)

    summary_rows: list[dict[str, Any]] = []
    for (scenario, mode), runs in sorted(grouped.items()):
        wall_med, wall_iqr = median_and_iqr([r["wall_ms"] for r in runs])
        crit_med, crit_iqr = median_and_iqr([r["critical_path_ms"] for r in runs])
        q50, _ = median_and_iqr([r["queue_p50_ms"] for r in runs])
        q95, _ = median_and_iqr([r["queue_p95_ms"] for r in runs])
        f50, _ = median_and_iqr([r["fetch_p50_ms"] for r in runs])
        f95, _ = median_and_iqr([r["fetch_p95_ms"] for r in runs])
        e50, _ = median_and_iqr([r["exec_p50_ms"] for r in runs])
        e95, _ = median_and_iqr([r["exec_p95_ms"] for r in runs])
        u50, _ = median_and_iqr([r["upload_p50_ms"] for r in runs])
        u95, _ = median_and_iqr([r["upload_p95_ms"] for r in runs])

        def _proc_med(proc_name: str, key: str, mode_runs: list[dict[str, Any]] = runs) -> float:
            vals = [r["cpu_rss"][proc_name][key] for r in mode_runs if proc_name in r["cpu_rss"]]
            return median_and_iqr(vals)[0] if vals else 0.0

        summary_rows.append(
            {
                "scenario": scenario,
                "mode": mode,
                "runs": len(runs),
                "spawns": int(median_and_iqr([float(r["spawn_count"]) for r in runs])[0]),
                "max_concurrency_overlap": max(r["max_concurrency_overlap"] for r in runs),
                "wall_median_ms": wall_med,
                "wall_iqr_ms": wall_iqr,
                "critical_path_median_ms": crit_med,
                "critical_path_iqr_ms": crit_iqr,
                "queue_p50_ms": q50,
                "queue_p95_ms": q95,
                "fetch_p50_ms": f50,
                "fetch_p95_ms": f95,
                "exec_p50_ms": e50,
                "exec_p95_ms": e95,
                "upload_p50_ms": u50,
                "upload_p95_ms": u95,
                "kernel_task_cpu_mean_pct": _proc_med("kernel_task", "cpu_mean_pct"),
                "bb_worker_cpu_mean_pct": _proc_med("bb_worker", "cpu_mean_pct"),
                "bb_worker_rss_peak_mib": _proc_med("bb_worker", "rss_peak_mib"),
                "bb_storage_rss_peak_mib": _proc_med("bb_storage", "rss_peak_mib"),
                "secondary_reads": sum(r["upstream"]["secondary_reads"] for r in runs),
                "secondary_writes": sum(r["upstream"]["secondary_writes"] for r in runs),
            }
        )

    report = {
        "summary": summary_rows,
        "parity": parity_report,
        "errors": errors,
    }
    return report, errors


def render_markdown(report: dict[str, Any]) -> str:
    lines = [
        "# macOS Buildbarn RBE VFS vs. Native Benchmark Report",
        "",
        "## Latency & Stage Timings (median / IQR in ms)",
        "",
        "| Scenario | Mode | Runs | Spawns | Peak Conc. | Wall ms (IQR) | Crit Path ms (IQR) | Queue p50/p95 | Fetch/Setup p50/p95 | Exec p50/p95 | Upload p50/p95 |",
        "|---|---|---:|---:|---:|---:|---:|---:|---:|---:|---:|",
    ]
    for row in report.get("summary", []):
        lines.append(
            f"| {row['scenario']} | {row['mode']} | {row['runs']} | {row['spawns']} | "
            f"{row['max_concurrency_overlap']} | "
            f"{row['wall_median_ms']:.1f} ({row['wall_iqr_ms']:.1f}) | "
            f"{row['critical_path_median_ms']:.1f} ({row['critical_path_iqr_ms']:.1f}) | "
            f"{row['queue_p50_ms']:.1f}/{row['queue_p95_ms']:.1f} | "
            f"{row['fetch_p50_ms']:.1f}/{row['fetch_p95_ms']:.1f} | "
            f"{row['exec_p50_ms']:.1f}/{row['exec_p95_ms']:.1f} | "
            f"{row['upload_p50_ms']:.1f}/{row['upload_p95_ms']:.1f} |"
        )

    lines.extend(
        [
            "",
            "## System CPU, Memory & Upstream Fallback Counters",
            "",
            "| Scenario | Mode | kernel_task CPU% | bb_worker CPU% | bb_worker RSS MiB | bb_storage RSS MiB | Upstream Reads | Upstream Writes |",
            "|---|---|---:|---:|---:|---:|---:|---:|",
        ]
    )
    for row in report.get("summary", []):
        lines.append(
            f"| {row['scenario']} | {row['mode']} | "
            f"{row['kernel_task_cpu_mean_pct']:.1f} | "
            f"{row['bb_worker_cpu_mean_pct']:.1f} | "
            f"{row['bb_worker_rss_peak_mib']:.1f} | "
            f"{row['bb_storage_rss_peak_mib']:.1f} | "
            f"{int(row['secondary_reads'])} | "
            f"{int(row['secondary_writes'])} |"
        )

    lines.extend(["", "## Output Digest Parity", ""])
    for scenario, pdata in sorted(report.get("parity", {}).items()):
        status = "PASS" if pdata["parity_ok"] else "FAIL"
        baseline = pdata["baseline_mode"]
        lines.append(f"- **{scenario}**: {status} ({pdata['output_count']} outputs compared against " f"'{baseline}')")
        for mismatch in pdata.get("mismatches", []):
            lines.append(f"  - MISMATCH: {mismatch}")

    if report.get("errors"):
        lines.extend(["", "## Validation Errors", ""])
        for err in report["errors"]:
            lines.append(f"- {err}")

    return "\n".join(lines) + "\n"


def main(argv: list[str] | None = None) -> int:
    parser = argparse.ArgumentParser(description="Analyze macOS Buildbarn benchmark runs.")
    parser.add_argument("results_dir", type=Path, help="Directory containing run-*.json records")
    parser.add_argument("--markdown-out", type=Path, default=None, help="Write Markdown report")
    parser.add_argument("--json-out", type=Path, default=None, help="Write JSON report")
    parser.add_argument(
        "--allow-local-spawns",
        action="store_true",
        help="Do not fail if non-remote spawns appear in the execution log",
    )
    parser.add_argument(
        "--check-zero-upstream-writes",
        action="store_true",
        help="Fail if Prometheus metrics record any secondary upstream Put operations",
    )
    args = parser.parse_args(argv)

    report, errors = analyze_runs(
        args.results_dir,
        require_remote=not args.allow_local_spawns,
        check_zero_upstream_writes=args.check_zero_upstream_writes,
    )
    md = render_markdown(report)
    if args.markdown_out:
        args.markdown_out.write_text(md, encoding="utf-8")
    else:
        sys.stdout.write(md)
    if args.json_out:
        args.json_out.write_text(json.dumps(report, indent=2, sort_keys=True) + "\n", encoding="utf-8")
    return 1 if errors else 0


if __name__ == "__main__":
    raise SystemExit(main())
