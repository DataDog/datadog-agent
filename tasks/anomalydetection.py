"""
Invoke tasks for anomaly detection dev tooling (not part of agent build).
"""

import glob
import json
import math
import os
import random
import shlex
import shutil
import socket
import subprocess
import sys
import tempfile
import time
from contextlib import chdir
from pathlib import Path

from invoke import Exit, task

from tasks.libs.anomalydetection.ablation import AgentCIClient, run_ablation, write_json
from tasks.libs.anomalydetection.datasets import (
    DEFAULT_DATASET,
    DEFAULT_PROJECT,
    DEFAULT_SITE,
    prepare_dataset,
    read_dataset,
)
from tasks.libs.anomalydetection.ddeval import (
    ARTIFACT_BUCKET,
    ARTIFACT_REGION,
    RedactingWriter,
    artifact_metadata_matches,
    build_experiment_config,
    local_testbench_key,
    redacted_presigned_url,
    sha256_file,
    validate_linux_amd64_executable,
    validate_presigned_artifact_url,
    workflow_run_args,
)
from tasks.libs.anomalydetection.eval import (
    ABLATION_CORRELATORS,
    DETECTORS,
    EXTRACTORS,
    F1_SCORING_VERSION,
    SUPPORTED_CORRELATORS,
    StepLogger,
    _anchor_combos,
    _build_optuna_config,
    _combo_to_config,
    _fmt_wall_dur,
    _full_stack_combo,
    _prepare_eval_output_dir,
    _scenario_f1_from_bayesian_report,
    aggregate_eval_component_results,
    print_eval_bayesian_summary,
    print_eval_component_summary,
    print_eval_scenarios_summary,
    print_eval_tp_summary,
    random_component_combinations,
    require_f1_report,
    scenario_mode,
    validate_workflow_components,
    workflow_detectors,
)
from tasks.libs.anomalydetection.eval import (
    AWS_PROFILE as AWS_VAULT_PROFILE,
)
from tasks.libs.common.auth import datadog_infra_token
from tasks.libs.common.color import Color, color_message
from tasks.libs.common.utils import join_command
from tasks.schema.generate import schema_codegen

# --- Build ---


@task
def build_scorer(ctx):
    """
    Builds the anomalydetection-scorer binary to bin/anomalydetection-scorer.
    """
    # TODO: remove once Bazel is used to build the Agent
    schema_codegen(ctx)

    ctx.run("go build -C internal/anomalydetection/scorer -o ../../../bin/anomalydetection-scorer .")


@task
def build_testbench(ctx):
    """
    Builds the anomalydetection-testbench binary to bin/anomalydetection-testbench.
    """
    _build_testbench(ctx)


def _resolve_main_base_commit(ctx) -> str:
    for ref in ("origin/main", "main"):
        result = ctx.run(f"git merge-base {ref} HEAD", hide=True, warn=True)
        if result and result.ok and result.stdout.strip():
            return result.stdout.strip()
    return ""


def _build_testbench(ctx, *, env: dict[str, str] | None = None):
    # TODO: remove once Bazel is used to build the Agent
    schema_codegen(ctx)
    commit = os.environ.get("CI_COMMIT_SHA", "").strip()
    if not commit:
        result = ctx.run("git rev-parse HEAD", hide=True, warn=True)
        if result and result.ok:
            commit = result.stdout.strip()
            status = ctx.run("git status --porcelain", hide=True, warn=True)
            if commit and status and status.ok and status.stdout.strip():
                commit = f"{commit}-dirty"
    main_base = _resolve_main_base_commit(ctx)
    cmd = ["go", "build", "-C", "internal/anomalydetection/testbench", "-tags", "python,anomalydetectiontestbench"]
    ldflags = []
    if commit:
        ldflags.append(f"-X github.com/DataDog/datadog-agent/pkg/version.FullCommit={commit}")
    if main_base:
        ldflags.append(
            f"-X github.com/DataDog/datadog-agent/internal/anomalydetection/testbench/bench.MainBaseCommit={main_base}"
        )
    if ldflags:
        cmd.extend(["-ldflags", " ".join(ldflags)])
    cmd.extend(["-o", "../../../bin/anomalydetection-testbench", "."])
    ctx.run(join_command(cmd), env=env or {})


# --- Run ---


def _run_headless_replay(ctx, args, *, retain_parquet=False, timeout=None):
    """Run replay once in the requested mode; raise if it fails."""
    result = ctx.run(join_command(args + (["--retain-parquet"] if retain_parquet else [])), timeout=timeout, warn=True)
    if result.failed:
        raise Exit(f"Testbench replay failed: {result.stderr}")


@task
def launch_testbench(
    ctx,
    scenarios_dir: str = "./comp/anomalydetection/observer/scenarios",
    build: bool = False,
    headless_scenario: str = "",
    headless_output: str = "",
    mem_profile: bool = False,
    cpu_profile: bool = False,
    open_pprof: bool = False,
    verbose: bool = False,
    mem_profile_path: str = "",
    cpu_profile_path: str = "",
    config: str = "",
    enable: str = "",
    disable: str = "",
    timeout: int = 0,
    logs_only: bool = False,
    retain_parquet: bool = False,
    allowed_types: str = "",
    dataset: str = DEFAULT_DATASET,
    local: bool = False,
    scenario: str = "",
    project: str = DEFAULT_PROJECT,
    site: str = DEFAULT_SITE,
    aws_profile: str = "",
    only: str = "",
    api_port: int = 8080,
    ui_port: int = 5173,
    use_metric_pipeline: bool = False,
):
    """
    Launches the anomalydetection-testbench backend (and UI in interactive mode).

    Args:
        scenarios_dir: Directory containing the scenarios to load.
        build: Whether to build the binary before launching.
        mem_profile: Whether to capture a heap profile (headless mode only).
        cpu_profile: Whether to capture a CPU profile (headless mode only).
        open_pprof: Open pprof UI after headless run (requires exactly one profile type).
        verbose: Pass --verbose to the testbench.
        mem_profile_path: Override the default heap-profile output path.
        cpu_profile_path: Override the default CPU-profile output path.
        config: JSON params file; overrides --enable/--disable when set.
        enable: Comma-separated components to enable (passed as --enable).
        disable: Comma-separated components to disable (passed as --disable).
        timeout: Kill the headless process after this many seconds (0 = no limit).
        logs_only: Pass --logs-only (skip parquet metrics and trace stats).
        retain_parquet: Pass --retain-parquet for unordered recordings (headless mode only).
        allowed_types: Comma-separated allowed metric types (passed as --allowed_types).
        dataset: LLMObs dataset name or UUID; reads its latest version.
        local: Use existing files under scenarios_dir without reading LLMObs.
        scenario: Select and open one recording in the interactive testbench.
        use_metric_pipeline: Opt into kind-routed metrics; legacy is the default.
    """
    if not local:
        try:
            root, _ = prepare_dataset(
                read_dataset(dataset, project, site),
                scenarios_dir,
                scenario=scenario or headless_scenario,
                aws_profile=aws_profile,
            )
        except (ValueError, OSError) as error:
            raise Exit(str(error)) from error
        scenarios_dir = str(root)
    if build:
        print("Building anomalydetection-testbench...")
        build_testbench(ctx)

    if open_pprof and not (mem_profile or cpu_profile):
        raise Exit("--open-pprof requires --mem-profile or --cpu-profile")
    if open_pprof and mem_profile and cpu_profile:
        raise Exit("--open-pprof supports one profile type at a time; choose --mem-profile or --cpu-profile")

    flags = []
    for enabled, flag in [
        (use_metric_pipeline, "--use-metric-pipeline"),
        (verbose, "--verbose"),
        (logs_only, "--logs-only"),
    ]:
        if enabled:
            flags.append(flag)
    if allowed_types:
        flags += ["--allowed_types", allowed_types]
    if config:
        flags += ["--config", config]
    elif only:
        flags += ["--only", only]
    else:
        if enable:
            flags += ["--enable", enable]
        if disable:
            flags += ["--disable", disable]

    if headless_scenario:
        if not headless_output:
            headless_output = f"/tmp/anomalydetection-testbench-headless-{headless_scenario}.json"
        if mem_profile:
            if not mem_profile_path:
                mem_profile_path = f"/tmp/anomalydetection-testbench-headless-{headless_scenario}.mem.prof"
            flags += ["--memprofile", mem_profile_path]
        if cpu_profile:
            if not cpu_profile_path:
                cpu_profile_path = f"/tmp/anomalydetection-testbench-headless-{headless_scenario}.cpu.prof"
            flags += ["--cpuprofile", cpu_profile_path]
        print(
            f"Launching anomalydetection-testbench in headless mode for scenario {headless_scenario}, output to {headless_output}"
        )
        headless_args = [
            "bin/anomalydetection-testbench",
            "--headless",
            headless_scenario,
            "--scenarios-dir",
            scenarios_dir,
            "--output",
            headless_output,
            *flags,
        ]
        try:
            _run_headless_replay(
                ctx, headless_args, retain_parquet=retain_parquet, timeout=None if timeout == 0 else timeout
            )
        except Exception as e:
            if type(e).__name__ == "CommandTimedOut":
                print(color_message(f"testbench timed out after {timeout}s", Color.ORANGE))
            else:
                raise
        selected_profile_path = mem_profile_path if mem_profile else cpu_profile_path
        if selected_profile_path:
            if open_pprof:
                print("Running pprof...")
                ctx.run(join_command(["go", "tool", "pprof", "-http=:8081", selected_profile_path]))
            else:
                print(f"To profile, run: go tool pprof -http=:8081 {selected_profile_path}")
    else:
        from urllib.parse import urlencode

        for port in (api_port, ui_port):
            try:
                with socket.socket() as probe:
                    probe.bind(("127.0.0.1", port))
            except OSError as error:
                raise Exit(f"Port {port} is unavailable; choose --api-port and --ui-port for this testbench") from error
        ui_dir = Path("internal/anomalydetection/testbench/ui")
        if not (ui_dir / "node_modules").is_dir():
            with chdir(ui_dir):
                ctx.run("npm ci")
        url = f"http://127.0.0.1:{ui_port}/" + ("?" + urlencode({"scenario": scenario}) if scenario else "")
        print(f"Open: {url}")
        print("Use Ctrl-C to stop this testbench and UI")
        backend_args = [
            "bin/anomalydetection-testbench",
            "--http",
            f"127.0.0.1:{api_port}",
            "--scenarios-dir",
            scenarios_dir,
            *flags,
        ]
        backend = subprocess.Popen(backend_args)
        try:
            with chdir(ui_dir):
                ctx.run(
                    join_command(
                        ["npm", "run", "dev", "--", "--host", "127.0.0.1", "--port", str(ui_port), "--strictPort"]
                    ),
                    env={"OBSERVER_TESTBENCH_API_URL": f"http://127.0.0.1:{api_port}", "VITE_SCENARIO": scenario},
                )
        finally:
            backend.terminate()
            try:
                backend.wait(timeout=5)
            except subprocess.TimeoutExpired:
                backend.kill()
                backend.wait()


@task
def list_datasets(ctx, project=DEFAULT_PROJECT, site=DEFAULT_SITE):
    """List the LLMObs datasets available for local evaluation."""
    for dataset in read_dataset(project=project, site=site):
        print(f"{dataset['name']}  ({dataset['id']})")


@task
def download_scenarios(
    ctx,
    scenario: str = "",
    scenarios_dir: str = "./comp/anomalydetection/observer/scenarios",
    dataset: str = DEFAULT_DATASET,
    project: str = DEFAULT_PROJECT,
    site: str = DEFAULT_SITE,
    aws_profile: str = "",
):
    """Download the latest LLMObs dataset's recordings and print the local replay directory.

    Matching SHA-256 recordings are reused. Changed recordings are refreshed
    even when scenario names match.
    """
    if not dataset:
        raise Exit("Choose --dataset NAME. List datasets with: dda inv anomalydetection.list-datasets")
    try:
        root, names = prepare_dataset(
            read_dataset(dataset, project, site), scenarios_dir, scenario=scenario, aws_profile=aws_profile
        )
    except (ValueError, OSError) as error:
        raise Exit(str(error)) from error
    print(f"Prepared {len(names)} scenarios at {root.resolve()}")


