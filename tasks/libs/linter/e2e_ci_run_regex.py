"""Checks that every `--run` / `--skip` filter of the fleet and installer E2E CI jobs selects at least one test.

A filter is evaluated with Go's `-run` semantics against a test tree parsed from the Go sources: an entry point,
its suite methods (through `e2e.Run`) and, for the fleet `suite.Run` helper, a platform level in between.
"""

from __future__ import annotations

import contextlib
import re
from collections.abc import Iterable
from dataclasses import dataclass, field
from pathlib import Path

import yaml

from tasks.libs.ciproviders.gitlab_api import ReferenceTag, expand_matrix_jobs, is_leaf_job, read_includes

REPO_ROOT = Path(__file__).resolve().parents[3]
GITLAB_CI_ENTRY = ".gitlab-ci.yml"
E2E_MODULE = Path("test/new-e2e")
ALLOWLIST_PATH = Path("tasks/libs/linter/e2e_ci_run_regex_allowlist.yml")
SCOPED_TARGETS = re.compile(r"^\./tests/(fleet|installer)(/|$)")
FILTER_FLAGS = ("--run", "--skip")
ALLOWLIST_FIELDS = ("job", "filter", "pattern", "finding")

# The fleet `suite.Run` helper names its subtests after the platform descriptor. CI narrows platforms with
# E2E_FLEET_PLATFORM_GROUP, so a segment at that level must accept every platform name.
PLATFORM_NAME_PROBES = ("a", "ubuntu_24-04_x86_64", "windows_2022_x86_64", "suse_15-sp6_arm64")

_SPECIAL_KEYS = {"variables", "include", "stages", "default", "workflow"}
_VARIABLE_REFERENCE = re.compile(r"\$\$|\$\{([A-Za-z_]\w*)\}|\$([A-Za-z_]\w*)")


class LintInputError(Exception):
    """The CI configuration, the Go sources or the allowlist cannot be read or interpreted."""


# === GitLab configuration === #


@dataclass(frozen=True)
class JobRun:
    """One matrix entry of a CI job, with its variables expanded."""

    job: str
    targets: str
    extra_params: str


def load_gitlab_config(root: Path) -> dict:
    entry = root / GITLAB_CI_ENTRY
    if not entry.is_file():
        raise LintInputError(f"{entry} not found")
    try:
        with contextlib.chdir(root):
            config = read_includes(None, GITLAB_CI_ENTRY, return_config=True)
    except (OSError, yaml.YAMLError, ValueError) as error:
        raise LintInputError(f"cannot read the GitLab CI configuration: {error}") from error
    if not isinstance(config, dict):
        raise LintInputError(f"{entry} is not a mapping")
    return config


def _deep_merge(base: dict, override: dict) -> dict:
    merged = dict(base)
    for key, value in override.items():
        if isinstance(value, dict) and isinstance(merged.get(key), dict):
            merged[key] = _deep_merge(merged[key], value)
        else:
            merged[key] = value
    return merged


class _JobResolver:
    def __init__(self, config: dict):
        self.config = config
        self.resolved: dict[str, dict] = {}

    def job(self, name: str, stack: tuple[str, ...] = ()) -> dict:
        if name in self.resolved:
            return self.resolved[name]
        if name in stack:
            raise LintInputError(f"`extends` cycle: {' -> '.join((*stack, name))}")
        raw = self.config.get(name)
        if not isinstance(raw, dict):
            raise LintInputError(f"job {stack[-1] if stack else name!r} extends unknown job {name!r}")
        parents = raw.get("extends", [])
        if isinstance(parents, str):
            parents = [parents]
        merged: dict = {}
        for parent in parents:
            merged = _deep_merge(merged, self.job(parent, (*stack, name)))
        merged = _deep_merge(merged, {key: value for key, value in raw.items() if key != "extends"})
        self.resolved[name] = merged
        return merged

    def references(self, value, stack: tuple[str, ...] = ()):
        if isinstance(value, ReferenceTag):
            path = list(value.references)
            if not path or str(path) in stack:
                raise LintInputError(f"invalid or cyclic `!reference {path}`")
            target = self.job(path[0])
            for key in path[1:]:
                if not isinstance(target, dict) or key not in target:
                    raise LintInputError(f"`!reference {path}` points to nothing")
                target = target[key]
            return self.references(target, (*stack, str(path)))
        if isinstance(value, dict):
            return {key: self.references(item, stack) for key, item in value.items()}
        if isinstance(value, list):
            flattened = []
            for item in value:
                resolved = self.references(item, stack)
                if isinstance(item, ReferenceTag) and isinstance(resolved, list):
                    flattened.extend(resolved)
                else:
                    flattened.append(resolved)
            return flattened
        return value


