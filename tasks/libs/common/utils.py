"""
Miscellaneous functions, no tasks here
"""

from __future__ import annotations

import os
import platform
import re
import shlex
import shutil
import sys
import tempfile
import time
import traceback
import uuid
from collections.abc import Sequence
from contextlib import contextmanager
from dataclasses import dataclass
from datetime import datetime
from functools import wraps
from pathlib import Path, PurePosixPath
from subprocess import list2cmdline
from types import SimpleNamespace

import requests
from invoke.context import Context
from invoke.exceptions import Exit

from tasks.libs.common.color import Color, color_message
from tasks.libs.common.constants import ALLOWED_REPO_ALL_BRANCHES, GITHUB_REPO_NAME, REPO_PATH
from tasks.libs.common.get_payload_version import get_payload_version
from tasks.libs.common.git import get_commit_sha, get_default_branch, set_git_config
from tasks.libs.releasing.version import get_version
from tasks.libs.types.arch import Arch

if sys.platform == "darwin":
    RTLOADER_LIB_NAME = "libdatadog-agent-rtloader.dylib"
elif sys.platform == "win32":
    RTLOADER_LIB_NAME = "libdatadog-agent-rtloader.a"
else:
    RTLOADER_LIB_NAME = "libdatadog-agent-rtloader.so"
RTLOADER_HEADER_NAME = "datadog_agent_rtloader.h"


@dataclass
class TimedOperationResult:
    name: str
    # In seconds
    duration: float

    @classmethod
    def run(cls, f, name, description, **f_kwargs):
        time_start = time.perf_counter()

        with gitlab_section(description, collapsed=True):
            result = f(**f_kwargs)

        time_end = time.perf_counter()
        duration = time_end - time_start

        return result, cls(name, duration)

    def __lt__(self, other):
        if isinstance(other, TimedOperationResult):
            return self.name < other.name
        else:
            return True


class TestsNotSupportedError(Exception):
    pass


def get_all_allowed_repo_branches():
    return ALLOWED_REPO_ALL_BRANCHES


def is_allowed_repo_branch(branch):
    return branch in ALLOWED_REPO_ALL_BRANCHES


def running_in_github_actions():
    return os.environ.get("GITHUB_ACTIONS") == "true"


def running_in_gitlab_ci():
    return os.environ.get("GITLAB_CI") == "true"


def running_in_ci():
    return running_in_github_actions() or running_in_gitlab_ci()


def running_in_pyapp():
    return os.environ.get("PYAPP") == "1"


def running_in_pre_commit():
    return os.environ.get("PRE_COMMIT") == "1"


def bin_name(name):
    """
    Generate platform dependent names for binaries
    """
    if sys.platform == 'win32':
        return f"{name}.exe"
    return name


def get_distro():
    """
    Get the distro name. Windows and Darwin stays the same.
    Linux is the only one that needs to be determined using the /etc/os-release file.
    """
    system = platform.system()
    arch = platform.machine()
    if system == 'Linux' and os.path.isfile('/etc/os-release'):
        with open('/etc/os-release', encoding="utf-8") as f:
            for line in f:
                if line.startswith('ID='):
                    system = line.strip().removeprefix('ID=').replace('"', '')
                    break
    return f"{system}_{arch}".lower()


def get_goenv(ctx, var):
    return ctx.run(f"go env {var}", hide=True).stdout.strip()


def get_gopath(ctx):
    return get_goenv(ctx, "GOPATH")


def get_gobin(ctx):
    gobin = get_goenv(ctx, "GOBIN")
    if not gobin:
        gopath = get_gopath(ctx)
        gobin = os.path.join(gopath, "bin")

    return gobin


def link_or_copy(src: Path, dst: Path) -> None:
    """Create dst from src using the first available strategy: relative symlink, hardlink, absolute symlink, or copy."""
    dst.unlink(missing_ok=True)
    for strategy in (
        lambda: dst.symlink_to(src.relative_to(dst.parent, walk_up=True)),
        lambda: dst.hardlink_to(src),
        lambda: dst.symlink_to(src),
    ):
        try:
            return strategy()
        except (NotImplementedError, OSError, ValueError):
            pass
    return shutil.copy2(src, dst)


