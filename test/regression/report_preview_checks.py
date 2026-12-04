"""Publish rendered synthetic reports to GitHub Checks."""

import argparse
import json
import os
from pathlib import Path
from urllib.error import HTTPError
from urllib.request import Request, urlopen


def write_comment(output, manifest, checks_url=None):
    cases = manifest["cases"]
    failures = sum(bool(case["head_errors"]) for case in cases)
    changed = sum(case["changed"] for case in cases)
    status = f"❌ {failures} preview checks failed" if failures else "✅ All reports rendered"
    body = f"{status} · {len(cases)} synthetic reports · {changed} changed.\n"
    links = []
    if checks_url:
        links.append(f"[View rendered cases on GitHub]({checks_url})")
    if job_url := manifest.get("job_url"):
        links.extend(
            [
                f"[HTML comparison]({job_url}/artifacts/file/outputs/report-preview/index.html)",
                f"[CI job]({job_url})",
            ]
        )
    if links:
        body += "\n" + " · ".join(links) + "\n"
    body += f"\n<sub>Base `{manifest['base'][:12]}` · Head `{manifest['head'][:12]}`.</sub>\n"
    (output / "comment.md").write_text(body, encoding="utf-8")


def publish(output, repository, token, post=None):
    if not token:
        raise ValueError("GITHUB_TOKEN must grant checks: write and pull_requests: write.")
    manifest = json.loads((output / "manifest.json").read_text(encoding="utf-8"))
    checks = json.loads((output / "checks.json").read_text(encoding="utf-8"))
    first_url = None
    for check in checks:
        request = Request(
            f"https://api.github.com/repos/{repository}/check-runs",
            data=json.dumps(check).encode("utf-8"),
            headers={
                "Authorization": f"Bearer {token}",
                "Accept": "application/vnd.github+json",
                "Content-Type": "application/json",
                "X-GitHub-Api-Version": "2022-11-28",
            },
            method="POST",
        )
        with (post or urlopen)(request, timeout=30) as response:
            result = json.load(response)
        first_url = first_url or result["html_url"]
    if not first_url:
        raise ValueError("No report cases are available to publish.")
    write_comment(output, manifest, first_url)
    return first_url


def main():
    parser = argparse.ArgumentParser(description=__doc__)
    parser.add_argument("--output", type=Path, default=Path("outputs/report-preview"))
    parser.add_argument("--repository", default="DataDog/datadog-agent")
    args = parser.parse_args()
    try:
        url = publish(args.output, args.repository, os.environ.get("GITHUB_TOKEN"))
    except HTTPError as error:
        parser.exit(
            1, f"GitHub Checks returned HTTP {error.code}. Verify the SMP preview token policy and permissions.\n"
        )
    print(f"Rendered cases: {url}")


if __name__ == "__main__":
    main()
