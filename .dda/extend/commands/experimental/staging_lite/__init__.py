from __future__ import annotations

from typing import TYPE_CHECKING

import click
from dda.cli.base import dynamic_command, pass_app

if TYPE_CHECKING:
    from dda.cli.application import Application


@dynamic_command(
    short_help="Keep a kind environment warm to validate Agent changes",
    context_settings={
        "help_option_names": [],
        "ignore_unknown_options": True,
        "allow_interspersed_args": False,
    },
)
@click.argument("args", nargs=-1, type=click.UNPROCESSED)
@pass_app
def cmd(app: Application, *, args: tuple[str, ...]) -> None:
    # Inherit the streams separately: stdout carries JSON reports, stderr progress.
    # Exit through DDA so its telemetry records the command's status and duration.
    process = app.subprocess.attach(
        ["bazel", "run", "//test/e2e-framework/cmd/staging-lite", "--", *args],
        check=False,
    )
    app.abort(code=process.returncode)