def get_rtloader_paths(embedded_path=None, rtloader_root=None):
    rtloader_lib = []
    rtloader_headers = ""
    rtloader_common_headers = ""

    for base_path in [rtloader_root, embedded_path]:
        if not base_path:
            continue

        rtloader_lib_found = False
        for candidate_path in [base_path, os.path.join(base_path, "embedded")]:
            # Keep only the first libdir that holds the lib for a given base_path, but still
            # look for headers under every candidate: a legacy lib install can be paired with
            # headers that only exist under the embedded directory.
            if not rtloader_lib_found:
                for libdir in ["lib", "lib64", "build/rtloader"]:
                    if os.path.exists(os.path.join(candidate_path, libdir, RTLOADER_LIB_NAME)):
                        rtloader_lib.append(os.path.join(candidate_path, libdir))
                        rtloader_lib_found = True
                        break

            if not rtloader_headers:
                header_path = os.path.join(candidate_path, "include")
                if os.path.exists(os.path.join(header_path, RTLOADER_HEADER_NAME)):
                    rtloader_headers = header_path

            if not rtloader_common_headers:
                common_path = os.path.join(candidate_path, "common")
                if os.path.exists(common_path):
                    rtloader_common_headers = common_path

    return rtloader_lib, rtloader_headers, rtloader_common_headers


def get_bazel_python_home(rtloader_lib):
    # The first entry is the rtloader that actually gets linked (it takes -L / rpath
    # precedence), so only infer the Python home from it.
    if not rtloader_lib:
        return None

    embedded_dir = Path(os.path.abspath(rtloader_lib[0])).parent
    if embedded_dir.name == "embedded":
        return str(embedded_dir)

    return None


def get_embedded_path():
    return get_repo_root() / "dev"


def get_rc_x509_build_path():
    """Where `dda inv` stages libdd-rc's header and static library for the cgo build.

    A build directory in the checkout, like rtloader's, so the build-only inputs
    never land in an install tree.
    """
    return get_repo_root() / "dev" / "rc-x509"


def get_repo_root():
    """
    Get the root of the repository, where the .git directory is.
    """
    import tasks

    return Path(tasks.__file__).parent.parent


def get_xcode_version(ctx):
    """
    Get the version of XCode used depending on how it's installed.
    """
    if sys.platform != "darwin":
        raise ValueError("The get_xcode_version function is only available on macOS")
    xcode_path = ctx.run("xcode-select -p", hide=True).stdout.strip()
    if xcode_path == "/Library/Developer/CommandLineTools":
        xcode_version = ctx.run("pkgutil --pkg-info=com.apple.pkg.CLTools_Executables", hide=True).stdout.strip()
        xcode_version = re.search(r"version: ([0-9.]+)", xcode_version).group(1)
        xcode_version = re.search(r"([0-9]+.[0-9]+)", xcode_version).group(1)
    elif xcode_path.startswith("/Applications/Xcode"):
        xcode_version = ctx.run(
            "xcodebuild -version | grep -Eo 'Xcode [0-9.]+' | awk '{print $2}'", hide=True
        ).stdout.strip()
    else:
        raise ValueError(f"Unknown XCode installation at {xcode_path}.")
    return xcode_version


_GOOS_TO_SYS_PLATFORM = {
    "windows": "win32",
}


def _resolve_target_platform(platform: str | None = None) -> str:
    """Return the effective target platform as a sys.platform-style string.

    If platform is explicitly provided, normalize it from GOOS format to
    sys.platform format (e.g. "windows" -> "win32"). Otherwise fall back to
    the GOOS env var, then sys.platform.
    """
    if platform is None:
        platform = os.getenv("GOOS") or sys.platform
    return _GOOS_TO_SYS_PLATFORM.get(platform, platform)


