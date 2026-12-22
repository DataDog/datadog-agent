from __future__ import annotations

from dda.cli.base import dynamic_group


@dynamic_group(short_help="Try experimental developer tools")
def cmd() -> None:
    pass
