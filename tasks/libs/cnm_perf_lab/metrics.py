"""Sends a run's aggregated means (agg.json) to Datadog as benchmark metrics."""

from __future__ import annotations

import json
import math
import os
import re
import time
from pathlib import Path

from invoke import Context

from tasks.libs.cnm_perf_lab.variants import Variant
from tasks.libs.common.constants import ORIGIN_CATEGORY, ORIGIN_PRODUCT, ORIGIN_SERVICE
from tasks.libs.common.datadog_api import create_gauge, send_metrics
from tasks.libs.common.utils import get_metric_origin

PREFIX = "datadog.agent.benchmark.cnm_perf_lab"
BATCH = 500
CORE_METRICS = {"sp_user", "sp_sys", "tap_outside_bpf", "kprobe_outside_bpf", "cnm_total"}


def unit(name: str) -> str | None:
    """The Datadog unit of an agg.json metric, where its name says it."""
    name = name.removesuffix("_adj")
    if name.startswith("perfpct_"):
        return "percent"
    if name.endswith("_cores") or name.startswith("perf_") or name in CORE_METRICS:
        return "core"
    if "_ns_per_" in name:
        return "nanosecond"
    if name.endswith("_ms") or "_ms_per_" in name:
        return "millisecond"
    return None


def metric_name(name: str) -> str:
    return f"{PREFIX}.{re.sub(r'[^A-Za-z0-9_.]', '_', name)}"


def _tag_value(v) -> str | None:
    if not isinstance(v, str | int | float) or isinstance(v, bool):
        return None
    return str(v).strip().replace(" ", "_") or None


def env_tags(env_path: Path) -> list[str]:
    """Cluster, AMI release and kernel tags from the run's env.json; missing fields are skipped."""
    try:
        env = json.loads(env_path.read_text())
    except (OSError, ValueError):
        return []
    if not isinstance(env, dict):
        return []
    tags = []
    for tag, key in (("cnm_perf_cluster", "cluster"), ("cnm_perf_ami", "ami_release")):
        if value := _tag_value(env.get(key)):
            tags.append(f"{tag}:{value}")
    nodes = env.get("nodes") if isinstance(env.get("nodes"), list) else []
    kernels = {_tag_value(n.get("kernel")) for n in nodes if isinstance(n, dict)}
    tags += [f"cnm_perf_kernel:{k}" for k in sorted(k for k in kernels if k)]
    return tags


def run_tags(ctx: Context, run_id: str, run_mode: str) -> list[str]:
    """Tags for every series of a run. git_ref is the pipeline's ref; the images are released ones, not its build."""
    ref = os.environ.get("CI_COMMIT_REF_NAME") or ctx.run("git rev-parse --abbrev-ref HEAD", hide=True).stdout.strip()
    return [
        f"git_ref:{ref}",
        f"run_id:{run_id}",
        f"run_mode:{run_mode}",
        f"pipeline_id:{os.environ.get('CI_PIPELINE_ID', 'local')}",
    ]


def series(agg: dict, variants: dict[str, Variant], base_tags: list[str]) -> list:
    """One gauge per tracer mode, variant and metric, with the mean of that metric's windows."""
    timestamp = int(time.time())
    origin = get_metric_origin(ORIGIN_PRODUCT, ORIGIN_CATEGORY, ORIGIN_SERVICE)
    out = []
    for mode, by_mode in agg.items():
        for slot, values in by_mode.get("variants", {}).items():
            tags = base_tags + [f"mode:{mode}", f"variant:{slot}"]
            if slot in variants:
                tags += variants[slot].tags()
            for name, value in values.items():
                mean = value.get("mean") if isinstance(value, dict) else None
                if isinstance(mean, int | float) and not isinstance(mean, bool) and math.isfinite(mean):
                    out.append(
                        create_gauge(metric_name(name), timestamp, mean, tags, unit=unit(name), metric_origin=origin)
                    )
    return out


def send(results_dir: Path, variants: dict[str, Variant], base_tags: list[str]) -> int:
    agg = json.loads((results_dir / "agg.json").read_text())
    all_series = series(agg, variants, base_tags + env_tags(results_dir / "env.json"))
    for offset in range(0, len(all_series), BATCH):
        send_metrics(all_series[offset : offset + BATCH])
    return len(all_series)
