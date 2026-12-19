"""
Run the CNM agent performance lab on the shared load-test platform in agent-sandbox, from CI.

A release-tracking run: it measures released agent images (latest 7.x GA, an anchor release, and main's nightly), not
the pipeline's own build. The platform's submitter sends the run, follows it, and downloads its results; these tasks
pick and pin the images and send the aggregated means to Datadog.
"""

from __future__ import annotations

import os
import time
from pathlib import Path

from invoke import Context, Exit, task

from tasks.libs.cnm_perf_lab import metrics, submitter, variants
from tasks.libs.common.utils import gitlab_section

REFS_FILE = Path("cnm-perf-lab-refs.txt")


def _write_refs(resolved: dict[str, variants.Variant], loadgen: str | None) -> None:
    lines = [f"{slot} {v.pinned}  # {v.label}" for slot, v in resolved.items()]
    if loadgen:
        lines.append(f"loadgen {loadgen}")
    REFS_FILE.write_text("\n".join(lines) + "\n")
    print("\n".join(lines))


@task(help={"refs": "Optional file of \"<slot> <image ref>\" lines (slot A, B, C or loadgen) over the release slots"})
def refs(ctx: Context, refs=None):
    """Resolve and pin the images a run would measure, without running it."""
    _write_refs(*variants.resolve(ctx, refs))


@task(
    help={
        "mode": "smoke (one short window per tracer mode) or rounds (the full Latin-square run)",
        "refs": "Optional file of \"<slot> <image ref>\" lines (slot A, B, C or loadgen) over the release slots",
        "spte_dir": "A checkout of ddoghq/system-probe-test-environments with the submitter installed in .venv",
        "results_dir": "Where the submitter downloads the run's results (job artifacts)",
        "send_metrics": "Send the aggregated means to Datadog (needs DD_API_KEY)",
    }
)
def run(
    ctx: Context,
    mode="smoke",
    refs=None,
    spte_dir=None,
    results_dir="cnm-perf-lab-results",
    send_metrics=True,
):
    """Run the CNM agent perf lab on the shared load-test platform and send its results to Datadog."""
    if mode not in ("smoke", "rounds"):
        raise Exit("mode must be smoke or rounds", code=2)
    spte_dir = spte_dir or os.environ.get("CNM_PERF_LAB_SPTE_DIR")
    if not spte_dir:
        raise Exit("pass --spte-dir or set CNM_PERF_LAB_SPTE_DIR", code=2)
    run_id = os.environ.get("CI_JOB_ID") or f"local-{int(time.time())}"

    with gitlab_section("Resolve the agent images", collapsed=True):
        resolved, loadgen = variants.resolve(ctx, refs)
        _write_refs(resolved, loadgen)

    submitter.fresh_dir(results_dir)
    with gitlab_section("Run the lab on the load-test platform"):
        submitter.run(ctx, spte_dir, submitter.command(spte_dir, resolved, mode, run_id, results_dir, loadgen))

    agg = Path(results_dir, "agg.json")
    if not agg.exists():
        raise Exit(f"the lab run reported ok but produced no agg.json; see {results_dir}/", code=1)
    if send_metrics:
        sent = metrics.send(Path(results_dir), resolved, metrics.run_tags(ctx, run_id, mode))
        print(f"sent {sent} metrics")
