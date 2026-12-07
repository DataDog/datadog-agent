#!/usr/bin/env python3
# /// script
# requires-python = ">=3.12"
# dependencies = ["cmarkgfm==2024.11.20"]
# ///
"""Test report rendering and generate a base/head comparison gallery."""

from __future__ import annotations

import argparse
import difflib
import html
import json
import os
import subprocess
import sys
import tempfile
import xml.etree.ElementTree as ET
from html.parser import HTMLParser
from pathlib import Path

ROOT = Path(__file__).resolve().parents[3]
SOURCES = ("test/regression/smp_ci.py", "test/regression/report_template.md.j2")


def git(*args):
    return subprocess.run(["git", *args], cwd=ROOT, check=True, capture_output=True, text=True).stdout


class Structure(HTMLParser):
    def __init__(self):
        super().__init__()
        self.details = 0
        self.errors = []

    def handle_starttag(self, tag, attrs):  # noqa: V105 - HTMLParser callback
        if tag == "details":
            self.details += 1

    def handle_endtag(self, tag):  # noqa: V105 - HTMLParser callback
        if tag == "details":
            self.details -= 1
            if self.details < 0:
                self.errors.append("A details block closes before it opens.")


def validate(markdown, rendered, case, directory):
    errors = []
    decision = json.loads((directory / "decision.json").read_text())
    if decision != case.decision:
        errors.append(f"Expected decision {case.decision}, received {decision}.")
    failed = (directory / "smp-failed-flag").exists()
    if failed != (case.decision["job"] == "failed"):
        errors.append("The failure marker does not match the expected job decision.")
    payload = json.loads((directory / "pr_report_comment.json").read_text())
    if payload.get("message") != markdown or payload.get("header") != "Regression Detector":
        errors.append("The PR comment payload does not match the Markdown report.")
    first_line = markdown.splitlines()[0] if markdown else ""
    verdict = "Passed" if case.decision["job"] == "passed" else "Failed"
    if verdict not in first_line:
        errors.append(f"The first line does not contain the expected verdict: {verdict}.")
    for value in (*case.contains, *(exp["name"] for exp in case.report["experiments"])):
        if value not in markdown:
            errors.append(f"The report omits {value!r}.")
    for line in markdown.splitlines():
        if "<details" in line and not line.lstrip().startswith("<details"):
            errors.append("A details block starts inside another Markdown block.")
        if "</details>" in line and line.strip() != "</details>":
            errors.append("A details block does not close on a separate line.")
    structure = Structure()
    structure.feed(rendered)
    errors.extend(structure.errors)
    if structure.details:
        errors.append("The report has unbalanced details blocks.")
    if len(markdown) > 65000:
        errors.append("The report exceeds the GitHub comment size limit.")
    return errors


def render(smp, sources, case, report_path, directory):
    from cmarkgfm import github_flavored_markdown_to_html
    from cmarkgfm.cmark import Options

    directory.mkdir(parents=True, exist_ok=True)
    for name in ("report.md", "report.html", "decision.json", "pr_report_comment.json", "smp-failed-flag"):
        (directory / name).unlink(missing_ok=True)
    command = [
        sys.executable,
        str(sources / "smp_ci.py"),
        "--smp",
        str(smp),
        "--template",
        str(sources / "report_template.md.j2"),
        "--report",
        str(report_path),
        "--commit",
        "b" * 40,
        "--output-report-md",
        str(directory / "report.md"),
        "--output-decision",
        str(directory / "decision.json"),
        "--output-pr-comment",
        str(directory / "pr_report_comment.json"),
        "--output-failure-mark",
        str(directory / "smp-failed-flag"),
    ]
    env = {**os.environ, "CI_JOB_URL": "https://example.invalid/jobs/report-preview"}
    result = subprocess.run(command, env=env, capture_output=True, text=True, timeout=60, check=False)
    (directory / "renderer.log").write_text(result.stdout + result.stderr, encoding="utf-8")
    if result.returncode:
        return "", "", [f"Renderer exited {result.returncode}: {result.stderr}"]
    markdown = (directory / "report.md").read_text(encoding="utf-8")
    rendered = github_flavored_markdown_to_html(
        markdown, options=Options.CMARK_OPT_UNSAFE | Options.CMARK_OPT_HARDBREAKS
    )
    (directory / "report.html").write_text(rendered, encoding="utf-8")
    return markdown, rendered, validate(markdown, rendered, case, directory)


