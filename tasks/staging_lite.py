"""
Keep a kind-on-EC2 cluster warm to validate Agent builds in a loop of a few minutes.

This wraps the standalone `cmd/staging-lite` binary in the `test/e2e-framework` Go module.
`up` provisions once with Pulumi; `deploy`, `churn`, `iterate` and `repro` then talk to the
cluster directly, from the state file `up` wrote. See doc/how-to/test/e2e/staging-lite.md.
"""

from __future__ import annotations

import os
import shlex

from invoke.tasks import task

from tasks.libs.common.utils import join_command

E2E_FRAMEWORK_DIR = "test/e2e-framework"
CLI_PACKAGE = "./cmd/staging-lite"
CLI_BIN = "bin/staging-lite"
# Keep in sync with defaultName in cmd/staging-lite/main.go.
DEFAULT_NAME = "staging-lite"


def _stale(bin_path: str) -> bool:
    """
    Whether the binary is missing or older than a file of the modules it's built from, e.g. after a pull: the
    e2e-framework module and the fakeintake one, whose client it links.
    """
    if not os.path.exists(bin_path):
        return True
    built = os.path.getmtime(bin_path)
    bin_dir = os.path.dirname(os.path.abspath(bin_path))
    for module in (E2E_FRAMEWORK_DIR, "test/fakeintake"):
        for root, dirs, files in os.walk(module):
            # Not the binary's own directory, nor hidden ones.
            dirs[:] = [d for d in dirs if not d.startswith(".") and os.path.abspath(os.path.join(root, d)) != bin_dir]
            for f in files:
                if os.path.getmtime(os.path.join(root, f)) > built:
                    return True
    return False


def _binary(ctx, rebuild: bool) -> str:
    from tasks.schema.generate import codegen as schema_codegen

    bin_path = os.path.join(E2E_FRAMEWORK_DIR, CLI_BIN)
    if rebuild or _stale(bin_path):
        # bin/ is gitignored, so it may not exist in a clean checkout.
        os.makedirs(os.path.dirname(bin_path), exist_ok=True)
        # TODO: remove once Bazel is used to build the Agent
        schema_codegen(ctx)
        with ctx.cd(E2E_FRAMEWORK_DIR):
            ctx.run(join_command(["go", "build", "-o", CLI_BIN, CLI_PACKAGE]))
    return os.path.abspath(bin_path)


def _forget_dead_vm(ctx, name: str) -> None:
    """Repairs the environment's stack if its VM is gone, asking the binary for its exact stack name."""
    from tasks.e2e_framework import tool as e2e_tool
    from tasks.libs import staging_lite_stack

    stack = ctx.run(
        join_command([_binary(ctx, rebuild=True), "stack-name", "--name", name]),
        env=e2e_tool.pulumi_env(),
        hide=True,
    ).stdout.strip()
    staging_lite_stack.forget_dead_vm(ctx, stack)


def _image_pull_env(ctx, flags: str) -> dict[str, str]:
    """
    The registry credentials of the internal ECRs the flags' images come from, like `new-e2e-tests.run`
    passes them: the installers make them an image pull Secret, and the VM logs in with them to pull an
    --overlay-base. Only minted when an image lives there, as minting needs that account's SSO profile.
    """
    from tasks.e2e_framework.image_pull import (
        AGENT_QA_ECR,
        agent_qa_ecr_credential,
        agent_sandbox_ecr_credential,
    )

    images = [arg.split("=", 1)[-1] for arg in shlex.split(flags)]
    creds = [agent_sandbox_ecr_credential(ctx, *images)]
    if any(image.startswith(f"{AGENT_QA_ECR}/") for image in images):
        creds.insert(0, agent_qa_ecr_credential(ctx))
    creds = [c for c in creds if c]
    if not creds:
        return {}
    return {
        "E2E_IMAGE_PULL_REGISTRY": ",".join(c[0] for c in creds),
        "E2E_IMAGE_PULL_USERNAME": ",".join(c[1] for c in creds),
        "E2E_IMAGE_PULL_PASSWORD": ",".join(c[2] for c in creds),
    }


def _run(ctx, subcommand: str, name: str, flags: str, rebuild: bool = True):
    from tasks.e2e_framework import tool as e2e_tool

    env_vars = e2e_tool.pulumi_env()
    if subcommand in ("deploy", "iterate"):
        env_vars.update(_image_pull_env(ctx, flags))
    # The binary drives the Automation API, which runs the pinned CLI installed in the Pulumi home.
    e2e_tool.install_pulumi()
    bin_path = _binary(ctx, rebuild)
    args = [bin_path, subcommand, "--name", name, *shlex.split(flags)]
    # No pty: it would merge stderr into stdout, which carries the JSON report.
    ctx.run(join_command(args), env=env_vars)