def _variables(raw, owner: str) -> dict[str, str]:
    if raw is None:
        return {}
    if not isinstance(raw, dict):
        raise LintInputError(f"`variables` of {owner} is not a mapping")
    variables = {}
    for name, value in raw.items():
        if isinstance(value, dict):
            value = value.get("value", "")
        if isinstance(value, bool):
            value = str(value).lower()
        variables[str(name)] = "" if value is None else str(value)
    return variables


def expand_variables(text: str, variables: dict[str, str], stack: tuple[str, ...] = ()) -> str:
    """Expand `$VAR` and `${VAR}` like GitLab does; `$$` is a literal `$`. Fails on an unknown or cyclic variable."""

    def substitute(match: re.Match) -> str:
        if match.group(0) == "$$":
            return "$"
        name = match.group(1) or match.group(2)
        if name in stack:
            raise LintInputError(f"variable cycle: {' -> '.join((*stack, name))}")
        if name not in variables:
            raise LintInputError(f"${name} cannot be resolved from the job variables or its matrix")
        return expand_variables(variables[name], variables, (*stack, name))

    return _VARIABLE_REFERENCE.sub(substitute, text)


def _validate_matrix(job: dict, name: str) -> None:
    parallel = job.get("parallel")
    if parallel is None or isinstance(parallel, int):
        return
    if not isinstance(parallel, dict) or not isinstance(parallel.get("matrix"), list):
        raise LintInputError(f"job {name!r} has an invalid `parallel` section")
    for entry in parallel["matrix"]:
        if not isinstance(entry, dict) or not entry:
            raise LintInputError(f"job {name!r} has an invalid `parallel.matrix` entry: {entry!r}")


def scoped_job_runs(config: dict) -> list[JobRun]:
    """Return every matrix entry of the leaf jobs whose TARGETS is under ./tests/fleet or ./tests/installer."""
    resolver = _JobResolver(config)
    global_variables = _variables(resolver.references(config.get("variables")), "the pipeline")
    runs = []
    for name in sorted(config):
        if name in _SPECIAL_KEYS or name.startswith(".") or not isinstance(config[name], dict):
            continue
        job = resolver.job(name)
        if not is_leaf_job(name, job):
            continue
        job = {
            "variables": resolver.references(job.get("variables")),
            **({"parallel": resolver.references(job["parallel"])} if "parallel" in job else {}),
        }
        _validate_matrix(job, name)
        for expanded in expand_matrix_jobs({name: job}).values():
            variables = global_variables | _variables(expanded.get("variables"), name)
            if "TARGETS" not in variables:
                continue
            try:
                targets = expand_variables(variables["TARGETS"], variables)
                if not SCOPED_TARGETS.match(targets):
                    continue
                extra_params = expand_variables(variables.get("EXTRA_PARAMS", ""), variables)
            except LintInputError as error:
                raise LintInputError(f"job {name!r}: {error}") from error
            runs.append(JobRun(job=name, targets=targets, extra_params=extra_params))
    return runs


@dataclass(frozen=True)
class Filter:
    flag: str
    pattern: str


def parse_filters(extra_params: str) -> list[Filter]:
    """Extract the `--run` / `--skip` values the way the CI script passes them.

    The job runs `new-e2e-tests.run ${EXTRA_PARAMS}` unquoted, so the shell only splits on whitespace and
    `new-e2e-tests.run` strips the double quotes that remain.
    """
    tokens = extra_params.split()
    filters = []
    index = 0
    while index < len(tokens):
        token = tokens[index]
        flag, separator, value = token.partition("=")
        if flag in FILTER_FLAGS:
            if not separator:
                index += 1
                if index >= len(tokens):
                    raise LintInputError(f"{flag} has no value in EXTRA_PARAMS {extra_params!r}")
                value = tokens[index]
            value = value.replace('"', "")
            if not value:
                raise LintInputError(f"{flag} has an empty value in EXTRA_PARAMS {extra_params!r}")
            filters.append(Filter(flag, value))
        index += 1
    return filters


