"""Hermetic ast-grep runner and tree-only per-file allowlist baseline."""

from __future__ import annotations

import json
import subprocess
from collections import defaultdict
from dataclasses import dataclass
from pathlib import Path

AST_GREP_DIR = Path("internal/tools/ast-grep")
AST_GREP_CONFIG = AST_GREP_DIR / "sgconfig.yml"
AST_GREP_ALLOWLIST_DIR = AST_GREP_DIR / "allowlists"
AST_GREP_MULTITOOL_CWD_TARGET = "@multitool//tools/ast-grep:cwd"


class AstGrepError(RuntimeError):
    """Raised when ast-grep cannot run or its inputs/output are unreadable."""


@dataclass(frozen=True)
class AstGrepFinding:
    """One ast-grep diagnostic normalized to 1-based line numbers."""

    file: str
    start_line: int
    rule_id: str
    severity: str
    message: str

    def format(self) -> str:
        return f"{self.file}:{self.start_line}: [{self.rule_id}] ({self.severity}) {self.message}"


def normalize_repo_path(raw_path: str | Path, repo_root: Path | None = None) -> str:
    """Return a repo-relative POSIX path when `raw_path` falls under `repo_root`."""
    path = Path(raw_path)
    root = repo_root if repo_root is not None else Path.cwd()
    resolved_root = root.resolve()
    candidate = path if path.is_absolute() else root / path
    resolved_candidate = candidate.resolve()
    if resolved_candidate.is_relative_to(resolved_root):
        return resolved_candidate.relative_to(resolved_root).as_posix()
    return path.as_posix()


def _parse_allowlist_json(text: str, source: str) -> dict[str, int]:
    try:
        raw = json.loads(text)
    except json.JSONDecodeError as exc:
        raise AstGrepError(f"Failed to read allowlist {source}: {exc}") from exc
    if not isinstance(raw, dict):
        raise AstGrepError(f"Allowlist {source} must be a JSON object mapping file paths to positive integers")
    parsed: dict[str, int] = {}
    for key, value in raw.items():
        if not isinstance(key, str) or not key or Path(key).is_absolute():
            raise AstGrepError(f"Invalid file path in {source}: {key!r}")
        if isinstance(value, bool) or not isinstance(value, int) or value <= 0:
            raise AstGrepError(f"Allowlist ceiling for {key!r} in {source} must be a positive integer, got {value!r}")
        normalized = Path(key).as_posix()
        if normalized in parsed:
            raise AstGrepError(f"Duplicate normalized path {normalized!r} in {source}")
        parsed[normalized] = value
    return parsed


def load_allowlists(allowlist_dir: Path) -> dict[str, dict[str, int]]:
    """Load and validate `{rule_id: {posix_rel_path: positive_int_ceiling}}` allowlists.

    Fails closed if the directory is missing or any allowlist file contains
    invalid JSON, non-string paths, or non-positive integer ceilings.
    """
    if not allowlist_dir.is_dir():
        raise AstGrepError(f"ast-grep allowlist directory not found: {allowlist_dir}")

    allowlists: dict[str, dict[str, int]] = {}
    for path in sorted(allowlist_dir.glob("*.json")):
        try:
            text = path.read_text(encoding="utf-8")
        except OSError as exc:
            raise AstGrepError(f"Failed to read allowlist {path}: {exc}") from exc
        allowlists[path.stem] = _parse_allowlist_json(text, str(path))
    return allowlists


def _parse_stream_json(stdout: str, *, repo_root: Path | None = None) -> list[AstGrepFinding]:
    findings: list[AstGrepFinding] = []
    for raw_line in stdout.splitlines():
        line = raw_line.strip()
        if not line:
            continue
        try:
            payload = json.loads(line)
        except json.JSONDecodeError as exc:
            raise AstGrepError(f"Failed to decode ast-grep JSON output: {exc}: {line!r}") from exc
        if not isinstance(payload, dict) or "file" not in payload or "range" not in payload:
            raise AstGrepError(f"Unexpected ast-grep JSON payload: {payload!r}")
        rng = payload["range"]
        try:
            start_line = int(rng["start"]["line"]) + 1
        except (KeyError, TypeError, ValueError) as exc:
            raise AstGrepError(f"Malformed range in ast-grep JSON payload: {payload!r}") from exc
        findings.append(
            AstGrepFinding(
                file=normalize_repo_path(payload["file"], repo_root=repo_root),
                start_line=start_line,
                rule_id=str(payload.get("ruleId", "")),
                severity=str(payload.get("severity", "error")),
                message=str(payload.get("message", "")),
            )
        )
    return findings


