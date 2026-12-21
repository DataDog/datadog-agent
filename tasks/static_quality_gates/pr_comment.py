from __future__ import annotations

import os

from tasks.github_tasks import pr_commenter
from tasks.libs.ciproviders.pr_comment_layout import Link, Status, details, render
from tasks.static_quality_gates.decisions import GateEvaluationResult, GateFailureKind
from tasks.static_quality_gates.gates import GateMetricHandler, byte_to_string

FAIL_CHAR = str(Status.FAILED)
SUCCESS_CHAR = str(Status.PASSED)
WARNING_CHAR = str(Status.WARNING)

DASHBOARD_URL = "https://app.datadoghq.com/dashboard/5np-man-vak/static-quality-gates"
RUNBOOK_URL = "https://datadoghq.atlassian.net/wiki/spaces/ABLD/pages/6034456675/Static+Quality+Gates+runbooks"
EXCEPTION_URL = f"{RUNBOOK_URL}#Exception-process"

# Gates named in the result line, the others are counted
MAX_GATES_IN_RESULT = 3

# Main table header for on-disk metrics
table_header = """||Quality gate|Change|Size (prev → **curr** → max)|
|--|--|--|--|
"""

# Table header for successful checks with minimal changes
collapsed_table_header = """||Quality gate|Current Size|
|--|--|--|
"""

error_details_header = """|Quality gate|Error type|Error message|
|----|---|--------|
"""


# Threshold for considering a size change as "neutral" (not meaningful)
# Changes below this threshold are collapsed and shown with simplified display
NEUTRAL_THRESHOLD_BYTES = 2 * 1024  # 2 KiB


def get_change_metrics(
    gate_name: str, metric_handler: GateMetricHandler, metric_type: str = "disk"
) -> tuple[str, str, bool]:
    """
    Calculate change metrics for a gate.

    Args:
        gate_name: The name of the quality gate
        metric_handler: The metric handler containing gate metrics
        metric_type: Either "disk" for on-disk sizes or "wire" for on-wire/compressed sizes

    Returns:
        Tuple of (change_str, limit_bounds_str, is_neutral) for display in PR comment.
        - change_str: e.g., "neutral", "-58.7 KiB (0.29% reduction, +2.10% of buffer)",
          "+98.3 KiB (1.35% increase, -12.40% of buffer)"
          Buffer % is reported from the buffer's POV: a size increase shrinks the buffer (negative),
          a size reduction grows it (positive).
        - limit_bounds_str: e.g., "**707.163** MiB" for neutral, "707.000 → **707.163** → 707.240" for changes
        - is_neutral: True if the change is below the threshold (< 2 KiB)
    """
    gate_metrics = metric_handler.metrics.get(gate_name, {})

    # Select metric keys based on type
    current_key = f"current_on_{metric_type}_size"
    max_key = f"max_on_{metric_type}_size"
    relative_key = f"relative_on_{metric_type}_size"

    current_size = gate_metrics.get(current_key)
    max_size = gate_metrics.get(max_key)
    relative_size = gate_metrics.get(relative_key)

    # If we don't have the required metrics, return N/A
    if current_size is None or max_size is None:
        return "N/A", "N/A", False

    # Calculate baseline (ancestor size) from current - relative
    if relative_size is not None:
        baseline_size = current_size - relative_size
    else:
        baseline_size = None

    # Convert to MiB for display
    current_mib = current_size / (1024 * 1024)
    max_mib = max_size / (1024 * 1024)
    baseline_mib = baseline_size / (1024 * 1024) if baseline_size is not None else None

    # Determine if change is neutral (below threshold)
    is_neutral = relative_size is not None and abs(relative_size) < NEUTRAL_THRESHOLD_BYTES

    # Build limit bounds string based on whether change is neutral
    if is_neutral:
        # For neutral changes, show the current size (bolded) → limit
        limit_bounds_str = f"**{current_mib:.3f}** MiB → {max_mib:.3f}"
    elif baseline_mib is not None:
        # For meaningful changes, show: baseline → current (bold) → limit
        limit_bounds_str = f"{baseline_mib:.3f} → **{current_mib:.3f}** → {max_mib:.3f}"
    else:
        limit_bounds_str = f"N/A → **{current_mib:.3f}** → {max_mib:.3f}"

    # Buffer = headroom between baseline and max. Change reported from buffer's POV:
    # size increase shrinks buffer (negative), size reduction grows buffer (positive).
    buffer_size = max_size - baseline_size if baseline_size is not None else None
    if buffer_size is not None and buffer_size > 0 and relative_size is not None:
        buffer_pct = -(relative_size / buffer_size) * 100
        buffer_str = f"{buffer_pct:+.2f}% of buffer"
    else:
        buffer_str = None

    # Build change string with delta and percentage
    if baseline_size is None or relative_size is None:
        change_str = "N/A"
    elif is_neutral:
        change_str = "neutral"
    else:
        # Format the delta in human-readable units
        delta_str = byte_to_string(relative_size)

        if baseline_size > 0:
            # Calculate percentage change relative to baseline
            pct_change = abs(relative_size / baseline_size) * 100

            if relative_size > 0:
                change_str = f"+{delta_str} ({pct_change:.2f}% increase)"
            else:
                change_str = f"{delta_str} ({pct_change:.2f}% reduction)"
        else:
            # Baseline is 0, can't calculate percentage
            if relative_size > 0:
                change_str = f"+{delta_str} (new)"
            else:
                change_str = f"{delta_str} (reduction)"

        if buffer_str is not None:
            change_str = f"{change_str[:-1]}, {buffer_str})"

    return change_str, limit_bounds_str, is_neutral