@task(auto_shortflags=False)
def eval_ddeval(
    ctx,
    dataset: str = DEFAULT_DATASET,
    dataset_version: int = 0,
    project: str = DEFAULT_PROJECT,
    service: str = "eval_worker_agent_aad",
    jobs: int = 6,
    max_attempts: int = 1,
    limit: int = 0,
    where_in: str = "",
    data_env: str = "",
    experiment_config: str = "",
    testbench_config: str = "",
    ddsource_dir: str = "",
    ddeval_executable: str = "",
    aws_profile: str = "",
    expires_in: int = 21600,
    build: bool = True,
    testbench_binary: str = "bin/anomalydetection-testbench",
    config: str = "",
    site: str = DEFAULT_SITE,
    env: str = "ddbuild",
    workflow_test_drive: str = "",
    scoped: bool = False,
    scoped_host_and_workload: bool = True,
    scoped_host_max_severity: str = "high",
):
    """
    Build and upload a local testbench for DDEval on DDBuild or a staging test drive.

    The binary is stored privately in qbranch-gensim-recordings under its SHA-256;
    an existing matching object is reused. It is shared with the worker through a
    six-hour presigned URL, which is redacted from local output but remains in
    Atlas/LLMObs workflow metadata until it expires.

    Examples:
        dda inv anomalydetection.eval-ddeval
        dda inv anomalydetection.eval-ddeval --env staging --workflow-test-drive my-drive --limit 1 --jobs 1
        dda inv anomalydetection.eval-ddeval --where-in=metadata.record_id=scenario-a,scenario-b
        dda inv anomalydetection.eval-ddeval --config=/tmp/observer-config.json
        dda inv anomalydetection.eval-ddeval --ddeval-executable="C:\\Program Files\\DDEval\\ddeval.exe"

    Args:
        dataset: LLMObs dataset; defaults to the same recording dataset as eval-scenarios.
        dataset_version: Optional dataset version to pin (0 uses the latest).
        project: LLMObs/DDEval project name.
        service: Remote DDEval worker service.
        jobs: Maximum number of scenarios evaluated concurrently (1-100).
        max_attempts: Maximum attempts per DDEval pipeline activity.
        limit: Optional maximum number of dataset records after filtering.
        where_in: Optional DDEval inclusion filter, such as metadata.record_id=a,b.
        env: DDEval environment (ddbuild or staging). Selects the corresponding LLMObs environment.
        workflow_test_drive: Existing Rapid test drive name; required for staging.
        site: Legacy site option; leave unset to use the site selected by --env.
        data_env: Legacy production selector; use --env staging for staging.
        experiment_config: Optional base DDEval experiment-config JSON file.
        config: Optional Observer component-config JSON file, as in eval-scenarios.
        testbench_config: Alias for --config.
        ddsource_dir: dd-source checkout used for rapid.json discovery and the Bazel fallback.
        ddeval_executable: Path or name of an installed DDEval executable; bypasses dd-source/Bazel discovery.
        aws_profile: Optional AWS CLI profile with write access to qbranch-gensim-recordings.
            When omitted, uses the standard 8-hour agent-sandbox aws-vault profile.
        expires_in: Presigned URL lifetime in seconds (60-604800).
        build: Build the testbench before uploading it.
        testbench_binary: Testbench binary to upload. Custom paths require --no-build.
    """
    if env not in {"ddbuild", "staging"}:
        raise Exit("--env must be ddbuild or staging", code=2)
    workflow_test_drive = workflow_test_drive.strip()
    if env == "staging" and not workflow_test_drive:
        raise Exit("--env staging requires --workflow-test-drive", code=2)
    if env == "ddbuild" and workflow_test_drive:
        raise Exit("--workflow-test-drive requires --env staging", code=2)
    if not 1 <= jobs <= 100:
        raise Exit("--jobs must be between 1 and 100", code=2)
    if dataset_version < 0:
        raise Exit("--dataset-version must be non-negative", code=2)
    if max_attempts < 1:
        raise Exit("--max-attempts must be at least 1", code=2)
    if limit < 0:
        raise Exit("--limit must be non-negative", code=2)
    if not 60 <= expires_in <= 604800:
        raise Exit("--expires-in must be between 60 and 604800 seconds", code=2)
    if site != DEFAULT_SITE or data_env not in ({"", "prod"} if env == "ddbuild" else {""}):
        raise Exit(
            "DDBuild uses production LLMObs. Use --env staging --workflow-test-drive NAME "
            "for staging LLMObs, without --site or --data-env.",
            code=2,
        )
    if config and testbench_config and config != testbench_config:
        raise Exit("--config and --testbench-config must not specify different files", code=2)
    if scoped_host_max_severity.strip().lower() not in {"low", "medium", "high"}:
        raise Exit("--scoped-host-max-severity must be low, medium, or high", code=2)
    testbench_config = config or testbench_config

    binary_path = Path(testbench_binary).expanduser().resolve()
    default_binary_path = Path("bin/anomalydetection-testbench").resolve()
    if build and binary_path != default_binary_path:
        raise Exit("custom --testbench-binary requires --no-build", code=2)

    if build:
        print("Building anomalydetection-testbench for Linux/amd64...")
        _build_testbench(ctx, env={"GOOS": "linux", "GOARCH": "amd64", "CGO_ENABLED": "0"})

    if not binary_path.is_file():
        raise Exit(f"testbench binary not found: {binary_path}", code=2)
    try:
        validate_linux_amd64_executable(binary_path)
    except ValueError as error:
        raise Exit(str(error), code=2) from error

    try:
        base_config = _load_json_object(experiment_config, "experiment config") if experiment_config else {}
        component_config = _load_json_object(testbench_config, "testbench config") if testbench_config else None
        command_prefix, command_dir = _local_ddeval_command(ddeval_executable, ddsource_dir)
    except ValueError as error:
        raise Exit(str(error), code=2) from error

    aws_command = _local_aws_command(aws_profile)
    digest = sha256_file(binary_path)
    commit = ctx.run("git rev-parse HEAD", hide=True).stdout.strip()
    object_key = local_testbench_key(digest)
    s3_uri = f"s3://{ARTIFACT_BUCKET}/{object_key}"

    head_result = ctx.run(
        join_command(
            [
                *aws_command,
                "--region",
                ARTIFACT_REGION,
                "s3api",
                "head-object",
                "--bucket",
                ARTIFACT_BUCKET,
                "--key",
                object_key,
            ]
        ),
        hide=True,
        warn=True,
    )
    remote_matches = False
    if head_result.ok:
        try:
            remote_matches = artifact_metadata_matches(
                json.loads(head_result.stdout), digest, binary_path.stat().st_size
            )
        except json.JSONDecodeError:
            pass

    if remote_matches:
        print(f"Reusing {s3_uri}")
    else:
        print(f"Uploading {binary_path.name} to {s3_uri}")
        upload_command = join_command(
            [
                *aws_command,
                "--region",
                ARTIFACT_REGION,
                "s3",
                "cp",
                str(binary_path),
                s3_uri,
                "--sse",
                "AES256",
                "--metadata",
                f"sha256={digest},agent-commit={commit}",
                "--only-show-errors",
            ]
        )
        ctx.run(upload_command)

    config_path = ""
    presigned_url = ""
    stdout_writer = None
    stderr_writer = None
    try:
        presign_result = ctx.run(
            join_command(
                [
                    *aws_command,
                    "--region",
                    ARTIFACT_REGION,
                    "s3",
                    "presign",
                    s3_uri,
                    "--expires-in",
                    str(expires_in),
                ]
            ),
            hide=True,
            warn=True,
        )
        if presign_result.failed:
            raise Exit("failed to create a presigned testbench URL", code=1)
        presigned_url = presign_result.stdout.strip()
        try:
            validate_presigned_artifact_url(presigned_url)
            remote_config = build_experiment_config(
                base_config,
                testbench_url=presigned_url,
                testbench_sha256=digest,
                testbench_config=component_config,
                scoped=scoped,
                scoped_host_and_workload=scoped_host_and_workload,
                scoped_host_max_severity=scoped_host_max_severity,
            )
            if env == "staging":
                remote_config["executor_config"].setdefault("score_timeout_as_zero", False)
        except ValueError as error:
            raise Exit(str(error), code=1) from error

        config_fd, config_path = tempfile.mkstemp(prefix="observer-ddeval-", suffix=".json")
        with os.fdopen(config_fd, "w") as config_file:
            json.dump(remote_config, config_file)

        command = workflow_run_args(
            command_prefix,
            service=service,
            project=project,
            dataset=dataset,
            dataset_version=dataset_version,
            config_path=config_path,
            jobs=jobs,
            max_attempts=max_attempts,
            limit=limit,
            where_in=where_in,
            env=env,
            workflow_test_drive=workflow_test_drive,
        )
        safe_url = redacted_presigned_url(presigned_url)
        stdout_writer = RedactingWriter(sys.stdout, presigned_url, safe_url)
        stderr_writer = RedactingWriter(sys.stderr, presigned_url, safe_url)

        print(f"Starting DDEval with testbench SHA-256 {digest}")
        if command_dir:
            with chdir(command_dir):
                result = ctx.run(
                    join_command(command),
                    warn=True,
                    out_stream=stdout_writer,
                    err_stream=stderr_writer,
                )
        else:
            result = ctx.run(
                join_command(command),
                warn=True,
                out_stream=stdout_writer,
                err_stream=stderr_writer,
            )
        if result.failed:
            raise Exit("DDEval workflow failed", code=result.exited or 1)
    finally:
        if stdout_writer:
            stdout_writer.finish()
        if stderr_writer:
            stderr_writer.finish()
        if config_path:
            Path(config_path).unlink(missing_ok=True)


def _load_json_object(path: str, description: str) -> dict:
    resolved_path = Path(path).expanduser().resolve()
    if not resolved_path.is_file():
        raise ValueError(f"{description} not found: {resolved_path}")
    try:
        with resolved_path.open() as source:
            value = json.load(source)
    except json.JSONDecodeError as error:
        raise ValueError(f"{description} is not valid JSON: {error}") from error
    if not isinstance(value, dict):
        raise ValueError(f"{description} must be a JSON object")
    return value


def _find_dd_source_root(ddsource_dir: str) -> Path:
    configured_dir = ddsource_dir or os.environ.get("DDSOURCE_DIR") or os.environ.get("DD_SOURCE_DIR")
    candidates = [Path(configured_dir).expanduser()] if configured_dir else [Path.home() / "dd" / "dd-source"]
    for candidate in candidates:
        resolved = candidate.resolve()
        target = resolved / "domains/ai_platform/shared/libs/ddeval/cli/BUILD.bazel"
        if target.is_file():
            return resolved

    if configured_dir:
        raise ValueError(f"dd-source checkout does not contain the DDEval target: {candidates[0].resolve()}")
    raise ValueError(
        "could not find dd-source at ~/dd/dd-source; set --ddsource-dir, $DDSOURCE_DIR, or --ddeval-executable"
    )


def _local_ddeval_command(ddeval_executable: str, ddsource_dir: str) -> tuple[list[str], Path | None]:
    executable = (ddeval_executable or os.environ.get("DDEVAL_EXECUTABLE", "")).strip()
    if executable:
        return [executable], None

    dd_source_root = _find_dd_source_root(ddsource_dir)
    installed = shutil.which("ddeval")
    if installed:
        return [os.path.abspath(installed)], dd_source_root
    return ["bzl", "run", "//domains/ai_platform/shared/libs/ddeval/cli:ddeval", "--"], dd_source_root


def _local_aws_command(aws_profile: str) -> list[str]:
    if aws_profile:
        return ["aws", "--profile", aws_profile]
    return ["aws-vault", "exec", AWS_VAULT_PROFILE, "--", "aws"]


def _require_local_scenarios(scenarios: str) -> list[str]:
    """Require explicit local inputs now that the old GenSim manifest is retired."""
    names = [name.strip() for name in scenarios.split(",") if name.strip()]
    if not names:
        raise Exit("Specify --scenario or --scenarios and provide recordings under --scenarios-dir.")
    return names