def _find_cross_compiler(target_platform: str, *compilers) -> str:
    # remove empty/None values
    compilers = list(filter(lambda cc: cc, compilers))

    # find the first compiler that is available on PATH
    for cc in compilers:
        if shutil.which(cc):
            return cc

    # fail with a clear error message
    if target_platform == "darwin":
        instr = "cloning https://github.com/tpoechtrager/osxcross.git, pulling the macos SDK from https://github.com/joseluisq/macosx-sdks/releases, building OSXcross and adding it to your PATH"
    elif target_platform == "win32":
        instr = "the mingw-w64 toolchain (eg. `apt install gcc-mingw-w64-x86-64 g++-mingw-w64-x86-64`)"
    elif target_platform == "aix":
        instr = "the AIX cross-compiler from dd/experimental/teams/agent-build/aix/toolchain/build-aix-cross.sh (requires an AIX sysroot)"
    else:
        instr = "the appropriate cross-compilation toolchain"
    print(
        color_message(
            f"Error: Couldn't find any of the following compilers on PATH: {', '.join(compilers)}. "
            f"Cross-linting for {target_platform} requires {instr}, or explicitly setting DD_CC and DD_CXX.",
            "red",
        )
    )
    raise Exit(code=1)


def get_build_flags(
    ctx: Context,
    static=False,
    install_path=None,
    run_path=None,
    embedded_path=None,
    rtloader_root=None,
    python_home_3=None,
    headless_mode=False,
    arch: Arch | None = None,
    include_python: bool = False,
    include_rc_x509: bool = False,
    target_platform: str | None = None,
):
    """
    Build the common value for both ldflags and gcflags, and return an env accordingly.

    include_rc_x509 links the Remote Config x509 client's native library, whose
    header and static archive are staged under get_rc_x509_build_path()'s include/
    and lib/.

    We need to invoke external processes here so this function need the
    Context object.
    """
    if arch is None:
        arch = Arch.from_str(os.getenv("GOARCH") or "local")
    target_platform = _resolve_target_platform(target_platform)

    gcflags = ""
    ldflags = get_version_ldflags(ctx, install_path=install_path)
    # External linker flags; needs to be handled separately to avoid overrides
    extldflags = ""
    env = {"GO111MODULE": "on"}

    if target_platform == 'win32':
        env["CGO_LDFLAGS_ALLOW"] = "-Wl,--allow-multiple-definition"
    else:
        # for pkg/ebpf/compiler on linux
        env['CGO_LDFLAGS_ALLOW'] = "-Wl,--wrap=.*"

    if embedded_path is None:
        embedded_path = get_embedded_path()

    rtloader_lib, rtloader_headers, rtloader_common_headers = get_rtloader_paths(embedded_path, rtloader_root)
    if not python_home_3:
        python_home_3 = get_bazel_python_home(rtloader_lib)

    # setting the install path, allowing the agent to be installed in a custom location
    if target_platform.startswith('linux') and install_path:
        ldflags += f"-X {REPO_PATH}/pkg/util/defaultpaths.defaultInstallPath={install_path} "

    # setting the run path
    if target_platform.startswith('linux') and run_path:
        ldflags += f"-X {REPO_PATH}/pkg/util/defaultpaths.runPath={run_path} "

    # lock down the agent to only use the symbols in the datadog-agent.map file
    # required because some go dependencies (such as go-nvml) will automatically include the --export-dynamic flag
    if target_platform.startswith('linux'):
        extldflags += f"-Wl,--version-script={get_repo_root()}/datadog-agent.map "

    # setting python homes in the code
    if include_python and python_home_3:
        ldflags += f"-X {REPO_PATH}/pkg/collector/python.pythonHome3={python_home_3} "

    # adding rtloader libs and headers to the env
    if include_python and rtloader_lib:
        if not headless_mode:
            print(
                f"--- Setting rtloader paths to lib:{','.join(rtloader_lib)} | header:{rtloader_headers} | common headers:{rtloader_common_headers}"
            )
        if target_platform == "aix":
            env['LIBPATH'] = os.environ.get('LIBPATH', '') + f":{':'.join(rtloader_lib)}"  # AIX
        env['CGO_LDFLAGS'] = os.environ.get('CGO_LDFLAGS', '') + f" -L{' -L '.join(rtloader_lib)}"

    # On AIX, libpython must be linked explicitly so that Python API symbols enter
    # the XCOFF process-global symbol table at startup (required by C extension modules).
    # Fall back to embedded_path when python_home_3 is not explicitly set, since on AIX
    # Python is installed alongside rtloader under the same embedded prefix.
    # Must follow the rtloader block: that block also writes env['CGO_LDFLAGS'] from
    # os.environ, so placing this before it would cause the python flag to be dropped.
    if include_python and target_platform == 'aix':
        aix_python_lib_path = python_home_3 or embedded_path
        if aix_python_lib_path:
            env['CGO_LDFLAGS'] = (
                env.get('CGO_LDFLAGS', os.environ.get('CGO_LDFLAGS', '')) + f" -L{aix_python_lib_path}/lib -lpython3"
            )

    if target_platform == 'win32':
        env['CGO_LDFLAGS'] = os.environ.get('CGO_LDFLAGS', '') + ' -Wl,--allow-multiple-definition'

    extra_cgo_flags = " -Werror -Wno-deprecated-declarations"
    if include_python and rtloader_headers:
        extra_cgo_flags += f" -I{rtloader_headers}"
    if include_python and rtloader_common_headers:
        extra_cgo_flags += f" -I{rtloader_common_headers}"
    # Go's default is -O2 -g, and only when CGO_CFLAGS is unset. Setting the
    # variable drops both. -O2 stays first so a later -O from the environment
    # still wins; -g stays off.
    inherited = os.environ.get('CGO_CFLAGS', '').strip()
    env['CGO_CFLAGS'] = ' '.join(flag for flag in ('-O2', inherited, extra_cgo_flags.strip()) if flag)

    if sys.platform == 'linux' and target_platform == "win32":
        # fake the minimum windows version
        env['CGO_CFLAGS'] = env['CGO_CFLAGS'] + " -D_WIN32_WINNT=0x0A00"

    if include_rc_x509:
        rc_x509_path = get_rc_x509_build_path()
        env['CGO_CFLAGS'] += f" -I{os.path.join(rc_x509_path, 'include')}"
        rc_x509_ldflags = f" -L{os.path.join(rc_x509_path, 'lib')}"
        if target_platform == 'win32':
            # The Rust library needs MinGW's libgcc unwinder, which needs
            # winpthread, and both would otherwise link as DLLs the Agent doesn't
            # ship. Link just those statically, as rustc does for a static
            # windows-gnu binary. They must follow -lrc_x509_ffi, so they go in
            # -extldflags, which Go appends after every cgo LDFLAGS (CGO_LDFLAGS
            # comes before them). Keep rc_x509_ffi_cc's linkopts in
            # deps/libdd_rc/libdd_rc.BUILD.bazel in sync.
            # TODO(agent-build): drop with the invoke build once the Agent builds with Bazel.
            extldflags += "-static-libgcc -lgcc_eh -l:libpthread.a "
        env['CGO_LDFLAGS'] = env.get('CGO_LDFLAGS', os.environ.get('CGO_LDFLAGS', '')) + rc_x509_ldflags

    # if `static` was passed ignore setting rpath, even if `embedded_path` was passed as well
    if static:
        ldflags += "-s -w -linkmode=external "
        extldflags += "-static "
    elif include_python and rtloader_lib:
        if target_platform == "darwin":
            extldflags += " ".join(f"-Wl,-rpath,{lib_path}" for lib_path in rtloader_lib) + " "
        elif target_platform != "aix":  # -r sets ELF RPATH; not valid for AIX XCOFF
            ldflags += f"-r {':'.join(rtloader_lib)} "

    if os.environ.get("DELVE"):
        gcflags = "all=-N -l"
        # if sys.platform == 'win32':
        # On windows, need to build with the extra argument -ldflags="-linkmode internal"
        # if you want to be able to use the delve debugger.
        #
        # Currently the presense of "-linkmode internal " actually causes link error which
        # is contrary to the assertions stated above and the line is temporary commented out.
        # ldflags += "-linkmode internal "
    elif os.environ.get("NO_GO_OPT"):
        gcflags = "-N -l"

    if target_platform == "darwin":
        # On macOS when using XCode 15 the -no_warn_duplicate_libraries linker flag is needed to avoid getting ld warnings
        # for duplicate libraries: `ld: warning: ignoring duplicate libraries: '-ldatadog-agent-rtloader', '-ldl'`.
        # Gotestsum sees the ld warnings as errors, breaking the test invoke task, so we have to remove them.
        # See https://indiestack.com/2023/10/xcode-15-duplicate-library-linker-warnings/
        try:
            xcode_version = get_xcode_version(ctx)
            if int(xcode_version.split('.')[0]) >= 15:
                extldflags += "-Wl,-no_warn_duplicate_libraries "
        except ValueError:
            print(
                color_message(
                    "Warning: Could not determine XCode version, not adding -no_warn_duplicate_libraries to extldflags",
                    Color.ORANGE,
                ),
                file=sys.stderr,
            )
    elif target_platform.startswith('linux'):
        # Use lazy symbol resolution to fix NVML issues on distributions with --enable-host-bind-now
        extldflags += "-Wl,-z,lazy "

    if extldflags:
        ldflags += f"'-extldflags={extldflags}' "

    if dd_cc := os.getenv("DD_CC"):
        env["CC"] = dd_cc
    if dd_cxx := os.getenv("DD_CXX"):
        env["CXX"] = dd_cxx

    # Cross-OS lint/build setup: configure cross-compilation environment
    if target_platform != sys.platform or arch.is_cross_compiling():
        env["CGO_ENABLED"] = "1"  # If we're cross-compiling, CGO is disabled by default. Ensure it's always enabled
        env["GOARCH"] = arch.go_arch

        env["CC"] = _find_cross_compiler(
            target_platform,
            os.getenv("DD_CC"),
            arch.compiler_name("gcc", target_platform),
            arch.compiler_name("clang", target_platform),
        )
        env["CXX"] = _find_cross_compiler(
            target_platform,
            os.getenv("DD_CXX"),
            arch.compiler_name("g++", target_platform),
            arch.compiler_name("clang++", target_platform),
        )
        print(f"Using CC {env['CC']} and CXX {env['CXX']} for cross-compilation")

        if target_platform == "aix":
            # Set the sysroot flag for the cross compiler
            sysroot = "/opt/aix-cross/sysroot"
            env["CGO_CFLAGS"] = env.get("CGO_CFLAGS", "") + f" --sysroot={sysroot} -maix64"
            env["CGO_LDFLAGS"] = env.get("CGO_LDFLAGS", "") + f" --sysroot={sysroot} -maix64 -Wl,-bbigtoc"

            # Go's DWARF-on-AIX support probes the external linker but fails to parse the output of
            # our gcc based cross compiler. -w skips the probe outright
            ldflags += "-w "
            # Ignore multiple definition errors
            # -brtl only for the final link: in CGO_LDFLAGS, the AIX linker records a ".." import that Go rejects
            ldflags += "-extldflags=-Wl,--allow-multiple-definition,-brtl "
    # Bazel's Go SDK follows the 64-bit kernel, so pin the armhf image's 32-bit userland, with cgo
    elif platform.machine() == "aarch64" and platform.architecture()[0] == "32bit":
        env |= {"CGO_ENABLED": "1", "GOARCH": "arm"}

    return ldflags, gcflags, env


