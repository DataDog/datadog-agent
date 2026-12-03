"""
Layout of the PR comments posted by CI jobs, e.g. through `tasks.github_tasks.pr_commenter`, which adds the `## <title>`
heading identifying the comment.

The comments of the static quality gates, of the Regression Detector and of benchmarkeks are moving to it, to look
alike and stay compact: until they do, each still builds its own layout. In this layout, the visible part is only:

- a result line: the symbol of a `Status`, the result in bold, then a one-line description,
- an optional note line, e.g. what to do about a failure,
- a links line: the job first, then e.g. dashboards,

and everything else goes in collapsed `<details>` blocks, never open by default, whose summary tells what they hold.

The Regression Detector renders its comment with a Jinja template (test/regression/report_template.md.j2), which can't
import this module: once it follows this layout, keep it in sync when changing the layout or the symbols.
"""

from __future__ import annotations

from collections.abc import Iterable
from dataclasses import dataclass
from enum import Enum


class Status(Enum):
    """
    The symbols of the results, used in the result line and the rows of the tables of the comments.
    """

    # Passed, no regression, or an improvement in a table row
    PASSED = "\N{WHITE HEAVY CHECK MARK}"
    # Failed, blocking, or a regression
    FAILED = "\N{CROSS MARK}"
    # A non-blocking failure, an incomplete comparison, or the tool itself failed
    WARNING = "\N{WARNING SIGN}\N{VARIATION SELECTOR-16}"
    # No significant change, or not evaluated
    NEUTRAL = "\N{HEAVY MINUS SIGN}"
    # Pending or running
    PENDING = "\N{HOURGLASS WITH FLOWING SAND}"

    def __str__(self) -> str:
        return self.value


@dataclass(frozen=True)
class Link:
    """
    A link of the links line. A link without URL, e.g. read from a missing environment variable, isn't shown.
    """

    text: str
    url: str | None


def links_line(links: Iterable[Link]) -> str:
    """
    Returns the links line, the links with a URL separated by middle dots, or an empty string if none has a URL.
    """
    return " \N{MIDDLE DOT} ".join(f"[{link.text}]({link.url})" for link in links if link.url)


def details(summary: str, body: str) -> str:
    """
    Returns a collapsed section, never open by default, showing summary, in HTML. The blank lines around body let
    GitHub render it as Markdown.
    """
    return f"<details>\n<summary>{summary}</summary>\n\n{body.strip()}\n\n</details>\n"


def render(
    status: Status,
    result: str,
    description: str = "",
    links: Iterable[Link] = (),
    sections: Iterable[str] = (),
    note: str = "",
) -> str:
    """
    Returns the body of a PR comment, without its heading: the result line, the note line if any, the links line if
    any link has a URL, then the sections, e.g. made by `details`, after a blank line.
    """
    result_line = f"{status} **{result}**"
    if description:
        result_line += f": {description}"
    visible = [result_line, note.strip(), links_line(links)]
    body = "\n".join(line for line in visible if line) + "\n"
    sections = [section for section in sections if section]
    if sections:
        body += "\n" + "".join(section if section.endswith("\n") else section + "\n" for section in sections)
    return body