@task
def eval_scenarios(
    ctx,
    scenario: str = "",
    scenarios_dir: str = "./comp/anomalydetection/observer/scenarios",
    sigma: float = 30.0,
    time_mode: str = "historical",
    only: str = "",
    build: bool = True,
    main_report_path: str = "/tmp/observer-eval-main-report.json",
    config: str = "",
    scenario_output_dir: str = "/tmp",
    timeout: int = 0,
    scenarios: str = "",
    _logger: StepLogger | None = None,
    dataset: str = DEFAULT_DATASET,
    project: str = DEFAULT_PROJECT,
    site: str = DEFAULT_SITE,
    aws_profile: str = "",
    local: bool = False,
    retain_parquet: bool = False,
    use_metric_pipeline: bool = False,
    scoped: bool = False,
    scoped_host_max_severity: str = "high",
) -> dict:
    """Replay recordings from the latest LLMObs dataset and score fault F1 or no-fault false positives.

    --dataset accepts any recording dataset name or UUID. --scenario or
    --scenarios filters its rows. --local reads existing recordings from
    --scenarios-dir without consulting LLMObs.
    --only automatically includes anomaly_scorer; --config takes precedence.
    Healthy episode metadata selects false-positive scoring; no F1 is computed.
    Completed results include a command to inspect the same recording/settings.
    use_metric_pipeline is local-only and independent of component params.
    """
    if time_mode not in ("historical", "trigger"):
        raise Exit("--time-mode must be 'historical' or 'trigger'")
    if scoped and scoped_host_max_severity.strip().lower() not in ("low", "medium", "high"):
        raise Exit("--scoped-host-max-severity must be 'low', 'medium', or 'high'")
    dataset_info = None
    if not local:
        try:
            dataset_info = read_dataset(dataset, project, site)
            root, selected = prepare_dataset(
                dataset_info, scenarios_dir, scenario=scenario or scenarios, aws_profile=aws_profile
            )
        except (ValueError, OSError) as error:
            raise Exit(str(error)) from error
        scenarios_dir = str(root)
        scenarios = ",".join(selected)
        print(f"Dataset: {dataset_info['name']} (latest), {len(selected)} scenarios")
    validate_workflow_components(use_metric_pipeline, only)
    scenarios_to_run = _require_local_scenarios(scenario or scenarios)

    only_flag = ""
    if only:
        components = {name.strip() for name in only.split(",") if name.strip()}
        components.add("anomaly_scorer")
        only_flag = ",".join(sorted(components))
        print(color_message(f"Only: {only_flag}", Color.BLUE))

    config_obj = None
    if config:
        print(color_message(f"Config: {config}", Color.BLUE))
        with open(config) as f:
            config_obj = json.load(f)
        if isinstance(config_obj, dict) and config_obj.get("use_metric_pipeline", False):
            use_metric_pipeline = True

    if build:
        build_testbench(ctx)
        build_scorer(ctx)

    scenario_logger = _logger or StepLogger(len(scenarios_to_run), "Scenario")

    os.makedirs(scenario_output_dir, exist_ok=True)
    Path(main_report_path).parent.mkdir(parents=True, exist_ok=True)
    results: list[dict] = []
    # Rolling budget: total = timeout * #scenarios. Each scenario gets whatever
    # time remains; unused time rolls over to subsequent scenarios.
    budget_remaining = timeout * len(scenarios_to_run) if timeout else 0
    for name in scenarios_to_run:
        parquet_dir = os.path.join(scenarios_dir, name, "parquet")
        scenario_root = os.path.join(scenarios_dir, name)
        if not os.path.isdir(parquet_dir) or not os.listdir(parquet_dir):
            # Fallback: check for *.parquet files directly in scenario root
            if not glob.glob(os.path.join(scenario_root, "*.parquet")):
                results.append({"name": name, "status": "error", "error": f"No parquet data at {parquet_dir}"})
                continue

        try:
            with open(os.path.join(scenario_root, "episode.json")) as source:
                episode = json.load(source)
            mode = scenario_mode(episode)
        except (OSError, ValueError) as error:
            results.append({"name": name, "status": "error", "error": str(error)})
            continue
        output_path = os.path.join(scenario_output_dir, f"observer-eval-{name}.json")
        scenario_logger.step(name)

        Path(output_path).unlink(missing_ok=True)
        scenario_start = time.monotonic()
        command_args = [
            "bin/anomalydetection-testbench",
            "--headless",
            name,
            "--output",
            output_path,
            "--scenarios-dir",
            scenarios_dir,
        ]
        if config:
            command_args += ["--config", config]
        elif only_flag:
            command_args += ["--only", only_flag]
        if use_metric_pipeline:
            command_args.append("--use-metric-pipeline")
        if scoped:
            command_args += ["--scoped-scorer", "--scoped-host-max-severity", scoped_host_max_severity]
        try:
            _run_headless_replay(
                ctx,
                command_args,
                retain_parquet=retain_parquet,
                timeout=None if timeout == 0 else max(0.001, budget_remaining),
            )
        except Exception as e:
            if type(e).__name__ == "CommandTimedOut":
                scenario_logger.detail(
                    f"testbench timed out (budget {budget_remaining:.0f}s remaining)",
                    Color.ORANGE,
                )
                if mode == "no_faults":
                    results.append({"name": name, "mode": mode, "status": "timed_out", "timed_out": True})
                    continue
                results.append(
                    {
                        "name": name,
                        "f1": 0.0,
                        "precision": 0.0,
                        "recall": 0.0,
                        "alpha": -1,
                        "num_predictions": 0,
                        "num_baseline_fps": 0,
                        "num_filtered_warmup": 0,
                        "num_filtered_cascading": 0,
                        "timed_out": True,
                        "status": "timed_out",
                        "mode": mode,
                    }
                )
                continue
            raise
        finally:
            if timeout:
                budget_remaining -= time.monotonic() - scenario_start

        if not os.path.isfile(output_path):
            results.append({"name": name, "mode": mode, "status": "error", "error": "Replay produced no output"})
            continue
        try:
            with open(output_path) as f:
                json.load(f)
        except (json.JSONDecodeError, OSError) as e:
            results.append({"name": name, "mode": mode, "status": "error", "error": f"Invalid replay JSON: {e}"})
            continue

        scorer_args = [
            "bin/anomalydetection-scorer",
            "--input",
            output_path,
            "--scenarios-dir",
            scenarios_dir,
            "--sigma",
            str(sigma),
            "--time-mode",
            time_mode,
            "--json",
        ]
        if mode == "no_faults":
            scorer_args.append("--score-no-faults")
        if scoped:
            scorer_args.append("--scoped")
        scorer_result = ctx.run(join_command(scorer_args), hide=True, warn=True)

        if scorer_result.failed:
            scenario_logger.detail(f"scorer failed:\n{scorer_result.stderr}", Color.RED)
            results.append({"name": name, "mode": mode, "status": "error", "error": scorer_result.stderr})
            continue

        try:
            score = json.loads(scorer_result.stdout.strip())
        except json.JSONDecodeError:
            results.append({"name": name, "mode": mode, "status": "error", "error": "Invalid scorer JSON"})
            continue

        if mode == "no_faults":
            if scoped:
                scenario_logger.detail(
                    f"Avg FP/svc={score.get('avg_false_positives_per_service', 0):.3f} "
                    f"({score.get('total_service_false_positives', 0)}/{score.get('service_count', 0)} svcs)"
                )
            else:
                scenario_logger.detail(f"False positives={score['false_positives']}")
        else:
            scenario_logger.detail(
                f"F1={score.get('f1', 0):.4f}  prec={score.get('precision', 0):.4f}  rec={score.get('recall', 0):.4f}"
            )
        inspect_args = [
            "dda",
            "inv",
            "anomalydetection.launch-testbench",
            "--local",
            "--scenarios-dir",
            str(Path(scenarios_dir).resolve()),
            "--scenario",
            name,
        ]
        if config_obj is not None:
            replay_config = Path(scenario_output_dir) / f"observer-eval-{name}-config.json"
            replay_config.write_text(json.dumps(config_obj, indent=2))
            inspect_args += ["--config", str(replay_config.resolve())]
        elif only_flag:
            inspect_args += ["--only", only_flag]
        if use_metric_pipeline:
            inspect_args += ["--use-metric-pipeline"]
        inspect = join_command(inspect_args)
        results.append(
            {
                "name": name,
                "mode": mode,
                "status": "completed",
                **score,
                "time_mode": time_mode,
                "inspect_command": inspect,
                "output": output_path,
                "replay_mode": "retained" if retain_parquet else "streaming",
            }
        )
        scenario_logger.detail(f"Inspect: {inspect}")

    print_eval_scenarios_summary(results, sigma)

    f1_scores: list[float] = [float(r["f1"]) for r in results if "f1" in r]
    main_score = sum(f1_scores) / len(f1_scores) if f1_scores else None
    modes = {r.get("mode", "faults") for r in results}
    total_fp = sum(
        (
            r["avg_false_positives_per_service"]
            if scoped and "avg_false_positives_per_service" in r
            else r["false_positives"]
        )
        for r in results
        if r.get("status") == "completed" and r.get("mode") == "no_faults"
    )
    if len(modes) > 1:
        main_score = None
    if modes == {"no_faults"}:
        main_score = total_fp if all(r.get("status") == "completed" for r in results) else None
    main_report = {
        "use_metric_pipeline": use_metric_pipeline,
        "time_mode": time_mode,
        "scoped": scoped,
        "score": main_score,
        "metadata": {r["name"]: r for r in results},
        "component_configs": config_obj,
        "complete": len(results) == len(scenarios_to_run)
        and all(r.get("status", "completed") == "completed" for r in results),
    }
    if scoped:
        main_report["scoped_host_max_severity"] = scoped_host_max_severity.strip().lower()
    if "no_faults" in modes:
        main_report["false_positives"] = total_fp
    if not main_report["complete"]:
        main_report["score"] = None
        main_score = None
    if dataset_info:
        main_report["dataset"] = {"id": dataset_info["id"], "name": dataset_info["name"]}
    with open(main_report_path, "w") as f:
        json.dump(main_report, f, indent=4)
    print(f"Saved main report to {main_report_path}")
    if modes == {"no_faults"}:
        print(f"Total false positives: {total_fp}" + (" [INCOMPLETE]" if not main_report["complete"] else ""))
    elif main_score is not None:
        print(color_message(f"Main F1: {main_score * 100:.1f}%", Color.GREEN))

    return main_report


@task
def eval_tp(
    ctx,
    scenario: str = "",
    scenarios_dir: str = "./comp/anomalydetection/observer/scenarios",
    sigma: float = 30.0,
    only: str = "",
    build: bool = True,
    use_metric_pipeline: bool = False,
):
    """
    Runs TP metric scoring: replays scenarios with the testbench passthrough adapter and scores
    each detected anomaly against ground truth metric labels in ground_truth.json.

    The passthrough adapter is auto-added if not specified (required for TP scoring).

    Examples:
        dda inv anomalydetection.eval-tp --only scanmw --scenario example # scanmw + passthrough (auto)
        dda inv anomalydetection.eval-tp --only bocpd,passthrough --scenario example # explicit

    Args:
        use_metric_pipeline: Opt into the metric pipeline independently of component params (local only).
        scenario: Run a single scenario (e.g. "213_pagerduty"). Required; recordings must already exist locally.
        scenarios_dir: Directory containing scenario subdirectories.
        sigma: Gaussian width in seconds for scoring.
        only: Comma-separated components to enable (passed as --only to testbench). Auto-adds passthrough.
    """
    validate_workflow_components(use_metric_pipeline, only)
    scenarios_to_run = _require_local_scenarios(scenario)

    if not only and use_metric_pipeline:
        only = "metric_pipeline"
    if not only:
        print(color_message("--only is required (e.g. --only scanmw)", Color.RED))
        return

    components = {name.strip() for name in only.split(",") if name.strip()}
    components.add("passthrough")
    only_flag = ",".join(sorted(components))

    print(color_message(f"Only: {only_flag}", Color.BLUE))

    if build:
        build_testbench(ctx)
        build_scorer(ctx)

    results = []
    for name in scenarios_to_run:
        parquet_dir = os.path.join(scenarios_dir, name, "parquet")
        scenario_root = os.path.join(scenarios_dir, name)
        if not os.path.isdir(parquet_dir) or not os.listdir(parquet_dir):
            if not glob.glob(os.path.join(scenario_root, "*.parquet")):
                print(color_message(f"Skipping {name} — no parquet data at {parquet_dir}", Color.ORANGE))
                continue

        output_path = f"/tmp/observer-eval-{name}-tp.json"
        print(color_message(f"\n{'=' * 60}", Color.BLUE))
        print(color_message(f"  {name}", Color.BLUE))
        print(color_message(f"{'=' * 60}", Color.BLUE))

        ctx.run(
            f"bin/anomalydetection-testbench --headless {shlex.quote(name)} --output {shlex.quote(output_path)}"
            f" --scenarios-dir {shlex.quote(scenarios_dir)}"
            f" --only {shlex.quote(only_flag)}"
            f" --verbose"
            f"{' --use-metric-pipeline' if use_metric_pipeline else ''}"
        )

        if not os.path.isfile(output_path):
            print(color_message(f"Testbench did not produce output at {output_path}", Color.RED))
            continue

        scorer_result = ctx.run(
            f"bin/anomalydetection-scorer --input {shlex.quote(output_path)} --scenarios-dir {shlex.quote(scenarios_dir)} --sigma {sigma} --score-tp --json",
            hide=True,
            warn=True,
        )

        if scorer_result.failed:
            print(color_message(f"Scorer failed for {name}:\n{scorer_result.stderr}", Color.RED))
            continue

        try:
            score = json.loads(scorer_result.stdout.strip())
        except json.JSONDecodeError:
            print(color_message(f"Scorer returned invalid JSON for {name}:\n{scorer_result.stdout}", Color.RED))
            continue

        results.append({"name": name, **score})

    print_eval_tp_summary(results)


# --- Combination search ---