def get_common_test_args(build_tags, failfast):
    return {
        "build_tags": ",".join(build_tags),
        "failfast": "-failfast" if failfast else "",
    }


def get_version_ldflags(ctx, install_path=None):
    """
    Compute the version from the git tags, and set the appropriate compiler
    flags
    """

    payload_v = get_payload_version()
    full_commit = get_commit_sha(ctx, short=False)
    # Keep the length in sync with bazel/rules/variables/variables.bzl.
    commit = full_commit[:8]
    version = get_version(ctx, include_git=True)
    version_url_safe = get_version(ctx, include_git=True, url_safe=True, include_pipeline_id=True)
    package_version = os.getenv('PACKAGE_VERSION', version)

    ldflags = f"-X {REPO_PATH}/pkg/version.Commit={commit} "
    ldflags += f"-X {REPO_PATH}/pkg/version.FullCommit={full_commit} "
    ldflags += f"-X {REPO_PATH}/pkg/version.AgentVersion={version} "
    ldflags += f"-X {REPO_PATH}/pkg/version.AgentPayloadVersion={payload_v} "
    if install_path:
        if sys.platform == 'win32':
            # On Windows we don't have a version in the install_path
            # so, set the package_version tag in order for Fleet Automation to detect
            # upgrade in the health check.
            # https://github.com/DataDog/dd-go/blob/cada5b3c2929473a2bd4a4142011767fe2dcce52/remote-config/apps/rc-api-internal/updater/health_check.go#L219
            package_version = version_url_safe
            # append suffix
            # TODO: what if we want a -2 ? Where does that value even come from in the pipeline?
            #       it's also hardcoded in Generate-OCIPackage.ps1
            package_version = f"{package_version}-1"
        elif sys.platform == 'darwin':
            # Fleet Automation health-checks the host against this value. Only the OCI layout,
            # <root>/datadog-packages/<product>/<version>, carries the version in the install path;
            # the .dmg is built into a staging directory such as $TMPDIR/datadog-agent-build/bin,
            # whose last component is not a version, so keep the default there.
            if PurePosixPath(install_path).parent.parent.name == "datadog-packages":
                package_version = PurePosixPath(install_path).name
        else:
            install_dir = os.path.basename(install_path)
            if install_dir != "datadog-agent":
                package_version = install_dir
    ldflags += f"-X {REPO_PATH}/pkg/version.AgentPackageVersion={package_version} "
    ldflags += f"-X {REPO_PATH}/pkg/version.AgentVersionURLSafe={version_url_safe} "
    return ldflags


