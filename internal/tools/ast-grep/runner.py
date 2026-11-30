"""Run the pinned ast-grep scanner on a Bazel test target's source files."""

import argparse
import json
import shutil
import subprocess
import sys
import tempfile
from collections import defaultdict
from pathlib import Path

_SLEEP_RULE = "no-test-time-sleep"
_ALLOWLIST = "internal/tools/ast-grep/allowlists/no_test_time_sleep.bzl"


def _ceilings(entries, sources):
    ceilings = {}
    for entry in entries:
        source, _, count = entry.rpartition("=")
        if source not in sources or source in ceilings or not count.isascii() or not count.isdecimal():
            raise ValueError(f"invalid or duplicate --ceiling {entry!r}; expected a scanned source path=N")
        ceilings[source] = int(count)
    return ceilings


def _scan(args):
    for source in args.sources:
        # ast-grep may silently skip an unreadable file. Opening it first also
        # lets us pass the declared path through without resolving its symlink.
        with Path(source).open("rb"):
            pass

    with tempfile.TemporaryDirectory(prefix="ast-grep-") as tmp:
        config = Path(tmp) / args.config.name
        rules = config.parent / "rules"
        rules.mkdir()
        # The pinned scanner skips symlinked rule files, such as Bazel inputs.
        shutil.copyfile(args.config, config)
        for rule in args.rule:
            shutil.copyfile(rule, rules / rule.name)
        proc = subprocess.run(
            [str(args.ast_grep), "scan", "--config", str(config), "--json=stream", "--", *args.sources],
            capture_output=True,
            encoding="utf-8",
            check=False,
        )

    findings = [json.loads(line) for line in proc.stdout.splitlines() if line.strip()]
    # Exit 1 is also used when the scanner reports ordinary rule violations.
    if proc.returncode != 0 and not (proc.returncode == 1 and findings):
        raise ValueError(f"ast-grep scan failed (exit {proc.returncode}): {proc.stderr.strip()}")
    return findings


def _validate(args):
    sources = set(args.sources)
    ceilings = _ceilings(args.ceiling, sources)
    sleeps = defaultdict(list)
    errors = []
    for finding in _scan(args):
        source = Path(finding["file"]).as_posix()
        if source not in sources:
            raise ValueError(f"ast-grep reported a finding outside the declared sources: {source}")
        rule = finding["ruleId"]
        line = finding["range"]["start"]["line"] + 1
        diagnostic = f"{source}:{line}: [{rule}] {finding['message']}"
        if rule == _SLEEP_RULE:
            sleeps[source].append(diagnostic)
        else:
            errors.append(diagnostic)

    for source in sorted(sleeps.keys() | ceilings.keys()):
        diagnostics = sleeps.get(source, [])
        actual, ceiling = len(diagnostics), ceilings.get(source, 0)
        summary = f"{source}: [{_SLEEP_RULE}] actual {actual}, ceiling {ceiling}"
        if actual > ceiling:
            errors.extend([summary, *sorted(diagnostics)])
        elif actual < ceiling:
            errors.append(f"{summary}; lower or remove the entry in {_ALLOWLIST}")

    if errors:
        raise ValueError("\n".join(errors))


def main():
    parser = argparse.ArgumentParser(description=__doc__)
    parser.add_argument("--ast-grep", required=True, type=Path)
    parser.add_argument("--config", required=True, type=Path)
    parser.add_argument("--rule", required=True, type=Path, action="append")
    parser.add_argument("--stamp", required=True, type=Path)
    parser.add_argument("--ceiling", action="append", default=[], metavar="SOURCE=N")
    parser.add_argument("sources", nargs="+")
    args = parser.parse_args()
    try:
        _validate(args)
        args.stamp.write_text("OK\n", encoding="utf-8")
    except (OSError, KeyError, TypeError, ValueError) as err:
        print(f"ast-grep validation: {err}", file=sys.stderr)
        return 1
    return 0


if __name__ == "__main__":
    sys.exit(main())
