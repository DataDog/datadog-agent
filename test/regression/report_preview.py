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
import re
import subprocess
import sys
import tempfile
import xml.etree.ElementTree as ET
from html.parser import HTMLParser
from pathlib import Path

from cmarkgfm import github_flavored_markdown_to_html
from cmarkgfm.cmark import Options
from report_preview_cases import cases
from report_preview_checks import write_comment

ROOT = Path(__file__).resolve().parents[2]
SOURCES = ("test/regression/smp_ci.py", "test/regression/report_template.md.j2")


def git(*args):
    return subprocess.run(["git", *args], cwd=ROOT, check=True, capture_output=True, text=True).stdout


class Structure(HTMLParser):
    def __init__(self):
        super().__init__()
        self.details = 0
        self.tables = 0
        self.errors = []

    def handle_starttag(self, tag, attrs):
        if tag == "details":
            self.details += 1
        elif tag == "table":
            self.tables += 1

    def handle_endtag(self, tag):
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
    expected_tables = len(re.findall(r"^\|[ :|\-]+\|\s*$", markdown, re.MULTILINE))
    if structure.tables != expected_tables:
        errors.append(f"Markdown contains {expected_tables} tables, but HTML contains {structure.tables}.")
    if len(markdown) > 65000:
        errors.append("The report exceeds the GitHub comment size limit.")
    return errors


def render(smp, sources, case, report_path, directory):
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
@media(max-width:900px){.panes{grid-template-columns:1fr}} input{padding:8px;width:340px;max-width:90%}
"""


def pane(rendered, errors):
    if errors:
        rendered = "<pre>" + html.escape("\n".join(errors)) + "</pre>" + rendered
    document = f'<!doctype html><meta charset="utf-8"><style>{STYLE}</style>{rendered}'
    return (
        f'<iframe sandbox title="Report preview" loading="lazy" srcdoc="{html.escape(document, quote=True)}"></iframe>'
    )


def gallery(output, rows, base, head, version):
    sections = []
    links = []
    for case, before, after in rows:
        old_md, old_html, old_errors = before
        new_md, new_html, new_errors = after
        links.append(f'<a href="#{case.name}">{case.name}</a>')
        diff = "".join(
            difflib.unified_diff(old_md.splitlines(True), new_md.splitlines(True), fromfile="base", tofile="head")
        )
        status = "FAIL" if new_errors else "PASS"
        if old_errors:
            status += " (base has validation errors)"
        sections.append(
            f'<section id="{case.name}"><h2>{case.name} · {status}</h2><p>{html.escape(case.description)}</p>'
            f'<p>Expected CI: {case.decision["job"]}. Base: {len(old_md)} characters. Head: {len(new_md)} characters.</p>'
            f'<div class="panes"><div><h3>Base</h3>{pane(old_html, old_errors)}</div>'
            f'<div><h3>Head</h3>{pane(new_html, new_errors)}</div></div>'
            f'<details><summary>Markdown diff</summary><pre>{html.escape(diff or "No changes.")}</pre></details>'
            f'<p><a href="{case.name}/report.v1.json">Synthetic input</a> · '
            f'<a href="{case.name}/base/report.md">Base Markdown</a> · '
            f'<a href="{case.name}/head/report.md">Head Markdown</a></p></section>'
        )
    document = (
        f'<!doctype html><html lang="en"><meta charset="utf-8"><meta name="viewport" content="width=device-width">'
        f'<title>SMP report previews</title><style>{STYLE}</style><h1>SMP report previews</h1>'
        f'<p>{len(rows)} synthetic outcomes. Real SMP renderer: {html.escape(version)}.</p>'
        f'<p>Base: <code>{html.escape(base)}</code><br>Head: <code>{html.escape(head)}</code></p>'
        '<p>Each side uses its own CI wrapper and template with identical synthetic inputs. '
        'GitHub Flavored Markdown uses cmark-gfm. GitHub styling and post-processing can differ.</p>'
        '<label>Filter cases <input id="filter" type="search" placeholder="For example: regression"></label>'
        f'<nav>{" ".join(links)}</nav>{"".join(sections)}'
        '<script>document.getElementById("filter").addEventListener("input",event=>{'
        'for(const section of document.querySelectorAll("section"))'
        'section.hidden=!section.textContent.toLowerCase().includes(event.target.value.toLowerCase())})</script></html>'
    )
    (output / "index.html").write_text(document, encoding="utf-8")


def check_payload(case, before, after, head, job_url):
    errors = "\n".join(after[2])
    summary = f"{case.description}\n\n### After\n\n" + (after[0] or "The report did not render.")
    if errors:
        summary = f"{case.description}\n\n```text\n{errors}\n```\n\n### After\n\n{after[0]}"
    text = "### Before\n\n" + (before[0] or "The base report did not render.")
    if len(summary) > 65535 or len(text) > 65535:
        raise ValueError(f"{case.name}: rendered case exceeds the GitHub Checks field limit.")
    payload = {
        "name": f"SMP report preview / {case.name}",
        "head_sha": head.split()[0],
        "status": "completed",
        "conclusion": "failure" if after[2] else "success",
        "output": {"title": case.name, "summary": summary, "text": text},
    }
    if job_url:
        payload["details_url"] = job_url
    return payload


def main():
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
    manifest = {"base": base, "head": head, "smp": version, "job_url": os.environ.get("CI_JOB_URL"), "cases": []}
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
                    "changed": results[0][0] != results[1][0],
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
    checks = [check_payload(case, before, after, head, manifest["job_url"]) for case, before, after in rows]
    (output / "checks.json").write_text(json.dumps(checks, indent=2) + "\n", encoding="utf-8")
    gallery(output, rows, base, head, version)
    write_comment(output, manifest)
    print(f"{len(suite)} render checks, {failures} failures. Gallery: {output / 'index.html'}")
    return int(bool(failures))


if __name__ == "__main__":
    sys.exit(main())