STYLE = """
body{font:14px/1.5 -apple-system,BlinkMacSystemFont,'Segoe UI',sans-serif;color:#1f2328;background:#fff;margin:0;padding:20px}
a{color:#0969da} table{border-collapse:collapse;display:block;overflow-x:auto;max-width:100%}
th,td{border:1px solid #d0d7de;padding:6px 12px} tr:nth-child(even){background:#f6f8fa}
summary{cursor:pointer} details{margin:14px 0} code{background:#eff1f3;padding:2px 4px;border-radius:4px}
pre{white-space:pre-wrap;overflow-wrap:anywhere} .panes{display:grid;grid-template-columns:1fr 1fr;gap:16px}
iframe{width:100%;height:600px;border:1px solid #d0d7de;border-radius:6px;box-sizing:border-box}
section{margin:32px 0} .error{color:#a40e26} nav a{margin-right:16px}
.diff{font-family:monospace;font-size:12px}.diff_header{background:#eff1f3}
.diff_add{background:#dafbe1;color:#116329}.diff_sub{background:#ffebe9;color:#82071e}
.diff_chg{background:#fff8c5;color:#633c01}.diff_next{background:#eff1f3}
@media(max-width:900px){.panes{grid-template-columns:1fr}} input{padding:8px;width:340px;max-width:90%}
"""


class ReportLines(HTMLParser):
    def __init__(self):
        super().__init__()
        self.collapsed = []
        self.summary_visible = False
        self.visible_lines = set()

    def handle_starttag(self, tag, attrs):  # noqa: V105 - HTMLParser callback
        if tag == "details":
            self.collapsed.append("open" not in dict(attrs))
        elif tag == "summary":
            self.summary_visible = not any(self.collapsed[:-1])
        elif tag in {"img", "hr"} and not any(self.collapsed):
            self.visible_lines.add(self.getpos()[0])

    def handle_endtag(self, tag):  # noqa: V105 - HTMLParser callback
        if tag == "details" and self.collapsed:
            self.collapsed.pop()
        elif tag == "summary":
            self.summary_visible = False

    def handle_data(self, data):  # noqa: V105 - HTMLParser callback
        if not any(self.collapsed) or self.summary_visible:
            for offset, line in enumerate(data.splitlines()):
                if line.strip():
                    self.visible_lines.add(self.getpos()[0] + offset)


def line_counts(markdown):
    """Count Markdown lines and estimate visible content lines."""
    report = ReportLines()
    report.feed(markdown)
    report.close()
    return f"{len(markdown.splitlines())} total / ~{len(report.visible_lines)} visible lines"


def pane(rendered, errors):
    if errors:
        rendered = "<pre>" + html.escape("\n".join(errors)) + "</pre>" + rendered
    document = f'<!doctype html><meta charset="utf-8"><style>{STYLE}</style>{rendered}'
    return (
        f'<iframe sandbox title="Report preview" loading="lazy" srcdoc="{html.escape(document, quote=True)}"></iframe>'
    )


def gallery(output, rows, base, head, version):
    def case_order(row):
        _, before, after = row
        if before[2] or after[2]:
            return 0
        return 1 if before[0] != after[0] else 2

    sections = []
    links = []
    ordered = sorted(rows, key=case_order)
    for case, before, after in ordered:
        old_md, old_html, old_errors = before
        new_md, new_html, new_errors = after
        links.append(f'<a href="#{case.name}">{case.name}</a>')
        changed = old_md != new_md
        diff = (
            difflib.HtmlDiff(wrapcolumn=80).make_table(
                old_md.splitlines(), new_md.splitlines(), fromdesc="Base", todesc="Head", context=True, numlines=3
            )
            if changed
            else "<p>No changes.</p>"
        )
        status = "FAIL" if new_errors else "PASS"
        if old_errors:
            status += " (base has validation errors)"
        sections.append(
            f'<section id="{case.name}"><h2>{case.name} · {status} · {"Changed" if changed else "Unchanged"}</h2>'
            f'<p>{html.escape(case.description)}</p>'
            f'<p>Expected CI: {case.decision["job"]}. Base: {line_counts(old_md)}. Head: {line_counts(new_md)}.</p>'
            f'<div class="panes"><div><h3>Base</h3>{pane(old_html, old_errors)}</div>'
            f'<div><h3>Head</h3>{pane(new_html, new_errors)}</div></div>'
            f'<details><summary>Markdown diff</summary>{diff}</details>'
            '</section>'
        )
    document = (
        f'<!doctype html><html lang="en"><meta charset="utf-8"><meta name="viewport" content="width=device-width">'
        f'<title>SMP report previews</title><style>{STYLE}</style><h1>SMP report previews</h1>'
        f'<p>{len(rows)} synthetic outcomes. Real SMP renderer: {html.escape(version)}.</p>'
        f'<p>Base: <code>{html.escape(base)}</code><br>Head: <code>{html.escape(head)}</code></p>'
        '<p>Each side uses its own CI wrapper and template with identical synthetic inputs. '
        'GitHub Flavored Markdown uses cmark-gfm. GitHub styling and post-processing can differ.</p>'
        '<p>Cases with validation errors appear first, then changed cases, then unchanged cases. '
        'Visible lines estimate nonblank content outside collapsed sections. Their summaries remain visible.</p>'
        '<label>Filter cases <input id="filter" type="search" placeholder="For example: regression"></label>'
        f'<nav>{" ".join(links)}</nav>{"".join(sections)}'
        '<script>document.getElementById("filter").addEventListener("input",event=>{'
        'for(const section of document.querySelectorAll("section"))'
        'section.hidden=!section.textContent.toLowerCase().includes(event.target.value.toLowerCase())})</script></html>'
    )
    (output / "index.html").write_text(document, encoding="utf-8")