def msgo_embedded_lib_rpath(install_path):
    """
    Return the -r linker argument of a Linux msgo (FIPS) binary, which dlopens OpenSSL from the embedded lib directory.

    Mirrors EMBEDDED_LIB_DIRS in bazel/rules/variables/variables.bzl, so that a binary gets the same RUNPATH whichever
    build system links it. The paths are absolute, as installed: OCI packages are built in their versioned directory,
    <root>/datadog-packages/datadog-agent/<version>, and unpacked there, and $ORIGIN is ignored for secure-execution
    processes, such as the FIPS installer's children. In those versioned directories, also look in the stable one:
    upgrades run the new installer before its version is unpacked.
    """
    rpath = [f"{install_path}/embedded/lib"]
    package_path = PurePosixPath(install_path).parent
    if package_path.parent.name == "datadog-packages":
        rpath.append(f"{package_path}/stable/embedded/lib")
    return ":".join(rpath)


@contextmanager
def timed(name="", quiet=False):
    """Context manager that prints how long it took"""
    start = time.time()
    res = SimpleNamespace()
    print(f"{name}")
    try:
        yield res
    finally:
        res.duration = time.time() - start
        if not quiet:
            print(f"{name} completed in {res.duration:.2f}s")


def clean_nested_paths(paths):
    """
    Clean a list of paths by removing paths that are included in other paths.

    Example:
    >>> clean_nested_paths(["./pkg/utils/toto", "./pkg/utils/", "./pkg", "./toto/pkg", "./pkg/utils/tata"])
    ["./pkg", "./toto/pkg"]
    """
    # sort the paths by length, so that the longest paths are at the beginning
    paths.sort()
    cleaned_paths = []
    for path in paths:
        # if the path is already included in another path, skip it
        if len(cleaned_paths) == 0:
            cleaned_paths.append(path)
        else:
            last_clean_path_splitted = cleaned_paths[-1].split("/")
            path_splitted = path.split("/")
            for idx, element in enumerate(last_clean_path_splitted):
                if idx >= len(path_splitted) or element != path_splitted[idx]:
                    cleaned_paths.append(path)
                    break

    return cleaned_paths


