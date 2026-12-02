"""Provides helper functions for invoking Bazel commands."""

from __future__ import annotations

import asyncio
import codecs
import json
import os
import platform
import shutil
import subprocess
import sys
import tempfile
from collections.abc import Callable, Iterable
from pathlib import Path
from typing import IO, Any, NamedTuple
from urllib.parse import urlparse
from urllib.request import url2pathname

from tasks.flavor import FipsBackend
from tasks.libs.common.color import color_message
from tasks.libs.common.utils import get_repo_root, join_command
from tasks.libs.types.arch import Arch


class Label(NamedTuple):
    """Component parts of a Bazel label."""

    repo: str | None
    package: str
    name: str | None


def split_label(label: str) -> Label:
    """Split a Bazel label into its component parts.

    The canonical format is ``@@repo//package/path:name``, where the repo
    prefix is optional and may carry one or two leading ``@`` characters.

    Returns a :class:`Label` namedtuple with:
    - ``repo``: the repository name, or ``None`` when absent (main workspace).
    - ``package``: the package path (empty string ``""`` for root labels such
      as ``//:foo``).
    - ``name``: the target name after ``:``, or ``None`` when omitted.
    """
    repo = None

    if label.startswith('@'):
        # Strip one or two leading '@' characters to reach "repo//…"
        rest = label.lstrip('@')
        slash_idx = rest.find('//')
        if slash_idx >= 0:
            repo_part = rest[:slash_idx]
            # Empty repo part (e.g. "@//" or "@@//") means the main workspace
            repo = repo_part if repo_part else None
            label = rest[slash_idx:]

    # label is now "//package:name" or "//package"
    if label.startswith('//'):
        label = label[2:]

    colon_idx = label.find(':')
    if colon_idx >= 0:
        package = label[:colon_idx]
        name = label[colon_idx + 1 :]
    else:
        package = label
        name = None

    return Label(repo=repo, package=package, name=name)


def package_from_path(path: str) -> str:
    """Return the Bazel package string corresponding to a filesystem path.

    - Relative paths are normalised: backslashes become forward slashes and
      any leading ``./`` is removed.
    - Absolute paths are made relative to the workspace root.

    Forward slashes are always used in the result, regardless of OS.
    """

    # Normalise backslashes to forward slashes before constructing Path so
    # that Windows-style separators are treated as directory separators on all
    # platforms (on POSIX, Path does not interpret '\' as a separator).
    normalised = path.replace('\\', '/')
    p = Path(normalised)
    if p.is_absolute():
        p = p.relative_to(get_repo_root())

    result = p.as_posix()
    # Path('.') represents "current directory" (i.e. the root package)
    if result == '.':
        return ''
    return result


def is_bazel_workspace() -> bool:
    """Whether the current directory is a Bazel workspace.

    Branches that predate the Bazel migration (e.g. Agent 6, handled by release tasks running from main) have no
    `MODULE.bazel`, so Bazel targets cannot be used there.
    """
    return os.path.exists("MODULE.bazel")


def bazel_not_found_message(color: str) -> str:
    return color_message("Please run `inv install-tools` for `bazel` support!", color)


def _run_command(
    cmd: tuple[str, ...],
    *,
    capture_stderr: bool,
    capture_stdout: bool,
    capture_for_result: bool,
    env: dict[str, str] | None,
    input: str | None,
) -> subprocess.CompletedProcess[str]:
    # Merge the provided `env` with the current outside environment.
    subprocess_env = {**os.environ, **env} if env else None

    if capture_for_result:
        return _run_command_with_tee(
            cmd,
            input=input,
            env=subprocess_env,
            tee_stdout=not capture_stdout,
            tee_stderr=not capture_stderr,
        )

    return subprocess.run(
        cmd,
        env=subprocess_env,
        input=input,
        stdin=subprocess.DEVNULL if input is None else None,
        stdout=subprocess.PIPE if capture_stdout else None,
        stderr=subprocess.PIPE if capture_stderr else None,
        encoding="utf-8",
        errors="backslashreplace",
    )


async def _collect_output(
    stream: asyncio.StreamReader,
    sink: IO[str] | None,
) -> str:
    decoder = codecs.getincrementaldecoder("utf-8")("backslashreplace")
    chunks: list[str] = []
    while data := await stream.read(8192):
        chunk = decoder.decode(data)
        chunks.append(chunk)
        if sink is not None:
            sink.write(chunk)
            sink.flush()

    tail = decoder.decode(b"", final=True)
    if tail:
        chunks.append(tail)
        if sink is not None:
            sink.write(tail)
            sink.flush()

    return "".join(chunks)


