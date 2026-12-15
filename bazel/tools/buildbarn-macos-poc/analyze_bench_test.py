"""Unit tests for analyze_bench.py with positive and negative control fixtures."""

from __future__ import annotations

import gzip
import json
import tempfile
import unittest
from pathlib import Path

import analyze_bench


def _encode_varint(v: int) -> bytes:
    if v < 0:
        v &= (1 << 64) - 1
    out = bytearray()
    while True:
        b = v & 0x7F
        v >>= 7
        if v:
            out.append(b | 0x80)
        else:
            out.append(b)
            return bytes(out)


def _field_varint(field_num: int, val: int) -> bytes:
    return _encode_varint((field_num << 3) | 0) + _encode_varint(val)


def _field_bytes(field_num: int, data: bytes) -> bytes:
    return _encode_varint((field_num << 3) | 2) + _encode_varint(len(data)) + data


def _delimited(msg: bytes) -> bytes:
    return _encode_varint(len(msg)) + msg


def _make_duration(ms: float) -> bytes:
    secs = int(ms // 1000)
    nanos = int((ms - secs * 1000) * 1_000_000)
    return _field_varint(1, secs) + _field_varint(2, nanos)


def _make_timestamp(secs: int, nanos: int = 0) -> bytes:
    return _field_varint(1, secs) + _field_varint(2, nanos)


def _build_compact_log(
    spawns: list[dict],
    symlink_actions: list[tuple[str, str, str, str]] | None = None,
) -> bytes:
    chunks: list[bytes] = []
    next_id = 1
    for in_path, out_path, label, mnem in symlink_actions or []:
        sa_msg = b""
        if in_path:
            sa_msg += _field_bytes(1, in_path.encode())
        if out_path:
            sa_msg += _field_bytes(2, out_path.encode())
        if label:
            sa_msg += _field_bytes(3, label.encode())
        if mnem:
            sa_msg += _field_bytes(4, mnem.encode())
        chunks.append(_delimited(_field_bytes(8, sa_msg)))
    for sp in spawns:
        output_msgs: list[bytes] = []
        for out_path, digest_hash, size_bytes in sp.get("outputs", []):
            fid = next_id
            next_id += 1
            digest_msg = _field_bytes(1, digest_hash.encode()) + _field_varint(2, size_bytes)
            file_msg = _field_bytes(1, out_path.encode()) + _field_bytes(2, digest_msg)
            chunks.append(_delimited(_field_varint(1, fid) + _field_bytes(3, file_msg)))
            output_msgs.append(_field_bytes(6, _field_varint(5, fid)))

        for sym_path, target_path in sp.get("symlinks", []):
            sid = next_id
            next_id += 1
            sym_msg = _field_bytes(1, sym_path.encode()) + _field_bytes(2, target_path.encode())
            chunks.append(_delimited(_field_varint(1, sid) + _field_bytes(5, sym_msg)))
            output_msgs.append(_field_bytes(6, _field_varint(5, sid)))

        for bad_oid in sp.get("unresolved_output_ids", []):
            output_msgs.append(_field_bytes(6, _field_varint(5, bad_oid)))

        for inv_path in sp.get("invalid_outputs", []):
            output_msgs.append(_field_bytes(6, _field_bytes(4, inv_path.encode())))

        metrics_msg = (
            _field_bytes(1, _make_duration(sp.get("total_ms", 200)))
            + _field_bytes(4, _make_duration(sp.get("client_download_ms", 3)))
            + _field_bytes(5, _make_duration(sp.get("queue_ms", 5)))
            + _field_bytes(6, _make_duration(sp.get("setup_ms", 25)))
            + _field_bytes(7, _make_duration(sp.get("client_upload_ms", 12)))
            + _field_bytes(8, _make_duration(sp.get("exec_ms", 150)))
            + _field_bytes(9, _make_duration(sp.get("process_outputs_ms", 420)))
            + _field_bytes(20, _make_timestamp(sp.get("start_s", 1700000000)))
        )
        spawn_msg = (
            b"".join(output_msgs)
            + _field_bytes(7, sp["target"].encode())
            + _field_bytes(8, sp["mnemonic"].encode())
            + _field_bytes(11, sp["runner"].encode())
            + _field_bytes(18, metrics_msg)
        )
        chunks.append(_delimited(_field_bytes(7, spawn_msg)))
    return b"".join(chunks)


def _write_run_fixture(
    root: Path,
    scenario: str,
    mode: str,
    run: int,
    spawns: list[dict],
    wall_ms: float,
    prom_before: str | None = "",
    prom_after: str | None = "",
    symlink_actions: list[tuple[str, str, str, str]] | None = None,
    sandbox: bool | None = None,
) -> None:
    stem = f"{scenario}-{mode}-r{run}"
    exec_path = root / f"{stem}.binpb"
    exec_path.write_bytes(_build_compact_log(spawns, symlink_actions=symlink_actions))

    profile_path = root / f"{stem}.profile.gz"
    profile_payload = {
        "traceEvents": [
            {"cat": "build", "ts": 0, "dur": int(wall_ms * 1000)},
            {"cat": "critical path component", "ts": 1000, "dur": int(wall_ms * 500)},
        ]
    }
    with gzip.open(profile_path, "wt", encoding="utf-8") as fh:
        json.dump(profile_payload, fh)

    csv_path = root / f"{stem}.cpu.csv"
    csv_path.write_text(
        "ts,process,cpu_pct,rss_kib\n"
        "1,kernel_task,12.5,0\n"
        "1,bb_worker,35.0,102400\n"
        "1,bb_runner,4.5,16384\n"
        "1,bb_storage,5.0,65536\n",
        encoding="utf-8",
    )

    meta: dict[str, object] = {
        "scenario": scenario,
        "mode": mode,
        "run": run,
        "wall_ms": wall_ms,
        "exec_log": exec_path.name,
        "profile": profile_path.name,
        "cpu_rss_csv": csv_path.name,
    }
    if sandbox is not None:
        meta["sandbox"] = sandbox
    if prom_before is not None and prom_after is not None:
        before_path = root / f"{stem}.storage.before.prom"
        after_path = root / f"{stem}.storage.after.prom"
        before_path.write_text(prom_before, encoding="utf-8")
        after_path.write_text(prom_after, encoding="utf-8")
        meta["storage_metrics_before"] = before_path.name
        meta["storage_metrics_after"] = after_path.name

    (root / f"run-{stem}.json").write_text(json.dumps(meta), encoding="utf-8")


class AnalyzeBenchTest(unittest.TestCase):
    def test_positive_stage_timing_separation_concurrency_and_zero_upstream_writes(self) -> None:
        prom_before = (
            "process_start_time_seconds 1700000100.5\n"
            'buildbarn_blobstore_blob_access_operations_duration_seconds_count'
            '{backend_type="grpc",name="ContentAddressableStorage",operation="Get"} 10\n'
            'buildbarn_blobstore_blob_access_operations_duration_seconds_count'
            '{backend_type="grpc",name="ContentAddressableStorage",operation="Put"} 0\n'
        )
        prom_after = (
            "process_start_time_seconds 1700000100.5\n"
            'buildbarn_blobstore_blob_access_operations_duration_seconds_count'
            '{backend_type="grpc",name="ContentAddressableStorage",operation="Get"} 14\n'
            'buildbarn_blobstore_blob_access_operations_duration_seconds_count'
            '{backend_type="grpc",name="ContentAddressableStorage",operation="Put"} 0\n'
        )
        spawns = [
            {
                "target": f"//pkg:t{i}",
                "mnemonic": "GoCompilePkg",
                "runner": "remote",
                "start_s": 1700000000,
                "setup_ms": 340,
                "exec_ms": 1500,
                "process_outputs_ms": 480,
                "client_upload_ms": 11,
                "client_download_ms": 2,
                "outputs": [(f"bazel-out/t{i}.a", f"deadbeef{i}", 42)],
            }
            for i in range(4)
        ]
        with tempfile.TemporaryDirectory() as tmp:
            root = Path(tmp)
            for idx, mode in enumerate(("native-1dir", "native-4dir", "nfsv4.0-4dir", "nfsv4.1-4dir")):
                _write_run_fixture(
                    root,
                    scenario="compile",
                    mode=mode,
                    run=1,
                    spawns=spawns,
                    wall_ms=1000.0 + idx * 100.0,
                    prom_before=prom_before,
                    prom_after=prom_after,
                )
            md_out = root / "report.md"
            json_out = root / "report.json"
            rc = analyze_bench.main(
                [
                    str(root),
                    "--markdown-out",
                    str(md_out),
                    "--json-out",
                    str(json_out),
                    "--check-zero-upstream-writes",
                ]
            )
            self.assertEqual(rc, 0)
            report = json.loads(json_out.read_text(encoding="utf-8"))
            self.assertEqual(report["errors"], [])
            self.assertTrue(report["parity"]["compile"]["parity_ok"])
            self.assertEqual(len(report["summary"]), 4)
            row0 = report["summary"][0]
            self.assertEqual(row0["max_concurrency_overlap"], 4)
            # Worker stage timings must be distinct from client input-upload / output-download timings.
            self.assertEqual(row0["worker_setup_p50_ms"], 340.0)
            self.assertEqual(row0["worker_output_upload_p50_ms"], 480.0)
            self.assertEqual(row0["client_upload_p50_ms"], 11.0)
            self.assertEqual(row0["client_download_p50_ms"], 2.0)
            self.assertEqual(row0["bb_runner_cpu_mean_pct"], 4.5)
            self.assertEqual(row0["bb_storage_cpu_mean_pct"], 5.0)
            self.assertEqual(row0["secondary_reads"], 4.0)
            self.assertEqual(row0["secondary_writes"], 0.0)
            md = md_out.read_text(encoding="utf-8")
            self.assertIn("Worker Setup+Fetch p50/p95", md)
            self.assertIn("Worker OutUp p50/p95", md)
            self.assertIn("Client InUp p50/p95", md)
            self.assertIn("Client DL p50/p95", md)

    def test_test_runner_timestamp_metadata_excluded_from_parity(self) -> None:
        with tempfile.TemporaryDirectory() as tmp:
            root = Path(tmp)
            spawns_a = [
                {
                    "target": "//bazel/tests:does_python_work",
                    "mnemonic": "TestRunner",
                    "runner": "remote",
                    "outputs": [
                        ("bazel-testlogs/bazel/tests/does_python_work/test.log", "aaa111", 10),
                        ("bazel-testlogs/bazel/tests/does_python_work/test.xml", "bbb111", 10),
                        ("bazel-bin/bazel/tests/does_python_work.validated", "same_hash", 10),
                    ],
                }
            ]
            spawns_b = [
                {
                    "target": "//bazel/tests:does_python_work",
                    "mnemonic": "TestRunner",
                    "runner": "remote",
                    "outputs": [
                        ("bazel-testlogs/bazel/tests/does_python_work/test.log", "ccc999", 10),
                        ("bazel-testlogs/bazel/tests/does_python_work/test.xml", "ddd999", 10),
                        ("bazel-bin/bazel/tests/does_python_work.validated", "same_hash", 10),
                    ],
                }
            ]
            _write_run_fixture(root, "light", "native-1dir", 1, spawns_a, 500.0)
            _write_run_fixture(root, "light", "nfsv4.1-4dir", 1, spawns_b, 480.0)
            rc = analyze_bench.main([str(root), "--markdown-out", str(root / "r.md")])
            self.assertEqual(rc, 0)

    def test_negative_zero_spawns_rejected(self) -> None:
        with tempfile.TemporaryDirectory() as tmp:
            root = Path(tmp)
            _write_run_fixture(root, "compile", "native-1dir", 1, [], 100.0)
            rc = analyze_bench.main([str(root), "--markdown-out", str(root / "r.md")])
            self.assertNotEqual(rc, 0)

    def test_negative_zero_outputs_parity_rejected(self) -> None:
        with tempfile.TemporaryDirectory() as tmp:
            root = Path(tmp)
            spawns = [
                {
                    "target": "//pkg:empty",
                    "mnemonic": "TestRunner",
                    "runner": "remote",
                    "outputs": [("bazel-testlogs/pkg/test.log", "aaa111", 10)],
                }
            ]
            _write_run_fixture(root, "light", "native-1dir", 1, spawns, 200.0)
            _write_run_fixture(root, "light", "nfsv4.1-4dir", 1, spawns, 200.0)
            rc = analyze_bench.main([str(root), "--markdown-out", str(root / "r.md")])
            self.assertNotEqual(rc, 0)

    def test_negative_digest_mismatch_rejected(self) -> None:
        with tempfile.TemporaryDirectory() as tmp:
            root = Path(tmp)
            base_spawns = [
                {
                    "target": "//pkg:a",
                    "mnemonic": "Genrule",
                    "runner": "remote",
                    "outputs": [("bazel-out/a.txt", "aaaa1111", 10)],
                }
            ]
            bad_spawns = [
                {
                    "target": "//pkg:a",
                    "mnemonic": "Genrule",
                    "runner": "remote",
                    "outputs": [("bazel-out/a.txt", "bbbb2222", 10)],
                }
            ]
            _write_run_fixture(root, "compile", "native-1dir", 1, base_spawns, 500.0)
            _write_run_fixture(root, "compile", "nfsv4.1-4dir", 1, bad_spawns, 550.0)
            rc = analyze_bench.main([str(root), "--markdown-out", str(root / "r.md")])
            self.assertNotEqual(rc, 0)

    def test_symlink_output_parity_and_mismatch_rejection(self) -> None:
        with tempfile.TemporaryDirectory() as tmp:
            root = Path(tmp)
            spawns_ok = [
                {
                    "target": "//pkg:sym",
                    "mnemonic": "Symlink",
                    "runner": "remote",
                    "symlinks": [("bazel-out/link", "../target_v1")],
                }
            ]
            spawns_bad = [
                {
                    "target": "//pkg:sym",
                    "mnemonic": "Symlink",
                    "runner": "remote",
                    "symlinks": [("bazel-out/link", "../target_v2")],
                }
            ]
            _write_run_fixture(root, "compile", "native-1dir", 1, spawns_ok, 100.0)
            _write_run_fixture(root, "compile", "nfsv4.1-4dir", 1, spawns_ok, 100.0)
            self.assertEqual(analyze_bench.main([str(root), "--markdown-out", str(root / "r.md")]), 0)

            _write_run_fixture(root, "compile", "nfsv4.1-4dir", 1, spawns_bad, 100.0)
            self.assertNotEqual(analyze_bench.main([str(root), "--markdown-out", str(root / "r.md")]), 0)

    def test_negative_unsupported_output_record_rejected(self) -> None:
        with tempfile.TemporaryDirectory() as tmp:
            root = Path(tmp)
            spawns = [
                {
                    "target": "//pkg:a",
                    "mnemonic": "Genrule",
                    "runner": "remote",
                    "outputs": [("bazel-out/a.txt", "aaaa1111", 10)],
                    "unresolved_output_ids": [9999],
                }
            ]
            _write_run_fixture(root, "compile", "native-1dir", 1, spawns, 100.0)
            rc = analyze_bench.main([str(root), "--markdown-out", str(root / "r.md")])
            self.assertNotEqual(rc, 0)

    def test_negative_local_fallback_rejected(self) -> None:
        with tempfile.TemporaryDirectory() as tmp:
            root = Path(tmp)
            spawns = [
                {
                    "target": "//pkg:a",
                    "mnemonic": "Genrule",
                    "runner": "darwin-sandbox",
                    "outputs": [("bazel-out/a.txt", "aaaa1111", 10)],
                }
            ]
            _write_run_fixture(root, "compile", "native-1dir", 1, spawns, 500.0)
            rc = analyze_bench.main([str(root), "--markdown-out", str(root / "r.md")])
            self.assertNotEqual(rc, 0)

    def test_negative_upstream_write_rejected(self) -> None:
        prom_before = (
            "process_start_time_seconds 1700000100.5\n"
            'buildbarn_blobstore_blob_access_operations_duration_seconds_count'
            '{backend_type="grpc",name="ContentAddressableStorage",operation="Put"} 0\n'
        )
        prom_after = (
            "process_start_time_seconds 1700000100.5\n"
            'buildbarn_blobstore_blob_access_operations_duration_seconds_count'
            '{backend_type="grpc",name="ContentAddressableStorage",operation="Put"} 1\n'
        )
        spawns = [
            {
                "target": "//pkg:a",
                "mnemonic": "Genrule",
                "runner": "remote",
                "outputs": [("bazel-out/a.txt", "aaaa1111", 10)],
            }
        ]
        with tempfile.TemporaryDirectory() as tmp:
            root = Path(tmp)
            _write_run_fixture(
                root,
                "compile",
                "native-1dir",
                1,
                spawns,
                500.0,
                prom_before=prom_before,
                prom_after=prom_after,
            )
            rc = analyze_bench.main([str(root), "--markdown-out", str(root / "r.md"), "--check-zero-upstream-writes"])
            self.assertNotEqual(rc, 0)

    def test_negative_missing_or_empty_prometheus_scrape_rejected(self) -> None:
        spawns = [
            {
                "target": "//pkg:a",
                "mnemonic": "Genrule",
                "runner": "remote",
                "outputs": [("bazel-out/a.txt", "aaaa1111", 10)],
            }
        ]
        # Missing scrape files entirely.
        with tempfile.TemporaryDirectory() as tmp:
            root = Path(tmp)
            _write_run_fixture(root, "compile", "native-1dir", 1, spawns, 500.0, prom_before=None, prom_after=None)
            rc = analyze_bench.main([str(root), "--markdown-out", str(root / "r.md"), "--check-zero-upstream-writes"])
            self.assertNotEqual(rc, 0)

        # Empty / unparseable scrape files.
        with tempfile.TemporaryDirectory() as tmp:
            root = Path(tmp)
            _write_run_fixture(root, "compile", "native-1dir", 1, spawns, 500.0, prom_before="not valid", prom_after="")
            rc = analyze_bench.main([str(root), "--markdown-out", str(root / "r.md"), "--check-zero-upstream-writes"])
            self.assertNotEqual(rc, 0)

    def test_negative_invalid_output_path_rejected(self) -> None:
        spawns = [
            {
                "target": "//pkg:a",
                "mnemonic": "GoCompilePkg",
                "runner": "remote",
                "outputs": [("bazel-out/a.a", "aaaa1111", 10)],
                "invalid_outputs": ["bazel-out/missing.x"],
            }
        ]
        with tempfile.TemporaryDirectory() as tmp:
            root = Path(tmp)
            _write_run_fixture(root, "compile", "native-1dir", 1, spawns, 200.0)
            _write_run_fixture(root, "compile", "nfsv4.1-4dir", 1, spawns, 200.0)
            rc = analyze_bench.main([str(root), "--markdown-out", str(root / "r.md")])
            self.assertNotEqual(rc, 0)

    def test_symlink_action_parity_and_mismatch_and_malformed_rejection(self) -> None:
        spawns = [
            {
                "target": "//pkg:a",
                "mnemonic": "Genrule",
                "runner": "remote",
                "outputs": [("bazel-out/a.txt", "aaaa1111", 10)],
            }
        ]
        sa_v1 = [("bazel-out/bin/tool_v1", "bazel-out/bin/tool_link", "//pkg:tool", "ExecutableSymlink")]
        sa_v2 = [("bazel-out/bin/tool_v2", "bazel-out/bin/tool_link", "//pkg:tool", "ExecutableSymlink")]
        sa_bad = [("", "bazel-out/bin/tool_link", "//pkg:tool", "ExecutableSymlink")]
        with tempfile.TemporaryDirectory() as tmp:
            root = Path(tmp)
            _write_run_fixture(root, "compile", "native-1dir", 1, spawns, 200.0, symlink_actions=sa_v1)
            _write_run_fixture(root, "compile", "nfsv4.1-4dir", 1, spawns, 200.0, symlink_actions=sa_v1)
            self.assertEqual(analyze_bench.main([str(root), "--markdown-out", str(root / "r.md")]), 0)

            _write_run_fixture(root, "compile", "nfsv4.1-4dir", 1, spawns, 200.0, symlink_actions=sa_v2)
            self.assertNotEqual(analyze_bench.main([str(root), "--markdown-out", str(root / "r.md")]), 0)

            _write_run_fixture(root, "compile", "nfsv4.1-4dir", 1, spawns, 200.0, symlink_actions=sa_bad)
            self.assertNotEqual(analyze_bench.main([str(root), "--markdown-out", str(root / "r.md")]), 0)

    def test_negative_unrelated_only_prometheus_scrape_rejected(self) -> None:
        spawns = [
            {
                "target": "//pkg:a",
                "mnemonic": "Genrule",
                "runner": "remote",
                "outputs": [("bazel-out/a.txt", "aaaa1111", 10)],
            }
        ]
        unrelated = "go_goroutines 42\nprocess_resident_memory_bytes 1048576\n"
        with tempfile.TemporaryDirectory() as tmp:
            root = Path(tmp)
            _write_run_fixture(
                root, "compile", "native-1dir", 1, spawns, 500.0, prom_before=unrelated, prom_after=unrelated
            )
            rc = analyze_bench.main([str(root), "--markdown-out", str(root / "r.md"), "--check-zero-upstream-writes"])
            self.assertNotEqual(rc, 0)

    def test_negative_prometheus_counter_reset_rejected(self) -> None:
        spawns = [
            {
                "target": "//pkg:a",
                "mnemonic": "Genrule",
                "runner": "remote",
                "outputs": [("bazel-out/a.txt", "aaaa1111", 10)],
            }
        ]
        prom_before = (
            "process_start_time_seconds 1700000100.5\n"
            'buildbarn_blobstore_blob_access_operations_duration_seconds_count'
            '{backend_type="grpc",name="ContentAddressableStorage",operation="Get"} 25\n'
            'buildbarn_blobstore_blob_access_operations_duration_seconds_count'
            '{backend_type="grpc",name="ContentAddressableStorage",operation="Put"} 0\n'
        )
        prom_after = (
            "process_start_time_seconds 1700000100.5\n"
            'buildbarn_blobstore_blob_access_operations_duration_seconds_count'
            '{backend_type="grpc",name="ContentAddressableStorage",operation="Get"} 3\n'
            'buildbarn_blobstore_blob_access_operations_duration_seconds_count'
            '{backend_type="grpc",name="ContentAddressableStorage",operation="Put"} 0\n'
        )
        with tempfile.TemporaryDirectory() as tmp:
            root = Path(tmp)
            _write_run_fixture(
                root, "compile", "native-1dir", 1, spawns, 500.0, prom_before=prom_before, prom_after=prom_after
            )
            rc = analyze_bench.main([str(root), "--markdown-out", str(root / "r.md"), "--check-zero-upstream-writes"])
            self.assertNotEqual(rc, 0)

    def test_negative_primary_only_prometheus_scrape_rejected(self) -> None:
        spawns = [
            {
                "target": "//pkg:a",
                "mnemonic": "Genrule",
                "runner": "remote",
                "outputs": [("bazel-out/a.txt", "aaaa1111", 10)],
            }
        ]
        primary_only = (
            "process_start_time_seconds 1700000100.5\n"
            'buildbarn_blobstore_blob_access_operations_duration_seconds_count'
            '{backend_type="local",name="ContentAddressableStorage",operation="Get"} 100\n'
            'buildbarn_blobstore_blob_access_operations_duration_seconds_count'
            '{backend_type="local",name="ContentAddressableStorage",operation="Put"} 20\n'
        )
        with tempfile.TemporaryDirectory() as tmp:
            root = Path(tmp)
            _write_run_fixture(
                root,
                "compile",
                "native-1dir",
                1,
                spawns,
                500.0,
                prom_before=primary_only,
                prom_after=primary_only,
            )
            rc = analyze_bench.main([str(root), "--markdown-out", str(root / "r.md"), "--check-zero-upstream-writes"])
            self.assertNotEqual(rc, 0)

    def test_negative_process_start_time_mismatch_rejected(self) -> None:
        spawns = [
            {
                "target": "//pkg:a",
                "mnemonic": "Genrule",
                "runner": "remote",
                "outputs": [("bazel-out/a.txt", "aaaa1111", 10)],
            }
        ]
        prom_before = (
            "process_start_time_seconds 1700000100.0\n"
            'buildbarn_blobstore_blob_access_operations_duration_seconds_count'
            '{backend_type="grpc",name="ContentAddressableStorage",operation="Get"} 10\n'
            'buildbarn_blobstore_blob_access_operations_duration_seconds_count'
            '{backend_type="grpc",name="ContentAddressableStorage",operation="Put"} 0\n'
        )
        prom_after = (
            "process_start_time_seconds 1700000200.0\n"
            'buildbarn_blobstore_blob_access_operations_duration_seconds_count'
            '{backend_type="grpc",name="ContentAddressableStorage",operation="Get"} 12\n'
            'buildbarn_blobstore_blob_access_operations_duration_seconds_count'
            '{backend_type="grpc",name="ContentAddressableStorage",operation="Put"} 0\n'
        )
        with tempfile.TemporaryDirectory() as tmp:
            root = Path(tmp)
            _write_run_fixture(
                root, "compile", "native-1dir", 1, spawns, 500.0, prom_before=prom_before, prom_after=prom_after
            )
            rc = analyze_bench.main([str(root), "--markdown-out", str(root / "r.md"), "--check-zero-upstream-writes"])
            self.assertNotEqual(rc, 0)

    def test_positive_cold_start_fallback_before_zero_series(self) -> None:
        spawns = [
            {
                "target": "//pkg:a",
                "mnemonic": "Genrule",
                "runner": "remote",
                "outputs": [("bazel-out/a.txt", "aaaa1111", 10)],
            }
        ]
        prom_before = (
            "process_start_time_seconds 1700000100.5\n"
            'buildbarn_blobstore_blob_access_operations_duration_seconds_count'
            '{backend_type="local_block_device",name="ContentAddressableStorage",operation="Get"} 5\n'
        )
        prom_after = (
            "process_start_time_seconds 1700000100.5\n"
            'buildbarn_blobstore_blob_access_operations_duration_seconds_count'
            '{backend_type="local_block_device",name="ContentAddressableStorage",operation="Get"} 20\n'
            'buildbarn_blobstore_blob_access_operations_duration_seconds_count'
            '{backend_type="grpc",name="ContentAddressableStorage",operation="Get"} 12\n'
        )
        with tempfile.TemporaryDirectory() as tmp:
            root = Path(tmp)
            json_out = root / "report.json"
            _write_run_fixture(
                root, "compile", "native-1dir", 1, spawns, 500.0, prom_before=prom_before, prom_after=prom_after
            )
            rc = analyze_bench.main(
                [
                    str(root),
                    "--markdown-out",
                    str(root / "r.md"),
                    "--json-out",
                    str(json_out),
                    "--check-zero-upstream-writes",
                ]
            )
            self.assertEqual(rc, 0)
            report = json.loads(json_out.read_text(encoding="utf-8"))
            self.assertEqual(report["summary"][0]["secondary_reads"], 12.0)
            self.assertEqual(report["summary"][0]["secondary_writes"], 0.0)

    def test_negative_missing_process_start_time_rejected(self) -> None:
        spawns = [
            {
                "target": "//pkg:a",
                "mnemonic": "Genrule",
                "runner": "remote",
                "outputs": [("bazel-out/a.txt", "aaaa1111", 10)],
            }
        ]
        grpc_only = (
            'buildbarn_blobstore_blob_access_operations_duration_seconds_count'
            '{backend_type="grpc",name="ContentAddressableStorage",operation="Get"} 10\n'
            'buildbarn_blobstore_blob_access_operations_duration_seconds_count'
            '{backend_type="grpc",name="ContentAddressableStorage",operation="Put"} 0\n'
        )
        grpc_with_start = "process_start_time_seconds 1700000100.5\n" + grpc_only
        # Missing from both scrapes.
        with tempfile.TemporaryDirectory() as tmp:
            root = Path(tmp)
            _write_run_fixture(
                root, "compile", "native-1dir", 1, spawns, 500.0, prom_before=grpc_only, prom_after=grpc_only
            )
            rc = analyze_bench.main([str(root), "--markdown-out", str(root / "r.md"), "--check-zero-upstream-writes"])
            self.assertNotEqual(rc, 0)
        # Missing from before scrape only.
        with tempfile.TemporaryDirectory() as tmp:
            root = Path(tmp)
            _write_run_fixture(
                root, "compile", "native-1dir", 1, spawns, 500.0, prom_before=grpc_only, prom_after=grpc_with_start
            )
            rc = analyze_bench.main([str(root), "--markdown-out", str(root / "r.md"), "--check-zero-upstream-writes"])
            self.assertNotEqual(rc, 0)

    def test_negative_non_finite_or_non_positive_process_start_time_rejected(self) -> None:
        spawns = [
            {
                "target": "//pkg:a",
                "mnemonic": "Genrule",
                "runner": "remote",
                "outputs": [("bazel-out/a.txt", "aaaa1111", 10)],
            }
        ]
        grpc_body = (
            'buildbarn_blobstore_blob_access_operations_duration_seconds_count'
            '{backend_type="grpc",name="ContentAddressableStorage",operation="Get"} 10\n'
            'buildbarn_blobstore_blob_access_operations_duration_seconds_count'
            '{backend_type="grpc",name="ContentAddressableStorage",operation="Put"} 0\n'
        )
        for bad_ts in ("0", "-5", "+Inf", "-Inf", "NaN"):
            prom = f"process_start_time_seconds {bad_ts}\n" + grpc_body
            with tempfile.TemporaryDirectory() as tmp:
                root = Path(tmp)
                _write_run_fixture(root, "compile", "native-1dir", 1, spawns, 500.0, prom_before=prom, prom_after=prom)
                rc = analyze_bench.main(
                    [str(root), "--markdown-out", str(root / "r.md"), "--check-zero-upstream-writes"]
                )
                self.assertNotEqual(rc, 0, f"Expected rejection for process_start_time_seconds={bad_ts}")

    def test_sandbox_metadata_and_legacy_backward_compat(self) -> None:
        spawns = [
            {
                "target": "//pkg:a",
                "mnemonic": "Genrule",
                "runner": "remote",
                "outputs": [("bazel-out/a.txt", "aaaa1111", 10)],
            }
        ]
        with tempfile.TemporaryDirectory() as tmp:
            root = Path(tmp)
            _write_run_fixture(root, "compile", "native-4dir", 1, spawns, 500.0, sandbox=False)
            _write_run_fixture(root, "compile", "nfsv4.1-4dir", 1, spawns, 600.0, sandbox=True)
            _write_run_fixture(root, "compile", "native-1dir", 1, spawns, 480.0, sandbox=None)
            _write_run_fixture(root, "compile", "nfsv4.0-4dir", 1, spawns, 610.0, sandbox=True)
            _write_run_fixture(root, "compile", "nfsv4.0-4dir", 2, spawns, 620.0, sandbox=False)

            report, errors = analyze_bench.analyze_runs(root)
            self.assertEqual(errors, [])
            by_mode = {row["mode"]: row for row in report["summary"]}
            self.assertIs(by_mode["native-4dir"]["sandbox"], False)
            self.assertIs(by_mode["nfsv4.1-4dir"]["sandbox"], True)
            self.assertIsNone(by_mode["native-1dir"]["sandbox"])
            self.assertEqual(by_mode["nfsv4.0-4dir"]["sandbox"], "mixed")

            md = analyze_bench.render_markdown(report)
            self.assertIn("| compile | native-4dir | off |", md)
            self.assertIn("| compile | nfsv4.1-4dir | on |", md)
            self.assertIn("| compile | native-1dir | n/a |", md)
            self.assertIn("| compile | nfsv4.0-4dir | mixed |", md)


if __name__ == "__main__":
    unittest.main()
