# SPDX-FileCopyrightText: 2026-present Datadog, Inc. <dev@datadoghq.com>
#
# SPDX-License-Identifier: MIT
"""Job ownership from `.gitlab/JOBOWNERS`, matched like CODEOWNERS (the last matching line wins).

Shared by `dda info owners jobs` and `dda test trigger --team`.
"""

from __future__ import annotations

JOBOWNERS_PATH = ".gitlab/JOBOWNERS"


def normalize_team(team: str) -> str:
    """`agent-devx`, `DataDog/agent-devx` and `@DataDog/agent-devx` all name the same team."""
    team = team.strip().lstrip("@")
    if "/" not in team:
        team = f"DataDog/{team}"
    return f"@{team}".casefold()


class JobOwners:
    def __init__(self, text: str):
        # Same parser as `tasks/libs/owners`; the commands using this declare the `codeowners` dda feature.
        from codeowners import CodeOwners

        self._owners = CodeOwners(text)

    def owners_of(self, job: str) -> list[str]:
        return [owner for _, owner in self._owners.of(job)]

    def owns(self, team: str, job: str) -> bool:
        team = normalize_team(team)
        return any(owner.casefold() == team for owner in self.owners_of(job))

    def teams(self) -> set[str]:
        return {owner.casefold() for _, _, owners, _, _ in self._owners.paths for _, owner in owners}