@contextmanager
def environ(env):
    original_environ = os.environ.copy()
    # Apply changes: support a special value "DELETE" to remove variables
    for key, value in env.items():
        if value == "DELETE":
            os.environ.pop(key, None)
        else:
            os.environ[key] = value
    try:
        yield
    finally:
        # Restore even if the body raised, so an exception doesn't leak a deleted/overridden
        # var into the rest of the process (e.g. a later nested `environ()` call).
        for var in env:
            if var in original_environ:
                os.environ[var] = original_environ[var]
            else:
                os.environ.pop(var, None)


def is_pr_context(branch, pr_id, test_name):
    if branch == get_default_branch():
        print(f"Running on {get_default_branch()}, skipping check for {test_name}.")
        return False
    if not pr_id:
        print(f"PR not found, skipping check for {test_name}.")
        return False
    return True


def set_gitconfig_in_ci(ctx):
    """
    Set username and email when runing git "write" commands in CI
    """
    if running_in_ci():
        set_git_config(ctx, 'user.name', 'github-actions[bot]')
        set_git_config(ctx, 'user.email', 'github-actions[bot]@users.noreply.github.com')


DEFAULT_GITLAB_PROJECT_URL = f"https://gitlab.ddbuild.io/{GITHUB_REPO_NAME}"


