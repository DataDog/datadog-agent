# SPDX-FileCopyrightText: 2026-present Datadog, Inc. <dev@datadoghq.com>
#
# SPDX-License-Identifier: MIT
"""Evaluate GitLab CI `rules` locally: which jobs a pipeline would create, and how they would run.

Supports what this repository's configuration uses: `if` expressions (variables, strings, `null`,
regexes, `==`, `!=`, `=~`, `!~`, `&&`, `||`, parentheses), `changes` (paths and `compare_to`), rule
`variables` in `workflow:rules`, and `when`. Anything else raises `RulesError`, so callers can treat the
job as unknown rather than guess.
"""

from __future__ import annotations

import re
from collections.abc import Callable, Mapping
from dataclasses import dataclass, field
from functools import lru_cache

from ci_trigger.gitlab_config import GitlabConfig, _flatten

# A job with one of these `when` is created and runs without anyone starting it.
AUTOMATIC_WHENS = frozenset({"on_success", "always", "delayed", "on_failure"})
_RULE_KEYS = frozenset({"if", "changes", "when", "allow_failure", "variables", "needs", "start_in", "interruptible"})


class RulesError(Exception):
    """A construct the evaluator does not support."""


# -- expressions ------------------------------------------------------------------

_TOKEN = re.compile(
    r"""\s*(?:
        (?P<op>==|!=|=~|!~|&&|\|\|)
      | (?P<paren>[()])
      | (?P<var>\$\{(?P<braced>\w+)\}|\$(?P<plain>\w+))
      | (?P<string>"(?:[^"\\]|\\.)*"|'(?:[^'\\]|\\.)*')
      | (?P<regex>/(?:[^/\\]|\\.)*/[imsx]*)
      | (?P<null>null)\b
    )""",
    re.X,
)

# Values: str, None (undefined or `null`) or a compiled regex
_Value = str | re.Pattern | None


def _tokenize(expression: str) -> list[tuple[str, object]]:
    tokens, position = [], 0
    while position < len(expression):
        if expression[position:].strip() == "":
            break
        match = _TOKEN.match(expression, position)
        if not match:
            raise RulesError(f"cannot parse `if: {expression}` at {expression[position:]!r}")
        position = match.end()
        if match["op"]:
            tokens.append(("op", match["op"]))
        elif match["paren"]:
            tokens.append(("paren", match["paren"]))
        elif match["var"]:
            tokens.append(("var", match["braced"] or match["plain"]))
        elif match["string"]:
            tokens.append(("string", match["string"][1:-1]))
        elif match["regex"]:
            tokens.append(("regex", match["regex"]))
        else:
            tokens.append(("null", None))
    return tokens


def _compile_regex(literal: str) -> re.Pattern:
    body, _, flags = literal[1:].rpartition("/")
    re_flags = 0
    for flag in flags:
        re_flags |= {"i": re.I, "m": re.M, "s": re.S, "x": re.X}[flag]
    try:
        return re.compile(body, re_flags)
    except re.error as e:
        raise RulesError(f"invalid regex {literal}: {e}") from e


class _Parser:
    """or := and ('||' and)* ; and := comparison ('&&' comparison)* ; comparison := operand (op operand)?"""

    def __init__(self, expression: str, variables: Mapping[str, str]):
        self.expression = expression
        self.tokens = _tokenize(expression)
        self.position = 0
        self.variables = variables

    def parse(self) -> bool:
        result = self._or()
        if self.position != len(self.tokens):
            raise RulesError(f"unexpected {self.tokens[self.position][1]!r} in `if: {self.expression}`")
        return result

    def _peek(self) -> tuple[str, object] | None:
        return self.tokens[self.position] if self.position < len(self.tokens) else None

    def _or(self) -> bool:
        result = self._and()
        while self._peek() == ("op", "||"):
            self.position += 1
            right = self._and()
            result = result or right
        return result

    def _and(self) -> bool:
        result = self._comparison()
        while self._peek() == ("op", "&&"):
            self.position += 1
            right = self._comparison()
            result = result and right
        return result

    def _comparison(self) -> bool:
        token = self._peek()
        if token == ("paren", "("):
            self.position += 1
            result = self._or()
            if self._peek() != ("paren", ")"):
                raise RulesError(f"missing `)` in `if: {self.expression}`")
            self.position += 1
            return result
        left = self._operand()
        token = self._peek()
        if token is None or token[0] != "op" or token[1] in ("&&", "||"):
            # A lone operand is true when it is a defined, non-empty value
            return isinstance(left, str) and left != "" or isinstance(left, re.Pattern)
        self.position += 1
        right = self._operand()
        operator = token[1]
        if operator in ("==", "!="):
            equal = _plain(left) == _plain(right)
            return equal if operator == "==" else not equal
        pattern = right if isinstance(right, re.Pattern) else _as_regex(right)
        matched = isinstance(left, str) and pattern is not None and pattern.search(left) is not None
        return matched if operator == "=~" else not matched

    def _operand(self) -> _Value:
        token = self._peek()
        if token is None:
            raise RulesError(f"incomplete `if: {self.expression}`")
        self.position += 1
        kind, value = token
        if kind == "var":
            return self.variables.get(value)
        if kind == "string":
            return value
        if kind == "regex":
            return _compile_regex(value)
        if kind == "null":
            return None
        raise RulesError(f"unexpected {value!r} in `if: {self.expression}`")


