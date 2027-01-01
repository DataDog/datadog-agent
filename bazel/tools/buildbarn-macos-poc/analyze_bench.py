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


def _parse_symlink_entry(buf: bytes) -> tuple[str, str]:
    path = ""
    target_path = ""
    for fnum, wtype, val in _iter_proto_fields(buf):
        if fnum == 1 and wtype == 2:
            path = val.decode("utf-8", errors="replace")
        elif fnum == 2 and wtype == 2:
            target_path = val.decode("utf-8", errors="replace")
    return path, target_path


def _parse_symlink_action_entry(buf: bytes) -> tuple[str, str, str, str]:
    """Parse ExecLogEntry.SymlinkAction (field 8): input_path, output_path, label, mnemonic."""
    input_path = ""
    output_path = ""
    target_label = ""
    mnemonic = ""
    for fnum, wtype, val in _iter_proto_fields(buf):
        if fnum == 1 and wtype == 2:
            input_path = val.decode("utf-8", errors="replace")
        elif fnum == 2 and wtype == 2:
            output_path = val.decode("utf-8", errors="replace")
        elif fnum == 3 and wtype == 2:
            target_label = val.decode("utf-8", errors="replace")
        elif fnum == 4 and wtype == 2:
            mnemonic = val.decode("utf-8", errors="replace")
    return input_path, output_path, target_label, mnemonic


def _is_test_runner_metadata(mnemonic: str, out_path: str) -> bool:
    """TestRunner writes wall-clock timestamps and optional failure logs; keep build artifacts strict."""
    if mnemonic != "TestRunner":
        return False
    return (
        out_path.endswith("/test.log")
        or out_path.endswith("/test.xml")
        or out_path.endswith("/test.cache_status")
        or out_path.endswith("/test.exited_prematurely")
        or out_path.endswith("/test.warnings")
        or out_path.endswith("/test.unused_runfiles_log")
        or out_path.endswith("/test.infrastructure_failure")
        or out_path.endswith("/test.raw_splitlogs/test.splitlogs")
        or "/test.outputs_manifest/" in out_path
        or out_path.endswith("test.outputs_manifest__MANIFEST")
        or "/test.attempts/" in out_path
    )


@dataclass
class SpawnRecord:
    target_label: str = ""
    mnemonic: str = ""
    runner: str = ""
    cache_hit: bool = False
    exit_code: int = 0
    status: str = ""
    total_ms: float = 0.0
    # Worker-side stage timings from Bazel 9.3.3 SpawnMetrics (Bazel folds REv2 worker
    # input_fetch into setup_time and does not emit separate input_fetch_* timestamps):
    queue_ms: float = 0.0  # field 5: queue_time
    setup_ms: float = 0.0  # field 6: setup_time (worker input fetch & build-dir setup)
    exec_ms: float = 0.0  # field 8: execution_wall_time (worker process execution)
    process_outputs_ms: float = 0.0  # field 9: process_outputs_time (worker output upload)
    # Client-side transfer timings (reported separately from worker stages):
    client_upload_ms: float = 0.0  # field 7: upload_time (client uploading inputs to CAS)
    client_download_ms: float = 0.0  # field 4: fetch_time (client downloading outputs)
    start_s: float = 0.0
    outputs: dict[str, str] = field(default_factory=dict)
    unsupported_outputs: list[str] = field(default_factory=list)