# === Go -run semantics === #


def split_test_pattern(pattern: str) -> list[list[str]]:
    """Split a `-run` pattern like Go's testing.splitRegexp: top-level `|` separates alternatives and `/` levels."""
    alternatives: list[list[str]] = []
    segments: list[str] = []
    brackets = parens = 0
    start = index = 0
    while index < len(pattern):
        char = pattern[index]
        if char == "[":
            brackets += 1
        elif char == "]":
            brackets = max(brackets - 1, 0)
        elif char == "(" and brackets == 0:
            parens += 1
        elif char == ")" and brackets == 0:
            parens -= 1
        elif char == "\\":
            index += 1
        elif char in "/|" and brackets == 0 and parens == 0:
            segments.append(pattern[start:index])
            start = index + 1
            if char == "|":
                alternatives.append(segments)
                segments = []
        index += 1
    segments.append(pattern[start:])
    alternatives.append(segments)
    return alternatives


def _top_level_branches(expression: str) -> list[str]:
    branches = []
    brackets = parens = 0
    start = index = 0
    while index < len(expression):
        char = expression[index]
        if char == "[":
            brackets += 1
        elif char == "]":
            brackets = max(brackets - 1, 0)
        elif char == "(" and brackets == 0:
            parens += 1
        elif char == ")" and brackets == 0:
            parens -= 1
        elif char == "\\":
            index += 1
        elif char == "|" and brackets == 0 and parens == 0:
            branches.append(expression[start:index])
            start = index + 1
        index += 1
    branches.append(expression[start:])
    return branches


def _is_balanced(expression: str) -> bool:
    depth = brackets = 0
    index = 0
    while index < len(expression):
        char = expression[index]
        if char == "[":
            brackets += 1
        elif char == "]":
            brackets = max(brackets - 1, 0)
        elif char == "(" and brackets == 0:
            depth += 1
        elif char == ")" and brackets == 0:
            depth -= 1
            if depth < 0:
                return False
        elif char == "\\":
            index += 1
        index += 1
    return depth == 0


def group_branches(segment: str) -> list[str]:
    """Split a segment of the form `^(A|B|C)$` into `^A$`, `^B$` and `^C$`; other segments are returned unchanged.

    Go only needs one branch to match, so a stale name inside such a group would otherwise go unnoticed.
    """
    match = re.fullmatch(r"(\^?)\((.*)\)(\$?)", segment)
    if not match or not _is_balanced(match.group(2)):
        return [segment]
    branches = _top_level_branches(match.group(2))
    if len(branches) < 2:
        return [segment]
    return [f"{match.group(1)}{branch}{match.group(3)}" for branch in branches]


# === Test tree === #


@dataclass
class TestNode:
    """A level of the test tree.

    `name` is the exact subtest name, `probes` are sample names for levels whose names are computed at runtime.
    A segment matches a platform level only when it matches every probe, and a dynamic level when it matches one.
    `children` is None when the level below cannot be derived from the sources.
    """

    __test__ = False

    path: str
    name: str | None = None
    probes: tuple[str, ...] = ()
    every_probe: bool = False
    children: list[TestNode] | None = field(default_factory=list)
    skips_first: bool = False

    def accepts(self, segment: re.Pattern) -> bool:
        if self.name is not None:
            return bool(segment.search(self.name))
        if self.every_probe:
            return all(segment.search(probe) for probe in self.probes)
        return any(segment.search(probe) for probe in self.probes)

    @property
    def always_skips(self) -> bool:
        if self.skips_first:
            return True
        return bool(self.children) and all(child.always_skips for child in self.children)


