"""Core check configuration specs.

Keeps the Fleet Automation configuration specs under
`cmd/agent/dist/assets/<check>/spec.yaml` in sync with the default/example
configuration files under `cmd/agent/dist/conf.d/<check>.d/`, using the same
mechanism as integrations-core (`ddev validate config`): the spec file is the
source of truth and the configuration file is rendered from it.
"""

from __future__ import annotations

import difflib
from dataclasses import dataclass, field
from pathlib import Path

from invoke import Context, task
from invoke.exceptions import Exit

from tasks.libs.common.color import Color, color_message

REPO_ROOT = Path(__file__).resolve().parent.parent
ASSETS_DIR = REPO_ROOT / "cmd" / "agent" / "dist" / "assets"
CONF_DIR = REPO_ROOT / "cmd" / "agent" / "dist" / "conf.d"
PREAMBLE_FILE_NAME = "conf_preamble.txt"


@dataclass
class SyncResult:
    """Outcome of a sync run over one or more checks.

    `failures` holds one entry per file that is out of sync, missing, or failed to
    render; `actions` holds one entry per file written by `--write`.
    """

    failures: list[str] = field(default_factory=list)
    actions: list[str] = field(default_factory=list)
    check_count: int = 0


def _load_renderer() -> tuple[type, type]:
    """Return (ConfigSpec, ExampleConsumer) from datadog-checks-dev.

    Both are task-only dependencies, imported lazily so loading the tasks
    collection never needs them. The ExampleConsumer is loaded from its module
    file because importing the consumers package also imports the model
    consumer, which needs the much heavier `cli` extra (datamodel-code-generator,
    and a click pin incompatible with dda's).
    """
    import importlib.util

    import datadog_checks.dev.tooling.configuration as configuration
    from datadog_checks.dev.tooling.configuration import ConfigSpec

    example_path = Path(configuration.__file__).parent / "consumers" / "example.py"
    spec = importlib.util.spec_from_file_location(
        "datadog_checks.dev.tooling.configuration.consumers.example", example_path
    )
    module = importlib.util.module_from_spec(spec)
    spec.loader.exec_module(module)
    return ConfigSpec, module.ExampleConsumer


def _render_spec_via_ddev(check: str, spec_path: Path) -> tuple[dict[str, str], list[str]]:
    """Render the example configuration files of a spec.

    Returns a mapping of rendered file name (e.g. `conf.yaml.default`) to its
    expected contents, and a list of error messages (empty when the spec is valid).
    """
    ConfigSpec, ExampleConsumer = _load_renderer()

    try:
        contents = spec_path.read_text(encoding="utf-8")
    except OSError as exc:
        return {}, [f"{spec_path}: unable to read the spec file: {exc}"]

    # The spec itself declares its version; `source` is only used in error messages.
    spec = ConfigSpec(contents, source=check)
    spec.load()
    if spec.errors:
        return {}, [f"{spec_path}: {error}" for error in spec.errors]

    rendered_files = {}
    errors = []
    for file_name, (contents, render_errors) in ExampleConsumer(spec.data).render().items():
        if render_errors:
            errors.extend(f"{spec_path}: {error}" for error in render_errors)
        else:
            rendered_files[file_name] = contents
    return rendered_files, errors


def _preamble_or_none(preamble_path: Path) -> str | None:
    """Return the check's preamble, or None when it has none.

    Raises `ValueError` on a preamble containing anything other than whitespace or
    YAML comments: a stray active line would either break the shipped YAML or
    silently change the default configuration.
    """
    if not preamble_path.is_file():
        return None
    preamble = preamble_path.read_text(encoding="utf-8").rstrip("\n")
    for line in preamble.splitlines():
        if line.strip() and not line.lstrip().startswith("#"):
            raise ValueError(f"{preamble_path}: preambles may only contain YAML comments, found {line!r}")
    return preamble


def _expected_content(check: str, assets_dir: Path, contents: str) -> str:
    """Prepend the check's preamble, if any, to the rendered contents.

    The optional `conf_preamble.txt` next to the spec keeps free-form comments that
    cannot be expressed in the spec format (e.g. the "This file is overwritten upon
    Agent upgrade" banner or a description of the check behavior).
    """
    preamble = _preamble_or_none(assets_dir / check / PREAMBLE_FILE_NAME)
    if preamble is None:
        return contents
    return f"{preamble}\n\n{contents}"