@task
def eval_combinations(
    ctx,
    n: int = 10,
    output_dir: str = "/tmp/observer-eval-combinations",
    scenarios_dir: str = "./comp/anomalydetection/observer/scenarios",
    sigma: float = 30.0,
    time_mode: str = "historical",
    seed: int = None,
    build: bool = True,
    overwrite: bool = False,
    force_enable: str = "",
    force_disable: str = "",
    scenarios: str = "",
    use_metric_pipeline: bool = False,
):
    """
    Run Gaussian F1 eval on n component combinations and rank them.

    The first combination (combo_000) always enables every detector and
    correlator not listed in --force-disable (full stack). Remaining
    combinations are random: each has at least 1 detector and 1 correlator.
    All EXTRACTORS are enabled in each combo unless named in --force-disable.
    A JSON config file is written per combination so enabled/disabled state is
    precise (no auto-add side effects from --only).

    Output layout:
        <output_dir>/combo_NNN/config.json   - exact component config used
        <output_dir>/combo_NNN/report.json   - per-scenario F1 scores
        <output_dir>/report.json             - all combos ranked by score, plus best_combination

    Args:
        use_metric_pipeline: Opt into the metric pipeline independently of component params (local only).
        n: Total combinations to evaluate: one full-stack plus (n - 1) random
            (default: 10). Use n=1 for only the full-stack baseline.
        output_dir: Root directory for per-combo results and summary. If this
            path already exists and contains report.json, the task aborts unless
            overwrite is True; otherwise the directory is removed first.
        overwrite: Allow replacing an existing output_dir that contains report.json.
        scenarios_dir: Directory containing scenario subdirectories.
        sigma: Gaussian width in seconds for F1 scoring.
        seed: Random seed for reproducibility (default: None = random).
        build: Whether to build anomalydetection-testbench and anomalydetection-scorer first.
        force_enable: Comma-separated components always present in every combination.
        force_disable: Comma-separated components never included in any combination.
        scenarios: Required comma-separated names of local scenarios to evaluate.

    Examples:
        dda inv anomalydetection.eval-combinations --n 20 --seed 42 --scenarios example
        dda inv anomalydetection.eval-combinations --n 5 --output-dir /tmp/ablation --scenarios example
        dda inv anomalydetection.eval-combinations --n 10 --force-enable bocpd --force-disable scanmw,scanwelch --scenarios example
    """
    if time_mode not in ("historical", "trigger"):
        raise Exit("--time-mode must be 'historical' or 'trigger'")
    validate_workflow_components(use_metric_pipeline, force_enable, force_disable)
    if use_metric_pipeline and "metric_pipeline" in {name.strip() for name in force_disable.split(",")}:
        raise Exit("The metric pipeline cannot be disabled through component selections")
    scenario_names = _require_local_scenarios(scenarios)

    if not _prepare_eval_output_dir(output_dir, overwrite=overwrite):
        return

    if build:
        build_testbench(ctx)
        build_scorer(ctx)

    if seed is not None:
        seed = int(seed)
    else:
        seed = random.randint(0, 2**32 - 1)

    force_enable_list = [c.strip() for c in force_enable.split(",") if c.strip()]
    force_disable_list = [c.strip() for c in force_disable.split(",") if c.strip()]

    if force_enable_list:
        print(color_message(f"Force-enabled:  {', '.join(force_enable_list)}", Color.BLUE))
    if force_disable_list:
        print(color_message(f"Force-disabled: {', '.join(force_disable_list)}", Color.BLUE))

    full_combo = _full_stack_combo(force_disable_list, force_enable_list, use_metric_pipeline=use_metric_pipeline)
    full_key = (tuple(full_combo["detectors"]), tuple(full_combo["correlators"]))
    random_count = max(0, n - 1)
    random_combos = random_component_combinations(
        random_count,
        seed=seed,
        force_enable=force_enable_list,
        force_disable=force_disable_list,
        exclude_combo_keys={full_key},
        use_metric_pipeline=use_metric_pipeline,
    )
    combos = [full_combo] + random_combos
    print(
        color_message(
            f"combo_000 = full stack; plus {len(random_combos)} random (seed={seed}, total={len(combos)})",
            Color.BLUE,
        )
    )

    combo_logger = StepLogger(len(combos), "Combo")
    summary_results = []
    for i, combo in enumerate(combos):
        combo_label = f"combo_{i:03d}"
        combo_dir = os.path.join(output_dir, combo_label)
        os.makedirs(combo_dir, exist_ok=True)

        config_data = _combo_to_config(
            combo["detectors"],
            combo["correlators"],
            force_disable=force_disable_list,
            use_metric_pipeline=use_metric_pipeline,
        )
        config_path = os.path.join(combo_dir, "config.json")
        with open(config_path, "w") as f:
            json.dump(config_data, f, indent=4)

        combo_title = f"{combo_label} (full stack)" if i == 0 else combo_label
        combo_logger.step(combo_title)
        combo_logger.detail(f"detectors:   {', '.join(combo['detectors'])}")
        combo_logger.detail(f"correlators: {', '.join(combo['correlators'])}")
        ext_on = [e for e in EXTRACTORS if e not in force_disable_list]
        combo_logger.detail(f"extractors:  {', '.join(ext_on)}")

        scenario_output_dir = os.path.join(combo_dir, "scenarios")
        os.makedirs(scenario_output_dir, exist_ok=True)

        report_path = os.path.join(combo_dir, "report.json")
        try:
            report = eval_scenarios(
                ctx,
                local=True,
                scenarios_dir=scenarios_dir,
                sigma=sigma,
                time_mode=time_mode,
                config=config_path,
                build=False,
                main_report_path=report_path,
                scenario_output_dir=scenario_output_dir,
                scenarios=scenarios,
                _logger=combo_logger.child(len(scenario_names), "Scenario"),
                use_metric_pipeline=use_metric_pipeline,
            )
            require_f1_report(report)
        except Exception as e:
            combo_logger.detail(f"eval_scenarios failed: {e}", Color.RED)
            report = None

        if report is not None:
            combo_logger.detail(f"score: {report.get('score', 0.0):.4f}")
            summary_results.append(
                {
                    "rank": 0,
                    "combo": combo_label,
                    "score": report.get("score", 0.0),
                    "detectors": combo["detectors"],
                    "correlators": combo["correlators"],
                    "report_path": report_path,
                    "config_path": config_path,
                }
            )

    summary_results.sort(key=lambda x: x["score"], reverse=True)
    for rank, r in enumerate(summary_results, 1):
        r["rank"] = rank

    if summary_results:
        print(color_message(f"\n{'=' * 70}", Color.GREEN))
        print(color_message("  Combinations Eval Summary", Color.GREEN))
        print(color_message(f"{'=' * 70}\n", Color.GREEN))
        header = f"{'Rank':<5}  {'Score':>6}  {'Detectors':<35}  Correlators"
        print(header)
        print("-" * 80)
        for r in summary_results:
            print(f"{r['rank']:<5}  {r['score']:>6.4f}  {', '.join(r['detectors']):<35}  {', '.join(r['correlators'])}")

        best = summary_results[0]
        print(color_message(f"\n{'=' * 70}", Color.GREEN))
        print(color_message(f"  Best combination: {best['combo']}  (score={best['score']:.4f})", Color.GREEN))
        print(color_message(f"    detectors:   {', '.join(best['detectors'])}", Color.GREEN))
        print(color_message(f"    correlators: {', '.join(best['correlators'])}", Color.GREEN))
        print(color_message(f"    config:      {best['config_path']}", Color.GREEN))
        print(color_message(f"    report:      {best['report_path']}", Color.GREEN))
        print(color_message(f"{'=' * 70}", Color.GREEN))

    scores = [r["score"] for r in summary_results]
    max_score = max(scores) if scores else 0.0
    avg_score = sum(scores) / len(scores) if scores else 0.0
    best_combination = summary_results[0] if summary_results else None

    report_path = os.path.join(output_dir, "report.json")
    with open(report_path, "w") as f:
        json.dump(
            {
                "use_metric_pipeline": use_metric_pipeline,
                "score": max_score,
                "avg_eval_score": avg_score,
                "seed": seed,
                "force_enable": force_enable_list,
                "force_disable": force_disable_list,
                "combos": summary_results,
                "best_combination": best_combination,
            },
            f,
            indent=4,
        )
    print(color_message(f"\nReport: {report_path}", Color.GREEN))
    print(color_message(f"  score (max):      {max_score:.4f}", Color.GREEN))
    print(color_message(f"  avg_eval_score:   {avg_score:.4f}", Color.GREEN))
    print(color_message(f"Per-combo reports: {output_dir}/combo_*/report.json", Color.GREEN))

    return summary_results


# --- Bayesian Optimization ---


def _load_completed_bayesian_report(
    output_dir: str,
    *,
    components: list[str],
    n_trials: int,
    seed: int,
    eval_backend: str,
    evaluation_inputs: dict,
) -> dict | None:
    """Load a completed Bayesian report only when it matches the requested run."""
    report_path = os.path.join(output_dir, "report.json")
    try:
        with open(report_path) as f:
            report = json.load(f)
    except (FileNotFoundError, json.JSONDecodeError, OSError):
        return None

    if (
        report.get("n_trials") != n_trials
        or report.get("completed_trials") != n_trials
        or report.get("failed_trials") != 0
        or report.get("seed") != seed
        or sorted(report.get("components", [])) != sorted(components)
        or report.get("eval_backend") != eval_backend
        or report.get("evaluation_inputs") != evaluation_inputs
    ):
        return None
    return report


def _bayesian_evaluation_inputs(
    *,
    scenarios_dir: str,
    sigma: float,
    timeout: int,
    time_mode: str = "historical",
    scenarios: str,
    lock: str,
    eval_backend: str,
    use_metric_pipeline: bool = False,
) -> dict:
    """Return the score-affecting inputs used to validate resumable runs."""
    selected_scenarios = sorted(_require_local_scenarios(scenarios)) if eval_backend == "local" else []
    inputs = {
        "scoring_version": F1_SCORING_VERSION if eval_backend == "local" else "ddeval",
        "scenarios": selected_scenarios if eval_backend == "local" else [],
        "scenarios_dir": os.path.abspath(scenarios_dir) if eval_backend == "local" else "",
        "sigma": float(sigma),
        "timeout": int(timeout),
        "time_mode": time_mode,
        "locked_components": sorted(c.strip() for c in lock.split(",") if c.strip()),
    }
    if eval_backend == "local":
        inputs["use_metric_pipeline"] = use_metric_pipeline
    return inputs


def _run_bayesian_runs(
    ctx,
    components_list: list,
    m_runs: int,
    n_trials: int,
    seeds: list,
    output_dir: str,
    scenarios_dir: str,
    sigma: float,
    timeout: int,
    scenarios: str,
    time_mode: str = "historical",
    lock: str = "",
    eval_backend: str = "local",
    run_logger: StepLogger | None = None,
    step_label_prefix: str = "",
    resume: bool = False,
    use_metric_pipeline: bool = False,
) -> dict:
    """Run M independent Bayesian optimisations on a fixed component set.

    Each run gets its own subdirectory (output_dir/run_NNN) and seed.
    Returns a dict with keys: run_scores, run_details, max_score, mean_score, failed_runs.
    """
    run_scores: list[float] = []
    run_details: list[dict] = []
    evaluation_inputs = _bayesian_evaluation_inputs(
        scenarios_dir=scenarios_dir,
        sigma=sigma,
        timeout=timeout,
        scenarios=scenarios,
        time_mode=time_mode,
        lock=lock,
        eval_backend=eval_backend,
        use_metric_pipeline=use_metric_pipeline,
    )

    for ri in range(m_runs):
        run_label = f"run_{ri:03d}"
        run_dir = os.path.join(output_dir, run_label)
        run_seed = seeds[ri]

        if run_logger:
            step_title = (
                f"{step_label_prefix} / {run_label}  (seed={run_seed})"
                if step_label_prefix
                else f"{run_label}  (seed={run_seed})"
            )
            run_logger.step(step_title)
            run_logger.detail(f"components: {', '.join(components_list)}")

        report = None
        if resume:
            report = _load_completed_bayesian_report(
                run_dir,
                components=components_list,
                n_trials=n_trials,
                seed=run_seed,
                eval_backend=eval_backend,
                evaluation_inputs=evaluation_inputs,
            )
            if report is not None and run_logger:
                run_logger.detail(f"reusing completed {run_label}", Color.GREEN)

        if report is None:
            trial_logger = run_logger.child(n_trials, "Trial") if run_logger else None
            report = eval_bayesian(
                ctx,
                components=",".join(components_list),
                lock=lock,
                n_trials=n_trials,
                output_dir=run_dir,
                scenarios_dir=scenarios_dir,
                sigma=sigma,
                time_mode=time_mode,
                seed=run_seed,
                build=False,
                overwrite=True,
                timeout=timeout,
                scenarios=scenarios,
                eval_backend=eval_backend,
                _logger=trial_logger,
                use_metric_pipeline=use_metric_pipeline,
            )

        run_failed = report is None or report.get("completed_trials", 0) == 0
        if run_failed and run_logger:
            if report is None:
                reason = "eval_bayesian returned None (aborted before producing a report)"
            else:
                n_ft = report.get("failed_trials", 0)
                reason = f"all {n_ft} trials failed — no completed trials in report"
            run_logger.detail(f"Warning: {run_label} failed: {reason}", Color.RED)

        best_score = report.get("score") if report and not run_failed else None
        avg_score_val = report.get("avg_eval_score") if report and not run_failed else None
        if not run_failed:
            run_scores.append(best_score)
        run_details.append(
            {
                "run": run_label,
                "seed": run_seed,
                "failed": run_failed,
                "best_score": best_score,
                "avg_score": avg_score_val,
                "report_path": os.path.join(run_dir, "report.json"),
                "scenario_f1": _scenario_f1_from_bayesian_report(report) if not run_failed else {},
            }
        )

    return {
        "run_scores": run_scores,
        "run_details": run_details,
        "max_score": max(run_scores) if run_scores else None,
        "mean_score": sum(run_scores) / len(run_scores) if run_scores else None,
        "failed_runs": sum(1 for r in run_details if r["failed"]),
    }