async def _run_command_with_tee_async(
    cmd: tuple[str, ...],
    *,
    input: str | None,
    env: dict[str, str] | None,
    tee_stdout: bool,
    tee_stderr: bool,
) -> subprocess.CompletedProcess[str]:
    proc = await asyncio.create_subprocess_exec(
        *cmd,
        env=env,
        stdin=asyncio.subprocess.PIPE if input is not None else subprocess.DEVNULL,
        stdout=asyncio.subprocess.PIPE,
        stderr=asyncio.subprocess.PIPE,
    )

    # Manage stdout and stderr in separate async tasks that tee output while collecting it.
    output_tasks = [
        asyncio.create_task(_collect_output(proc.stdout, sys.stdout if tee_stdout else None)),
        asyncio.create_task(_collect_output(proc.stderr, sys.stderr if tee_stderr else None)),
    ]

    # Feed input to the process stdin
    if input is not None and proc.stdin is not None:
        try:
            proc.stdin.write(input.encode("utf-8"))
            await proc.stdin.drain()
        except (BrokenPipeError, ConnectionResetError):
            pass
        finally:
            proc.stdin.close()
            await proc.stdin.wait_closed()

    returncode = await proc.wait()
    stdout, stderr = await asyncio.gather(*output_tasks)

    return subprocess.CompletedProcess(cmd, returncode, stdout, stderr)


def _run_command_with_tee(
    cmd: tuple[str, ...],
    *,
    input: str | None,
    env: dict[str, str] | None,
    tee_stdout: bool,
    tee_stderr: bool,
) -> subprocess.CompletedProcess[str]:
    return asyncio.run(
        _run_command_with_tee_async(
            cmd,
            input=input,
            env=env,
            tee_stdout=tee_stdout,
            tee_stderr=tee_stderr,
        )
    )


def bazel(
    *args: str,
    allowed_exit_codes: frozenset[int] = frozenset(),
    capture_stderr: bool = False,
    capture_output: bool = False,
    env: dict[str, str] | None = None,
    fips_backend: FipsBackend = FipsBackend.none,
    ignore_errors: bool = False,
    input: str | None = None,
) -> str | subprocess.CompletedProcess[str]:
    """Execute a bazel command.

    allowed_exit_codes: nonzero exit codes to tolerate, keeping the command's live output and
        returning normally instead of failing fast.  Inert when `ignore_errors` is set, since the
        caller then decides what to do with the raw `CompletedProcess`.
    env: environment variables when passing them through the corresponding Bazel `--*_env=` flags is not suitable.
    input: text to pass to the Bazel subprocess stdin.
    ignore_errors: do not fail fast, but instead return the raw `CompletedProcess`, whether the Bazel command
        succeeded or not.
    """

    if capture_output and capture_stderr and not ignore_errors:
        raise ValueError("Capturing both stdout and stderr requires ignore_errors to return both.")

    if not (bazelisk := shutil.which("bazelisk")):  # `/usr/bin/bazel` may otherwise take precedence in DD Workspaces
        raise SystemExit(bazel_not_found_message("red"))
    cmd = (bazelisk, *_insert_omnibazel_flags(args, fips_backend))
    cmdline = join_command(cmd)
    print(color_message(cmdline.replace(bazelisk, "bazel", 1), "bold"), file=sys.stderr)  # brevity: abspath -> bazel

    completed = _run_command(
        cmd,
        capture_stderr=capture_stderr,
        capture_stdout=capture_output,
        capture_for_result=ignore_errors,
        env=env,
        input=input,
    )
    if ignore_errors:
        return completed
    if completed.returncode != 0 and completed.returncode not in allowed_exit_codes:
        if capture_stderr:
            sys.stderr.write(completed.stderr)
        raise SystemExit(completed.returncode)
    if capture_stderr:
        return completed.stderr
    return completed.stdout if capture_output else ""


def _normalize_label(label: str) -> Label:
    """Normalize a Bazel label so shorthand and canonical forms compare equal."""
    parts = split_label(label)
    name = parts.name if parts.name is not None else parts.package.rsplit("/", 1)[-1]
    return Label(repo=parts.repo, package=parts.package, name=name)


def _existing_bep_path(args: list[str]) -> Path | None:
    for i, arg in enumerate(args):
        if arg.startswith("--build_event_json_file="):
            return Path(arg.split("=", 1)[1])
        if arg == "--build_event_json_file" and i + 1 < len(args):
            return Path(args[i + 1])
    return None