def gitlab_project_url() -> str:
    """URL of the GitLab project running this job, so links also work from mirrors of the repository."""
    return os.environ.get("CI_PROJECT_URL") or DEFAULT_GITLAB_PROJECT_URL


@contextmanager
def gitlab_section(section_name, collapsed=False, echo=False):
    """
    - echo: If True, will echo the gitlab section in bold in CLI mode instead of not showing anything
    """
    section_id = str(uuid.uuid4())
    in_ci = running_in_gitlab_ci()
    try:
        if in_ci:
            collapsed = '[collapsed=true]' if collapsed else ''
            print(
                f"\033[0Ksection_start:{int(time.time())}:{section_id}{collapsed}\r\033[0K{section_name + '...'}",
                flush=True,
            )
        elif echo:
            print(color_message(f"> {section_name}...", 'bold'))
        yield
    finally:
        if in_ci:
            print(f"\033[0Ksection_end:{int(time.time())}:{section_id}\r\033[0K", flush=True)


def retry_function(action_name_fmt, max_retries=2, retry_delay=1):
    """
    Decorator to retry a function in case of failure and print its traceback.
    - action_name_fmt: String that will be formatted with the function arguments to describe the action (for example: "Running {0}" will display "Running arg1" if the function is called with arg1 and "Refresh {0.id}" will display "Refresh 123" if the function is called with an object with an id of 123)
    """

    def decorator(f):
        @wraps(f)
        def wrapper(*args, **kwargs):
            action_name = action_name_fmt.format(*args)

            for i in range(max_retries + 1):
                try:
                    res = f(*args, **kwargs)
                    if i != 0:
                        print(color_message(f'Note: {action_name} successful after {i} retries', 'green'))

                    # Action ok
                    return res
                except KeyboardInterrupt:
                    # Let the user interrupt without retries
                    raise
                except Exception:
                    if i == max_retries:
                        print(
                            color_message(f'Error: {action_name} failed after {max_retries} retries', Color.RED),
                            file=sys.stderr,
                        )
                        # The stack trace is not printed here but the error is raised if we
                        # want to catch it above
                        raise
                    else:
                        print(
                            color_message(
                                f'Warning: {action_name} failed (retry {i + 1}/{max_retries}), retrying in {retry_delay}s',
                                Color.ORANGE,
                            ),
                            file=sys.stderr,
                        )
                        with gitlab_section(f"Retry {i + 1}/{max_retries} {action_name}", collapsed=True):
                            traceback.print_exc()
                        time.sleep(retry_delay)
                        print(color_message(f'Retrying {action_name}', 'blue'))

        return wrapper

    return decorator


def parse_kernel_version(version: str) -> tuple[int, int, int, int]:
    """
    Parse a kernel version contained in the given string and return a
    tuple with kernel version, major and minor revision and patch number
    """
    kernel_version_regex = re.compile(r'(\d+)\.(\d+)(\.(\d+))?(-(\d+))?')
    match = kernel_version_regex.search(version)
    if match is None:
        raise ValueError(f"Cannot parse kernel version from {version}")

    return (int(match.group(1)), int(match.group(2)), int(match.group(4) or "0"), int(match.group(6) or "0"))