@task(auto_shortflags=False)
def eval_bayesian(
    ctx,
    components: str = "",
    lock: str = "",
    only: str = "",
    n_trials: int = 10,
    output_dir: str = "/tmp/observer-optuna-eval",
    scenarios_dir: str = "./comp/anomalydetection/observer/scenarios",
    sigma: str = "30.0",
    time_mode: str = "historical",
    seed: int = None,
    build: bool = True,
    overwrite: bool = False,
    timeout: int = 0,
    scenarios: str = "",
    eval_backend: str = "local",
    ddeval_config_template: str = "",
    ddeval_dataset: str = "Golden 25",
    ddeval_dataset_version: int = 0,
    ddeval_jobs: int = 6,
    ddeval_limit: int = 0,
    ddeval_testbench_binary_s3_uri: str = "",
    ddeval_testbench_sha256: str = "",
    ddeval_workflow_timeout: int = 7200,
    resume: bool = False,
    _logger: StepLogger | None = None,
    use_metric_pipeline: bool = False,
):
    """
    Run Bayesian hyperparameter optimization (Optuna TPE) for a fixed set of observer components.

    Each trial enables the specified components, sampling hyperparameters and scoring via
    eval_scenarios (mean F1). Locked components (--lock) are enabled but use Go defaults (not tuned).

    Requires optuna: dda inv --feat anomalydetection anomalydetection.eval-bayesian ...

    Output layout:
        <output_dir>/trial_NNN/config.json     - sampled component config for this trial
        <output_dir>/trial_NNN/report.json     - eval_scenarios output for this trial
        <output_dir>/trial_NNN/scenarios/      - per-scenario testbench outputs
        <output_dir>/study.pkl                 - serialized Optuna study
        <output_dir>/report.json               - summary: best score, best params, avg_eval_score
        <output_dir>/best_config.json          - best config used

    Args:
        use_metric_pipeline: Opt into the metric pipeline independently of component params (local only).
        components: Comma-separated component names to enable (default: all).
        lock: Comma-separated components to enable but not tune (keep at Go defaults).
        only: Tune only the listed components; lock everything else. Mutually exclusive with --lock.
        n_trials: Number of Optuna trials (default: 10).
        output_dir: Root output directory.
        overwrite: Replace local output only; remote studies require a new directory or --resume.
        resume: Continue a remote study with the original seed and inputs.
        scenarios_dir: Directory containing scenario subdirectories.
        sigma: Gaussian width in seconds for F1 scoring.
        time_mode: Episode timestamp for F1: historical (default) or trigger. Overrides the DDEval template.
        seed: Random seed for TPE sampler reproducibility.
        build: Whether to build testbench and scorer first.
        timeout: Per-scenario time budget in seconds (rolling). 0 = no limit.
        scenarios: Comma-separated scenario names to run (required for local evaluation).
        eval_backend: Evaluation backend. "local" runs eval_scenarios; "ddeval" submits
            each trial to the remote ddeval workflow and optimizes the returned mean F1.
        ddeval_config_template: Experiment config containing a testbench S3 URI and SHA-256.
        ddeval_dataset: LLMObs dataset name (default: Golden 25).
        ddeval_dataset_version: Version to evaluate; 0 pins the first trial's resolved version.
        ddeval_jobs: Concurrent scenarios within one experiment. Experiments run sequentially.
        ddeval_limit: Limit dataset records for a smoke test; 0 evaluates the entire dataset.
        ddeval_testbench_binary_s3_uri: Published binary URI, overriding the template.
        ddeval_testbench_sha256: SHA-256 accompanying the published binary URI.
        ddeval_workflow_timeout: Polling timeout in seconds; resume to continue a running workflow.

    Examples:
        dda inv --feat anomalydetection anomalydetection.eval-bayesian --scenarios example
        dda inv --feat anomalydetection anomalydetection.eval-bayesian --components bocpd,scanmw,time_cluster --scenarios example
        dda inv --feat anomalydetection anomalydetection.eval-bayesian --only bocpd --scenarios example
        dda inv --feat anomalydetection anomalydetection.eval-bayesian --n-trials 100 --seed 42 --scenarios example
        dda inv --feat anomalydetection anomalydetection.eval-bayesian --eval-backend ddeval \
            --ddeval-testbench-binary-s3-uri s3://.../anomalydetection-testbench \
            --ddeval-testbench-sha256 <sha256> \
            --n-trials 3
    """
    import pickle

    if use_metric_pipeline and eval_backend != "local":
        raise Exit("--use-metric-pipeline is supported only for local evaluation")
    validate_workflow_components(use_metric_pipeline, components, only, lock)
    detectors = workflow_detectors(use_metric_pipeline)

    sigma = float(sigma)

    try:
        import optuna
    except Exception:
        import sys

        print(
            color_message('Please use dda inv --feat anomalydetection ... to run this task', Color.RED), file=sys.stderr
        )
        raise Exit from None

    only_list = [c.strip() for c in only.split(",") if c.strip()]
    if only_list and lock:
        print(color_message("Error: --only and --lock are mutually exclusive", Color.RED))
        return

    components_list = [c.strip() for c in components.split(",") if c.strip()]

    if time_mode not in ("historical", "trigger"):
        raise Exit("--time-mode must be 'historical' or 'trigger'")

    if only_list:
        default_components = detectors + ABLATION_CORRELATORS + EXTRACTORS
        known_components = detectors + SUPPORTED_CORRELATORS + EXTRACTORS
        unknown_only = set(only_list) - set(known_components)
        if unknown_only:
            print(color_message(f"Error: unknown components in --only: {', '.join(sorted(unknown_only))}", Color.RED))
            return
        if not components_list:
            components_list = list(dict.fromkeys(default_components + only_list))
        else:
            unknown_only_in_subset = set(only_list) - set(components_list)
            if unknown_only_in_subset:
                print(
                    color_message(
                        f"Error: --only targets not in --components: {', '.join(sorted(unknown_only_in_subset))}",
                        Color.RED,
                    )
                )
                return
        locked_set = {c for c in components_list if c not in set(only_list)}
    else:
        if not components_list:
            components_list = detectors + ABLATION_CORRELATORS + EXTRACTORS
        locked_set = {c.strip() for c in lock.split(",") if c.strip()}

    if not components_list:
        print(color_message("Error: at least one component is required (--components)", Color.RED))
        return

    unknown = (set(components_list) | locked_set) - set(detectors + SUPPORTED_CORRELATORS + EXTRACTORS)
    if unknown:
        print(color_message(f"Error: unknown components: {', '.join(sorted(unknown))}", Color.RED))
        return

    not_active = locked_set - set(components_list)
    if not_active:
        print(color_message(f"Error: locked components not in active set: {', '.join(sorted(not_active))}", Color.RED))
        return

    if resume and seed is None:
        raise Exit("--resume requires the original --seed")
    if resume and eval_backend == "local":
        raise Exit("Local Bayesian resume is supported through eval-pipeline --resume")
    if seed is not None:
        seed = int(seed)
    else:
        seed = 42 if eval_backend == "ddeval" else random.randint(0, 2**32 - 1)

    if eval_backend == "ddeval":
        if scenarios:
            raise Exit("--scenarios is local-only; use --ddeval-limit for a remote smoke test")
        return _remote_ablation(
            ctx,
            output_dir=output_dir,
            resume=resume,
            seed=seed,
            sigma=sigma,
            time_mode=time_mode,
            dataset=ddeval_dataset,
            dataset_version=ddeval_dataset_version,
            jobs=ddeval_jobs,
            limit=ddeval_limit,
            config_template=ddeval_config_template,
            binary_uri=ddeval_testbench_binary_s3_uri,
            binary_sha256=ddeval_testbench_sha256,
            workflow_timeout=ddeval_workflow_timeout,
            components=components_list,
            locked=sorted(locked_set),
            n_trials_tune=n_trials,
        )
    if eval_backend != "local":
        raise Exit(f"Unknown eval backend: {eval_backend}")

    evaluation_inputs = _bayesian_evaluation_inputs(
        scenarios_dir=scenarios_dir,
        sigma=sigma,
        timeout=timeout,
        scenarios=scenarios,
        time_mode=time_mode,
        lock=",".join(sorted(locked_set)),
        eval_backend=eval_backend,
        use_metric_pipeline=use_metric_pipeline,
    )

    if not _prepare_eval_output_dir(output_dir, overwrite=overwrite):
        return

    if build and eval_backend == "local":
        build_testbench(ctx)
        build_scorer(ctx)

    tuned = [c for c in components_list if c not in locked_set]
    trial_logger = _logger or StepLogger(n_trials, "Trial")

    if not _logger:
        print(color_message(f"\n{'=' * 60}", Color.BLUE))
        print(color_message("  Observer Bayesian Optimization", Color.BLUE))
        print(color_message(f"{'=' * 60}", Color.BLUE))
        print(color_message(f"  components:  {', '.join(components_list)}", Color.BLUE))
        if locked_set:
            print(color_message(f"  locked:      {', '.join(sorted(locked_set))} (not tuned)", Color.BLUE))
        print(color_message(f"  tuned:       {', '.join(tuned)}", Color.BLUE))
        print(color_message(f"  n_trials:    {n_trials}", Color.BLUE))
        print(color_message(f"  output_dir:  {output_dir}", Color.BLUE))
        print(color_message(f"  seed:        {seed}", Color.BLUE))
        print(color_message(f"  backend:     {eval_backend}", Color.BLUE))

    completed_trials: list[dict] = []
    failed_trials: list[dict] = []

    def objective(trial):
        trial_label = f"trial_{trial.number:03d}"
        trial_dir = os.path.join(output_dir, trial_label)
        os.makedirs(trial_dir, exist_ok=True)

        config_data = _build_optuna_config(trial, components_list, locked_set, use_metric_pipeline=use_metric_pipeline)
        config_path = os.path.join(trial_dir, "config.json")
        with open(config_path, "w") as f:
            json.dump(config_data, f, indent=4)

        trial_logger.step(trial_label)
        for key, val in sorted(trial.params.items()):
            trial_logger.detail(f"{key}: {val}")
        _log_trial_config(trial_logger, config_data)

        report_path = os.path.join(trial_dir, "report.json")
        scenario_output_dir = os.path.join(trial_dir, "scenarios")
        os.makedirs(scenario_output_dir, exist_ok=True)

        failure_reason: str | None = None
        report = None
        try:
            scenarios_list = _require_local_scenarios(scenarios)
            report = eval_scenarios(
                ctx,
                local=True,
                scenarios_dir=scenarios_dir,
                sigma=sigma,
                time_mode=time_mode,
                config=config_path,
                build=False,
                main_report_path=report_path,
                scenario_output_dir=scenario_output_dir,
                timeout=timeout,
                scenarios=scenarios,
                _logger=trial_logger.child(len(scenarios_list), "Scenario"),
                use_metric_pipeline=use_metric_pipeline,
            )
            require_f1_report(report)
        except Exception as e:
            failure_reason = f"{eval_backend} eval raised {type(e).__name__}: {e}"

        if failure_reason is None and report is None:
            failure_reason = f"{eval_backend} eval returned None (no report produced)"

        if failure_reason is not None:
            trial_logger.detail(f"Trial failed: {failure_reason}", Color.RED)
            failed_trials.append(
                {"trial": trial.number, "label": trial_label, "reason": failure_reason, "config_path": config_path}
            )
            return float("-inf")

        score = report.get("score", 0.0)
        trial_logger.score(score)
        completed_trials.append(
            {
                "trial": trial.number,
                "label": trial_label,
                "score": score,
                "params": dict(trial.params),
                "config_path": config_path,
                "report_path": report_path,
                "experiment_url": report.get("experiment_url") or report.get("experimentUrl"),
                "workflow_id": report.get("workflow_id"),
                "workflow_run_id": report.get("workflow_run_id"),
                "duration_s": report.get("duration_s"),
                "metrics": report.get("metrics"),
                "experiment_config_path": report.get("experiment_config_path"),
                "workflow_log_path": report.get("workflow_log_path"),
            }
        )
        return score

    optuna.logging.set_verbosity(optuna.logging.WARNING)
    sampler = optuna.samplers.TPESampler(seed=seed)
    study = optuna.create_study(direction="maximize", sampler=sampler)
    study.optimize(objective, n_trials=n_trials)

    study_path = os.path.join(output_dir, "study.pkl")
    with open(study_path, "wb") as f:
        pickle.dump(study, f)

    completed_trials.sort(key=lambda x: x["score"], reverse=True)
    scores = [t["score"] for t in completed_trials]
    max_score = max(scores) if scores else 0.0
    avg_score = sum(scores) / len(scores) if scores else 0.0
    best = completed_trials[0] if completed_trials else None

    n_failed = len(failed_trials)
    if n_failed > 0:
        fail_pct = 100 * n_failed / n_trials
        clr = Color.RED if not completed_trials else Color.ORANGE
        print(
            color_message(
                f"Warning: {n_failed}/{n_trials} trials failed ({fail_pct:.0f}%).  "
                "Failed trials are excluded from scoring.",
                clr,
            )
        )
        for ft in failed_trials:
            print(color_message(f"  [{ft['label']}] {ft['reason']}", clr))
        if not completed_trials:
            print(color_message("Error: all trials failed — scores are meaningless.", Color.RED))

    final_report = {
        "score": max_score,
        "avg_eval_score": avg_score,
        "n_trials": n_trials,
        "completed_trials": len(completed_trials),
        "failed_trials": n_failed,
        "seed": seed,
        "components": components_list,
        "locked": sorted(locked_set),
        "eval_backend": eval_backend,
        "evaluation_inputs": evaluation_inputs,
        "best_combination": best,
        "trials": completed_trials,
        "failures": failed_trials,
    }
    report_path = os.path.join(output_dir, "report.json")
    with open(report_path, "w") as f:
        json.dump(final_report, f, indent=4)

    if best and best.get("config_path") and os.path.exists(best["config_path"]):
        with open(best["config_path"]) as f:
            best_config = json.load(f)
        best_config_path = os.path.join(output_dir, "best_config.json")
        with open(best_config_path, "w") as f:
            json.dump(best_config, f, indent=4)

    print_eval_bayesian_summary(completed_trials, best, max_score, avg_score, output_dir, study_path)

    return final_report


def _log_trial_config(logger: StepLogger, config: dict) -> None:
    logger.detail("component config:")
    for line in json.dumps(config, indent=2, sort_keys=True).splitlines():
        logger.detail(f"  {line}")


def _remote_ablation(
    ctx,
    *,
    output_dir,
    resume,
    seed,
    sigma,
    time_mode,
    dataset,
    dataset_version,
    jobs,
    limit,
    config_template,
    binary_uri,
    binary_sha256,
    workflow_timeout,
    n_combos=1,
    n_trials_search=1,
    n_trials_tune=1,
    m_runs=1,
    force_enable="",
    force_disable="",
    components=None,
    locked=None,
):
    import optuna

    from tasks.libs.anomalydetection.ablation import fingerprint

    if resume and seed is None:
        raise Exit("--resume requires the original --seed")
    seed = int(seed) if seed is not None else 42
    if not dataset.strip() or dataset_version < 0 or limit < 0:
        raise Exit("Provide a dataset name and nonnegative dataset version/limit")
    if min(n_combos, n_trials_search, n_trials_tune, m_runs, jobs, workflow_timeout) < 1:
        raise Exit("Trial counts, concurrency, and workflow timeout must be positive")
    if not 0 <= seed < 2**32 or not math.isfinite(sigma) or sigma <= 0:
        raise Exit("Seed must be in [0, 2^32); sigma must be positive")
    enable = sorted(set(filter(None, (c.strip() for c in force_enable.split(",")))))
    disable = sorted(set(filter(None, (c.strip() for c in force_disable.split(",")))))
    known = set(DETECTORS + SUPPORTED_CORRELATORS + EXTRACTORS)
    if (set(enable + disable) - known) or set(enable) & set(disable):
        raise Exit("Force-enabled/disabled components must be known and must not overlap")

    config = json.loads(Path(config_template).read_text()) if config_template else {}
    if not isinstance(config, dict):
        raise Exit("Experiment config must be a JSON object")
    executor = config.setdefault("executor_config", {})
    artifacts = executor.get("binary_artifacts") or {}
    artifact = artifacts.get("testbench") or {}
    if binary_uri or binary_sha256:
        if not binary_uri or not binary_sha256:
            raise Exit("Supply both --ddeval-testbench-binary-s3-uri and --ddeval-testbench-sha256")
        artifact = {"uri": binary_uri, "sha256": binary_sha256, "filename": "anomalydetection-testbench"}
    uri = artifact.get("uri") or artifact.get("s3_uri") or ""
    digest = artifact.get("sha256", "")
    if not uri.startswith("s3://") or len(digest) != 64 or any(c not in "0123456789abcdef" for c in digest):
        raise Exit("A testbench S3 URI and lowercase SHA-256 are required (directly or in the config template)")
    executor["binary_artifacts"] = {"testbench": {**artifact, "uri": uri}}
    executor["sigma"] = sigma
    executor["time_mode"] = time_mode
    source_commit = ctx.run("git rev-parse HEAD", hide=True).stdout.strip()
    code_dir = Path(__file__).parent / "libs" / "anomalydetection"
    spec = {
        "dataset": dataset.strip(),
        "dataset_version": dataset_version,
        "dataset_filter": {"limit": limit} if limit else {},
        "jobs": jobs,
        "seed": seed,
        "n_combos": n_combos,
        "n_trials_search": n_trials_search,
        "n_trials_tune": n_trials_tune,
        "m_runs": m_runs,
        "force_enable": enable,
        "force_disable": disable,
        "components": components,
        "locked": locked,
        "experiment_config": config,
        "source_commit": source_commit,
        "optimizer_version": optuna.__version__,
        "driver_hash": fingerprint([sha256_file(code_dir / name) for name in ("ablation.py", "eval.py")]),
    }
    client = AgentCIClient(lambda: datadog_infra_token(ctx, audience="rapid-agent-devx", datacenter="us1.ddbuild.io"))
    print(f"Dataset: {dataset}; seed: {seed}; at most {jobs} scenarios in one experiment at a time", flush=True)
    return run_ablation(Path(output_dir), spec, client, resume=resume, timeout=workflow_timeout)