def _resolve_bep_file(file_entry: dict[str, Any], get_execroot: Callable[[], str]) -> str:
    path_prefix = file_entry.get("pathPrefix")
    name = file_entry.get("name", "")
    uri = file_entry.get("uri", "")
    if path_prefix:
        # Generated output under execroot (e.g. bazel-out/<cfg>/bin/<name>).
        # Prefer pathPrefix + name over uri so remote cache hits with bytestream:// URIs
        # still resolve to the materialized local path under execution_root, without
        # depending on convenience symlinks that CI disables (--symlink_prefix=/dev/null).
        return os.path.join(get_execroot(), *path_prefix, name)
    if isinstance(uri, str) and uri.startswith("file://"):
        return url2pathname(urlparse(uri).path)
    if name:
        return os.path.join(get_execroot(), name)
    raise SystemExit(f"Could not resolve Bazel output file from BEP entry: {file_entry!r}")


def _parse_bep_outputs(bep_path: Path, fallback_execroot: Callable[[], str]) -> dict[Label, list[str]]:
    """Parse a Bazel BEP NDJSON file and return each target's default output paths."""
    local_exec_root: str | None = None
    named_sets: dict[str, dict[str, Any]] = {}
    target_filesets: dict[Label, list[str]] = {}

    with bep_path.open(encoding="utf-8") as f:
        for line in f:
            line = line.strip()
            if not line:
                continue
            event = json.loads(line)
            eid = event.get("id", {})
            if "workspace" in eid:
                local_exec_root = event.get("workspaceInfo", {}).get("localExecRoot") or local_exec_root
            elif "namedSet" in eid:
                set_id = eid["namedSet"].get("id")
                if set_id is not None:
                    named_sets[set_id] = event.get("namedSetOfFiles", {})
            elif "targetCompleted" in eid:
                tc_id = eid["targetCompleted"]
                if "aspect" in tc_id:
                    continue
                label_str = tc_id.get("label")
                if not label_str:
                    continue
                norm = _normalize_label(label_str)
                roots = target_filesets.setdefault(norm, [])
                for group in event.get("completed", {}).get("outputGroup", []):
                    if group.get("name") == "default":
                        roots.extend(fs["id"] for fs in group.get("fileSets", []) if "id" in fs)

    def get_execroot() -> str:
        nonlocal local_exec_root
        if not local_exec_root:
            local_exec_root = fallback_execroot()
        return local_exec_root

    outputs_by_label: dict[Label, list[str]] = {}
    for norm, root_ids in target_filesets.items():
        resolved: list[str] = []
        seen_paths: set[str] = set()
        visited_sets: set[str] = set()
        stack = list(reversed(root_ids))
        while stack:
            set_id = stack.pop()
            if set_id in visited_sets:
                continue
            visited_sets.add(set_id)
            ns = named_sets.get(set_id)
            if not ns:
                continue
            for file_entry in ns.get("files", []):
                path = _resolve_bep_file(file_entry, get_execroot)
                if path not in seen_paths:
                    seen_paths.add(path)
                    resolved.append(path)
            child_ids = [child["id"] for child in ns.get("fileSets", []) if "id" in child]
            stack.extend(reversed(child_ids))
        outputs_by_label[norm] = resolved

    return outputs_by_label


def bazel_build_outputs(
    targets: Iterable[str],
    args: list[str] | None = None,
    fips_backend: FipsBackend = FipsBackend.none,
) -> dict[str, list[str]]:
    """Build targets in one Bazel invocation and return each target's default output paths.

    Reads output paths from Bazel's Build Event Protocol (--build_event_json_file) emitted
    by the build itself, avoiding follow-up per-target cquery and info invocations.
    """
    target_list = list(targets)
    if not target_list:
        return {}
    args = list(args or [])

    existing_bep = _existing_bep_path(args)
    if existing_bep is not None:
        bep_path = existing_bep
        build_args = (*target_list, *args)
        cleanup = False
    else:
        with tempfile.NamedTemporaryFile(prefix="bazel-bep-", suffix=".json", delete=False) as tmp:
            bep_path = Path(tmp.name)
        build_args = (f"--build_event_json_file={bep_path}", *target_list, *args)
        cleanup = True

    try:
        bazel("build", *build_args, fips_backend=fips_backend)
        outputs_by_label = _parse_bep_outputs(
            bep_path,
            fallback_execroot=lambda: bazel(
                "info", "execution_root", capture_output=True, fips_backend=fips_backend
            ).strip(),
        )
    finally:
        if cleanup:
            bep_path.unlink(missing_ok=True)

    return {target: outputs_by_label.get(_normalize_label(target), []) for target in target_list}


