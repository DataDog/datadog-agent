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
    return path, tool, result.returncode, result.stdout, result.stderr


def _prebuild_std(path, env, verbose):
    """Compile the Go standard library into the build cache before the parallel `go install` step.

    Since Go 1.20 the standard library is not shipped precompiled, so each `go install` indexes and
    compiles the standard packages it needs, reading their sources from GOROOT. Without this step, the
    parallel installs all do that at the same time, which is the likely cause of intermittent "The
    process cannot access the file because it is being used by another process" failures on Windows
    CI. Building it once here lets the installs reuse the package index and compiled packages from
    the build cache.

    This runs in the same directory and with the same environment as `_install_tool` so that the
    build cache keys match. A failure only prints a warning: the installs can still compile what they
    need, and they report their own errors.
    """
    cmd = ['go', 'build']
    if verbose:
        cmd.append('-x')
    cmd.append('std')
    result = subprocess.run(cmd, cwd=path, env=env)
    if result.returncode != 0:
        print(
            color_message(
                f"Warning: failed to prebuild the Go standard library (in {path}), continuing with the tool installs",
                Color.ORANGE,
            )
        )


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

        for path in TOOLS:
            _prebuild_std(path, env, verbose)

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