def _publish_ddeval_testbench(ctx):
    """Build and publish this CI commit's Linux/amd64 testbench, returning its config."""
    from tasks.libs.anomalydetection.ablation import ARTIFACT_BUCKET

    commit = os.environ.get("CI_COMMIT_SHA", "")
    if not commit or any(c not in "0123456789abcdef" for c in commit):
        raise Exit("CI_COMMIT_SHA is required; local builds use anomalydetection.eval-ddeval")
    _build_testbench(ctx, env={"GOOS": "linux", "GOARCH": "amd64", "CGO_ENABLED": "0"})
    binary = Path("bin/anomalydetection-testbench")
    validate_linux_amd64_executable(binary)
    digest = sha256_file(binary)
    # Commit + digest is immutable even if the same source is rebuilt with a different toolchain.
    uri = f"s3://{ARTIFACT_BUCKET}/official-releases/{commit}/{digest}/linux-amd64/anomalydetection-testbench"
    ctx.run(
        join_command(
            [
                "aws",
                "s3",
                "cp",
                "--region",
                "us-east-1",
                "--only-show-errors",
                "--sse",
                "AES256",
                "--metadata",
                f"sha256={digest},commit={commit}",
                str(binary),
                uri,
            ]
        )
    )
    config = {
        "executor_config": {
            "binary_artifacts": {
                "testbench": {
                    "uri": uri,
                    "sha256": digest,
                    "filename": binary.name,
                }
            }
        },
        "input_parameters": {"trial_metadata": {"binary_commit": commit}},
    }
    print(f"Published {binary.stat().st_size} bytes: {uri}")
    return config


@task
def ablation_ci(ctx):
    """Build/publish once, then run or resume the manual CI ablation."""
    from tasks.libs.anomalydetection.ablation import checkpoint_resume_spec, restore_checkpoint

    output = Path("observer-ablation-ddeval")
    manifest = output / "testbench.json"
    resume_job = os.environ.get("OBSERVER_ABLATION_RESUME_JOB_ID", "")
    if resume_job:
        restore_checkpoint(resume_job, output)
        spec = checkpoint_resume_spec(output)
        print("Resuming saved study settings and binary; completed trials will not be rerun", flush=True)
        client = AgentCIClient(
            lambda: datadog_infra_token(ctx, audience="rapid-agent-devx", datacenter="us1.ddbuild.io")
        )
        return run_ablation(
            output,
            spec,
            client,
            resume=True,
            timeout=int(os.environ.get("OBSERVER_ABLATION_WORKFLOW_TIMEOUT", "7200")),
        )
    else:
        if output.exists():
            raise Exit(f"Refusing to overwrite existing ablation output: {output}")
        write_json(manifest, _publish_ddeval_testbench(ctx))
    # Resume uses the original binary; rebuilding could change its digest and invalidate the study.
    published = json.loads(manifest.read_text(encoding="utf-8"))
    template = os.environ.get("OBSERVER_ABLATION_CONFIG_TEMPLATE") or str(manifest)
    artifact = published["executor_config"]["binary_artifacts"]["testbench"]
    return eval_pipeline(
        ctx,
        eval_backend="ddeval",
        output_dir=str(output),
        resume=bool(resume_job),
        ddeval_config_template=template,
        ddeval_testbench_binary_s3_uri=artifact["uri"],
        ddeval_testbench_sha256=artifact["sha256"],
        ddeval_dataset=os.environ.get("OBSERVER_ABLATION_DATASET", "Golden 25"),
        ddeval_dataset_version=int(os.environ.get("OBSERVER_ABLATION_DATASET_VERSION", "0")),
        ddeval_jobs=int(os.environ.get("OBSERVER_ABLATION_SCENARIO_CONCURRENCY", "6")),
        ddeval_limit=int(os.environ.get("OBSERVER_ABLATION_LIMIT", "0")),
        ddeval_workflow_timeout=int(os.environ.get("OBSERVER_ABLATION_WORKFLOW_TIMEOUT", "7200")),
        n_combos=int(os.environ.get("OBSERVER_ABLATION_COMBOS", "10")),
        n_trials_search=int(os.environ.get("OBSERVER_ABLATION_SEARCH_TRIALS", "5")),
        n_trials_tune=int(os.environ.get("OBSERVER_ABLATION_TUNE_TRIALS", "20")),
        seed=int(os.environ.get("OBSERVER_ABLATION_SEED", "42")),
        force_enable=os.environ.get("OBSERVER_ABLATION_FORCE_ENABLE", ""),
        force_disable=os.environ.get("OBSERVER_ABLATION_FORCE_DISABLE", ""),
    )


