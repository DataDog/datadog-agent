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
DEFAULT_FLAVOR = "small"


def sandbox_name(flavor: str) -> str:
    """Default name of a flavor's environment; keep in sync with sandboxNameFor in cmd/staging-lite/flavors.go."""
    return "staging-lite" if flavor == DEFAULT_FLAVOR else f"staging-lite-{flavor}"


def _binary(ctx, rebuild: bool) -> str:
    from tasks.schema.generate import codegen as schema_codegen

    bin_path = os.path.join(E2E_FRAMEWORK_DIR, CLI_BIN)
    if rebuild or not os.path.exists(bin_path):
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
        env=e2e_tool.pulumi_env(skip_update_check=True),
        hide=True,
    ).stdout.strip()
    staging_lite_stack.forget_dead_vm(ctx, stack)


def _run(ctx, subcommand: str, name: str, flags: str, rebuild: bool = True):
    from tasks.e2e_framework import tool as e2e_tool
    from tasks.libs import staging_lite_dddev

    # Staging-lite environments of costly flavors destroy themselves after `repro`: delete their dddev keys left behind. Not on `up`,
    # which creates its key before the state it belongs to.
    if subcommand != "up":
        staging_lite_dddev.delete_orphan_api_keys(ctx, staging_lite_dddev.default_state_dir())
    env_vars = e2e_tool.pulumi_env(skip_update_check=False)
    bin_path = _binary(ctx, rebuild)
    # Without a name, the binary picks the environment: the default one, or the one of the scenario's flavor.
    name_args = ["--name", name] if name else []
    args = [bin_path, subcommand, *name_args, *shlex.split(flags)]
    # No pty: it would merge stderr into stdout, which carries the JSON report.
    ctx.run(join_command(args), env=env_vars)


_FLAGS_HELP = "Extra flags passed to the subcommand (see `staging-lite <subcommand> -h`)"
_NAME_HELP = "Environment name (default: staging-lite, or staging-lite-<flavor>)"


@task(
    help={
        "name": _NAME_HELP,
        "flavor": "Environment shape: small (t3.xlarge) or big-cpu (96 vCPU, destroyed after `repro` unless --keep)",
        "flags": _FLAGS_HELP,
        "dddev": "Forward what fakeintake receives to dddev, with an API key created for this environment, and set up the dddev dashboard",
    }
)
def up(ctx, name="", flavor=DEFAULT_FLAVOR, flags="", dddev=False):
    """
    Provision the kind VM, cluster and fakeintake, without any Agent. Run it once.
    """
    name = name or sandbox_name(flavor)
    if dddev:
        from tasks.e2e_framework import tool as e2e_tool
        from tasks.libs import staging_lite_dddev

        state_dir = staging_lite_dddev.default_state_dir()
        staging_lite_dddev.ensure_api_key(ctx, state_dir, name, e2e_tool.get_resource_owner_id())
        staging_lite_dddev.ensure_dashboard(ctx, state_dir)
        staging_lite_dddev.ensure_log_index(ctx)
    _forget_dead_vm(ctx, name)
    # Already built by _forget_dead_vm.
    _run(ctx, "up", name, f"--flavor {shlex.quote(flavor)} {flags}", rebuild=False)


@task(help={"name": _NAME_HELP, "flags": _FLAGS_HELP, "rebuild": "Rebuild the staging-lite binary first"})
def deploy(ctx, name="", flags="", rebuild=False):
    """
    Install or upgrade the Agent under test with Helm.

    Examples:
        dda inv staging-lite.deploy --flags="--agent-image registry.datadoghq.com/agent:7.86.0"
        dda inv staging-lite.deploy --flags="--local-image my-agent:dev"
        dda inv staging-lite.deploy --flags="--overlay ./bin/agent/agent=/opt/datadog-agent/bin/agent/agent"
    """
    _run(ctx, "deploy", name, flags, rebuild)


@task(help={"name": _NAME_HELP, "flags": _FLAGS_HELP, "rebuild": "Rebuild the staging-lite binary first"})
def churn(ctx, name="", flags="", rebuild=False):
    """
    Create short-lived pods and check their logs reach fakeintake. Exits non-zero below --min-coverage.
    """
    _run(ctx, "churn", name, flags, rebuild)


@task(help={"name": _NAME_HELP, "flags": _FLAGS_HELP, "rebuild": "Rebuild the staging-lite binary first"})
def iterate(ctx, name="", flags="", rebuild=False):
    """
    Deploy then churn, and print how long each step took as JSON.
    """
    _run(ctx, "iterate", name, flags, rebuild)


@task(help={"name": _NAME_HELP, "flavor": "The flavor of the environment, to find its default name"})
def down(ctx, name="", flavor=DEFAULT_FLAVOR):
    """
    Destroy the environment, and delete its dddev API key if it has one.
    """
    from tasks.libs import staging_lite_dddev

    name = name or sandbox_name(flavor)
    _forget_dead_vm(ctx, name)
    _run(ctx, "down", name, "", rebuild=False)
    staging_lite_dddev.delete_api_key(ctx, staging_lite_dddev.default_state_dir(), name)


@task(
    help={
        "name": "Environment name (default: the environment of the scenario's flavor)",
        "scenario": "Regression scenario to reproduce, or `all` (see `staging-lite repro -h`)",
        "flags": _FLAGS_HELP,
        "rebuild": "Rebuild the staging-lite binary first",
    }
)
def repro(ctx, scenario, name="", flags="", rebuild=False):
    """
    Reproduce a regression: deploy an Agent version that has it, then the one that fixed it, and check each.

    Example:
        dda inv staging-lite.repro --scenario ad-short-lived-pod-logs
        dda inv staging-lite.repro --scenario ad-short-lived-pod-logs --flags="--only bad --agent-version 7.86.1"
        dda inv staging-lite.repro --scenario otel-agent-malloc-arenas --flags="--soak 30m"   # needs a big-cpu environment
    """
    _run(ctx, "repro", name, f"--scenario {shlex.quote(scenario)} {flags}", rebuild)


@task(help={"name": _NAME_HELP, "flavor": "The flavor of the environment, to find its default name"})
def recover(ctx, name="", flavor=DEFAULT_FLAVOR):
    """
    Repair the state of an environment whose VM was deleted (e.g. by test-infra-cleaner), so that `up` or `down` work
    again without running anything against the VM's old IP. `up` and `down` do it on their own.
    """
    _forget_dead_vm(ctx, name or sandbox_name(flavor))