_FUNC_TEST = re.compile(r"^func (Test\w*)\(\s*t \*testing\.T\s*\)\s*\{", re.MULTILINE)
_FUNC_METHOD = re.compile(r"^func \(\s*\w+\s+\*?(\w+)\s*\)\s+(Test\w*)\(\)\s*\{", re.MULTILINE)
_FUNC_CONSTRUCTOR = re.compile(r"^func (\w+)\(\)[^{\n]*\{", re.MULTILINE)
_TYPE_STRUCT = re.compile(r"^type (\w+) struct \{\n(.*?)^\}", re.MULTILINE | re.DOTALL)
_EMBEDDED_FIELD = re.compile(r"^\s+\*?(?:\w+\.)?(\w+)(?:\[[^\]]*\])?\s*(?:`[^`]*`)?\s*(?://.*)?$")
_RETURN_ADDRESS = re.compile(r"return\s+&(\w+)\s*\{")
_FLEET_SUITE_RUN = re.compile(r"\bsuite\.Run\(\s*t\s*,\s*(\w+)\s*,")
_E2E_RUN_LITERAL = re.compile(r"\be2e\.Run\(\s*t\s*,\s*&(\w+)\s*\{")
_E2E_RUN_CONSTRUCTOR = re.compile(r"\be2e\.Run\(\s*t\s*,\s*(\w+)\(\)")
_E2E_RUN_VARIABLE = re.compile(r"\be2e\.Run\(\s*t\s*,\s*(\w+)\s*,")
_ANY_RUN = re.compile(r"\b(?:e2e|suite)\.Run\(")
_SUBTEST_RUN = re.compile(r"\bt\.Run\(")
_SUBTEST_LITERAL = re.compile(r"\bt\.Run\(\s*\"([^\"]*)\"")
_SUBTEST_SUITE_NAME = re.compile(r"\bt\.Run\(\s*\w+\.Name\(\)")
_SUITE_NAME_LITERAL = re.compile(r"\bnew\w*Suite\(\s*\"([^\"]+)\"")
_SKIP_STATEMENT = re.compile(r"^(?:t|s\.T\(\))\.Skip(?:f|Now)?\(")


def _function_body(source: str, header_end: int) -> str:
    end = re.compile(r"^\}", re.MULTILINE).search(source, header_end)
    if not end:
        raise LintInputError("unterminated function")
    return source[header_end : end.start()]


def _first_statement(body: str) -> str:
    for line in body.splitlines():
        line = line.strip()
        if line and not line.startswith("//"):
            return line
    return ""


@dataclass
class _GoPackage:
    directory: Path
    tests: dict[str, str] = field(default_factory=dict)
    methods: dict[str, dict[str, str]] = field(default_factory=dict)
    embedded: dict[str, list[str]] = field(default_factory=dict)
    constructors: dict[str, str] = field(default_factory=dict)
    suite_names: set[str] = field(default_factory=set)


def _parse_package(directory: Path, files: Iterable[Path]) -> _GoPackage:
    package = _GoPackage(directory)
    for path in files:
        try:
            source = path.read_text(encoding="utf-8")
        except (OSError, UnicodeDecodeError) as error:
            raise LintInputError(f"cannot read {path}: {error}") from error
        try:
            if path.name.endswith("_test.go"):
                for match in _FUNC_TEST.finditer(source):
                    package.tests[match.group(1)] = _function_body(source, match.end())
            for match in _FUNC_METHOD.finditer(source):
                package.methods.setdefault(match.group(1), {})[match.group(2)] = _function_body(source, match.end())
            for match in _FUNC_CONSTRUCTOR.finditer(source):
                returned = _RETURN_ADDRESS.search(_function_body(source, match.end()))
                if returned:
                    package.constructors[match.group(1)] = returned.group(1)
        except LintInputError as error:
            raise LintInputError(f"cannot parse {path}: {error}") from error
        for match in _TYPE_STRUCT.finditer(source):
            fields = [_EMBEDDED_FIELD.match(line) for line in match.group(2).splitlines()]
            package.embedded[match.group(1)] = [field.group(1) for field in fields if field]
        package.suite_names.update(re.sub(r"[^a-zA-Z0-9]+", "_", name) for name in _SUITE_NAME_LITERAL.findall(source))
    return package


def _suite_methods(package: _GoPackage, receiver: str, seen: frozenset[str] = frozenset()) -> dict[str, str]:
    if receiver in seen:
        return {}
    methods = {}
    for embedded in package.embedded.get(receiver, []):
        methods |= _suite_methods(package, embedded, seen | {receiver})
    return methods | package.methods.get(receiver, {})


def _suite_receivers(package: _GoPackage, body: str) -> list[str] | None:
    receivers = _E2E_RUN_LITERAL.findall(body)
    receivers += [
        package.constructors[name] for name in _E2E_RUN_CONSTRUCTOR.findall(body) if name in package.constructors
    ]
    for variable in _E2E_RUN_VARIABLE.findall(body):
        assigned = re.search(rf"\b{re.escape(variable)}\s*:?=\s*&(\w+)\s*\{{", body)
        if assigned:
            receivers.append(assigned.group(1))
    if receivers:
        return sorted(set(receivers))
    return None