@contextmanager
def download_to_tempfile(url, checksum=None):
    """
    Download a file from @url to a temporary file and yields the path.

    The temporary file is removed when the context manager exits.

    if @checksum is provided it will be updated with each chunk of the file
    """
    fd, tmp_path = tempfile.mkstemp()
    try:
        with requests.get(url, stream=True) as r:
            r.raise_for_status()
            with os.fdopen(fd, "wb") as f:
                # fd will be closed by context manager, so we no longer need it
                fd = None
                for chunk in r.iter_content(chunk_size=8192):
                    if checksum:
                        checksum.update(chunk)
                    f.write(chunk)
        yield tmp_path
    finally:
        if fd is not None:
            os.close(fd)
        if os.path.exists(tmp_path):
            os.remove(tmp_path)


def experimental(message):
    """
    Marks this task as experimental and prints the message.

    Note: This decorator must be placed after the `task` decorator.
    """

    def decorator(f):
        @wraps(f)
        def wrapper(*args, **kwargs):
            fname = f.__name__
            print(color_message(f"Warning: {fname} is experimental: {message}", Color.ORANGE), file=sys.stderr)

            return f(*args, **kwargs)

        return wrapper

    return decorator


def get_metric_origin(origin_product, origin_sub_product, origin_product_detail, origin_field=False):
    """
    Returns a dictionary representing metric origin metadata.

    When origin_field is True, wraps the origin data in an "origin" field,
    for dictionary-based(unstructured) calls where the API expects the "origin" wrapper.
    When origin_field is False, returns the origin data directly, suitable
    for class-based(structured) calls that handle the wrapper internally.
    """
    metric_origin = {
        "origin_product": origin_product,
        "origin_sub_product": origin_sub_product,
        "origin_product_detail": origin_product_detail,
    }
    if origin_field:
        return {"origin": metric_origin}
    return metric_origin


def agent_working_directory():
    """Returns the working directory for the current context (agent 6 / 7)."""

    from tasks.libs.common.worktree import LOCAL_DIRECTORY, WORKTREE_DIRECTORY, is_worktree

    return WORKTREE_DIRECTORY if is_worktree() else LOCAL_DIRECTORY


def is_macos():
    return sys.platform == 'darwin'


def is_linux():
    return sys.platform.startswith('linux')


def is_windows():
    return sys.platform == 'win32'


def is_installed(binary) -> bool:
    return shutil.which(binary) is not None


# Characters cmd.exe acts on rather than passing through, per
# https://learn.microsoft.com/en-us/windows-server/administration/windows-commands/cmd#remarks.
_CMD_METACHARACTERS = frozenset("&|<>^()")


def join_command(args: Sequence[str]) -> str:
    """
    Join arguments into a command line for the shell Invoke runs commands through.

    That shell is cmd.exe on Windows, where the single quotes shlex produces are literal characters
    rather than quoting.
    """
    if not is_windows():
        return shlex.join(args)

    return " ".join(_quote_for_cmd(arg) for arg in args)


def _quote_for_cmd(arg: str) -> str:
    """
    Quote a single argument so that cmd.exe passes it to the program unaltered.

    list2cmdline quotes for the C runtime's argument parsing, which leaves cmd.exe free to act on any
    metacharacter it finds outside quotes: `HEAD^...HEAD` reaches git as `HEAD...HEAD`, and a path
    such as `C:\\src\\R&D` is split at the ampersand. Double quotes suppress all of them, so add them
    to any argument list2cmdline left bare. Note that cmd.exe still expands `%VAR%` inside quotes.
    """
    quoted = list2cmdline([arg])
    if quoted.startswith('"') or not _CMD_METACHARACTERS.intersection(arg):
        return quoted

    # Adding quotes would turn a trailing backslash into an escape for the closing quote, so double
    # any trailing backslashes the way list2cmdline does when it quotes an argument itself.
    return '"{}"'.format(quoted + "\\" * (len(quoted) - len(quoted.rstrip("\\"))))


def is_conductor_scheduled_pipeline() -> bool:
    pipeline_start = datetime.fromisoformat(os.environ['CI_PIPELINE_CREATED_AT'])
    return pipeline_start.hour in [5, 6] and pipeline_start.minute < 30
