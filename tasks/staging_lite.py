"""
Keep a kind-on-EC2 cluster warm to validate Agent builds in a loop of a few minutes.

Deprecated: staging-lite is a standalone Go command, which these tasks only call. Run it directly with
`bazel run //test/e2e-framework/cmd/staging-lite -- <command> [flags]`. See doc/how-to/test/e2e/staging-lite.md.
"""

from __future__ import annotations

import shlex

from invoke.tasks import task

TARGET = "//test/e2e-framework/cmd/staging-lite"
# Keep in sync with defaultName in cmd/staging-lite/main.go.
DEFAULT_NAME = "staging-lite"

_FLAGS_HELP = (
    "Extra flags passed to the command (see `bazel run //test/e2e-framework/cmd/staging-lite -- <command> -h`)"
)
_NAME_HELP = "Environment name"
_REBUILD_HELP = "Ignored: `bazel run` rebuilds the command when its sources change"


def _run(_ctx, command: str, name: str, flags: str = "") -> None:
    from tasks.e2e_framework import tool as e2e_tool
    from tasks.libs.build.bazel import bazel

    # The command drives the Automation API, which runs the pinned Pulumi CLI installed in the Pulumi home;
    # it can't install it itself from inside `bazel run`.
    e2e_tool.install_pulumi()
    # Through bazelisk, as install_pulumi: a system Bazel can come first on PATH. stdout, which carries the JSON
    # report, stays apart from stderr.
    bazel("run", TARGET, "--", command, "--name", name, *shlex.split(flags))


@task(help={"name": _NAME_HELP, "flags": _FLAGS_HELP, "dddev": "Forward to dddev (see `up -h`)"})
def up(ctx, name=DEFAULT_NAME, flags="", dddev=False):
    """
    Provision the kind VM, cluster and fakeintake, without any Agent. Run it once.
    """
    _run(ctx, "up", name, ("--dddev " if dddev else "") + flags)


@task(help={"name": _NAME_HELP, "flags": _FLAGS_HELP, "rebuild": _REBUILD_HELP})
def deploy(ctx, name=DEFAULT_NAME, flags="", rebuild=False):  # noqa: ARG001
    """
    Install or upgrade the Agent under test, with Helm or the Datadog Operator (--installer operator).
    """
    _run(ctx, "deploy", name, flags)


@task(help={"name": _NAME_HELP, "flags": _FLAGS_HELP, "rebuild": _REBUILD_HELP})
def churn(ctx, name=DEFAULT_NAME, flags="", rebuild=False):  # noqa: ARG001
    """
    Create short-lived pods and check their logs reach fakeintake.
    """
    _run(ctx, "churn", name, flags)


@task(help={"name": _NAME_HELP, "flags": _FLAGS_HELP, "rebuild": _REBUILD_HELP})
def iterate(ctx, name=DEFAULT_NAME, flags="", rebuild=False):  # noqa: ARG001
    """
    Deploy then churn, and print how long each step took as JSON.
    """
    _run(ctx, "iterate", name, flags)


@task(help={"name": _NAME_HELP})
def down(ctx, name=DEFAULT_NAME):
    """
    Destroy the environment.
    """
    _run(ctx, "down", name)


@task(
    help={
        "name": _NAME_HELP,
        "scenario": "Regression scenario to reproduce, or `all` (see `repro -h`)",
        "flags": _FLAGS_HELP,
        "rebuild": _REBUILD_HELP,
    }
)
def repro(ctx, scenario, name=DEFAULT_NAME, flags="", rebuild=False):  # noqa: ARG001
    """
    Reproduce a regression: deploy an Agent version that has it, then the one that fixed it, and check each.
    """
    _run(ctx, "repro", name, f"--scenario {shlex.quote(scenario)} {flags}")


@task(help={"name": _NAME_HELP})
def recover(ctx, name=DEFAULT_NAME):
    """
    Repair the state of an environment whose VM was deleted (e.g. by test-infra-cleaner). `up` and `down` do it on their own.
    """
    _run(ctx, "recover", name)