def _method_nodes(package: _GoPackage, receivers: Iterable[str], parent: str) -> list[TestNode]:
    methods: dict[str, str] = {}
    for receiver in receivers:
        methods |= _suite_methods(package, receiver)
    return [
        TestNode(
            path=f"{parent}/{name}",
            name=name,
            skips_first=bool(_SKIP_STATEMENT.match(_first_statement(body))),
        )
        for name, body in sorted(methods.items())
    ]


def _entry_node(package: _GoPackage, name: str, body: str) -> TestNode:
    node = TestNode(path=name, name=name, skips_first=bool(_SKIP_STATEMENT.match(_first_statement(body))))
    fleet_suite = _FLEET_SUITE_RUN.search(body)
    if fleet_suite:
        receiver = package.constructors.get(fleet_suite.group(1))
        platform = TestNode(path=f"{name}/<platform>", probes=PLATFORM_NAME_PROBES, every_probe=True)
        platform.children = _method_nodes(package, [receiver], platform.path) if receiver else None
        node.children = [platform]
    elif _SUBTEST_RUN.search(body):
        probes = set(_SUBTEST_LITERAL.findall(body))
        if _SUBTEST_SUITE_NAME.search(body):
            probes.update(f"{suite_name}_" for suite_name in package.suite_names)
        node.children = (
            [TestNode(path=f"{name}/<subtest>", probes=tuple(sorted(probes)), children=None)] if probes else None
        )
    elif _ANY_RUN.search(body):
        receivers = _suite_receivers(package, body)
        node.children = _method_nodes(package, receivers, name) if receivers else None
    return node


def build_test_tree(root: Path, targets: str) -> list[TestNode]:
    directory = root / E2E_MODULE / targets
    if not directory.is_dir():
        raise LintInputError(f"TARGETS {targets!r} does not exist: {directory}")
    files_by_directory: dict[Path, list[Path]] = {}
    for path in sorted(directory.rglob("*.go")):
        if "testdata" not in path.relative_to(directory).parts:
            files_by_directory.setdefault(path.parent, []).append(path)
    nodes = []
    for package_directory, files in files_by_directory.items():
        package = _parse_package(package_directory, files)
        nodes += [_entry_node(package, name, body) for name, body in sorted(package.tests.items())]
    if not nodes:
        raise LintInputError(f"TARGETS {targets!r} has no Test function")
    return nodes


# === Matching === #


@dataclass
class MatchResult:
    matched: list[TestNode] = field(default_factory=list)
    unverifiable: list[str] = field(default_factory=list)


def match_segments(nodes: list[TestNode], segments: list[str]) -> MatchResult:
    """Return the nodes a full path of the tree reaches when every segment matches its level."""
    try:
        compiled = [re.compile(segment) for segment in segments]
    except re.error as error:
        raise LintInputError(f"invalid regex in {'/'.join(segments)!r}: {error}") from error
    result = MatchResult()
    _match(nodes, compiled, result)
    return result


def _match(nodes: list[TestNode], segments: list[re.Pattern], result: MatchResult) -> None:
    head, rest = segments[0], segments[1:]
    for node in nodes:
        if not node.accepts(head):
            continue
        if not rest:
            result.matched.append(node)
        elif node.children is None:
            result.unverifiable.append(node.path)
        else:
            _match(node.children, rest, result)


# === Report === #


@dataclass(frozen=True)
class Mismatch:
    job: str
    flag: str
    pattern: str
    reason: str

    @property
    def key(self) -> tuple[str, str, str]:
        return self.job, self.flag, self.pattern

    def __str__(self) -> str:
        return f"{self.job}: {self.flag} {self.pattern!r} {self.reason}"


@dataclass
class Report:
    mismatches: list[Mismatch] = field(default_factory=list)
    warnings: list[str] = field(default_factory=list)
    checked_filters: int = 0


