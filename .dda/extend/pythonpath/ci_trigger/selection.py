# SPDX-FileCopyrightText: 2026-present Datadog, Inc. <dev@datadoghq.com>
#
# SPDX-License-Identifier: MIT
"""Build the selectors that resolve to a set of configuration jobs up front (`--team`, ...)."""

from __future__ import annotations

from ci_trigger.gitlab_config import GitlabConfig
from ci_trigger.owners import JobOwners, normalize_team
from ci_trigger.plan import Selector

# Stages of the test jobs. Their setup (`e2e_init`, `kernel_matrix_testing_prepare`) and cleanup jobs are
# started as dependencies when needed, so selecting by team does not list them.
TEST_STAGES = frozenset(
    {
        "e2e",
        "e2e_install_packages",
        "kernel_matrix_testing_security_agent",
        "kernel_matrix_testing_system_probe",
    }
)


class SelectionError(Exception):
    pass


def select_test_jobs(config: GitlabConfig) -> list[str]:
    return [name for name in config.job_names if config.job(name).get("stage") in TEST_STAGES]


def team_selector(team: str, owners: JobOwners, config: GitlabConfig) -> Selector:
    """The test jobs that `.gitlab/JOBOWNERS` assigns to `team`."""
    normalized = normalize_team(team)
    if normalized not in owners.teams():
        raise SelectionError(f"--team {team}: no job of .gitlab/JOBOWNERS is owned by {normalized}")
    jobs = frozenset(name for name in select_test_jobs(config) if owners.owns(team, name))
    return Selector("team", team, jobs=jobs)