def _single_bazel_output(target: str, outputs: list[str]) -> str:
    if len(outputs) != 1:
        raise SystemExit(f"Expected exactly one output file for Bazel target {target!r}, got: {outputs!r}")
    return outputs[0]


def _install_bazel_binary(src: str, bin_path: str, embedded_path: str | None = None) -> None:
    os.makedirs(os.path.dirname(bin_path), exist_ok=True)
    shutil.copy2(src, bin_path)
    os.chmod(bin_path, 0o755)
    uid = os.environ.get("HOST_UID", "-1")
    gid = os.environ.get("HOST_GID", "-1")
    if uid != "-1" and gid != "-1":
        os.chown(bin_path, int(uid), int(gid))

    if embedded_path:
        # `bazel run` executes with the execution root as cwd, not the caller's cwd,
        # so bin_path must be absolute for the tool to find it.
        bazel("run", "//bazel/rules:replace_prefix", "--", "--prefix", embedded_path, os.path.abspath(bin_path))


def build_binary_with_bazel(
    target: str,
    args: list[str] | None = None,
    bin_path: str = None,
    embedded_path: str | None = None,
    fips_backend: FipsBackend = FipsBackend.none,
) -> None:
    """Build a Bazel target and copy its output to bin_path.

    Args:
        target: Bazel target
        args: extra arguments passed to the build invocation
        bin_path: path to copy the binary to. None for no copy.
        embedded_path: directory holding shared libraries the binary links
        against.
        When set, rewrites the copied binary's RPATH to point there instead of
        Bazel's sandbox paths.
    """
    outputs_by_target = bazel_build_outputs([target], args=args, fips_backend=fips_backend)
    src = _single_bazel_output(target, outputs_by_target[target])

    if bin_path:
        _install_bazel_binary(src, bin_path, embedded_path)


def build_binaries_with_bazel(
    dest_by_target: dict[str, str],
    args: list[str] | None = None,
    embedded_path: str | None = None,
    fips_backend: FipsBackend = FipsBackend.none,
) -> None:
    """Build many Bazel targets in one invocation and copy each output.

    dest_by_target maps labels to destination paths.
    """
    if not dest_by_target:
        return
    outputs_by_target = bazel_build_outputs(dest_by_target, args=args, fips_backend=fips_backend)
    for target, bin_path in dest_by_target.items():
        _install_bazel_binary(_single_bazel_output(target, outputs_by_target[target]), bin_path, embedded_path)


def _insert_omnibazel_flags(args: tuple[str, ...], fips_backend: FipsBackend) -> tuple[str, ...]:
    """Insert either --platforms for the given FIPS backend or --//packages/agent:flavor, then --//:install_dir and
    --//:output_config_dir, pinned from the corresponding omnibus build environment variables.
    💡 Mirrors `omnibazel_flags` in omnibus/lib/ostools.rb.
    """
    flags = []
    if fips_backend == FipsBackend.msgo:
        flags.append(f"--platforms=//bazel/platforms:{platform.system().lower()}_{Arch.local().bazel_cpu}_fips")
    elif fips_backend != FipsBackend.none:
        raise NotImplementedError(f"Bazel does not support --fips-backend={fips_backend} yet.")
    elif (agent_flavor := os.environ.get("AGENT_FLAVOR")) == "fips":
        raise ValueError("AGENT_FLAVOR=fips but fips_backend=FipsBackend.none: missing fips_backend=FipsBackend.msgo?")
    elif agent_flavor:
        flags.append(f"--//packages/agent:flavor={agent_flavor}")
    if install_dir := os.environ.get("INSTALL_DIR"):
        # In macos, omnibus install_dir is the build location, which is different from the expected install location
        if platform.system() == "Darwin":
            flags.append("--//:install_dir=/opt/datadog-agent")
        else:
            flags.append(f"--//:install_dir={install_dir}")
        flags.append(f"--//:output_config_dir={os.environ.get("OUTPUT_CONFIG_DIR", "")}")
    if not flags:
        return args
    # insert flags right after the bazel command, preserving startup options before it and subcommand arguments after it
    index = next((i for i, a in enumerate(args, 1) if not a.startswith("-")), len(args))
    return (*args[:index], *flags, *args[index:])