@dataclass
class ExecLogSummary:
    spawns: list[SpawnRecord] = field(default_factory=list)
    output_digests: dict[str, str] = field(default_factory=dict)
    non_remote_spawns: list[SpawnRecord] = field(default_factory=list)
    unsupported_outputs: list[str] = field(default_factory=list)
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
    symlink_entries: dict[int, tuple[str, str]] = {}
    symlink_action_outputs: dict[str, str] = {}
    top_level_unsupported: list[str] = []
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
            elif fnum == 5 and wtype == 2:
                symlink_entries[entry_id] = _parse_symlink_entry(val)
            elif fnum == 7 and wtype == 2:
                spawns.append(_parse_spawn(val, file_entries, dir_entries, symlink_entries))
            elif fnum == 8 and wtype == 2:
                in_path, out_path, _label, mnem = _parse_symlink_action_entry(val)
                if out_path and in_path:
                    symlink_action_outputs[out_path] = f"symlink_action:{in_path}"
                else:
                    top_level_unsupported.append(
                        f"{mnem or 'SymlinkAction'}: malformed SymlinkAction (input={in_path!r}, output={out_path!r})"
                    )

    summary = ExecLogSummary(
        spawns=spawns,
        output_digests=dict(symlink_action_outputs),
        unsupported_outputs=list(top_level_unsupported),
    )
    intervals: list[tuple[float, int]] = []
    for sp in spawns:
        for out_path, digest in sp.outputs.items():
            if not _is_test_runner_metadata(sp.mnemonic, out_path):
                summary.output_digests[out_path] = digest
        if sp.unsupported_outputs:
            summary.unsupported_outputs.extend(sp.unsupported_outputs)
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
    symlink_entries: dict[int, tuple[str, str]],
) -> SpawnRecord:
    rec = SpawnRecord()
    output_refs: list[tuple[int, Any]] = []
    for fnum, wtype, val in _iter_proto_fields(buf):
        if fnum == 6 and wtype == 2:
            out_fields = _iter_proto_fields(val)
            if not out_fields:
                rec.unsupported_outputs.append("empty Output message")
            for ofnum, owtype, oval in out_fields:
                output_refs.append((ofnum, oval if owtype in (0, 2) else None))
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
                    rec.client_download_ms = _parse_duration_ms(mval)
                elif mfnum == 5:
                    rec.queue_ms = _parse_duration_ms(mval)
                elif mfnum == 6:
                    rec.setup_ms = _parse_duration_ms(mval)
                elif mfnum == 7:
                    rec.client_upload_ms = _parse_duration_ms(mval)
                elif mfnum == 8:
                    rec.exec_ms = _parse_duration_ms(mval)
                elif mfnum == 9:
                    rec.process_outputs_ms = _parse_duration_ms(mval)
                elif mfnum == 20:
                    rec.start_s = _parse_timestamp_s(mval)

    for ofnum, oval in output_refs:
        if ofnum in (1, 2, 3, 5) and isinstance(oval, int):
            oid = oval
            if oid in file_entries:
                fpath, fhash, fsize = file_entries[oid]
                rec.outputs[fpath] = f"{fhash}/{fsize}" if fhash else f"empty/{fsize}"
            elif oid in dir_entries:
                dpath, dfiles = dir_entries[oid]
                if not dfiles:
                    rec.outputs[dpath] = "empty_dir"
                for rel, fhash, fsize in dfiles:
                    full = f"{dpath}/{rel}" if dpath else rel
                    rec.outputs[full] = f"{fhash}/{fsize}" if fhash else f"empty/{fsize}"
            elif oid in symlink_entries:
                spath, target = symlink_entries[oid]
                rec.outputs[spath] = f"symlink:{target}"
            else:
                rec.unsupported_outputs.append(f"{rec.mnemonic}: unresolved output_id={oid} (field={ofnum})")
        elif ofnum == 4 and isinstance(oval, bytes):
            inv_path = oval.decode("utf-8", errors="replace")
            if not _is_test_runner_metadata(rec.mnemonic, inv_path):
                rec.unsupported_outputs.append(f"{rec.mnemonic}: invalid_output_path={inv_path}")
        else:
            rec.unsupported_outputs.append(f"{rec.mnemonic}: unsupported Output field={ofnum}")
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


_BLOBSTORE_OPS_METRIC = "buildbarn_blobstore_blob_access_operations_duration_seconds_count"
_FALLBACK_BACKEND_TYPES = frozenset(("grpc", "read_fallback"))


def _extract_process_start_time(metrics: dict[tuple[str, tuple[tuple[str, str], ...]], float]) -> float | None:
    for (name, _labels), val in metrics.items():
        if name == "process_start_time_seconds":
            if math.isfinite(val) and val > 0.0:
                return val
            return None
    return None


