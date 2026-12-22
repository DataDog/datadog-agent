from __future__ import annotations

import os
import os.path
import platform
import re
import shutil
import subprocess
import sys
from concurrent.futures import ThreadPoolExecutor, as_completed
from pathlib import Path
from time import sleep

from invoke.context import Context, MockContext
from invoke.exceptions import Exit

from tasks.flavor import FipsBackend
from tasks.libs.build.bazel import bazel
from tasks.libs.common.color import color_message
from tasks.libs.common.retry import run_command_with_retry
from tasks.libs.common.utils import join_command, msgo_embedded_lib_rpath, timed
from tasks.schema.generate import schema_codegen


def download_go_dependencies(
    ctx: Context, paths: list[str], verbose: bool = False, max_retry: int = 3, max_workers: int = 8
):
    """
    Download and tidy Go dependencies for all modules in parallel.

    Args:
        ctx: Invoke context
        paths: List of paths to Go modules
        verbose: Enable verbose output
        max_retry: Maximum retries per module (uses exponential backoff: 10s, 100s, 1000s)
        max_workers: Maximum parallel workers (default: 8)
    """
    if not paths:
        return

    if max_retry < 1:
        max_retry = 1

    verbosity = ' -x' if verbose else ''
    cmd = f"go mod download{verbosity} && go mod tidy{verbosity}"

    # Sequential path for MockContext (tests) - ctx.run() isn't thread-safe
    if isinstance(ctx, MockContext) or max_workers == 1:
        for path in paths:
            with ctx.cd(path):
                run_command_with_retry(ctx, cmd, max_retry=max_retry)
        return

    # Parallel path for production - uses subprocess
    print(f"downloading dependencies for {len(paths)} modules (max {max_workers} parallel workers)")

    def process_module(path: str):
        """Process a single module. Raises Exit on failure after retries."""
        result = None
        for attempt in range(max_retry):
            result = subprocess.run(cmd, shell=True, cwd=path, capture_output=True, text=True)
            if result.returncode == 0:
                if verbose:
                    print(f"  [ok] {path}")
                return
            if attempt < max_retry - 1:
                wait = 10 ** (attempt + 1)
                print(f"  [{attempt + 1}/{max_retry}] Failed `{cmd}` in {path}, retrying in {wait}s")
                sleep(wait)
        error_output = result.stderr or result.stdout if result else "unknown error"
        raise Exit(f"go mod failed for {path}: {error_output}", code=1)

    with timed("go mod download && go mod tidy"):
        with ThreadPoolExecutor(max_workers=max_workers) as executor:
            futures = [executor.submit(process_module, path) for path in paths]
            for future in as_completed(futures):
                future.result()  # Raises if module failed


# Linux FIPS flavors disable X25519 and X25519MLKEM768 (Microsoft Go's ms_tlsx25519 setting): Go computes the X25519
# half of X25519MLKEM768 outside the OpenSSL FIPS provider, which only allows X25519 inside its own hybrid. They offer
# the NIST-curve hybrids (SecP384r1MLKEM1024, SecP256r1MLKEM768) and P-curves instead, which the FIPS provider computes.
# Keep in sync with _LINUX_FIPS_X_DEFS in bazel/rules/go/go_binary.bzl.
LINUX_FIPS_GODEBUG_DEFAULT = "ms_tlsx25519=0"

# Windows FIPS flavors keep post-quantum key exchange disabled. Their FIPS module is CNG, and no FIPS-validated CNG
# release includes ML-KEM yet. On Windows versions whose CNG lacks ML-KEM, Microsoft Go still offers the hybrids and
# computes ML-KEM itself. Keep in sync with _WINDOWS_FIPS_X_DEFS in bazel/rules/go/go_binary.bzl.
WINDOWS_FIPS_GODEBUG_DEFAULT = "tlsmlkem=0"


def _with_fips_godebug_default(ldflags: str, target_os: str) -> str:
    """
    Set the default GODEBUG of a FIPS binary for ``target_os``.

    The last ``-X`` for a symbol wins, and `go build` puts the user's ``-ldflags`` after the ``-X`` it adds itself for
    go.work's ``godebug`` directives.
    """
    godebug = WINDOWS_FIPS_GODEBUG_DEFAULT if target_os == "windows" else LINUX_FIPS_GODEBUG_DEFAULT
    flag = f"-X runtime.godebugDefault={godebug}"
    return f"{ldflags} {flag}" if ldflags else flag


