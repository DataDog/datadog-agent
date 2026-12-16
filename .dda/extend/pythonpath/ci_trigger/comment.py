# SPDX-FileCopyrightText: 2026-present Datadog, Inc. <dev@datadoghq.com>
#
# SPDX-License-Identifier: MIT
"""The summary comment `dda test trigger` keeps on a pull request.

There is one comment per PR, found by `MARKER`. Its state is stored in the comment itself, in a hidden
HTML comment, so that every run on the same commit merges into the same summary, whoever runs it.
A run on a new commit starts a new summary and keeps a count of the jobs started on earlier commits.
"""

from __future__ import annotations

import json
import re
from dataclasses import dataclass, field

from ci_trigger.gitlab import GITLAB_URL

MARKER = "<!-- dda-test-trigger -->"
_STATE = re.compile(r"<!-- dda-test-trigger-state (?P<json>.*?) -->", re.S)
STATE_VERSION = 1
# Older commits listed in the summary
MAX_PREVIOUS_COMMITS = 5


@dataclass
class Run:
    at: str
    by: str
    actor: str
    selections: list[str]
    started: int


@dataclass
class StartedTest:
    name: str
    url: str
    selected_by: list[str]
    by: str


@dataclass
class Summary:
    commit: str
    pipeline_url: str = ""
    jobs: dict[str, StartedTest] = field(default_factory=dict)
    runs: list[Run] = field(default_factory=list)
    # [{"commit": ..., "jobs": N}], newest first
    previous: list[dict] = field(default_factory=list)

    def to_json(self) -> str:
        data = {
            "version": STATE_VERSION,
            "commit": self.commit,
            "pipeline_url": self.pipeline_url,
            "jobs": {name: vars(job) for name, job in self.jobs.items()},
            "runs": [vars(run) for run in self.runs],
            "previous": self.previous,
        }
        # `--` cannot appear inside an HTML comment
        return json.dumps(data, separators=(",", ":")).replace("--", "-\\u002d")

    @classmethod
    def from_json(cls, text: str) -> Summary:
        data = json.loads(text)
        return cls(
            commit=data["commit"],
            pipeline_url=data.get("pipeline_url", ""),
            jobs={name: StartedTest(**job) for name, job in (data.get("jobs") or {}).items()},
            runs=[Run(**run) for run in data.get("runs") or []],
            previous=list(data.get("previous") or []),
        )


def job_url(project_path: str, job_id: str) -> str:
    return f"{GITLAB_URL}/{project_path}/-/jobs/{job_id}"


def parse(body: str) -> Summary | None:
    """The summary stored in a comment body, or None when there is none (or it can't be read)."""
    match = _STATE.search(body or "")
    if not match:
        return None
    try:
        return Summary.from_json(match["json"])
    except (ValueError, KeyError, TypeError):
        return None


def merge(previous: Summary | None, *, commit: str, pipeline_url: str, run: Run, jobs: list[StartedTest]) -> Summary:
    """Add one run to the summary of `commit`; a new commit starts a new summary."""
    if previous is not None and previous.commit == commit:
        summary = previous
    else:
        summary = Summary(commit=commit)
        if previous is not None:
            summary.previous = [{"commit": previous.commit, "jobs": len(previous.jobs)}, *previous.previous]
            summary.previous = summary.previous[:MAX_PREVIOUS_COMMITS]
    summary.pipeline_url = pipeline_url or summary.pipeline_url
    for job in jobs:
        known = summary.jobs.get(job.name)
        if known is None:
            summary.jobs[job.name] = job
        else:
            known.selected_by = list(dict.fromkeys(known.selected_by + job.selected_by))
    summary.runs.append(run)
    return summary


def _cell(text: str) -> str:
    return text.replace("|", "\\|")


def render(summary: Summary, pr_number: int) -> str:
    pipeline = f"[pipeline]({summary.pipeline_url})" if summary.pipeline_url else "pipeline"
    lines = [
        MARKER,
        "### `dda test trigger`",
        "",
        f"Jobs started on the {pipeline} of `{summary.commit[:10]}`:",
        "",
        "| Job | Selected by | Started by |",
        "| --- | --- | --- |",
    ]
    for name in sorted(summary.jobs):
        job = summary.jobs[name]
        selected_by = ", ".join(f"`{_cell(s)}`" for s in job.selected_by)
        lines.append(f"| [{_cell(name)}]({job.url}) | {selected_by} | `{job.by}` |")
    lines += ["", f"<details>\n<summary>Runs ({len(summary.runs)})</summary>", ""]
    for run in summary.runs:
        selections = ", ".join(f"`{_cell(s)}`" for s in run.selections)
        lines.append(f"- {run.at}, `{run.by}` ({run.actor}): {selections}, {run.started} job(s) started")
    lines += ["", "</details>", ""]
    if summary.previous:
        earlier = ", ".join(f"`{p['commit'][:10]}` ({p['jobs']} job(s))" for p in summary.previous)
        lines += [f"Earlier commits: {earlier}.", ""]
    lines += [
        f"Start more with `dda test trigger --pr {pr_number} --job <name>` (or `--team`, `--group`);"
        " see `dda test trigger --help`.",
        f"<!-- dda-test-trigger-state {summary.to_json()} -->",
    ]
    return "\n".join(lines) + "\n"