def summarize_upstream_storage_deltas(before_text: str, after_text: str) -> dict[str, Any]:
    """Compute gRPC secondary read/write counter deltas from bb_storage Prometheus scrapes."""
    before = parse_prometheus_text(before_text)
    after = parse_prometheus_text(after_text)

    before_fallback_series = sum(
        1
        for name, labels in before
        if name == _BLOBSTORE_OPS_METRIC and dict(labels).get("backend_type") in _FALLBACK_BACKEND_TYPES
    )
    after_fallback_series = sum(
        1
        for name, labels in after
        if name == _BLOBSTORE_OPS_METRIC and dict(labels).get("backend_type") in _FALLBACK_BACKEND_TYPES
    )

    before_start = _extract_process_start_time(before)
    after_start = _extract_process_start_time(after)
    process_start_time_missing = before_start is None or after_start is None
    process_restarted = before_start is not None and after_start is not None and before_start != after_start

    secondary_reads = 0.0
    secondary_find_missing = 0.0
    secondary_writes = 0.0
    counter_resets: list[str] = []

    all_keys = sorted(set(before.keys()) | set(after.keys()))
    for name, labels in all_keys:
        if name != _BLOBSTORE_OPS_METRIC:
            continue
        label_map = dict(labels)
        if label_map.get("backend_type") != "grpc":
            continue
        before_val = before.get((name, labels), 0.0)
        after_val = after.get((name, labels), 0.0)
        op = label_map.get("operation", "")
        if after_val < before_val:
            counter_resets.append(f"{label_map.get('name', '?')}/{op}: before={before_val} > after={after_val}")
            continue
        delta = after_val - before_val
        if op in ("Get", "GetFromComposite"):
            secondary_reads += delta
        elif op == "FindMissing":
            secondary_find_missing += delta
        elif op == "Put":
            secondary_writes += delta

    return {
        "before_metric_count": len(before),
        "after_metric_count": len(after),
        "before_fallback_series": before_fallback_series,
        "after_fallback_series": after_fallback_series,
        "process_start_time_missing": process_start_time_missing,
        "process_restarted": process_restarted,
        "counter_resets": counter_resets,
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
        raw_sandbox = meta.get("sandbox")
        sandbox_val: bool | None
        if isinstance(raw_sandbox, bool):
            sandbox_val = raw_sandbox
        elif isinstance(raw_sandbox, int) and raw_sandbox in (0, 1):
            sandbox_val = bool(raw_sandbox)
        elif raw_sandbox is None:
            sandbox_val = None
        else:
            errors.append(f"Invalid sandbox metadata '{raw_sandbox}' in scenario={scenario} mode={mode} run={run_idx}")
            sandbox_val = None

        exec_log_path = Path(meta["exec_log"])
        if not exec_log_path.is_absolute():
            exec_log_path = results_dir / exec_log_path
        exec_summary = parse_compact_exec_log(read_compact_exec_log_bytes(exec_log_path))

        remote_spawns = [s for s in exec_summary.spawns if s.runner == "remote"]
        if len(exec_summary.spawns) == 0:
            errors.append(f"Zero spawns recorded in scenario={scenario} mode={mode} run={run_idx}")
        elif require_remote and len(remote_spawns) == 0:
            errors.append(f"Zero remote spawns recorded in scenario={scenario} mode={mode} run={run_idx}")

        if require_remote and exec_summary.non_remote_spawns:
            bad = ", ".join(f"{s.mnemonic}:{s.runner}" for s in exec_summary.non_remote_spawns[:5])
            errors.append(f"Non-remote spawn detected in scenario={scenario} mode={mode} run={run_idx}: {bad}")

        if exec_summary.unsupported_outputs:
            sample = ", ".join(exec_summary.unsupported_outputs[:5])
            errors.append(f"Unsupported output record(s) in scenario={scenario} mode={mode} run={run_idx}: {sample}")

        if len(exec_summary.output_digests) == 0:
            errors.append(
                f"Zero comparable outputs recorded for parity in scenario={scenario} mode={mode} run={run_idx}"
            )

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

        upstream_deltas: dict[str, Any] = {
            "before_metric_count": 0,
            "after_metric_count": 0,
            "before_fallback_series": 0,
            "after_fallback_series": 0,
            "process_start_time_missing": False,
            "process_restarted": False,
            "counter_resets": [],
            "secondary_reads": 0.0,
            "secondary_find_missing": 0.0,
            "secondary_writes": 0.0,
        }
        before_ref = meta.get("storage_metrics_before")
        after_ref = meta.get("storage_metrics_after")
        if before_ref and after_ref:
            before_p = Path(before_ref)
            after_p = Path(after_ref)
            if not before_p.is_absolute():
                before_p = results_dir / before_p
            if not after_p.is_absolute():
                after_p = results_dir / after_p
            if before_p.is_file() and after_p.is_file():
                upstream_deltas = summarize_upstream_storage_deltas(
                    before_p.read_text(encoding="utf-8", errors="replace"),
                    after_p.read_text(encoding="utf-8", errors="replace"),
                )
                if check_zero_upstream_writes:
                    if upstream_deltas["process_start_time_missing"]:
                        errors.append(
                            f"Missing required process_start_time_seconds in Prometheus scrape for "
                            f"scenario={scenario} mode={mode} run={run_idx}"
                        )
                    elif upstream_deltas["process_restarted"]:
                        errors.append(
                            f"Inconclusive upstream write check (bb_storage process_start_time_seconds changed) "
                            f"in scenario={scenario} mode={mode} run={run_idx}"
                        )
                    elif upstream_deltas["after_fallback_series"] == 0:
                        errors.append(
                            f"Missing required grpc/read_fallback {_BLOBSTORE_OPS_METRIC} series in "
                            f"after Prometheus scrape for scenario={scenario} mode={mode} run={run_idx} "
                            f"(before_series={upstream_deltas['before_fallback_series']}, "
                            f"after_series={upstream_deltas['after_fallback_series']})"
                        )
                    elif upstream_deltas["counter_resets"]:
                        resets = ", ".join(upstream_deltas["counter_resets"][:5])
                        errors.append(
                            f"Inconclusive upstream write check (Prometheus counter reset) in "
                            f"scenario={scenario} mode={mode} run={run_idx}: {resets}"
                        )
                    elif upstream_deltas["secondary_writes"] > 0:
                        errors.append(
                            f"Upstream secondary writes > 0 in scenario={scenario} mode={mode} "
                            f"run={run_idx}: {upstream_deltas['secondary_writes']}"
                        )
            elif check_zero_upstream_writes:
                errors.append(
                    f"Missing Prometheus scrape file(s) for --check-zero-upstream-writes in "
                    f"scenario={scenario} mode={mode} run={run_idx}"
                )
        elif check_zero_upstream_writes:
            errors.append(
                f"Missing storage_metrics_before/after metadata for --check-zero-upstream-writes in "
                f"scenario={scenario} mode={mode} run={run_idx}"
            )

        prev = digests_by_scenario.setdefault(scenario, {}).get(mode)
        if prev is None:
            digests_by_scenario[scenario][mode] = exec_summary.output_digests
        elif prev != exec_summary.output_digests:
            errors.append(f"Output digest drift across runs for scenario={scenario} mode={mode} run={run_idx}")

        stage_spawns = remote_spawns if remote_spawns else exec_summary.spawns
        entry = {
            "run": run_idx,
            "sandbox": sandbox_val,
            "wall_ms": wall_ms if wall_ms > 0 else profile_stats["profile_wall_ms"],
            "critical_path_ms": profile_stats["critical_path_ms"],
            "spawn_count": len(exec_summary.spawns),
            "remote_spawn_count": len(remote_spawns),
            "max_concurrency_overlap": exec_summary.max_concurrency_overlap,
            "queue_p50_ms": round(percentile([s.queue_ms for s in stage_spawns], 50.0), 2),
            "queue_p95_ms": round(percentile([s.queue_ms for s in stage_spawns], 95.0), 2),
            "worker_setup_p50_ms": round(percentile([s.setup_ms for s in stage_spawns], 50.0), 2),
            "worker_setup_p95_ms": round(percentile([s.setup_ms for s in stage_spawns], 95.0), 2),
            "worker_exec_p50_ms": round(percentile([s.exec_ms for s in stage_spawns], 50.0), 2),
            "worker_exec_p95_ms": round(percentile([s.exec_ms for s in stage_spawns], 95.0), 2),
            "worker_output_upload_p50_ms": round(percentile([s.process_outputs_ms for s in stage_spawns], 50.0), 2),
            "worker_output_upload_p95_ms": round(percentile([s.process_outputs_ms for s in stage_spawns], 95.0), 2),
            "client_upload_p50_ms": round(percentile([s.client_upload_ms for s in stage_spawns], 50.0), 2),
            "client_upload_p95_ms": round(percentile([s.client_upload_ms for s in stage_spawns], 95.0), 2),
            "client_download_p50_ms": round(percentile([s.client_download_ms for s in stage_spawns], 50.0), 2),
            "client_download_p95_ms": round(percentile([s.client_download_ms for s in stage_spawns], 95.0), 2),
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
        if len(baseline) == 0:
            mismatches.append(f"{scenario}: baseline mode '{baseline_mode}' produced 0 comparable outputs")
        for mode in modes:
            if mode == baseline_mode:
                continue
            cand = mode_digests[mode]
            all_keys = sorted(set(baseline.keys()) | set(cand.keys()))
            for k in all_keys:
                if baseline.get(k) != cand.get(k):
                    mismatches.append(
                        f"{scenario}: {mode} vs {baseline_mode} path={k} ({cand.get(k)} != {baseline.get(k)})"
                    )
        parity_report[scenario] = {
            "baseline_mode": baseline_mode,
            "output_count": len(baseline),
            "parity_ok": len(mismatches) == 0 and len(baseline) > 0,
            "mismatches": mismatches,
        }
        errors.extend(mismatches)

    summary_rows: list[dict[str, Any]] = []
    for (scenario, mode), runs in sorted(grouped.items()):
        wall_med, wall_iqr = median_and_iqr([r["wall_ms"] for r in runs])
        crit_med, crit_iqr = median_and_iqr([r["critical_path_ms"] for r in runs])

        def _med(field_key: str, mode_runs: list[dict[str, Any]] = runs) -> float:
            return median_and_iqr([r[field_key] for r in mode_runs])[0]

        def _proc_med(proc_name: str, key: str, mode_runs: list[dict[str, Any]] = runs) -> float:
            vals = [r["cpu_rss"][proc_name][key] for r in mode_runs if proc_name in r["cpu_rss"]]
            return median_and_iqr(vals)[0] if vals else 0.0

        sandbox_vals = {r["sandbox"] for r in runs}
        if sandbox_vals == {True}:
            sandbox_summary: bool | str | None = True
        elif sandbox_vals == {False}:
            sandbox_summary = False
        elif sandbox_vals == {None}:
            sandbox_summary = None
        else:
            sandbox_summary = "mixed"

        summary_rows.append(
            {
                "scenario": scenario,
                "mode": mode,
                "sandbox": sandbox_summary,
                "runs": len(runs),
                "spawns": int(median_and_iqr([float(r["spawn_count"]) for r in runs])[0]),
                "max_concurrency_overlap": max(r["max_concurrency_overlap"] for r in runs),
                "wall_median_ms": wall_med,
                "wall_iqr_ms": wall_iqr,
                "critical_path_median_ms": crit_med,
                "critical_path_iqr_ms": crit_iqr,
                "queue_p50_ms": _med("queue_p50_ms"),
                "queue_p95_ms": _med("queue_p95_ms"),
                "worker_setup_p50_ms": _med("worker_setup_p50_ms"),
                "worker_setup_p95_ms": _med("worker_setup_p95_ms"),
                "worker_exec_p50_ms": _med("worker_exec_p50_ms"),
                "worker_exec_p95_ms": _med("worker_exec_p95_ms"),
                "worker_output_upload_p50_ms": _med("worker_output_upload_p50_ms"),
                "worker_output_upload_p95_ms": _med("worker_output_upload_p95_ms"),
                "client_upload_p50_ms": _med("client_upload_p50_ms"),
                "client_upload_p95_ms": _med("client_upload_p95_ms"),
                "client_download_p50_ms": _med("client_download_p50_ms"),
                "client_download_p95_ms": _med("client_download_p95_ms"),
                "kernel_task_cpu_mean_pct": _proc_med("kernel_task", "cpu_mean_pct"),
                "bb_worker_cpu_mean_pct": _proc_med("bb_worker", "cpu_mean_pct"),
                "bb_worker_rss_peak_mib": _proc_med("bb_worker", "rss_peak_mib"),
                "bb_runner_cpu_mean_pct": _proc_med("bb_runner", "cpu_mean_pct"),
                "bb_runner_rss_peak_mib": _proc_med("bb_runner", "rss_peak_mib"),
                "bb_storage_cpu_mean_pct": _proc_med("bb_storage", "cpu_mean_pct"),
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
        "## Worker Stage & Client Transfer Timings (median / IQR in ms)",
        "",
        "| Scenario | Mode | Sandbox | Runs | Spawns | Peak Conc. | Wall ms (IQR) | Crit Path ms (IQR) | Queue p50/p95 | Worker Setup+Fetch p50/p95 | Worker Exec p50/p95 | Worker OutUp p50/p95 | Client InUp p50/p95 | Client DL p50/p95 |",
        "|---|---|---|---:|---:|---:|---:|---:|---:|---:|---:|---:|---:|---:|",
    ]
    for row in report.get("summary", []):
        sb = row.get("sandbox")
        sb_label = "on" if sb is True else "off" if sb is False else ("mixed" if sb == "mixed" else "n/a")
        lines.append(
            f"| {row['scenario']} | {row['mode']} | {sb_label} | {row['runs']} | {row['spawns']} | "
            f"{row['max_concurrency_overlap']} | "
            f"{row['wall_median_ms']:.1f} ({row['wall_iqr_ms']:.1f}) | "
            f"{row['critical_path_median_ms']:.1f} ({row['critical_path_iqr_ms']:.1f}) | "
            f"{row['queue_p50_ms']:.1f}/{row['queue_p95_ms']:.1f} | "
            f"{row['worker_setup_p50_ms']:.1f}/{row['worker_setup_p95_ms']:.1f} | "
            f"{row['worker_exec_p50_ms']:.1f}/{row['worker_exec_p95_ms']:.1f} | "
            f"{row['worker_output_upload_p50_ms']:.1f}/{row['worker_output_upload_p95_ms']:.1f} | "
            f"{row['client_upload_p50_ms']:.1f}/{row['client_upload_p95_ms']:.1f} | "
            f"{row['client_download_p50_ms']:.1f}/{row['client_download_p95_ms']:.1f} |"
        )

    lines.extend(
        [
            "",
            "## Sampled Process CPU/Memory & Upstream Fallback Counters",
            "",
            "| Scenario | Mode | kernel_task CPU% (mean) | bb_worker CPU% (mean) | bb_worker RSS MiB (peak) | bb_runner CPU% (mean) | bb_runner RSS MiB (peak) | bb_storage CPU% (mean) | bb_storage RSS MiB (peak) | Upstream Reads | Upstream Writes |",
            "|---|---|---:|---:|---:|---:|---:|---:|---:|---:|---:|",
        ]
    )
    for row in report.get("summary", []):
        lines.append(
            f"| {row['scenario']} | {row['mode']} | "
            f"{row['kernel_task_cpu_mean_pct']:.1f} | "
            f"{row['bb_worker_cpu_mean_pct']:.1f} | "
            f"{row['bb_worker_rss_peak_mib']:.1f} | "
            f"{row['bb_runner_cpu_mean_pct']:.1f} | "
            f"{row['bb_runner_rss_peak_mib']:.1f} | "
            f"{row['bb_storage_cpu_mean_pct']:.1f} | "
            f"{row['bb_storage_rss_peak_mib']:.1f} | "
            f"{int(row['secondary_reads'])} | "
            f"{int(row['secondary_writes'])} |"
        )

    lines.extend(["", "## Output Digest Parity", ""])
    for scenario, pdata in sorted(report.get("parity", {}).items()):
        status = "PASS" if pdata["parity_ok"] else "FAIL"
        baseline = pdata["baseline_mode"]
        lines.append(f"- **{scenario}**: {status} ({pdata['output_count']} outputs compared against '{baseline}')")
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
        help="Fail if Prometheus scrapes are missing/unparseable or record any secondary upstream Put operations",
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