def _plural(count: int, noun: str) -> str:
    return f"{count} {noun}{'' if count == 1 else 's'}"


def _gate_list(gates: list[str]) -> str:
    """
    Returns the names of gates for the result line, the first MAX_GATES_IN_RESULT ones then their count.
    """
    shown = ", ".join(gates[:MAX_GATES_IN_RESULT])
    if len(gates) > MAX_GATES_IN_RESULT:
        shown += f" and {len(gates) - MAX_GATES_IN_RESULT} more"
    return shown


def _largest_change(evaluation: GateEvaluationResult, metric_handler: GateMetricHandler) -> str:
    """
    Returns the gate whose on-disk size changed the most and its change, e.g. "agent_deb_amd64 +44.09 KiB", or an
    empty string if no change is known or all are below the neutral threshold.
    """
    changes = [
        (gate.name.replace("static_quality_gate_", ""), relative)
        for gate in evaluation.verdicts
        if (relative := metric_handler.metrics.get(gate.name, {}).get("relative_on_disk_size")) is not None
    ]
    if not changes:
        return ""
    name, relative = max(changes, key=lambda change: abs(change[1]))
    if abs(relative) < NEUTRAL_THRESHOLD_BYTES:
        return ""
    return f"{name} {'+' if relative > 0 else ''}{byte_to_string(relative)}"