def _check_filter(job: str, flag: str, pattern: str, tree: list[TestNode], report: Report) -> None:
    for segments in split_test_pattern(pattern):
        alternative = "/".join(segments)
        result = match_segments(tree, segments)
        if result.unverifiable and not result.matched:
            paths = ", ".join(sorted(set(result.unverifiable)))
            report.mismatches.append(
                Mismatch(job, flag, alternative, f"cannot be verified: the subtests of {paths} are computed at runtime")
            )
            continue
        if not result.matched:
            report.mismatches.append(Mismatch(job, flag, alternative, "matches no test"))
            continue
        if flag == "--run" and all(node.always_skips for node in result.matched):
            paths = ", ".join(sorted({node.path for node in result.matched}))
            report.warnings.append(
                f"{job}: --run {alternative!r} only selects tests that skip unconditionally: {paths}"
            )
        for index, segment in enumerate(segments):
            for branch in group_branches(segment):
                if branch == segment:
                    continue
                narrowed = [*segments[:index], branch, *segments[index + 1 :]]
                if not match_segments(tree, narrowed).matched:
                    report.mismatches.append(
                        Mismatch(job, flag, alternative, f"has a branch {branch!r} that matches no test")
                    )


def lint(root: Path) -> Report:
    config = load_gitlab_config(root)
    runs = scoped_job_runs(config)
    if not runs:
        raise LintInputError("no CI job has TARGETS under ./tests/fleet or ./tests/installer")
    trees: dict[str, list[TestNode]] = {}
    report = Report()
    seen: set[tuple[str, str, str, str]] = set()
    for run in runs:
        if run.targets not in trees:
            trees[run.targets] = build_test_tree(root, run.targets)
        for test_filter in parse_filters(run.extra_params):
            checked = (run.job, run.targets, test_filter.flag, test_filter.pattern)
            if checked in seen:
                continue
            seen.add(checked)
            report.checked_filters += 1
            _check_filter(run.job, test_filter.flag, test_filter.pattern, trees[run.targets], report)
    report.mismatches = sorted(set(report.mismatches), key=lambda mismatch: (mismatch.key, mismatch.reason))
    report.warnings = sorted(set(report.warnings))
    return report


# === Allowlist === #


@dataclass(frozen=True)
class AllowlistEntry:
    job: str
    filter: str
    pattern: str
    finding: str

    @property
    def key(self) -> tuple[str, str, str]:
        return self.job, self.filter, self.pattern


def load_allowlist(path: Path) -> list[AllowlistEntry]:
    try:
        entries = yaml.safe_load(path.read_text(encoding="utf-8"))
    except (OSError, UnicodeDecodeError, yaml.YAMLError) as error:
        raise LintInputError(f"cannot read the allowlist {path}: {error}") from error
    if entries is None:
        return []
    if not isinstance(entries, list):
        raise LintInputError(f"the allowlist {path} must be a list")
    allowlist = []
    for entry in entries:
        if not isinstance(entry, dict) or sorted(entry) != sorted(ALLOWLIST_FIELDS):
            raise LintInputError(
                f"allowlist entry {entry!r} must have exactly the fields {', '.join(ALLOWLIST_FIELDS)}"
            )
        if not all(isinstance(entry[name], str) and entry[name] for name in ALLOWLIST_FIELDS):
            raise LintInputError(f"allowlist entry {entry!r} must have non-empty string fields")
        if entry["filter"] not in FILTER_FLAGS:
            raise LintInputError(f"allowlist entry {entry!r} has a filter other than {' or '.join(FILTER_FLAGS)}")
        allowlist.append(AllowlistEntry(**entry))
    return allowlist


@dataclass
class Verdict:
    errors: list[str]
    allowlisted: list[Mismatch]
    warnings: list[str]


def evaluate(report: Report, allowlist: list[AllowlistEntry]) -> Verdict:
    allowed = {entry.key: entry for entry in allowlist}
    errors = [str(mismatch) for mismatch in report.mismatches if mismatch.key not in allowed]
    allowlisted = [mismatch for mismatch in report.mismatches if mismatch.key in allowed]
    mismatched = {mismatch.key for mismatch in report.mismatches}
    errors += [
        f"stale allowlist entry ({entry.finding}): {entry.job}: {entry.filter} {entry.pattern!r} no longer mismatches; "
        f"remove it from {ALLOWLIST_PATH}"
        for entry in allowlist
        if entry.key not in mismatched
    ]
    if len(allowed) != len(allowlist):
        errors.append(f"{ALLOWLIST_PATH} has duplicate entries")
    return Verdict(errors=errors, allowlisted=allowlisted, warnings=report.warnings)
