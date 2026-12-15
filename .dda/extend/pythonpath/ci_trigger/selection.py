# SPDX-FileCopyrightText: 2026-present Datadog, Inc. <dev@datadoghq.com>
#
# SPDX-License-Identifier: MIT
"""Build the selectors that resolve to a set of configuration jobs up front (`--team`, `--group`, `--changed`)."""

from __future__ import annotations

from dataclasses import dataclass, field

import yaml
from utils.jobowners import JobOwners, normalize_team

from ci_trigger.gitlab_config import GitlabConfig
from ci_trigger.plan import Selector, glob_match
from ci_trigger.rules import Context, Pipeline, RulesError

# The pipeline `--changed` evaluates: the same PR pipeline with pre-merge tests enabled, i.e. the jobs
# that ran before E2E jobs became manual on PRs (DDCI_DISABLE_PRE_MERGE_TESTS_AGENT, ACIX-2276).
PRE_MERGE_ENABLED = {"DDCI_DISABLE_PRE_MERGE_TESTS_AGENT": "false"}

GROUPS_PATH = "test-groups.yaml"

# Stages holding test jobs, of any kind. Setup (`e2e_init`, `kernel_matrix_testing_prepare`, deploy stages) and
# cleanup jobs are not tests: they are started as dependencies when a selected test needs them.
TEST_STAGES = frozenset(
    {
        "benchmarks",
        "e2e",
        "e2e_install_packages",
        "e2e_k8s",
        "functional_test",
        "install_script_testing",
        "integration_test",
        "kernel_matrix_testing_security_agent",
        "kernel_matrix_testing_system_probe",
        "source_test",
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


@dataclass(frozen=True)
class Group:
    name: str
    description: str = ""
    jobs: tuple[str, ...] = ()
    exclude: tuple[str, ...] = ()
    groups: tuple[str, ...] = ()


@dataclass
class Groups:
    groups: dict[str, Group] = field(default_factory=dict)

    @classmethod
    def parse(cls, text: str) -> Groups:
        try:
            data = yaml.safe_load(text) or {}
        except yaml.YAMLError as e:
            raise SelectionError(f"{GROUPS_PATH} is not valid YAML: {e}") from e
        raw = data.get("groups") if isinstance(data, dict) else None
        if not isinstance(raw, dict):
            raise SelectionError(f"{GROUPS_PATH}: expected a top-level `groups` mapping")
        groups = {}
        for name, value in raw.items():
            if not isinstance(value, dict):
                raise SelectionError(f"{GROUPS_PATH}: group {name!r} must be a mapping")
            unknown = set(value) - {"description", "jobs", "exclude", "groups"}
            if unknown:
                raise SelectionError(f"{GROUPS_PATH}: group {name!r} has unknown keys: {', '.join(sorted(unknown))}")
            groups[name] = Group(
                name=name,
                description=str(value.get("description", "")),
                jobs=_strings(name, value, "jobs"),
                exclude=_strings(name, value, "exclude"),
                groups=_strings(name, value, "groups"),
            )
        return cls(groups)

    def resolve(self, name: str, test_jobs: list[str], stack: tuple[str, ...] = ()) -> set[str]:
        """The test jobs of `name`: its patterns minus its exclusions, plus the jobs of the groups it includes."""
        if name in stack:
            raise SelectionError(f"{GROUPS_PATH}: group cycle {' -> '.join((*stack, name))}")
        group = self.groups.get(name)
        if group is None:
            known = ", ".join(sorted(self.groups)) or "none"
            where = f" (included by {stack[-1]})" if stack else ""
            raise SelectionError(f"unknown group {name!r}{where}; groups in {GROUPS_PATH}: {known}")
        jobs = {
            job
            for job in test_jobs
            if any(glob_match(job, p) for p in group.jobs) and not any(glob_match(job, p) for p in group.exclude)
        }
        for child in group.groups:
            jobs |= self.resolve(child, test_jobs, (*stack, name))
        return jobs


def _strings(group: str, value: dict, key: str) -> tuple[str, ...]:
    """A list of strings; a scalar would otherwise be read character by character (`*` matches every job)."""
    items = value.get(key)
    if items is None:
        return ()
    if not isinstance(items, list) or not all(isinstance(item, str) for item in items):
        raise SelectionError(f"{GROUPS_PATH}: `{key}` of group {group!r} must be a list of strings")
    return tuple(items)


def group_selector(name: str, groups: Groups, config: GitlabConfig) -> Selector:
    """The test jobs of a group of `test-groups.yaml`."""
    return Selector("group", name, jobs=frozenset(groups.resolve(name, select_test_jobs(config))))


def pr_pipeline_variables(*, branch: str, base_branch: str, commit_message: str) -> dict[str, str]:
    """The variables of the push pipeline DDCI creates for a PR branch (what the rules read)."""
    return {
        "CI_PIPELINE_SOURCE": "push",
        "CI_COMMIT_BRANCH": branch,
        "CI_COMMIT_REF_NAME": branch,
        "CI_DEFAULT_BRANCH": "main",
        "CI_COMMIT_MESSAGE": commit_message,
        # Set by DDCI to the PR's base branch: stacked PRs get light pipelines
        "GIT_BASE_BRANCH": base_branch,
        **PRE_MERGE_ENABLED,
    }


def changed_selector(config: GitlabConfig, context: Context) -> tuple[Selector, list[str]]:
    """The test jobs that would run automatically for the PR's changes, and the jobs whose rules can't be read.

    A job whose rules use an unsupported construct is selected anyway (with a warning): starting a test
    too many is cheaper than missing one.
    """
    pipeline = Pipeline(config, context)
    jobs, unsupported = set(), []
    for name in select_test_jobs(config):
        try:
            decision = pipeline.job(name)
        except RulesError as e:
            unsupported.append(f"{name}: {e}")
            jobs.add(name)
            continue
        if decision.automatic:
            jobs.add(name)
    return Selector("changed", "", jobs=frozenset(jobs)), unsupported