def display_pr_comment(
    ctx,
    evaluation: GateEvaluationResult,
    metric_handler: GateMetricHandler,
    ancestor: str,
    pr,
):
    """
    Display a comment on a PR with results from our static quality gates checks, in the layout of
    tasks.libs.ciproviders.pr_comment_layout: the result, failing gates first, and links, with the tables collapsed.
    :param ctx: Invoke task context
    :param evaluation: Result of gate evaluation (verdicts, blocking failures, exception info)
    :param metric_handler: Precise metrics of each quality gate
    :param ancestor: Ancestor used for relative size comparaison
    :return:
    """
    title = "Static quality checks"
    job_url = os.environ.get("CI_JOB_URL", "")

    # Table rows
    rows_error = ""
    rows_error_details = ""
    rows_info = ""
    rows_info_collapsed = ""

    blocking_gates = []
    non_blocking_gates = []
    significant_success_count = 0
    collapsed_success_count = 0
    has_na_change = False

    # Sort gates by error_types to group failures first
    for gate in sorted(evaluation.verdicts, key=lambda x: x.failure is None):
        gate_name = gate.name.replace("static_quality_gate_", "")
        gate_metrics = metric_handler.metrics.get(gate.name, {})

        # Get change metrics for on-disk (delta with percentage and limit bounds)
        change_str, limit_bounds, is_neutral = get_change_metrics(gate.name, metric_handler, metric_type="disk")
        if change_str == "N/A":
            has_na_change = True

        if gate.failure is None:
            if is_neutral:
                # Neutral changes go to their own section (just show current size)
                current_disk = gate_metrics.get("current_on_disk_size")
                if current_disk is not None:
                    current_mib = current_disk / (1024 * 1024)
                    current_size_str = f"**{current_mib:.3f}** MiB"
                else:
                    current_size_str = "N/A"
                rows_info_collapsed += f"|{SUCCESS_CHAR}|{gate_name}|{current_size_str}|\n"
                collapsed_success_count += 1
            else:
                rows_info += f"|{SUCCESS_CHAR}|{gate_name}|{change_str}|{limit_bounds}|\n"
                significant_success_count += 1
        else:
            # Check if this is a blocking or non-blocking failure
            status_char = FAIL_CHAR if gate.blocking else WARNING_CHAR

            if gate.failure == GateFailureKind.PerPRThresholdExceeded:
                rows_error += f"|{status_char}|{gate_name} (per-PR threshold)|{change_str}|{limit_bounds}|\n"
            elif gate.failure == GateFailureKind.PerPRWireThresholdExceeded:
                wire_change_str, _, _ = get_change_metrics(gate.name, metric_handler, metric_type="wire")
                rows_error += f"|{status_char}|{gate_name} (per-PR wire threshold)|{wire_change_str}| N/A |\n"
            else:
                rows_error += f"|{status_char}|{gate_name} (on disk)|{change_str}|{limit_bounds}|\n"

            error_message = (gate.message or "").replace('\n', '<br>')
            note_suffix = f" ({gate.blocking_note})" if gate.blocking_note else ""
            rows_error_details += f"|{gate_name}|{gate.failure}{note_suffix}|{error_message}|\n"

            if gate.blocking:
                blocking_gates.append(gate_name)
            else:
                non_blocking_gates.append(gate_name)

    failing_count = len(blocking_gates) + len(non_blocking_gates)
    notes = []
    if blocking_gates:
        status, result = Status.FAILED, "Failed"
        description = (
            f"{_plural(len(blocking_gates), 'gate')} failing, which blocks the merge: {_gate_list(blocking_gates)}."
        )
        if non_blocking_gates:
            description += f" {_plural(len(non_blocking_gates), 'other gate')} failing without blocking."
        notes.append("Fix the size or request an exception.")
    elif non_blocking_gates:
        status, result = Status.WARNING, "Passed with warnings"
        description = f"{_plural(len(non_blocking_gates), 'gate')} failing without blocking the merge: {_gate_list(non_blocking_gates)}."
    else:
        status, result = Status.PASSED, "Passed"
        within = "within its limit" if len(evaluation.verdicts) == 1 else "within their limits"
        description = f"{_plural(len(evaluation.verdicts), 'gate')} {within}"
        largest = _largest_change(evaluation, metric_handler)
        description += f"; largest change: {largest}." if largest else "."

    if evaluation.exception_note:
        notes.append(f"{WARNING_CHAR} {evaluation.exception_note.strip()}")
    # Some deltas are N/A when the ancestor metrics aren't available yet, due to a race condition
    if has_na_change and job_url:
        notes.append(
            f"{WARNING_CHAR} Some size changes are N/A because the ancestor metrics aren't available yet: retry the job."
        )

    links = [
        Link("Job", job_url),
        Link("Dashboard", DASHBOARD_URL),
        Link(f"Ancestor {ancestor[:8]}", f"https://github.com/DataDog/datadog-agent/commit/{ancestor}"),
    ]
    if blocking_gates:
        links += [Link("Runbook", RUNBOOK_URL), Link("Request an exception", EXCEPTION_URL)]

    sections = []
    if failing_count:
        sections.append(details(_plural(failing_count, "failing gate"), table_header + rows_error))
        sections.append(details("Gate failure full details", error_details_header + rows_error_details))
    if significant_success_count:
        sections.append(details(_plural(significant_success_count, "successful check"), table_header + rows_info))
    if collapsed_success_count:
        sections.append(
            details(
                f"{_plural(collapsed_success_count, 'successful check')} with minimal change (&lt; 2 KiB)",
                collapsed_table_header + rows_info_collapsed,
            )
        )

    body = render(status, result, description, links=links, sections=sections, note="\n".join(notes))
    pr_commenter(ctx, title=title, body=body, pr=pr)