def _with_msgo_embedded_lib_rpath(ldflags: str, install_dir: str) -> str:
    """
    Add the Agent's embedded lib directories to the ``-r`` of a Linux msgo binary, which dlopens OpenSSL from there.

    Go's linker honors only the last ``-r``, and `get_build_flags` can already add one (rtloader), so merge every ``-r``
    into a single one, keeping the existing directories first.
    """
    rpath = []

    def collect(match: re.Match) -> str:
        rpath.extend(match.group(1).split(":"))
        return ""

    ldflags = re.sub(r"(?:^|\s)-r\s+(\S+)", collect, ldflags).strip()
    rpath.extend(msgo_embedded_lib_rpath(install_dir).split(":"))
    merged = ":".join(dict.fromkeys(path for path in rpath if path))
    return f"{ldflags} -r {merged}" if ldflags else f"-r {merged}"


def _with_pdb_extldflag(ldflags: str, bin_path: str) -> str:
    """
    Insert ``-Wl,--pdb=<abs(bin_path)>.pdb`` into the linker's external-
    linker flags so mingw ld emits a PDB next to the binary.

    `tasks/libs/common/utils.py:get_build_flags` emits its accumulated
    extldflags as a single-quoted whole arg ``'-extldflags=...'``. If
    that group is present we splice our flag in just before the closing
    quote, so the Go linker still sees one ``-extldflags=`` token (it
    honors only the last one). Otherwise we append a fresh
    ``'-extldflags=<our flag>'``.
    """
    pdb_flag = f"-Wl,--pdb={os.path.abspath(bin_path)}.pdb"
    open_marker = "'-extldflags="
    open_idx = ldflags.find(open_marker)
    if open_idx != -1:
        close_idx = ldflags.find("'", open_idx + len(open_marker))
        if close_idx != -1:
            return ldflags[:close_idx] + " " + pdb_flag + ldflags[close_idx:]
    suffix = f" '-extldflags={pdb_flag}'"
    return (ldflags + suffix) if ldflags else suffix.lstrip()


def _with_hermetic_mingw_path(ctx: Context, env: dict[str, str] | None, fips_backend: FipsBackend) -> dict[str, str]:
    """
    Prepend the Bazel hermetic MinGW (GNU ld >= 2.44) to PATH for a Windows cgo
    build, so the linker emits PDBs that Microsoft dbghelp/symstore can read. The
    build image's default mingw is ld 2.43, whose `--pdb` output those tools
    can't parse (WINA-2770).

    TODO: remove once migrated fully to the Bazel MinGW toolchain.
    """
    # bazel cquery is idempotent: it fetches/extracts @winlibs_mingw64 only if missing.
    gcc = bazel(
        "cquery", "@winlibs_mingw64//:gcc", "--output=files", capture_output=True, fips_backend=fips_backend
    ).strip()
    output_base = bazel("info", "output_base", capture_output=True, fips_backend=fips_backend).strip()
    mingw_bin = Path(output_base, gcc).parent
    path = (env or {}).get("PATH") or os.environ.get("PATH", "")
    return {**(env or {}), "PATH": f"{mingw_bin}{os.pathsep}{path}"}