def sync_specs(
    assets_dir: Path, conf_dir: Path, write: bool = False, check: str | None = None, render_func=_render_spec_via_ddev
) -> SyncResult:
    """Compare (or rewrite with `write`) the configuration files of every check with a spec.

    `render_func(check, spec_path)` is the renderer; it is a parameter so tests can
    exercise the sync logic without datadog-checks-dev installed.
    """
    result = SyncResult()

    if not assets_dir.is_dir():
        result.failures.append(f"{assets_dir}: configuration specs directory not found")
        return result

    spec_checks = sorted(d.name for d in assets_dir.iterdir() if d.is_dir() and (d / "spec.yaml").is_file())
    if check is not None:
        if check not in spec_checks:
            result.failures.append(f"{assets_dir / check / 'spec.yaml'}: no spec file found for check {check!r}")
            return result
        spec_checks = [check]
    result.check_count = len(spec_checks)

    for check in spec_checks:
        spec_path = assets_dir / check / "spec.yaml"
        rendered_files, errors = render_func(check, spec_path)
        result.failures.extend(errors)

        # The agent loads conf.yaml.default on every install, so whenever a check
        # ships one the spec must render it; rendering only a conf.yaml.example
        # would leave the active configuration unchecked.
        if (conf_dir / f"{check}.d" / "conf.yaml.default").is_file() and "conf.yaml.default" not in rendered_files:
            result.failures.append(
                f"{check} ships a conf.yaml.default, but its spec does not render one."
                f"\n    Fix: add `example_name: conf.yaml.default` to the file entry of {spec_path}"
            )
            # The spec's file naming is wrong: don't render anything from it
            # (e.g. a conf.yaml.example) until it is fixed.
            continue

        for rendered_name, contents in rendered_files.items():
            target = conf_dir / f"{check}.d" / rendered_name

            try:
                expected = _expected_content(check, assets_dir, contents)
            except ValueError as exc:
                result.failures.append(str(exc))
                continue
            except OSError as exc:
                result.failures.append(f"{target}: unable to read the check preamble: {exc}")
                continue

            try:
                if not target.is_file():
                    if rendered_name == "conf.yaml.default":
                        # Unlike conf.yaml.example, a conf.yaml.default is loaded by the
                        # agent on every install, so creating one enables the check by
                        # default. Never auto-create it, shipping a default config is a
                        # deliberate change.
                        result.failures.append(
                            f"{target} is missing. A conf.yaml.default is loaded by the agent on every install,"
                            " so the check would be enabled by default; this task does not create one."
                            " Create the file manually if shipping a default configuration is intended."
                        )
                    elif write:
                        target.parent.mkdir(parents=True, exist_ok=True)
                        target.write_text(expected, encoding="utf-8")
                        result.actions.append(f"Wrote {target}")
                    else:
                        result.failures.append(
                            f"{target} is missing, run `dda inv checks.spec-sync --write` to create it"
                        )
                elif target.read_text(encoding="utf-8") != expected:
                    if write:
                        target.write_text(expected, encoding="utf-8")
                        result.actions.append(f"Updated {target}")
                    else:
                        diff = "\n".join(
                            difflib.unified_diff(
                                target.read_text(encoding="utf-8").splitlines(),
                                expected.splitlines(),
                                fromfile=str(target),
                                tofile=f"rendered from {spec_path}",
                                lineterm="",
                            )
                        )
                        result.failures.append(
                            f"{target} is not in sync with {spec_path}, run `dda inv checks.spec-sync --write`:\n{diff}"
                        )
            except OSError as exc:
                result.failures.append(f"{target}: unable to read or write the configuration file: {exc}")
    return result


@task(
    help={
        "check": "Only validate the spec of this check (e.g. `cpu`).",
        "write": "Rewrite the configuration files to match the specs, like `ddev validate config --sync`.",
    }
)
def spec_sync(ctx: Context, check: str | None = None, write: bool = False):
    """Validate that check specs and their default configuration files are in sync.

    The spec file `cmd/agent/dist/assets/<check>/spec.yaml` is the source of truth
    for the check configuration schema. This task renders the expected default
    configuration file from the spec (with datadog-checks-dev, the same renderer
    as integrations-core's `ddev validate config`) and compares it with
    `cmd/agent/dist/conf.d/<check>.d/conf.yaml.default` (or `conf.yaml.example`).

    Fails when a file is missing, out of sync, or the spec is invalid. Use
    `--write` to regenerate the configuration files.

    Example: `dda inv -- -e checks.spec-sync --write`
    """
    result = sync_specs(ASSETS_DIR, CONF_DIR, write=write, check=check)

    for action in result.actions:
        print(color_message(action, Color.GREEN))

    if result.failures:
        for failure in result.failures:
            print(color_message(failure, Color.RED))
        raise Exit(color_message(f"{len(result.failures)} failure(s)", Color.RED), code=1)

    print(color_message(f"All {result.check_count} spec(s) are valid and in sync", Color.GREEN))
