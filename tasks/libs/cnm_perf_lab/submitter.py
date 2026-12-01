"""Runs the load-test platform's submitter (`inv cnm-perf` in ddoghq/system-probe-test-environments loadtest/linux)."""

from __future__ import annotations

import os
import shlex
import shutil
from pathlib import Path

from invoke import Context, Exit
from invoke.exceptions import CommandTimedOut

from tasks.libs.cnm_perf_lab.variants import Variant

# The submitter's infra overrides, from the job's variables, so CI needs no Pulumi state
INFRA_OVERRIDES = {
    "--queue-url": "CNM_PERF_LAB_QUEUE_URL",
    "--env-table": "CNM_PERF_LAB_ENV_TABLE",
    "--results-bucket": "CNM_PERF_LAB_RESULTS_BUCKET",
    "--loadgen-repo": "CNM_PERF_LAB_LOADGEN_REPO",
    "--max-envs": "CNM_PERF_LAB_MAX_ENVS",
}
STAGING_KEY_VAR = "CNM_PERF_LAB_STAGING_API_KEY"
ENV_FILE = "cnm-perf-lab-env"  # the env name, for `inv cancel` in after_script
# A full run takes about 3 h and the runner stops it by 6 h; leave time to send metrics before the job's script timeout
TIMEOUT_S = 6 * 3600 + 5 * 60


def command(
    spte_dir: str, variants: dict[str, Variant], mode: str, run_id: str, results_dir: str, loadgen: str | None
) -> list[str]:
    args = [
        str(Path(spte_dir, ".venv", "bin", "inv")),
        "cnm-perf",
        "--variants",
        ",".join(f"{slot}={v.pinned}" for slot, v in variants.items()),
        "--labels",
        ",".join(f"{slot}={v.label}" for slot, v in variants.items()),
        "--mode",
        mode,
        # The net_dev_queue program check only holds for the lab's own builds, not released images
        "--no-check-ndq",
        "--wait",
        "--results-dir",
        str(Path(results_dir).resolve()),
        "--env-file",
        str(Path(ENV_FILE).resolve()),
        "--run-id",
        run_id,
    ]
    if loadgen:
        args += ["--loadgen-image", loadgen]
    for flag, var in INFRA_OVERRIDES.items():
        if os.environ.get(var):
            args += [flag, os.environ[var]]
    return args


def fresh_dir(path: str) -> None:
    """Empty a results directory, so files from an earlier run can't pass for this one's."""
    resolved = Path(path).resolve()
    cwd = Path.cwd().resolve()
    if resolved == cwd or resolved in cwd.parents:
        raise Exit(f"results_dir {path} would empty the working directory", code=2)
    shutil.rmtree(resolved, ignore_errors=True)
    resolved.mkdir(parents=True)


def run(ctx: Context, spte_dir: str, args: list[str]) -> None:
    """Run the submitter until the run ends; any non-zero exit fails the job."""
    staging_key = os.environ.get(STAGING_KEY_VAR)
    if not staging_key:
        raise Exit(f"{STAGING_KEY_VAR} is not set: the lab's agents need a staging API key", code=2)
    try:
        with ctx.cd(str(Path(spte_dir, "loadtest", "linux"))):
            # The key goes to the submitter's environment only, never on its command line
            result = ctx.run(
                shlex.join(args), env={"DD_API_KEY": staging_key}, warn=True, in_stream=False, timeout=TIMEOUT_S
            )
    except CommandTimedOut as e:
        raise Exit(f"the submitter was still waiting after {TIMEOUT_S}s", code=1) from e
    if result.exited != 0:
        raise Exit(f"the lab run failed (submitter exited {result.exited})", code=1)