@task(auto_shortflags=False)
def eval_pipeline(
    ctx,
    n_combos: int = 10,
    n_trials_search: int = 5,
    n_trials_tune: int = 20,
    m_runs: int = 1,
    output_dir: str = "/tmp/observer-pipeline-eval",
    scenarios_dir: str = "./comp/anomalydetection/observer/scenarios",
    sigma: str = "30.0",
    seed: int = None,
    build: bool = True,
    overwrite: bool = False,
    resume: bool = False,
    force_enable: str = "",
    force_disable: str = "",
    timeout: int = 0,
    scenarios: str = "",
    eval_backend: str = "local",
    ddeval_config_template: str = "",
    ddeval_dataset: str = "Golden 25",
    ddeval_dataset_version: int = 0,
    ddeval_jobs: int = 6,
    ddeval_limit: int = 0,
    ddeval_testbench_binary_s3_uri: str = "",
    ddeval_testbench_sha256: str = "",
    ddeval_workflow_timeout: int = 7200,
    time_mode: str = "historical",
    use_metric_pipeline: bool = False,
):
    """
    Full pipeline fine-tuning: Bayesian search over component combinations, then deep tuning on the winner.

    Step 1 — Search: for each of n_combos combinations (full stack + anchor subsets + random),
        run Bayesian HP optimisation with n_trials_search trials. The combination with the
        highest optimised score wins.
    Step 2 — Tune: runs a deeper Bayesian optimisation (n_trials_tune trials) on the winner.

    Use --force-enable to pin a newly added component to every combination after
    eval_component recommends KEEP for it.

    Output layout:
        <output_dir>/search/combo_NNN/run_NNN/  - Bayesian search runs per combination
        <output_dir>/tune/                      - deep Bayesian tuning on the winner
        <output_dir>/report.json                - best combo, best HP config, final score

    Args:
        use_metric_pipeline: Opt into the metric pipeline independently of component params (local only).
        n_combos: Target number of combinations to evaluate in Step 1 (default: 10).
        n_trials_search: Optuna trials per combination during the search phase (default: 5).
        n_trials_tune: Optuna trials for the final fine-tuning pass on the winner (default: 20).
        m_runs: Independent Bayesian runs per combination (default: 1).
        output_dir: Root output directory.
        overwrite: Allow replacing an existing output_dir that contains report.json.
        resume: Continue remote submissions/results, or reuse completed local Bayesian runs.
            Requires the original explicit seed and inputs.
        scenarios_dir: Directory containing scenario subdirectories.
        sigma: Gaussian width in seconds for F1 scoring.
        time_mode: Episode timestamp for F1: historical (default) or trigger. Overrides the DDEval template.
        seed: Base seed for deterministic reproducibility.
        build: Whether to build testbench and scorer first.
        force_enable: Comma-separated components always present in every combination.
        force_disable: Comma-separated components never included.
        timeout: Per-scenario time budget in seconds (0 = no limit).
        scenarios: Comma-separated scenario names to run (required for local evaluation).
        eval_backend: Evaluation backend for each Bayesian trial ("local" or "ddeval").
        ddeval_config_template: Experiment config containing a testbench S3 URI and SHA-256.
        ddeval_dataset: LLMObs dataset name (default: Golden 25).
        ddeval_dataset_version: Version to evaluate; 0 pins the first trial's resolved version.
        ddeval_jobs: Concurrent scenarios within one experiment. Experiments run sequentially.
        ddeval_limit: Limit dataset records for a smoke test; 0 evaluates the entire dataset.
        ddeval_testbench_binary_s3_uri: Published binary URI, overriding the template.
        ddeval_testbench_sha256: SHA-256 accompanying the published binary URI.
        ddeval_workflow_timeout: Polling timeout in seconds; resume to continue a running workflow.

    Examples:
        dda inv --feat anomalydetection anomalydetection.eval-pipeline --scenarios example
        dda inv --feat anomalydetection anomalydetection.eval-pipeline --n-combos 20 --n-trials-search 10 --n-trials-tune 50 --seed 42 --scenarios example
        dda inv --feat anomalydetection anomalydetection.eval-pipeline --force-enable scanmw --scenarios example
        dda inv --feat anomalydetection anomalydetection.eval-pipeline --force-disable scanwelch --scenarios example
        dda inv --feat anomalydetection anomalydetection.eval-pipeline --eval-backend ddeval \
            --ddeval-testbench-binary-s3-uri s3://.../anomalydetection-testbench \
            --ddeval-testbench-sha256 <sha256> \
            --n-combos 3 --n-trials-search 2 --n-trials-tune 3
    """
    validate_workflow_components(use_metric_pipeline, force_enable, force_disable)
    if use_metric_pipeline and "metric_pipeline" in {name.strip() for name in force_disable.split(",")}:
        raise Exit("The metric pipeline cannot be disabled through component selections")
    if use_metric_pipeline and eval_backend != "local":
        raise Exit("--use-metric-pipeline is supported only for local evaluation")
    if time_mode not in ("historical", "trigger"):
        raise Exit("--time-mode must be 'historical' or 'trigger'")
    sigma = float(sigma)
    if eval_backend == "ddeval":
        if scenarios:
            raise Exit("--scenarios is local-only; use --ddeval-limit for a remote smoke test")
        return _remote_ablation(
            ctx,
            output_dir=output_dir,
            resume=resume,
            seed=seed,
            sigma=sigma,
            time_mode=time_mode,
            dataset=ddeval_dataset,
            dataset_version=ddeval_dataset_version,
            jobs=ddeval_jobs,
            limit=ddeval_limit,
            config_template=ddeval_config_template,
            binary_uri=ddeval_testbench_binary_s3_uri,
            binary_sha256=ddeval_testbench_sha256,
            workflow_timeout=ddeval_workflow_timeout,
            n_combos=n_combos,
            n_trials_search=n_trials_search,
            n_trials_tune=n_trials_tune,
            m_runs=m_runs,
            force_enable=force_enable,
            force_disable=force_disable,
        )
    if eval_backend != "local":
        raise Exit(f"Unknown eval backend: {eval_backend}")

    scenario_names = _require_local_scenarios(scenarios)

    if resume and seed is None:
        print(color_message("Error: --resume requires an explicit --seed.", Color.RED))
        return

    if seed is not None:
        seed = int(seed)
    else:
        seed = random.randint(0, 2**32 - 1)

    rng = random.Random(seed)
    force_enable_list = [c.strip() for c in force_enable.split(",") if c.strip()]
    force_disable_list = [c.strip() for c in force_disable.split(",") if c.strip()]

    all_known = workflow_detectors(use_metric_pipeline) + ABLATION_CORRELATORS + EXTRACTORS
    unknown = set(force_enable_list + force_disable_list) - set(all_known)
    if unknown:
        print(color_message(f"Error: unknown components: {', '.join(sorted(unknown))}", Color.RED))
        return

    if resume:
        if not os.path.isdir(output_dir):
            print(color_message(f"Error: resume output directory does not exist: {output_dir}", Color.RED))
            return
    elif not _prepare_eval_output_dir(output_dir, overwrite=overwrite):
        return

    full_combo = _full_stack_combo(
        force_disable=force_disable_list, force_enable=force_enable_list, use_metric_pipeline=use_metric_pipeline
    )
    anchor_list = _anchor_combos(
        force_disable=force_disable_list, force_enable=force_enable_list, use_metric_pipeline=use_metric_pipeline
    )
    fixed_combos = [full_combo] + anchor_list
    fixed_keys = {(tuple(c["detectors"]), tuple(c["correlators"])) for c in fixed_combos}
    combo_seed = rng.randint(0, 2**32 - 1)
    random_count = max(0, n_combos - len(fixed_combos))
    random_combos = random_component_combinations(
        random_count,
        seed=combo_seed,
        force_enable=force_enable_list,
        force_disable=force_disable_list,
        exclude_combo_keys=fixed_keys,
        use_metric_pipeline=use_metric_pipeline,
    )
    combos = fixed_combos + random_combos
    actual_n_combos = len(combos)

    combo_run_seeds = [[rng.randint(0, 2**32 - 1) for _ in range(m_runs)] for _ in range(actual_n_combos)]
    tune_seed = rng.randint(0, 2**32 - 1)

    n_scenarios = len(scenario_names)
    total_search_runs = actual_n_combos * m_runs
    total_testbench_runs = total_search_runs * n_trials_search * n_scenarios

    if build and eval_backend == "local":
        build_testbench(ctx)
        build_scorer(ctx)

    print(color_message(f"\n{'=' * 70}", Color.BLUE))
    print(color_message("  Observer Pipeline Eval", Color.BLUE))
    print(color_message(f"{'=' * 70}", Color.BLUE))
    print(color_message(f"  n_combos:            {actual_n_combos}", Color.BLUE))
    print(color_message(f"  n_trials_search:     {n_trials_search} (per combo)", Color.BLUE))
    print(color_message(f"  n_trials_tune:       {n_trials_tune} (winner fine-tune)", Color.BLUE))
    print(color_message(f"  m_runs:              {m_runs}", Color.BLUE))
    print(color_message(f"  total search runs:   {total_search_runs}", Color.BLUE))
    print(color_message(f"  total testbench:     {total_testbench_runs}", Color.BLUE))
    print(color_message(f"  seed:                {seed}", Color.BLUE))
    print(color_message(f"  output_dir:          {output_dir}", Color.BLUE))
    print(color_message(f"  backend:             {eval_backend}", Color.BLUE))
    print(color_message(f"  resume:              {resume}", Color.BLUE))
    if force_enable_list:
        print(color_message(f"  force-enabled:       {', '.join(force_enable_list)}", Color.BLUE))
    if force_disable_list:
        print(color_message(f"  force-disabled:      {', '.join(force_disable_list)}", Color.BLUE))
    print(color_message(f"{'=' * 70}\n", Color.BLUE))

    print(color_message(f"\n{'=' * 70}", Color.BLUE))
    print(color_message("  Pipeline Eval — Step 1/2: Combination Search", Color.BLUE))
    print(color_message(f"{'=' * 70}", Color.BLUE))

    search_dir = os.path.join(output_dir, "search")
    os.makedirs(search_dir, exist_ok=True)
    run_logger = StepLogger(total_search_runs, "Search run")

    combo_results = []
    for ci, combo in enumerate(combos):
        combo_label = f"combo_{ci:03d}"
        combo_dir = os.path.join(search_dir, combo_label)
        os.makedirs(combo_dir, exist_ok=True)

        components_list = sorted(
            set(
                list(combo["detectors"])
                + list(combo["correlators"])
                + [e for e in EXTRACTORS if e not in force_disable_list]
            )
        )

        combo_name = f"{combo_label} (full stack)" if ci == 0 else combo_label
        run_logger.detail(combo_name)
        run_logger.detail(f"detectors:   {', '.join(combo['detectors'])}")
        run_logger.detail(f"correlators: {', '.join(combo['correlators'])}")

        run_result = _run_bayesian_runs(
            ctx,
            components_list=components_list,
            m_runs=m_runs,
            n_trials=n_trials_search,
            seeds=combo_run_seeds[ci],
            output_dir=combo_dir,
            scenarios_dir=scenarios_dir,
            sigma=sigma,
            timeout=timeout,
            scenarios=scenarios,
            time_mode=time_mode,
            eval_backend=eval_backend,
            run_logger=run_logger,
            step_label_prefix=combo_label,
            resume=resume,
            use_metric_pipeline=use_metric_pipeline,
        )

        combo_results.append(
            {
                "combo": combo_label,
                "detectors": combo["detectors"],
                "correlators": combo["correlators"],
                "components": components_list,
                "max_score": run_result["max_score"],
                "mean_score": run_result["mean_score"],
                "failed_runs": run_result["failed_runs"],
                "runs": run_result["run_details"],
            }
        )

    valid_combos = [c for c in combo_results if c["max_score"] is not None]
    if not valid_combos:
        print(color_message("Error: all combinations failed — aborting.", Color.RED))
        return

    valid_combos.sort(key=lambda c: c["max_score"], reverse=True)
    best_combo = valid_combos[0]

    print(color_message(f"\n{'=' * 60}", Color.GREEN))
    print(color_message("  Combination Search Summary", Color.GREEN))
    print(color_message(f"{'=' * 60}\n", Color.GREEN))
    header = f"  {'Combo':<12}  {'Score':>6}  {'Detectors':<30}  Correlators"
    print(header)
    print(f"  {'-' * 70}")
    for c in valid_combos:
        print(
            f"  {c['combo']:<12}  {c['max_score']:>6.4f}"
            f"  {', '.join(c['detectors']):<30}  {', '.join(c['correlators'])}"
        )

    print(color_message(f"\n{'=' * 70}", Color.BLUE))
    print(color_message("  Pipeline Eval — Step 2/2: Fine-Tuning on Winner", Color.BLUE))
    print(color_message(f"{'=' * 70}", Color.BLUE))
    print(
        color_message(f"  Winner:     {best_combo['combo']}  (search score={best_combo['max_score']:.4f})", Color.BLUE)
    )
    print(color_message(f"  Components: {', '.join(best_combo['components'])}", Color.BLUE))

    tune_dir = os.path.join(output_dir, "tune")
    tune_result = None
    if resume:
        evaluation_inputs = _bayesian_evaluation_inputs(
            scenarios_dir=scenarios_dir,
            sigma=sigma,
            timeout=timeout,
            scenarios=scenarios,
            time_mode=time_mode,
            lock="",
            eval_backend=eval_backend,
            use_metric_pipeline=use_metric_pipeline,
        )
        tune_result = _load_completed_bayesian_report(
            tune_dir,
            components=best_combo["components"],
            n_trials=n_trials_tune,
            seed=tune_seed,
            eval_backend=eval_backend,
            evaluation_inputs=evaluation_inputs,
        )
        if tune_result is not None:
            print(color_message("  Reusing completed fine-tuning run.", Color.GREEN))

    if tune_result is None:
        tune_result = eval_bayesian(
            ctx,
            components=",".join(best_combo["components"]),
            n_trials=n_trials_tune,
            output_dir=tune_dir,
            scenarios_dir=scenarios_dir,
            sigma=sigma,
            time_mode=time_mode,
            seed=tune_seed,
            build=False,
            overwrite=True,
            timeout=timeout,
            scenarios=scenarios,
            eval_backend=eval_backend,
            use_metric_pipeline=use_metric_pipeline,
        )

    if not tune_result or tune_result.get("completed_trials", 0) == 0:
        print(color_message("Error: fine-tuning produced no results.", Color.RED))
        return

    final_score = tune_result.get("score", 0.0)
    best_config_path = os.path.join(tune_dir, "best_config.json")

    report = {
        "use_metric_pipeline": use_metric_pipeline,
        "score": final_score,
        "seed": seed,
        "force_enable": force_enable_list,
        "force_disable": force_disable_list,
        "n_combos": actual_n_combos,
        "n_trials_search": n_trials_search,
        "n_trials_tune": n_trials_tune,
        "resumed": resume,
        "best_combo": best_combo,
        "tune": {
            "components": best_combo["components"],
            "score": final_score,
            "best_config_path": best_config_path,
            "report_path": os.path.join(tune_dir, "report.json"),
        },
        "combo_results": combo_results,
    }
    report_path = os.path.join(output_dir, "report.json")
    with open(report_path, "w") as f:
        json.dump(report, f, indent=4)

    print(color_message(f"\n{'=' * 70}", Color.GREEN))
    print(color_message("  Pipeline Eval — Final Summary", Color.GREEN))
    print(color_message(f"{'=' * 70}", Color.GREEN))
    print(
        color_message(
            f"  Winner:        {best_combo['combo']}  ({', '.join(best_combo['detectors'] + best_combo['correlators'])})",
            Color.GREEN,
        )
    )
    print(color_message(f"  Search score:  {best_combo['max_score']:.4f}", Color.GREEN))
    print(color_message(f"  Final score:   {final_score:.4f}", Color.GREEN))
    print(color_message(f"  Best config:   {best_config_path}", Color.GREEN))
    print(color_message(f"  Report:        {report_path}", Color.GREEN))
    if eval_backend == "local":
        print(color_message("\n  Verify with:", Color.BOLD))
        print(
            color_message(
                f"    dda inv anomalydetection.eval-scenarios --config {shlex.quote(best_config_path)}"
                f" --scenarios {shlex.quote(scenarios)} --scenarios-dir {shlex.quote(scenarios_dir)}"
                f"{' --use-metric-pipeline' if use_metric_pipeline else ''}",
                Color.BOLD,
            )
        )
    print(color_message(f"{'=' * 70}", Color.GREEN))

    return report