_FLAGS_HELP = "Extra flags passed to the subcommand (see `staging-lite <subcommand> -h`)"
_NAME_HELP = "Environment name"


@task(
    help={
        "name": _NAME_HELP,
        "flags": _FLAGS_HELP,
        "dddev": "Forward what fakeintake receives to dddev, with the API key shared by staging-lite environments, and set up the dddev dashboard and log index",
    }
)
def up(ctx, name=DEFAULT_NAME, flags="", dddev=False):
    """
    Provision the kind VM, cluster and fakeintake, without any Agent. Run it once.
    """
    if dddev:
        from tasks.libs import staging_lite_dddev

        state_dir = staging_lite_dddev.default_state_dir()
        staging_lite_dddev.enable(state_dir, name)
        staging_lite_dddev.ensure_dashboard(ctx, state_dir)
        staging_lite_dddev.ensure_log_index(ctx)
    _forget_dead_vm(ctx, name)
    # Already built by _forget_dead_vm.
    _run(ctx, "up", name, flags, rebuild=False)


@task(help={"name": _NAME_HELP, "flags": _FLAGS_HELP, "rebuild": "Rebuild the staging-lite binary first"})
def deploy(ctx, name=DEFAULT_NAME, flags="", rebuild=False):
    """
    Install or upgrade the Agent under test with Helm, or with the Datadog Operator (--installer operator).

    Examples:
        dda inv staging-lite.deploy --flags="--agent-image registry.datadoghq.com/agent:7.86.0"
        dda inv staging-lite.deploy --flags="--local-image my-agent:dev"
        dda inv staging-lite.deploy --flags="--overlay ./bin/agent/agent=/opt/datadog-agent/bin/agent/agent"
        dda inv staging-lite.deploy --flags="--installer operator --datadog-agent dda.yaml"
    """
    _run(ctx, "deploy", name, flags, rebuild)


@task(help={"name": _NAME_HELP, "flags": _FLAGS_HELP, "rebuild": "Rebuild the staging-lite binary first"})
def churn(ctx, name=DEFAULT_NAME, flags="", rebuild=False):
    """
    Create short-lived pods and check their logs reach fakeintake. Exits non-zero below --min-coverage.
    """
    _run(ctx, "churn", name, flags, rebuild)


@task(help={"name": _NAME_HELP, "flags": _FLAGS_HELP, "rebuild": "Rebuild the staging-lite binary first"})
def iterate(ctx, name=DEFAULT_NAME, flags="", rebuild=False):
    """
    Deploy then churn, and print how long each step took as JSON.
    """
    _run(ctx, "iterate", name, flags, rebuild)


@task(
    help={
        "action": "list, up, check or down",
        "workloads": "Workloads of the catalog, space-separated, or `all` (see `--action list`)",
        "name": _NAME_HELP,
        "flags": _FLAGS_HELP,
        "rebuild": "Rebuild the staging-lite binary first",
    }
)
def workload(ctx, action, workloads="all", name=DEFAULT_NAME, flags="", rebuild=False):
    """
    Run workloads of the catalog, modeled on what staging runs, and check that their data reaches fakeintake.

    Examples:
        dda inv staging-lite.workload --action list
        dda inv staging-lite.workload --action up
        dda inv staging-lite.workload --action check --workloads "redisdb postgres"
    """
    targets = "" if action == "list" else workloads
    _run(ctx, "workload", name, f"{shlex.quote(action)} {flags} {targets}", rebuild)


@task(help={"name": _NAME_HELP})
def down(ctx, name=DEFAULT_NAME):
    """
    Destroy the environment.
    """
    _forget_dead_vm(ctx, name)
    _run(ctx, "down", name, "", rebuild=False)


@task(
    help={
        "name": _NAME_HELP,
        "scenario": "Regression scenario to reproduce, or `all` (see `staging-lite repro -h`)",
        "flags": _FLAGS_HELP,
        "rebuild": "Rebuild the staging-lite binary first",
    }
)
def repro(ctx, scenario, name=DEFAULT_NAME, flags="", rebuild=False):
    """
    Reproduce a regression: deploy an Agent version that has it, then the one that fixed it, and check each.

    Example:
        dda inv staging-lite.repro --scenario ad-short-lived-pod-logs
        dda inv staging-lite.repro --scenario ad-short-lived-pod-logs --flags="--only bad --agent-version 7.86.1"
    """
    _run(ctx, "repro", name, f"--scenario {shlex.quote(scenario)} {flags}", rebuild)


@task(help={"name": _NAME_HELP})
def recover(ctx, name=DEFAULT_NAME):
    """
    Repair the state of an environment whose VM was deleted (e.g. by test-infra-cleaner), so that `up` or `down` work
    again without running anything against the VM's old IP. `up` and `down` do it on their own.
    """
    _forget_dead_vm(ctx, name)
