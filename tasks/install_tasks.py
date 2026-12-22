import multiprocessing
import os
import subprocess
import sys
from pathlib import Path
from time import sleep

from invoke import Context, Exit, task

from tasks.libs.common.color import Color, color_message
from tasks.libs.common.go import download_go_dependencies
from tasks.libs.common.utils import environ, get_gobin, gitlab_section, link_or_copy

TOOL_LIST = [
    'github.com/bazelbuild/bazelisk',
    'github.com/wadey/gocovmerge',
    'github.com/uber-go/gopatch',
    'golang.org/x/perf/cmd/benchstat',  # dda inv logs-tokenizer.bench-compare
    'gotest.tools/gotestsum',
]

TOOLS = {
    'internal/tools': TOOL_LIST,
}


def _install_tool(args):
    """Worker function to install a single Go tool via subprocess."""
    path, tool, env, verbose = args
    cmd = ['go', 'install']
    if verbose:
        cmd.append('-x')
    cmd.append(tool)
    result = subprocess.run(cmd, cwd=path, env=env, capture_output=True, text=True)
    if result.returncode != 0 and sys.platform == 'win32' and 'being used by another process' in result.stderr:
        _dump_sharing_violation(tool, result.stderr)
    return path, tool, result.returncode, result.stdout, result.stderr


def _dump_sharing_violation(tool, stderr):
    """DEBUG (do not merge): print who holds a GOROOT file that `go install` could not open."""
    import re
    import time

    try:
        import psutil
    except ImportError:
        psutil = None

    match = re.search(r'open (\S+): The process cannot access the file', stderr)
    locked = match.group(1) if match else None
    out = [f"=== DEBUG sharing violation for {tool}: {locked} at {time.strftime('%H:%M:%S')}"]
    try:
        import winreg

        with winreg.OpenKey(winreg.HKEY_LOCAL_MACHINE, r'SOFTWARE\Microsoft\Windows NT\CurrentVersion') as k:
            build = winreg.QueryValueEx(k, 'CurrentBuildNumber')[0]
            ubr = winreg.QueryValueEx(k, 'UBR')[0]
        out.append(f"container registry build: 10.0.{build}.{ubr}; kernel: {sys.getwindowsversion()}")
    except Exception as e:  # noqa: BLE001
        out.append(f"build info failed: {e}")
    if locked and psutil:
        target = os.path.normcase(os.path.abspath(locked))
        holders = []
        for p in psutil.process_iter(['pid', 'name', 'create_time', 'cmdline']):
            try:
                files = [f.path for f in p.open_files()]
            except Exception:  # noqa: BLE001
                continue
            same_dir = [f for f in files if os.path.normcase(f).startswith(os.path.dirname(target))]
            if any(os.path.normcase(f) == target for f in files) or same_dir:
                info = p.info
                holders.append(f"pid={info['pid']} name={info['name']} cmd={info['cmdline']} files={same_dir[:5]}")
        out.append(f"in-container processes with the file or its directory open: {holders or 'NONE'}")
        # How long does the lock last? Retry the same kind of open (read, share read+write) for up to 90s.
        start = time.monotonic()
        while True:
            try:
                with open(locked, 'rb'):
                    out.append(f"file opened OK after {time.monotonic() - start:.1f}s")
                break
            except PermissionError as e:
                if time.monotonic() - start > 90:
                    out.append(f"still locked after 90s: {e}")
                    break
                time.sleep(1)
    if psutil:
        procs = [f"{p.info['pid']}:{p.info['name']}" for p in psutil.process_iter(['pid', 'name'])]
        out.append("process list: " + "; ".join(procs))
    print("\n".join(out), flush=True)


@task
def download_tools(ctx):
    """Download all Go tools for testing."""
    print(color_message("This command is deprecated, please use `install-tools` instead", Color.ORANGE))
    with environ({'GO111MODULE': 'on'}):
        download_go_dependencies(ctx, paths=list(TOOLS.keys()))


@task
def install_tools(ctx: Context, max_retry: int = 3, verbose: bool = False):
    """Install all Go tools for testing."""
    with gitlab_section("Installing Go tools", collapsed=True):
        env = {**os.environ, 'GO111MODULE': 'on'}
        if os.getenv('DD_CC'):
            env['CC'] = os.getenv('DD_CC')
        if os.getenv('DD_CXX'):
            env['CXX'] = os.getenv('DD_CXX')

        pending = [(path, tool) for path, tools in TOOLS.items() for tool in tools]
        for attempt in range(max_retry):
            last = attempt == max_retry - 1

            with multiprocessing.Pool() as pool:
                results = pool.map(_install_tool, [(path, tool, env, verbose) for path, tool in pending])

            failed = [(path, tool) for path, tool, rc, _, _ in results if rc != 0]
            if last:
                for path, tool, rc, stdout, stderr in results:
                    if verbose and (stdout or stderr):
                        print(f"[{tool}]\n{stdout}{stderr}")
                    elif rc != 0:
                        print(f"Failed to install {tool} (in {path}):\n{stderr}")
            elif failed:
                wait = 10**attempt
                failed_names = [tool.rsplit('/', 1)[-1] for _, tool in failed]
                print(
                    f"[{attempt + 1} / {max_retry}] {len(failed)} tool(s) failed, retrying in {wait}s: {failed_names}"
                )
                sleep(wait)
            pending = failed

        if pending:
            failed_list = '\n'.join(f"  {path}: {tool}" for path, tool in pending)
            raise Exit(f"Failed to install tools:\n{failed_list}", code=1)

        for bazelisk in Path(get_gobin(ctx)).glob('bazelisk*'):
            link_or_copy(bazelisk, bazelisk.with_stem(bazelisk.stem.replace('isk', '')))


@task
def install_shellcheck(ctx, version="0.8.0", destination="/usr/local/bin"):
    """
    Installs the requested version of shellcheck in the specified folder (by default /usr/local/bin).
    Required to run the shellcheck pre-commit hook.
    """

    if sys.platform == 'win32':
        print("shellcheck is not supported on Windows")
        raise Exit(code=1)
    if sys.platform.startswith('darwin'):
        platform = "darwin"
    if sys.platform.startswith('linux'):
        platform = "linux"

    ctx.run(
        f"wget -qO- \"https://github.com/koalaman/shellcheck/releases/download/v{version}/shellcheck-v{version}.{platform}.x86_64.tar.xz\" | tar -xJv -C /tmp"
    )
    ctx.run(f"cp \"/tmp/shellcheck-v{version}/shellcheck\" {destination}")
    ctx.run(f"rm -rf \"/tmp/shellcheck-v{version}\"")


@task
def install_rust_license_tool(ctx):
    """
    Install dd-rust-license-tool and cargo-deny for Rust license verification.
    Required to run the lint-rust-licenses task.
    """
    ctx.run("cargo install dd-rust-license-tool@1.0.6 --locked")
    ctx.run("cargo install cargo-deny@0.19.4 --locked")


@task
def install_devcontainer_cli(ctx):
    """
    Install the devcontainer CLI
    """
    ctx.run("npm install -g @devcontainers/cli@0.86.0")