def write_comment(output, rows, failures, job_url, base, head):
    changed = sum(before[0] != after[0] for _, before, after in rows)
    status = f"❌ {failures} render checks failed" if failures else "✅ All reports rendered"
    body = f"{status} · {len(rows)} synthetic reports · {changed} changed.\n"
    if job_url:
        body += (
            f"\n[Download report preview (.html)]({job_url}/artifacts/raw/outputs/report-preview/index.html?inline=false)"
            f" · [CI job]({job_url})\n"
        )
    body += (
        "\nOpen the downloaded `index.html` in your browser. It includes every before/after report and Markdown diff.\n"
    )
    body += f"\n<sub>Base `{base[:12]}` · Head `{head[:12]}` · artifacts expire after two weeks.</sub>\n"
    (output / "comment.md").write_text(body, encoding="utf-8")


def main():
    from smp_report_preview_cases import cases

    parser = argparse.ArgumentParser(description=__doc__)
    parser.add_argument("--smp", type=Path, required=True)
    parser.add_argument("--base-ref", required=True, help="Compare with the merge base of this Git ref and HEAD.")
    parser.add_argument("--output", type=Path, default=Path("outputs/report-preview"))
    args = parser.parse_args()
    smp = args.smp.resolve()
    output = args.output.resolve()
    output.mkdir(parents=True, exist_ok=True)
    base = git("merge-base", "HEAD", args.base_ref).strip()
    head = git("rev-parse", "HEAD").strip()
    if git("status", "--porcelain", "--", *SOURCES):
        head += " (working tree)"
    version = subprocess.run([str(smp), "--version"], capture_output=True, text=True, check=True).stdout.strip()
    suite = ET.Element("testsuite", name="smp-report-preview")
    rows = []
    manifest = {"base": base, "head": head, "smp": version, "cases": []}
    with tempfile.TemporaryDirectory(prefix="smp-report-preview-") as temporary:
        sources = {side: Path(temporary) / side for side in ("base", "head")}
        for side, directory in sources.items():
            directory.mkdir()
            for source in SOURCES:
                content = git("show", f"{base}:{source}") if side == "base" else (ROOT / source).read_text()
                (directory / Path(source).name).write_text(content, encoding="utf-8")
        for case in cases():
            directory = output / case.name
            directory.mkdir(exist_ok=True)
            report_path = directory / "report.v1.json"
            report_path.write_text(json.dumps(case.report, indent=2) + "\n", encoding="utf-8")
            results = []
            for side in ("base", "head"):
                try:
                    result = render(smp, sources[side], case, report_path, directory / side)
                except (OSError, ValueError, subprocess.TimeoutExpired) as error:
                    result = ("", "", [str(error)])
                results.append(result)
                test = ET.SubElement(suite, "testcase", classname=f"smp.report.{side}", name=case.name)
                if result[2]:
                    tag = "failure" if side == "head" else "skipped"
                    ET.SubElement(test, tag, message="Report validation failed").text = "\n".join(result[2])
                print(f'{side}/{case.name}: {"FAIL: " + "; ".join(result[2]) if result[2] else "PASS"}')
            rows.append((case, *results))
            manifest["cases"].append(
                {
                    "name": case.name,
                    "expected_decision": case.decision,
                    "base_errors": results[0][2],
                    "head_errors": results[1][2],
                }
            )
    failures = len(suite.findall("testcase/failure"))
    suite.set("tests", str(len(suite)))
    suite.set("failures", str(failures))
    suite.set("skipped", str(len(suite.findall("testcase/skipped"))))
    ET.ElementTree(suite).write(output / "junit.xml", encoding="utf-8", xml_declaration=True)
    (output / "manifest.json").write_text(json.dumps(manifest, indent=2) + "\n", encoding="utf-8")
    gallery(output, rows, base, head, version)
    write_comment(output, rows, failures, os.environ.get("CI_JOB_URL"), base, head)
    print(f"{len(suite)} render checks, {failures} failures. Gallery: {output / 'index.html'}")
    return int(bool(failures))


if __name__ == "__main__":
    sys.exit(main())