def parse_ast_grep_scan_result(
    proc: subprocess.CompletedProcess[str],
    *,
    repo_root: Path | None = None,
) -> list[AstGrepFinding]:
    """Parse `ast-grep scan --json=stream` output, failing closed on tool or config errors."""
    findings = _parse_stream_json(proc.stdout, repo_root=repo_root)
    # ast-grep exits 0 when no error-level findings match, and 1 when error-level
    # findings are emitted on stdout. Any non-zero exit without parsed findings
    # (e.g., Bazel build failure, exit 6 on unreadable config, invalid rule YAML,
    # or invocation error) must fail closed.
    if proc.returncode == 0:
        return findings
    if proc.returncode == 1 and findings:
        return findings
    detail = proc.stderr.strip() or proc.stdout.strip() or f"exit status {proc.returncode}"
    raise AstGrepError(f"ast-grep scan failed (exit {proc.returncode}): {detail}")


def run_ast_grep_scan(
    config: Path,
    targets: list[str],
    cwd: Path | None = None,
) -> list[AstGrepFinding]:
    """Run hermetic `ast-grep scan` via `bazel run @multitool//tools/ast-grep:cwd`."""
    from tasks.libs.build.bazel import bazel

    config_path = config if config.is_absolute() else (cwd or Path.cwd()) / config
    if not config_path.is_file():
        raise AstGrepError(f"ast-grep configuration file not found: {config}")
    if not targets:
        return []

    proc = bazel(
        "run",
        "--ui_event_filters=-info,-stdout,-stderr",
        "--noshow_progress",
        AST_GREP_MULTITOOL_CWD_TARGET,
        "--",
        "scan",
        "-c",
        str(config),
        "--json=stream",
        *targets,
        capture_output=True,
        capture_stderr=True,
        ignore_errors=True,
    )
    return parse_ast_grep_scan_result(proc, repo_root=cwd)


def evaluate_allowlists(
    findings: list[AstGrepFinding],
    allowlists: dict[str, dict[str, int]],
    *,
    scoped_files: set[str] | None = None,
    repo_root: Path | None = None,
) -> list[str]:
    """Compare findings against monotone per-file ceilings and return error messages.

    - Any finding in a file not listed in its rule's allowlist fails.
    - Any file exceeding its recorded ceiling fails.
    - Any allowlisted file whose actual count dropped below its ceiling (or whose
      file no longer exists in full-repo mode) fails so ceilings are lowered or
      removed as violations are burned down.
    """
    by_rule_file: dict[tuple[str, str], list[AstGrepFinding]] = defaultdict(list)
    for finding in findings:
        by_rule_file[(finding.rule_id, finding.file)].append(finding)

    errors: list[str] = []

    for (rule_id, file_path), file_findings in sorted(by_rule_file.items()):
        ceiling = allowlists.get(rule_id, {}).get(file_path, 0)
        if len(file_findings) > ceiling:
            if ceiling == 0:
                errors.extend(f.format() for f in file_findings)
            else:
                errors.append(
                    f"{file_path}: [{rule_id}] has {len(file_findings)} violation(s), "
                    f"exceeding legacy allowlist ceiling of {ceiling} "
                    f"(do not raise ceilings in {AST_GREP_ALLOWLIST_DIR / f'{rule_id}.json'}):"
                )
                errors.extend(f"  {f.format()}" for f in file_findings)

    for rule_id, entries in sorted(allowlists.items()):
        allowlist_path = (AST_GREP_ALLOWLIST_DIR / f"{rule_id}.json").as_posix()
        for file_path, ceiling in sorted(entries.items()):
            if scoped_files is not None and file_path not in scoped_files:
                continue
            if repo_root is not None and not (repo_root / file_path).is_file():
                errors.append(
                    f"{allowlist_path}: stale entry {file_path!r} (file no longer exists); remove it from the allowlist"
                )
                continue
            actual = len(by_rule_file.get((rule_id, file_path), ()))
            if actual == 0:
                errors.append(
                    f"{allowlist_path}: {file_path!r} now has 0 [{rule_id}] violation(s) "
                    f"(ceiling was {ceiling}); remove it from the allowlist"
                )
            elif actual < ceiling:
                errors.append(
                    f"{allowlist_path}: {file_path!r} now has {actual} [{rule_id}] violation(s) "
                    f"(ceiling was {ceiling}); lower its allowlist ceiling to {actual}"
                )

    return errors