def _plain(value: _Value) -> str | None:
    return value.pattern if isinstance(value, re.Pattern) else value


def _as_regex(value: _Value) -> re.Pattern | None:
    """The right side of `=~` can be a variable holding `/regex/`."""
    if isinstance(value, str) and len(value) >= 2 and value.startswith("/") and "/" in value[1:]:
        return _compile_regex(value)
    return None


def evaluate_expression(expression: str, variables: Mapping[str, str]) -> bool:
    return _Parser(expression, variables).parse()


# -- `changes` globs ----------------------------------------------------------------


@lru_cache(maxsize=4096)
def glob_regex(pattern: str) -> re.Pattern:
    """GitLab matches `changes` paths with Ruby's `File.fnmatch` (FNM_PATHNAME, FNM_DOTMATCH, FNM_EXTGLOB).

    `*` and `?` stay within a path segment, `**/` matches any number of directories, `**` not followed by
    `/` is a plain `*`, `{a,b}` is an alternative and `[...]` a character class.
    """
    out, i, depth = [], 0, 0
    while i < len(pattern):
        c = pattern[i]
        if pattern.startswith("**/", i):
            out.append("(?:[^/]*/)*")
            i += 3
            continue
        if pattern.startswith("**", i):
            out.append("[^/]*")
            i += 2
            continue
        if c == "*":
            out.append("[^/]*")
        elif c == "?":
            out.append("[^/]")
        elif c == "{":
            out.append("(?:")
            depth += 1
        elif c == "}" and depth:
            out.append(")")
            depth -= 1
        elif c == "," and depth:
            out.append("|")
        elif c == "[":
            end = pattern.find("]", i + 1)
            if end == -1:
                out.append(re.escape(c))
            else:
                body = pattern[i + 1 : end]
                if body.startswith("!"):
                    body = "^" + body[1:]
                out.append(f"[{body}]")
                i = end
        else:
            out.append(re.escape(c))
        i += 1
    return re.compile("".join(out) + r"\Z")


def path_matches(pattern: str, path: str) -> bool:
    return glob_regex(pattern).match(path) is not None


# -- rules ------------------------------------------------------------------------


@dataclass
class Context:
    """What a pipeline is evaluated for: its variables and the files it changes.

    `changed_files(compare_to)` returns the files changed against `compare_to`. It is called with None for
    a `changes` clause without `compare_to`: GitLab then compares with the branch's previous push, and on
    a branch's first push every such clause is true, which the function says by returning None.
    """

    variables: dict[str, str]
    changed_files: Callable[[str | None], list[str] | None]
    _changes: dict[str | None, list[str] | None] = field(default_factory=dict)

    def changes(self, compare_to: str | None) -> list[str] | None:
        if compare_to not in self._changes:
            self._changes[compare_to] = self.changed_files(compare_to)
        return self._changes[compare_to]


@dataclass(frozen=True)
class Decision:
    # when the job is created: on_success, manual, always, ...; None when no rule adds it to the pipeline
    when: str | None
    # index of the matching rule in the flattened `rules`, None when the job has no `rules`
    rule: int | None = None
    variables: tuple[tuple[str, str], ...] = ()

    @property
    def created(self) -> bool:
        return self.when not in (None, "never")

    @property
    def automatic(self) -> bool:
        return self.when in AUTOMATIC_WHENS