def go_build(
    ctx: Context,
    entrypoint: str | Path,
    mod: str | None = None,
    race: bool = False,
    gcflags: str | None = None,
    ldflags: str | None = None,
    build_tags: list[str] | None = None,
    rebuild: bool = False,
    env: dict[str, str] | None = None,
    bin_path: str | Path | None = None,
    verbose: bool = False,
    echo: bool = False,
    check_deadcode: bool = False,
    coverage: bool = False,
    trimpath: bool = True,
    fips_backend: FipsBackend = FipsBackend.none,
    install_path: str | None = None,
) -> None:
    env = env or {}
    with_bazel = fips_backend in (FipsBackend.msgo, FipsBackend.fips140) or shutil.which("bazelisk") is not None
    if check_deadcode and not with_bazel:
        print(color_message("Ignoring check_deadcode without Bazel", "orange"), file=sys.stderr)
        check_deadcode = False

    # TODO: remove once Bazel is used to build the Agent
    schema_codegen(ctx)

    # When targeting Windows with a known output path, ensure the parent
    # directory exists and ask mingw ld to emit a PDB next to the binary
    # so cdb/WPA/xperf can resolve Go symbols. ld writes the PDB during
    # the link step — before `go build` copies the .exe to bin_path —
    # which is why the pre-create is needed.
    target_os = env.get("GOOS") or os.getenv("GOOS") or platform.system().lower()
    if bin_path and target_os == "windows":
        os.makedirs(os.path.dirname(os.path.abspath(str(bin_path))) or ".", exist_ok=True)
        if os.environ.get("DD_GO_PDB", "1") != "0":
            ldflags = _with_pdb_extldflag(ldflags or "", str(bin_path))
            if sys.platform == "win32":
                env = _with_hermetic_mingw_path(ctx, env, fips_backend)

    if fips_backend == FipsBackend.msgo and target_os == "linux":
        # Microsoft Go's OpenSSL backend dlopens libcrypto: point every binary to the Agent's embedded one, as Bazel's
        # dd_agent_go_binary does with EMBEDDED_LIB_DIRS from //:install_dir.
        if not install_path:
            raise Exit("Linux msgo builds need an install path, to load OpenSSL from its embedded/lib")
        ldflags = _with_msgo_embedded_lib_rpath(ldflags or "", install_path)

    if fips_backend == FipsBackend.msgo:
        # These are Microsoft Go defaults. BoringCrypto builds import crypto/tls/fipsonly (pkg/fips), which already
        # restricts TLS key exchange to P-256, P-384 and P-521.
        ldflags = _with_fips_godebug_default(ldflags or "", target_os)

    args = ["build"]
    if coverage:
        args += ["-cover", "-covermode=atomic"]
        build_tags = build_tags or []
        build_tags.append("e2ecoverage")
    if mod:
        args.append(f"-mod={mod}")
    if race:
        args.append("-race")
    if rebuild:
        args.append("-a")
    if verbose:
        args.append("-v")
    if echo:
        args.append("-x")
    if build_tags:
        # sort build tags to have the same order and ensure caching hits properly
        args += ["-tags", ",".join(sorted(build_tags))]
    if bin_path:
        args += ["-o", str(bin_path)]
    if gcflags:
        args.append(f"-gcflags={gcflags}")
    if check_deadcode:
        ldflags = (ldflags or "") + " -dumpdep"
    if ldflags:
        args.append(f"-ldflags={ldflags}")
    if trimpath and 'DELVE' not in os.environ:
        args.append("-trimpath")

    args.append(str(entrypoint))

    if fips_backend == FipsBackend.fips140:
        # Upstream Go's FIPS 140-3 module: link the validated snapshot and default
        # to GODEBUG=fips140=on, mirroring the fips140 Bazel SDK.
        env = env | {"GOFIPS140": "certified"}

    if fips_backend == FipsBackend.boringcrypto:
        env = env | {"GOEXPERIMENT": "boringcrypto"}

    if with_bazel:
        stderr = bazel(
            "run",
            "@rules_go//go",
            "--",
            "-C",
            os.getcwd(),
            *args,
            capture_stderr=check_deadcode,
            env=env,
            fips_backend=fips_backend,
        )
    else:  # AIX and the Docker images building the OTel agent
        ctx.run(join_command(["go", *args]), env=env)

    # whydeadcode --ignore-unrecognized-input prints dead code call stack on stdout
    # it returns 0, even if dead code elimination is disabled
    # so we check whether stdout is empty to know if dead code elimination is disabled
    if check_deadcode and (
        whydeadcode_out := bazel(
            "run",
            *(f"--run_env={k}={v}" for k, v in env.items()),
            "@com_github_aarzilli_whydeadcode//:whydeadcode",
            "--",
            "--ignore-unrecognized-input",
            input=stderr,
            capture_output=True,
            fips_backend=fips_backend,
        )
    ):
        print(
            f"dead code elimination is disabled for {os.path.basename(entrypoint)} on {sys.platform} {platform.machine()} by the following call stack (only the first one is guaranteed to be a true positive):\n{whydeadcode_out}"
        )

    if sys.platform == "win32" or bin_path is None:
        return

    if os.path.exists(bin_path):
        uid = os.environ.get("HOST_UID", "-1")
        gid = os.environ.get("HOST_GID", "-1")
        if uid != "-1" and gid != "-1":
            os.chown(bin_path, int(uid), int(gid))