@task
def eval_component(
    ctx,
    component: str,
    n_subsets: int = 5,
    n_trials: int = 5,
    m_runs: int = 1,
    output_dir: str = "/tmp/observer-component-eval",
    scenarios_dir: str = "./comp/anomalydetection/observer/scenarios",
    sigma: float = 30.0,
    time_mode: str = "historical",
    seed: int = None,
    build: bool = True,
    overwrite: bool = False,
    tune_evaluated_component: bool = False,
    enable: str = "",
    disable: str = "",
    lock: str = "",
    timeout: int = 300,
    scenarios: str = "",
    use_metric_pipeline: bool = False,
):
    """
    Evaluate whether adding a component improves observer accuracy via Bayesian optimization.

    For N random subsets of detectors/correlators:
      - Run M independent Bayesian optimizations WITHOUT the target component.
      - Run M independent Bayesian optimizations WITH the target component.
      - Compare max best-score across the M runs per subset, averaged over all subsets.

    Output layout:
        <output_dir>/without/subset_NNN/run_NNN/  - bayesian_eval output
        <output_dir>/with/subset_NNN/run_NNN/      - bayesian_eval output
        <output_dir>/report.json                   - comparison report with KEEP/DISCARD recommendation

    Args:
        use_metric_pipeline: Opt into the metric pipeline independently of component params (local only).
        component: Component to evaluate (any detector, correlator, or extractor).
        n_subsets: Number of random detector/correlator subsets (default: 5).
        n_trials: Optuna trials per Bayesian run (default: 5).
        m_runs: Independent Bayesian optimisation runs per subset per variant (default: 1).
        output_dir: Root output directory.
        overwrite: Allow replacing an existing output_dir that contains report.json.
        scenarios_dir: Directory containing scenario subdirectories.
        sigma: Gaussian width in seconds for F1 scoring.
        seed: Base seed for deterministic reproducibility (default: random).
        build: Whether to build testbench and scorer first.
        tune_evaluated_component: If True, Optuna also tunes the target component's hyperparameters.
        enable: Comma-separated components to force-enable in every subset.
        disable: Comma-separated components to force-disable from every subset.
        lock: Comma-separated components to lock at Go defaults in every Bayesian run.
        timeout: Per-scenario time budget in seconds (default: 300).
        scenarios: Comma-separated scenario names (required for local evaluation).

    Examples:
        dda inv --feat anomalydetection anomalydetection.eval-component --component scanmw --scenarios example
        dda inv --feat anomalydetection anomalydetection.eval-component --component bocpd --seed 42 --n-trials 10 --scenarios example
        dda inv --feat anomalydetection anomalydetection.eval-component --component bocpd --timeout 120 --scenarios example
        dda inv --feat anomalydetection anomalydetection.eval-component --component bocpd --scenarios food_delivery_redis
    """
    validate_workflow_components(use_metric_pipeline, component, enable, disable, lock)
    if time_mode not in ("historical", "trigger"):
        raise Exit("--time-mode must be 'historical' or 'trigger'")
    if use_metric_pipeline and "metric_pipeline" in {name.strip() for name in disable.split(",")}:
        raise Exit("The metric pipeline cannot be disabled through component selections")
    if component == "metric_pipeline":
        raise Exit("Compare metric workflows in separate runs; the pipeline cannot be ablated as a component")
    all_known = workflow_detectors(use_metric_pipeline) + SUPPORTED_CORRELATORS + EXTRACTORS
    if component not in all_known:
        print(color_message(f"Error: unknown component '{component}'. Known: {', '.join(all_known)}", Color.RED))
        return

    scenario_names = _require_local_scenarios(scenarios)

    force_enable_list = [c.strip() for c in enable.split(",") if c.strip()]
    force_disable_extra_list = [c.strip() for c in disable.split(",") if c.strip()]
    extra_lock_list = [c.strip() for c in lock.split(",") if c.strip()]

    unknown = set(force_enable_list + force_disable_extra_list + extra_lock_list) - set(all_known)
    if unknown:
        print(color_message(f"Error: unknown components: {', '.join(sorted(unknown))}", Color.RED))
        return

    if component in force_disable_extra_list:
        print(color_message(f"Error: cannot force-disable the evaluated component '{component}'", Color.RED))
        return

    if seed is not None:
        seed = int(seed)
    else:
        seed = random.randint(0, 2**32 - 1)

    rng = random.Random(seed)
    subset_seed = rng.randint(0, 2**32 - 1)
    run_seeds: dict[tuple[str, int], list[int]] = {}
    for variant in ("without", "with"):
        for si in range(n_subsets):
            run_seeds[(variant, si)] = [rng.randint(0, 2**32 - 1) for _ in range(m_runs)]

    is_extractor = component in EXTRACTORS
    force_disable_subsets: list[str] = sorted(set(([] if is_extractor else [component]) + force_disable_extra_list))

    full_stack = _full_stack_combo(
        force_disable=force_disable_subsets, force_enable=force_enable_list, use_metric_pipeline=use_metric_pipeline
    )
    anchor_subsets = _anchor_combos(
        force_disable=force_disable_subsets, force_enable=force_enable_list, use_metric_pipeline=use_metric_pipeline
    )
    fixed_subsets = [full_stack] + anchor_subsets
    fixed_keys = {(tuple(s["detectors"]), tuple(s["correlators"])) for s in fixed_subsets}
    random_count = max(0, n_subsets - len(fixed_subsets))
    random_subsets = random_component_combinations(
        random_count,
        seed=subset_seed,
        force_enable=force_enable_list,
        force_disable=force_disable_subsets,
        exclude_combo_keys=fixed_keys,
        use_metric_pipeline=use_metric_pipeline,
    )
    subsets = fixed_subsets + random_subsets
    if len(subsets) < n_subsets:
        print(
            color_message(
                f"Warning: only {len(subsets)} unique subsets generated (requested {n_subsets})",
                Color.ORANGE,
            )
        )
        n_subsets = len(subsets)
    elif len(subsets) > n_subsets:
        for variant in ("without", "with"):
            for si in range(n_subsets, len(subsets)):
                run_seeds[(variant, si)] = [rng.randint(0, 2**32 - 1) for _ in range(m_runs)]
        n_subsets = len(subsets)

    n_scenarios = len(scenario_names)
    total_bayesian_runs = n_subsets * 2 * m_runs
    total_testbench_runs = total_bayesian_runs * n_trials * n_scenarios

    if not _prepare_eval_output_dir(output_dir, overwrite=overwrite):
        return

    eval_start = time.perf_counter()

    if build:
        build_testbench(ctx)
        build_scorer(ctx)

    print(color_message(f"\n{'=' * 70}", Color.BLUE))
    print(color_message("  Observer Component Evaluation", Color.BLUE))
    print(color_message(f"{'=' * 70}", Color.BLUE))
    print(color_message(f"  component:             {component}", Color.BLUE))
    print(color_message(f"  n_subsets:             {n_subsets}", Color.BLUE))
    print(color_message(f"  m_runs:                {m_runs}", Color.BLUE))
    print(color_message(f"  n_trials:              {n_trials}", Color.BLUE))
    print(color_message(f"  seed:                  {seed}", Color.BLUE))
    print(color_message(f"  scenarios:             {n_scenarios} ({', '.join(scenario_names)})", Color.BLUE))
    print(color_message(f"  total bayesian runs:   {total_bayesian_runs}", Color.BLUE))
    print(color_message(f"  total testbench runs:  {total_testbench_runs}", Color.BLUE))
    print(color_message(f"  output_dir:            {output_dir}", Color.BLUE))
    if force_enable_list:
        print(color_message(f"  force-enabled:         {', '.join(force_enable_list)}", Color.BLUE))
    if force_disable_extra_list:
        print(color_message(f"  force-disabled:        {', '.join(force_disable_extra_list)}", Color.BLUE))
    if extra_lock_list:
        print(color_message(f"  extra locked HPs:      {', '.join(extra_lock_list)}", Color.BLUE))
    if timeout:
        print(
            color_message(
                f"  timeout:               {timeout}s/scenario ({timeout * n_scenarios}s total budget per run)",
                Color.BLUE,
            )
        )
    if tune_evaluated_component:
        print(color_message("  target component HPs:  tuned (Optuna search on 'with')", Color.ORANGE))
    else:
        print(color_message("  target component HPs:  locked at defaults ('with' vs fair baseline)", Color.BLUE))
    print(color_message(f"{'=' * 70}\n", Color.BLUE))

    variant_results: dict[str, list] = {"without": [], "with": []}
    run_logger = StepLogger(total_bayesian_runs, "Bayesian run")

    for variant in ("without", "with"):
        variant_dir = os.path.join(output_dir, variant)
        os.makedirs(variant_dir, exist_ok=True)

        for si, subset in enumerate(subsets):
            subset_label = f"subset_{si:03d}"
            subset_dir = os.path.join(variant_dir, subset_label)
            os.makedirs(subset_dir, exist_ok=True)

            components_list = list(subset["detectors"]) + list(subset["correlators"])
            disabled_set = set(force_disable_extra_list)
            for ext in EXTRACTORS:
                if ext in disabled_set:
                    pass
                elif ext == component:
                    if variant == "with":
                        components_list.append(ext)
                else:
                    components_list.append(ext)
            if not is_extractor and variant == "with":
                components_list.append(component)
            components_list = sorted(set(components_list))

            active_set = set(components_list)
            lock_components = [c for c in extra_lock_list if c in active_set]
            if variant == "with" and not tune_evaluated_component:
                lock_components.append(component)
            lock_for_run = ",".join(sorted(set(lock_components)))

            run_result = _run_bayesian_runs(
                ctx,
                components_list=components_list,
                m_runs=m_runs,
                n_trials=n_trials,
                seeds=run_seeds[(variant, si)],
                output_dir=subset_dir,
                scenarios_dir=scenarios_dir,
                sigma=sigma,
                time_mode=time_mode,
                timeout=timeout,
                scenarios=scenarios,
                lock=lock_for_run,
                run_logger=run_logger,
                step_label_prefix=f"{variant} / {subset_label}",
                use_metric_pipeline=use_metric_pipeline,
            )

            variant_results[variant].append(
                {
                    "subset": subset_label,
                    "detectors": subset["detectors"],
                    "correlators": subset["correlators"],
                    "components": components_list,
                    "run_scores": run_result["run_scores"],
                    "max_score": run_result["max_score"],
                    "mean_score": run_result["mean_score"],
                    "failed_runs": run_result["failed_runs"],
                    "runs": run_result["run_details"],
                }
            )

    aggregated = aggregate_eval_component_results(variant_results, n_subsets)

    full_eval_wall_time_seconds = round(time.perf_counter() - eval_start, 3)
    wall_str = f"{_fmt_wall_dur(full_eval_wall_time_seconds)} ({full_eval_wall_time_seconds:.3f}s)"

    print_eval_component_summary(
        component,
        aggregated["per_subset"],
        aggregated["per_scenario_summary"],
        aggregated,
        wall_str,
    )

    all_with_runs = [run for subset in variant_results["with"] for run in subset["runs"] if not run.get("failed")]
    best_with_run = max(all_with_runs, key=lambda r: r["best_score"]) if all_with_runs else None
    best_config_path = None
    if best_with_run:
        src = os.path.join(os.path.dirname(best_with_run["report_path"]), "best_config.json")
        if os.path.isfile(src):
            best_config_path = os.path.join(output_dir, "best_config.json")
            shutil.copy2(src, best_config_path)

    final_report = {
        "use_metric_pipeline": use_metric_pipeline,
        "component": component,
        "tune_evaluated_component": tune_evaluated_component,
        "recommendation": aggregated["recommendation"],
        "seed": seed,
        "n_subsets": n_subsets,
        "m_runs": m_runs,
        "n_trials": n_trials,
        "full_eval_wall_time_seconds": full_eval_wall_time_seconds,
        "total_bayesian_runs": total_bayesian_runs,
        "total_testbench_runs": total_testbench_runs,
        "best_config_path": best_config_path,
        "best_with_run": best_with_run,
        "summary": {
            "avg_max_score_without": aggregated["avg_max_without"],
            "avg_max_score_with": aggregated["avg_max_with"],
            "delta_max": aggregated["delta_max"],
            "avg_mean_score_without": aggregated["avg_mean_without"],
            "avg_mean_score_with": aggregated["avg_mean_with"],
            "delta_mean": aggregated["delta_mean"],
            "failed_subsets": aggregated["n_failed_subsets"],
            "total_failed_runs": aggregated["total_failed_runs"],
        },
        "per_subset": aggregated["per_subset"],
        "per_subset_scenario": aggregated["per_subset_scenario"],
        "per_scenario_summary": aggregated["per_scenario_summary"],
        "without": variant_results["without"],
        "with": variant_results["with"],
    }
    report_path = os.path.join(output_dir, "report.json")
    with open(report_path, "w") as f:
        json.dump(final_report, f, indent=4)

    print(color_message(f"\n  Report:      {report_path}", Color.GREEN))
    print(color_message(f"  Wall time:   {wall_str}", Color.GREEN))
    if best_config_path:
        score_str = (
            f"{best_with_run['best_score']:.4f}" if best_with_run and best_with_run["best_score"] is not None else "n/a"
        )
        print(color_message(f"  Best config: {best_config_path}  (score={score_str})", Color.GREEN))

    return final_report


# --- Workspace report retrieval ---


@task
def eval_component_workspace_report(
    ctx,
    workspace_name: str,
    output_dir: str = "/tmp/observer-component-eval",
    local_dir: str = "",
    only_report: bool = False,
):
    """
    After ``anomalydetection.eval-component`` on a remote dev workspace, copy results to your machine.

    SSH host is ``workspace-<workspace_name>`` (same as ``workspaces.create``). If
    ``report.json`` exists under ``output_dir``, copies the tree to ``local_dir``
    via ``scp -r`` (or only ``report.json`` with ``--only-report``). If the report
    is missing, eval may still be running — reattach to the tmux session on the host.

    Args:
        workspace_name: Workspace name (SSH: ``workspace-<name>``).
        output_dir:     Remote directory passed to ``anomalydetection.eval-component`` (default: ``/tmp/observer-component-eval``).
        local_dir:      Local destination (default: ``./eval-results/<workspace_name>``).
        only_report:    Copy only ``report.json`` instead of the full output directory.

    Examples:
        dda inv anomalydetection.eval-component-workspace-report --workspace-name eval-bocpd
        dda inv anomalydetection.eval-component-workspace-report --workspace-name eval-bocpd --only-report
    """
    ws_name = workspace_name.strip()
    if not ws_name:
        raise Exit("workspace_name is required")

    ssh_host = f"workspace-{ws_name}"
    remote_report = f"{output_dir}/report.json"

    check = ctx.run(
        f"ssh {shlex.quote(ssh_host)} test -f {shlex.quote(remote_report)}",
        warn=True,
        hide=True,
    )
    if check is None or check.failed:
        print(
            color_message(
                f"Report not found at {remote_report} on {ssh_host} — eval may still be running.",
                Color.ORANGE,
            )
        )
        print(color_message("  Reattach to the workspace tmux session to watch progress:", Color.BLUE))
        print(color_message(f"    dda inv workspaces.tmux-attach --name {ws_name}", Color.BLUE))
        return

    dest = local_dir.strip() or os.path.join("eval-results", ws_name)
    os.makedirs(dest, exist_ok=True)

    print(color_message(f"Copying report from {ssh_host}:{remote_report} to {dest}...", Color.BLUE))

    if only_report:
        ctx.run(f"scp {shlex.quote(f'{ssh_host}:{remote_report}')} {shlex.quote(dest)}/")
        print(color_message(f"report.json copied to {dest}/report.json", Color.GREEN))
    else:
        ctx.run(f"scp -r {shlex.quote(f'{ssh_host}:{output_dir}/.')} {shlex.quote(dest)}/")
        print(color_message(f"Results copied to {dest}/", Color.GREEN))

    print(color_message(f"  report.json: {os.path.join(dest, 'report.json')}", Color.GREEN))


@task
def eval_pipeline_workspace_report(
    ctx,
    workspace_name: str,
    output_dir: str = "/tmp/observer-pipeline-eval",
    local_dir: str = "",
    only_report: bool = False,
):
    """
    After ``anomalydetection.eval-pipeline`` on a remote dev workspace, copy results to your machine.

    Args:
        workspace_name: Workspace name (SSH: ``workspace-<name>``).
        output_dir:     Remote directory passed to ``anomalydetection.eval-pipeline`` (default: ``/tmp/observer-pipeline-eval``).
        local_dir:      Local destination (default: ``./eval-results/<workspace_name>``).
        only_report:    Copy only ``report.json`` instead of the full output directory.

    Examples:
        dda inv anomalydetection.eval-pipeline-workspace-report --workspace-name finetune
        dda inv anomalydetection.eval-pipeline-workspace-report --workspace-name finetune --only-report
    """
    ws_name = workspace_name.strip()
    if not ws_name:
        raise Exit("workspace_name is required")

    ssh_host = f"workspace-{ws_name}"
    remote_report = f"{output_dir}/report.json"

    check = ctx.run(
        f"ssh {shlex.quote(ssh_host)} test -f {shlex.quote(remote_report)}",
        warn=True,
        hide=True,
    )
    if check is None or check.failed:
        print(
            color_message(
                f"Report not found at {remote_report} on {ssh_host} — eval may still be running.",
                Color.ORANGE,
            )
        )
        print(color_message("  Reattach to the workspace tmux session to watch progress:", Color.BLUE))
        print(color_message(f"    dda inv workspaces.tmux-attach --name {ws_name}", Color.BLUE))
        return

    dest = local_dir.strip() or os.path.join("eval-results", ws_name)
    os.makedirs(dest, exist_ok=True)

    print(color_message(f"Copying report from {ssh_host}:{output_dir} to {dest}...", Color.BLUE))

    if only_report:
        ctx.run(f"scp {shlex.quote(f'{ssh_host}:{remote_report}')} {shlex.quote(dest)}/")
        print(color_message(f"report.json copied to {dest}/report.json", Color.GREEN))
    else:
        ctx.run(f"scp -r {shlex.quote(f'{ssh_host}:{output_dir}/.')} {shlex.quote(dest)}/")
        print(color_message(f"Results copied to {dest}/", Color.GREEN))

    print(color_message(f"  report.json: {os.path.join(dest, 'report.json')}", Color.GREEN))