def expand(value: object, variables: Mapping[str, str], depth: int = 0, *, keep_undefined: bool = False) -> str:
    """A variable value with `$VAR`/`${VAR}` references expanded, as GitLab does.

    With `keep_undefined`, a reference to an undefined variable stays as written (GitLab does so in
    `changes` paths); otherwise it expands to an empty string.
    """
    if isinstance(value, dict):
        value = value.get("value", "")
    text = "" if value is None else str(value)
    if depth > 10 or "$" not in text:
        return text

    def replace(match: re.Match) -> str:
        name = match[1] or match[2]
        if keep_undefined and name not in variables:
            return match[0]
        return expand(variables.get(name, ""), variables, depth + 1, keep_undefined=keep_undefined)

    return re.sub(r"\$\{(\w+)\}|\$(\w+)", replace, text)


def _rule_matches(rule: dict, variables: Mapping[str, str], context: Context) -> bool:
    unknown = set(rule) - _RULE_KEYS
    if unknown:
        raise RulesError(f"unsupported rule keys: {', '.join(sorted(unknown))}")
    if "if" in rule and not evaluate_expression(str(rule["if"]), variables):
        return False
    if "changes" in rule:
        changes = rule["changes"]
        if isinstance(changes, dict):
            if set(changes) - {"paths", "compare_to"}:
                raise RulesError(f"unsupported `changes` keys: {', '.join(sorted(changes))}")
            paths = list(_flatten(changes.get("paths") or []))
            compare_to = expand(changes["compare_to"], variables) if changes.get("compare_to") else None
        else:
            paths, compare_to = list(_flatten(changes)), None
        files = context.changes(compare_to)
        if files is None:
            return True
        patterns = [expand(p, variables, keep_undefined=True) for p in paths]
        if not any(path_matches(p, f) for p in patterns for f in files):
            return False
    return True


def evaluate_rules(
    rules: list, variables: Mapping[str, str], context: Context, *, default_when: str = "on_success"
) -> Decision:
    for index, rule in enumerate(_flatten(rules)):
        if not isinstance(rule, dict):
            raise RulesError(f"unsupported rule {rule!r}")
        if _rule_matches(rule, variables, context):
            rule_variables = tuple((k, expand(v, variables)) for k, v in (rule.get("variables") or {}).items())
            return Decision(when=rule.get("when", default_when), rule=index, variables=rule_variables)
    return Decision(when=None)


class Pipeline:
    """Evaluate the jobs of a configuration for one pipeline (variables + changed files)."""

    def __init__(self, config: GitlabConfig, context: Context):
        self.config = config
        self.context = context
        # Pipeline variables (predefined, or passed by the caller) win over the configuration's. Values are
        # expanded against the merged map, so YAML variables can refer to each other.
        raw = {
            k: (v.get("value", "") if isinstance(v, dict) else v)
            for k, v in (config.raw.get("variables") or {}).items()
        }
        raw.update(context.variables)
        self.variables = {k: expand(v, raw) for k, v in raw.items()}
        self.workflow = self._evaluate_workflow()
        if self.workflow.created:
            # workflow:rules variables override the configuration's global variables, not pipeline ones
            for key, value in self.workflow.variables:
                if key not in context.variables:
                    self.variables[key] = value

    def _evaluate_workflow(self) -> Decision:
        rules = (self.config.raw.get("workflow") or {}).get("rules")
        if rules is None:
            return Decision(when="always")
        rules = self.config._resolve_references(rules, ("workflow",))
        return evaluate_rules(rules, self.variables, self.context, default_when="always")

    def job(self, name: str) -> Decision:
        if not self.workflow.created:
            return Decision(when=None)
        if name in self.config.mixed_origins:
            raise RulesError(f"{name} is defined in files included under different `include:rules`")
        # A job of a file included with `include:rules` exists when one of the file's inclusions is active.
        chains = self.config.include_rules(name)
        if chains and not any(
            all(evaluate_rules(rules, self.variables, self.context, default_when="always").created for rules in chain)
            for chain in chains
        ):
            return Decision(when=None)
        job = self.config.job(name)
        if "only" in job or "except" in job:
            raise RulesError(f"{name}: `only`/`except` are not supported")
        variables = dict(self.variables)
        for key, value in (job.get("variables") or {}).items():
            if key not in self.context.variables:
                variables[key] = expand(value, variables)
        default_when = job.get("when", "on_success")
        rules = job.get("rules")
        if rules is None:
            return Decision(when=default_when)
        return evaluate_rules(rules, variables, self.context, default_when=default_when)
