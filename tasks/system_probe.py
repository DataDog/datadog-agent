from __future__ import annotations

import glob
import itertools
import json
import os
import platform
import re
import shlex
import shutil
import string
import sys
import tempfile
from pathlib import Path
from subprocess import check_output

import requests
from invoke.context import Context
from invoke.exceptions import Exit
from invoke.tasks import task

from tasks.bazel import bazel_build_with_bindir
from tasks.build_tags import UNIT_TEST_TAGS, get_default_build_tags
from tasks.flavor import FipsBackend
from tasks.gotest import _minimize_bazel_patterns, _target_to_bazel_pattern
from tasks.libs.build.bazel import bazel, build_binary_with_bazel
from tasks.libs.build.ninja import NinjaWriter
from tasks.libs.common.color import color_message
from tasks.libs.common.go import go_build
from tasks.libs.common.utils import (
    REPO_PATH,
    bin_name,
    get_build_flags,
    get_common_test_args,
    get_embedded_path,
    join_command,
    parse_kernel_version,
)
from tasks.libs.types.arch import ALL_ARCHS, Arch
from tasks.schema.generate import schema_codegen

BIN_DIR = os.path.join(".", "bin", "system-probe")
BIN_PATH = os.path.join(BIN_DIR, bin_name("system-probe"))

BAZEL_TARGET = "//cmd/system-probe:system-probe"
MACOS_TESTS_TARGET = "//cmd/system-probe:macos_tests"

BPF_TAG = "bpf"
BUNDLE_TAG = "ebpf_bindata"
NPM_TAG = "npm"

TEST_PACKAGES_LIST = [
    "./cmd/system-probe/modules/...",
    "./pkg/ebpf/...",
    "./pkg/network/...",
    "./pkg/collector/corechecks/ebpf/...",
    "./pkg/discovery/module/...",
    "./pkg/process/monitor/...",
    "./pkg/dyninst/...",
    "./pkg/gpu/probe",
    "./pkg/logs/launchers/file/",
    "./pkg/privileged-logs/test/...",
    "./pkg/system-probe/config/...",
    "./comp/metadata/inventoryagent/...",
    "./pkg/util/kernel",
    "./pkg/util/kernel/headers/...",
]
TEST_PACKAGES = " ".join(TEST_PACKAGES_LIST)
# change `timeouts` in `test/new-e2e/system-probe/test-runner/main.go` if you change them here
TEST_TIMEOUTS = {
    "pkg/network/protocols": "5m",
    "pkg/network/protocols/http$": "15m",
    "pkg/network/tracer$": "55m",
    "pkg/network/usm$": "55m",
    "pkg/network/usm/tests$": "55m",
}
EMBEDDED_SHARE_DIR = os.path.join("/opt", "datadog-agent", "embedded", "share", "system-probe", "ebpf")

is_windows = sys.platform == "win32"
is_macos = sys.platform == "darwin"

arch_mapping = {
    "amd64": "x64",
    "x86_64": "x64",
    "x64": "x64",
    "i386": "x86",
    "i686": "x86",
    "aarch64": "arm64",  # linux
    "arm64": "arm64",  # darwin
}
CURRENT_ARCH = arch_mapping.get(platform.machine(), "x64")
# system-probe doesn't depend on any particular version of libpcap so use the latest one (as of 2024-10-28)
# this version should be kept in sync with the one in the agent omnibus build
LIBPCAP_VERSION = "1.10.5"

TEST_HELPER_CBINS = ["cudasample"]

RUST_BINARIES = [
    "pkg/discovery/module/rust",
]

# Rust static libraries that must be installed next to the Go source so cgo can
# link against them. Maps source package -> install destination directory.
RUST_STATIC_LIBS = {
    "pkg/discovery/module/rust": "pkg/discovery/module/rust",
}


def get_ebpf_build_dir(arch: Arch) -> Path:
    return Path("pkg/ebpf/bytecode/build") / arch.kmt_arch  # Use KMT arch names for compatibility with CI


def get_ebpf_runtime_dir() -> Path:
    return Path("pkg/ebpf/bytecode/build/runtime")


def ninja_define_ebpf_compiler(
    nw: NinjaWriter,
    kernel_release=None,
    with_unit_test=False,
    arch: Arch | None = None,
):
    if arch is not None and arch.is_cross_compiling():
        # -target ARCH is important even if we're just emitting LLVM. If we're cross-compiling, clang
        # might fail to interpret cross-arch assembly code (e.g, the headers with arm64-specific ASM code
        # of the linux kernel will fail compilation in x64 hosts due to unknown register names).
        nw.variable("target", f"-target {arch.gcc_arch} -emit-llvm")
    else:
        nw.variable("target", "-emit-llvm")
    nw.variable("ebpfflags", get_ebpf_build_flags(with_unit_test, arch=arch))
    nw.variable("kheaders", get_kernel_headers_flags(kernel_release, arch=arch))
    nw.rule(
        name="ebpfclang",
        command="/opt/datadog-agent/embedded/bin/clang-bpf -MD -MF $out.d $target $ebpfflags $kheaders $flags -c $in -o $out",
        depfile="$out.d",
    )


def ninja_define_exe_compiler(nw: NinjaWriter, compiler='clang'):
    nw.rule(
        name="exe" + compiler,
        command=f"{compiler} -MD -MF $out.d $exeflags $flags $in -o $out $exelibs",
        depfile="$out.d",
    )


@task
def build_libpcap(ctx, env: dict, arch: Arch | None = None, fips_backend: FipsBackend = FipsBackend.none):
    """Download and build libpcap as a static library in the agent dev directory.
    The library is not rebuilt if it already exists.
    """
    embedded_path = get_embedded_path()
    target_file = embedded_path / "embedded" / "lib" / "libpcap.a"
    if target_file.exists():
        version = ctx.run(f"strings {target_file} | grep -E '^libpcap version' | cut -d ' ' -f 3").stdout.strip()
        if version == LIBPCAP_VERSION:
            ctx.run(f"echo 'libpcap version {version} already exists at {target_file}'")
            return

    bazel("run", "--", "@libpcap//:install", f"--destdir={embedded_path}", fips_backend=fips_backend)
    ctx.run(f"strip -g {target_file}")
    return


def get_libpcap_cgo_flags():
    """Return CGO flags for the development tree where build_libpcap installs its output."""
    embedded_path = get_embedded_path()
    return {
        'CGO_CFLAGS': f"-I{embedded_path / 'embedded' / 'include'}",
        'CGO_LDFLAGS': f"-L{embedded_path / 'embedded' / 'lib'}",
    }


@task
def build(
    ctx,
    race=False,
    rebuild=False,
    go_mod="readonly",
    arch: str = CURRENT_ARCH,
    bundle_ebpf=False,
    strip_binary=False,
    static=False,
    fips_backend=FipsBackend.none,
    glibc=True,
    enable_bazel=False,
):
    """
    Build the system-probe
    """
    if not is_macos and not (is_windows and enable_bazel):
        build_object_files(ctx, fips_backend=fips_backend)

    build_sysprobe_binary(
        ctx,
        bundle_ebpf=bundle_ebpf,
        go_mod=go_mod,
        race=race,
        rebuild=rebuild,
        strip_binary=strip_binary,
        arch=arch,
        static=static,
        fips_backend=fips_backend,
        glibc=glibc,
        enable_bazel=enable_bazel,
    )


@task
def clean(
    ctx,
):
    clean_object_files(
        ctx,
    )
    ctx.run("go clean -cache")


@task
def build_sysprobe_binary(
    ctx,
    race=False,
    rebuild=False,
    go_mod="readonly",
    arch: str = CURRENT_ARCH,
    binary=BIN_PATH,
    install_path=None,
    bundle_ebpf=False,
    strip_binary=False,
    fips_backend=FipsBackend.none,
    static=False,
    glibc=True,
    enable_bazel=False,
) -> None:
    arch_obj = Arch.from_str(arch)

    if enable_bazel:
        if race:
            raise NotImplementedError("--enable-bazel does not support --race.")
        if bundle_ebpf:
            raise NotImplementedError("--enable-bazel does not support --bundle-ebpf.")
        if strip_binary:
            raise NotImplementedError("--enable-bazel does not support --strip-binary.")
        if static:
            raise NotImplementedError("--enable-bazel does not support --static.")
        if not glibc:
            raise NotImplementedError("--enable-bazel does not support --no-glibc.")
        if arch_obj.is_cross_compiling():
            raise NotImplementedError("--enable-bazel does not support cross-compilation.")

        bazel_args = [f"--//:install_dir={install_path}"] if install_path else []
        # abspath so a bare filename (e.g. --binary=system-probe) has a directory to create.
        build_binary_with_bazel(
            BAZEL_TARGET,
            args=bazel_args,
            bin_path=os.path.abspath(binary),
            fips_backend=fips_backend,
            require_pdb=is_windows,
        )
        return

    ldflags, gcflags, env = get_build_flags(
        ctx,
        install_path=install_path,
        arch=arch_obj,
        static=static,
    )

    build_tags = get_default_build_tags(build="system-probe", flavor=fips_backend.agent_flavor())
    if bundle_ebpf:
        build_tags.append(BUNDLE_TAG)
    if strip_binary:
        ldflags += ' -s -w'

    if static:
        build_tags.extend(["osusergo", "netgo", "static"])
        build_tags = list(set(build_tags).difference({"netcgo"}))

    if not glibc:
        build_tags = list(set(build_tags).difference({"nvml"}))

    if not is_windows and "pcap" in build_tags:
        build_libpcap(ctx, arch=arch_obj, env=env, fips_backend=fips_backend)
        cgo_flags = get_libpcap_cgo_flags()
        # append libpcap cgo-related environment variables to any existing ones
        for k, v in cgo_flags.items():
            if k in env:
                env[k] += f" {v}"
            else:
                env[k] = v

    if os.path.exists(binary):
        os.remove(binary)

    go_build(
        ctx,
        f"{REPO_PATH}/cmd/system-probe",
        mod=go_mod,
        race=race,
        rebuild=rebuild,
        build_tags=build_tags,
        bin_path=binary,
        gcflags=gcflags,
        ldflags=ldflags,
        check_deadcode=os.getenv("DEPLOY_AGENT") == "true",
        coverage=os.getenv("E2E_COVERAGE_PIPELINE") == "true",
        env=env,
        fips_backend=fips_backend,
        install_path=install_path,
    )


def get_sysprobe_test_buildtags(is_windows, bundle_ebpf):
    platform = "windows" if is_windows else "linux"
    build_tags = get_default_build_tags(build="system-probe", platform=platform)

    if not is_windows and bundle_ebpf:
        build_tags.append(BUNDLE_TAG)

    # Some flags are not supported on KMT testing, so we remove them
    # until we have extra fixes (mainly coming from the unified build images)
    temporarily_unsupported_build_tags = [
        "pcap",  # libpcap headers not supported yet, specially for cross-compilation
        "trivy",  # trivy introduces dependencies on a higher version of glibc
    ]
    for tag in temporarily_unsupported_build_tags:
        if tag in build_tags:
            build_tags.remove(tag)

    build_tags.extend(UNIT_TEST_TAGS)

    return build_tags


_GO_DURATION_RE = re.compile(r"^(?:(\d+)h)?(?:(\d+)m)?(?:(\d+)s)?$")
_BUILD_EXPR_TOKEN_RE = re.compile(r"\s*(?:(&&|\|\||[()!])|([A-Za-z0-9_.-]+))")
_DARWIN_TEST_FILE_RE = re.compile(
    r"_darwin(?:_(?:386|amd64|arm|arm64|loong64|mips|mips64|mips64le|mipsle|ppc64|ppc64le|riscv64|s390x|wasm))?_test\.go$"
)
_GO_TEST_BINARY_FLAGS = frozenset(
    {
        "bench",
        "benchmem",
        "benchtime",
        "blockprofile",
        "blockprofilerate",
        "count",
        "coverprofile",
        "cpu",
        "cpuprofile",
        "failfast",
        "fullpath",
        "fuzz",
        "fuzzminimizetime",
        "fuzztime",
        "list",
        "memprofile",
        "memprofilerate",
        "mutexprofile",
        "mutexprofilefraction",
        "outputdir",
        "paniconexit0",
        "parallel",
        "run",
        "short",
        "shuffle",
        "skip",
        "timeout",
        "trace",
        "v",
    }
)


def _has_positive_darwin_tag(expr: str) -> bool:
    tokens = [m.group(1) or m.group(2) for m in _BUILD_EXPR_TOKEN_RE.finditer(expr)]
    pos = 0

    def parse_or(negated: bool) -> bool:
        nonlocal pos
        found = parse_and(negated)
        while pos < len(tokens) and tokens[pos] == "||":
            pos += 1
            found = parse_and(negated) or found
        return found

    def parse_and(negated: bool) -> bool:
        nonlocal pos
        found = parse_unary(negated)
        while pos < len(tokens) and tokens[pos] == "&&":
            pos += 1
            found = parse_unary(negated) or found
        return found

    def parse_unary(negated: bool) -> bool:
        nonlocal pos
        if pos >= len(tokens):
            return False
        tok = tokens[pos]
        if tok == "!":
            pos += 1
            return parse_unary(not negated)
        if tok == "(":
            pos += 1
            found = parse_or(negated)
            if pos < len(tokens) and tokens[pos] == ")":
                pos += 1
            return found
        pos += 1
        return tok == "darwin" and not negated

    return parse_or(False)


def _has_darwin_build_constraint(path: Path) -> bool:
    for line in path.read_text(encoding="utf-8", errors="ignore").splitlines():
        stripped = line.strip()
        if stripped.startswith("package "):
            return False
        if stripped.startswith("//go:build"):
            return _has_positive_darwin_tag(stripped[len("//go:build") :])
    return False


def darwin_test_packages(root: Path) -> list[str]:
    """Return Gazelle Bazel test labels for system-probe packages with Darwin-specific tests."""
    scan_roots = ["cmd/system-probe", "pkg/system-probe"]
    for entry in TEST_PACKAGES_LIST:
        rel = entry.removeprefix("./").removesuffix("/...").rstrip("/")
        if rel not in scan_roots:
            scan_roots.append(rel)

    packages: set[str] = set()
    for rel_root in scan_roots:
        base_dir = root / rel_root
        if not base_dir.is_dir():
            continue
        for test_file in base_dir.rglob("*_test.go"):
            if _DARWIN_TEST_FILE_RE.search(test_file.name) or _has_darwin_build_constraint(test_file):
                pkg_dir = test_file.parent.relative_to(root).as_posix()
                packages.add(f"//{pkg_dir}:{test_file.parent.name}_test")

    return sorted(packages)


def _go_duration_seconds(value: str) -> int:
    match = _GO_DURATION_RE.match(value.strip())
    if not match or not any(match.groups()):
        raise Exit(code=1, message=f"Invalid --timeout value {value!r}: expected Go duration like '5m' or '1h30m'")
    hours, minutes, seconds = (int(group) if group else 0 for group in match.groups())
    total = hours * 3600 + minutes * 60 + seconds
    if total <= 0:
        raise Exit(code=1, message=f"Invalid --timeout value {value!r}: duration must be greater than zero")
    return total


def _test_binary_flags(extra_arguments: str) -> list[str]:
    """Rewrite `go test` testing flags into compiled test-binary `-test.<flag>` form."""
    if not extra_arguments:
        return []
    flags: list[str] = []
    for token in shlex.split(extra_arguments):
        if token.startswith("--test."):
            flags.append(token[1:])
            continue
        if token.startswith("-test."):
            flags.append(token)
            continue
        if token.startswith("-"):
            name, sep, value = token.lstrip("-").partition("=")
            if name in _GO_TEST_BINARY_FLAGS:
                flags.append(f"-test.{name}{sep}{value}")
                continue
        flags.append(token)
    return flags


def _test_macos(
    packages: str | None,
    bundle_ebpf: bool,
    output_path: str | None,
    run: str | None,
    failfast: bool,
    timeout: str | None,
    extra_arguments: str,
    bazel_args: str,
    functional: bool,
) -> None:
    if output_path:
        raise Exit(
            code=1,
            message="--output-path is not supported on macOS; use `bazel build` to build test binaries",
        )
    if bundle_ebpf:
        raise Exit(code=1, message="--bundle-ebpf is Linux-only and not supported on macOS")

    bazel_flags = ["--test_output=errors"]
    if packages is None:
        targets = [MACOS_TESTS_TARGET, BAZEL_TARGET]
    else:
        pkg_list = packages.split()
        if not pkg_list:
            raise Exit(code=1, message="--packages cannot be empty")
        bazel_flags.append("--build_tests_only")
        targets = _minimize_bazel_patterns([_target_to_bazel_pattern(p, recursive=False) for p in pkg_list])

    if run:
        bazel_flags.append(f"--test_arg=-test.run={run}")
    if failfast:
        bazel_flags.extend(["--test_arg=-test.failfast", "--notest_keep_going"])
    if timeout is not None:
        normalized_timeout = timeout.strip()
        seconds = _go_duration_seconds(normalized_timeout)
        bazel_flags.extend([f"--test_arg=-test.timeout={normalized_timeout}", f"--test_timeout={seconds}"])
    for flag in _test_binary_flags(extra_arguments):
        bazel_flags.append(f"--test_arg={flag}")
    if functional:
        bazel_flags.extend(["--test_env=RUN_NSTAT_FUNCTIONAL_TEST=1", "--nocache_test_results"])
    if bazel_args:
        bazel_flags.extend(shlex.split(bazel_args))

    bazel("test", *bazel_flags, *targets)


def _test_on_kmt(
    ctx: Context,
    kmt_vms: str | None,
    alien_vms: str | None,
    packages: str | None,
    bundle_ebpf: bool,
    output_path: str | None,
    skip_object_files: bool,
    run: str | None,
    failfast: bool,
    timeout: str | None,
    extra_arguments: str,
    bazel_args: str,
    functional: bool,
) -> None:
    if kmt_vms is not None and alien_vms is not None:
        raise Exit(code=1, message="--kmt-vms and --alien-vms are mutually exclusive")
    if kmt_vms is not None:
        kmt_vms = kmt_vms.strip()
        if not kmt_vms:
            raise Exit(code=1, message="--kmt-vms cannot be empty")
    if alien_vms is not None:
        alien_vms = alien_vms.strip()
        if not alien_vms:
            raise Exit(code=1, message="--alien-vms cannot be empty")
    if output_path:
        raise Exit(code=1, message="--output-path cannot be used with --kmt-vms/--alien-vms")
    if bundle_ebpf:
        raise Exit(code=1, message="--bundle-ebpf cannot be used with --kmt-vms/--alien-vms")
    if skip_object_files:
        raise Exit(code=1, message="--skip-object-files cannot be used with --kmt-vms/--alien-vms")
    if functional:
        raise Exit(code=1, message="--functional cannot be used with --kmt-vms/--alien-vms")
    if bazel_args:
        raise Exit(code=1, message="--bazel-args cannot be used with --kmt-vms/--alien-vms")

    kmt_packages: str | None = None
    if packages is not None:
        pkg_list = packages.split()
        if not pkg_list:
            raise Exit(code=1, message="--packages cannot be empty")
        kmt_packages = ",".join(pkg_list)

    extra = _test_binary_flags(extra_arguments)
    if failfast:
        extra.append("-test.failfast")
    if timeout is not None:
        normalized_timeout = timeout.strip()
        _go_duration_seconds(normalized_timeout)
        extra.append(f"-test.timeout={normalized_timeout}")

    from tasks import kmt  # tasks/kmt.py imports tasks.system_probe at module level

    kmt.test(
        ctx,
        component="system-probe",
        vms=kmt_vms,
        alien_vms=alien_vms,
        packages=kmt_packages,
        run=run,
        test_extra_arguments=" ".join(extra) or None,
    )


@task(
    help={
        "packages": "Space-separated Go packages to test (defaults to macOS native suite on macOS, TEST_PACKAGES elsewhere).",
        "bundle_ebpf": "Embed eBPF bytecode into the test binary (Linux only).",
        "output_path": "Compile tests into a binary at this path instead of running them (Linux/Windows only).",
        "skip_object_files": "Skip rebuilding eBPF object files (no-op on macOS).",
        "run": "Regular expression selecting tests to run.",
        "failfast": "Stop after the first test failure.",
        "timeout": "Go duration timeout for tests (for example '5m' or '1h30m').",
        "extra_arguments": "Additional Go test flags (for example '-short -count=1'). Note: the KMT test runner splits extra arguments on spaces.",
        "bazel_args": "Additional flags passed directly to `bazel test` (macOS only).",
        "functional": "Enable live nstat functional tests via RUN_NSTAT_FUNCTIONAL_TEST=1 (macOS only).",
        "kmt_vms": "Delegate Linux eBPF tests to `kmt.test` on these KMT VMs (mutually exclusive with --alien-vms). Requires Docker, a one-time `dda inv -e kmt.init`, and a running KMT stack.",
        "alien_vms": "Delegate Linux eBPF tests to `kmt.test` using this alien VM profile JSON (mutually exclusive with --kmt-vms).",
    }
)
def test(
    ctx,
    packages=None,
    bundle_ebpf=False,
    output_path=None,
    skip_object_files=False,
    run=None,
    failfast=False,
    timeout=None,
    extra_arguments="",
    bazel_args="",
    functional=False,
    kmt_vms=None,
    alien_vms=None,
):
    """
    Run tests on system-probe packages (native Bazel suite on macOS; eBPF/Windows go test elsewhere).
    Pass --kmt-vms or --alien-vms to delegate Linux eBPF tests to `kmt.test`.
    If skip_object_files is set to True, this won't rebuild object files.
    If output_path is set, we run `go test` with the flags `-c -o output_path`, which *compiles* the test suite
    into a single binary. This artifact is meant to be used in conjunction with e2e tests.
    """
    if kmt_vms is not None or alien_vms is not None:
        _test_on_kmt(
            ctx=ctx,
            kmt_vms=kmt_vms,
            alien_vms=alien_vms,
            packages=packages,
            bundle_ebpf=bundle_ebpf,
            output_path=output_path,
            skip_object_files=skip_object_files,
            run=run,
            failfast=failfast,
            timeout=timeout,
            extra_arguments=extra_arguments,
            bazel_args=bazel_args,
            functional=functional,
        )
        return

    if is_macos:
        _test_macos(
            packages=packages,
            bundle_ebpf=bundle_ebpf,
            output_path=output_path,
            run=run,
            failfast=failfast,
            timeout=timeout,
            extra_arguments=extra_arguments,
            bazel_args=bazel_args,
            functional=functional,
        )
        return

    if functional:
        raise Exit(code=1, message="--functional is only supported on macOS")
    if bazel_args:
        raise Exit(code=1, message="--bazel-args is only supported on macOS")

    packages = packages or TEST_PACKAGES

    if os.getenv("GOPATH") is None:
        raise Exit(
            code=1,
            message="GOPATH is not set, if you are running tests with sudo, you may need to use the -E option to "
            "preserve your environment",
        )

    if not skip_object_files:
        build_object_files(ctx, tests=True)

    build_tags = get_sysprobe_test_buildtags(is_windows, bundle_ebpf)

    args = get_common_test_args(build_tags, failfast)
    args["output_params"] = f"-c -o {output_path}" if output_path else ""
    args["run"] = f"-run {run}" if run else ""
    args["go"] = "go"
    args["sudo"] = "sudo -E " if not is_windows and not output_path and not is_root() else ""
    args["extra_arguments"] = extra_arguments

    _, _, env = get_build_flags(ctx)
    env["DD_SYSTEM_PROBE_BPF_DIR"] = EMBEDDED_SHARE_DIR

    go_root = os.getenv("GOROOT")
    if go_root:
        args["go"] = os.path.join(go_root, "bin", "go")

    # TODO: remove once Bazel is used to build the Agent
    schema_codegen(ctx)

    failed_pkgs = []
    package_dirs = go_package_dirs(packages.split(" "), build_tags)
    # we iterate over the packages here to get the nice streaming test output
    for pdir in package_dirs:
        args["dir"] = pdir
        testto = timeout if timeout else get_test_timeout(pdir)
        args["timeout"] = f"-timeout {testto}" if testto else ""
        # we must negate the -s flag, otherwise the test binary will not include required DWARF information
        cmd = '{sudo}{go} test -ldflags="-s=0" -mod=readonly -v {failfast} {timeout} -tags "{build_tags}" {extra_arguments} {output_params} {dir} {run}'
        res = ctx.run(cmd.format(**args), env=env, warn=True)
        if res.exited is None or res.exited > 0:
            failed_pkgs.append(os.path.relpath(pdir, ctx.cwd))
            if failfast:
                break

    if len(failed_pkgs) > 0:
        print(color_message("failed packages:\n" + "\n".join(failed_pkgs), "red"))
        raise Exit(code=1, message="system-probe tests failed")


@task(
    help={
        "package": "The package to test. REQUIRED ",
        "skip_object_files": "Skip rebuilding the object files.",
        "run": "The name of the test to run. REQUIRED",
    }
)
def test_debug(
    ctx,
    package,
    run,
    bundle_ebpf=False,
    skip_object_files=False,
    failfast=False,
):
    """
    Run delve on a specific system-probe test.
    """

    if os.getenv("GOPATH") is None:
        raise Exit(
            code=1,
            message="GOPATH is not set, if you are running tests with sudo, you may need to use the -E option to "
            "preserve your environment",
        )

    if not skip_object_files:
        build_object_files(ctx, tests=True)

    build_tags = [NPM_TAG]
    build_tags.extend(UNIT_TEST_TAGS)
    if not is_windows:
        build_tags.append(BPF_TAG)
        if bundle_ebpf:
            build_tags.append(BUNDLE_TAG)

    args = get_common_test_args(build_tags, failfast)
    args["run"] = run
    args["dlv"] = "dlv"
    args["sudo"] = "sudo -E " if not is_windows and not is_root() else ""
    args["dir"] = package

    _, _, env = get_build_flags(ctx)
    env["DD_SYSTEM_PROBE_BPF_DIR"] = EMBEDDED_SHARE_DIR

    cmd = '{sudo}{dlv} test {dir} --build-flags="-mod=readonly -v {failfast} -tags={build_tags}" -- -test.run {run}'
    ctx.run(cmd.format(**args), env=env, pty=True, warn=True)


def get_test_timeout(pkg):
    for tt, to in TEST_TIMEOUTS.items():
        if re.search(tt, pkg) is not None:
            return to
    return None


def go_package_dirs(packages, build_tags):
    """
    Retrieve a list of all packages we want to test
    This handles the ellipsis notation (eg. ./pkg/ebpf/...)
    """

    format_arg = '{{ .Dir }}'
    buildtags_arg = ",".join(build_tags)

    # Prepend module path if the package path is relative
    # and doesn't start with ./ (which go list handles correctly for local paths)
    if not is_windows:
        full_path_packages = []
        module_path = "github.com/DataDog/datadog-agent/"
        for pkg in packages:
            if not pkg.startswith(".") and not pkg.startswith(module_path):
                full_path_packages.append(module_path + pkg)
            else:
                full_path_packages.append(pkg)
        packages_arg = " ".join(full_path_packages)
    else:
        packages_arg = " ".join(packages)

    # Disable buildvcs to avoid attempting to invoke git, which can be slow in
    # VMs and we don't need its output here.
    cmd = f"go list -find -buildvcs=false -f \"{format_arg}\" -mod=readonly -tags \"{buildtags_arg}\" {packages_arg}"

    target_packages = [p.strip() for p in check_output(cmd, shell=True, encoding='utf-8').split("\n")]
    return [p for p in target_packages if len(p) > 0]


def get_linux_header_dirs(
    kernel_release: str | None = None,
    minimal_kernel_release: tuple[int, int, int] | None = None,
    arch: Arch | None = None,
) -> list[Path]:
    """Return a list of paths to the linux header directories for the given parameters.

    Raises ValueError if no kernel paths can be found

    :param kernel_release: The kernel release to use. If not provided, the current kernel release is used.
        If no headers are found for the given kernel release, the function will try to find the headers for
        some common kernel releases.
    :param minimal_kernel_release: The minimal kernel release to use. If provided, the function will discard
        any headers that are older than the minimal kernel release.
    :param arch: The architecture to use. If not provided, the current architecture is used. If no headers are
        found for the given architecture, the function will try to find the headers for any architecture.
    """
    if not kernel_release:
        os_info = os.uname()
        kernel_release = os_info.release
    kernel_release_vers = parse_kernel_version(kernel_release)

    if arch is None:
        arch = Arch.local()

    # Possible paths where the kernel headers can be found
    kernels_path = Path("/usr/src/kernels")
    usr_src_path = Path("/usr/src")
    lib_modules_path = Path("/lib/modules")

    # Get all possible candidates, we will filter them later based on the criteria given
    # by the arguments.
    candidates: set[Path] = set()
    if kernels_path.is_dir():
        # /usr/src/kernels doesn't always exist, so we check first. The other paths
        # are expected to exist, so we do want to raise an exception if they don't, as
        # it's an unexpected situation.
        candidates.update(kernels_path.iterdir())
    candidates.update(d for d in usr_src_path.iterdir() if d.name.startswith("linux-"))
    candidates.update(lib_modules_path.glob("*/build"))
    candidates.update(lib_modules_path.glob("*/source"))

    # Many of the candidates might be symlinks, resolve and de-duplicate
    candidates = {c.resolve() for c in candidates if c.is_dir()}

    # Inspect the paths and compute a priority for each of them based on how well
    # they match the restrictions given by our arguments.
    # Also, maintain a sort order to ensure that headers are included in the right position.
    # Priority and sort order will be the first two elements of each tuple of the list.
    paths_with_priority_and_sort_order: list[tuple[int, int, Path]] = []
    discarded_paths: list[tuple[str, Path]] = []  # Keep track of the discarded paths so we can debug failures
    for path in candidates:
        # Get the kernel name, discard when we cannot get a kernel version out of them
        candidate_kernel = path.name.removeprefix("linux-headers-").removeprefix("linux-kbuild-")
        try:
            candidate_kernel_vers = parse_kernel_version(candidate_kernel)
        except ValueError:
            discarded_paths.append(("no kernel version", path))
            continue

        priority = 0
        sort_order = 100

        # If the kernel version matches increase priority, this is the best match.
        if candidate_kernel_vers == kernel_release_vers:
            priority += 1

        # Completely discard kernels that don't match the minimal version
        if minimal_kernel_release is not None and candidate_kernel_vers < minimal_kernel_release:
            discarded_paths.append(
                (f"kernel version {candidate_kernel_vers} less than minimal {minimal_kernel_release}", path)
            )
            continue

        # Give more priority to kernels that match the desired architecture.
        matching_kernel_archs = {a for a in ALL_ARCHS if any(x in candidate_kernel for x in a.spellings)}
        if arch in matching_kernel_archs:
            sort_order = 0  # Matching architecture paths should be sorted the first
            priority += 1
        elif len(matching_kernel_archs) == 0:
            # If we find no match, assume it's a common path (e.g., -common folders in Debian)
            # which matches everything
            sort_order = 1  # Common folders should be after arch-specific ones
            priority += 1

        # Don't add duplicates
        if not any(p == path for _, _, p in paths_with_priority_and_sort_order):
            paths_with_priority_and_sort_order.append((priority, sort_order, path))

    if len(paths_with_priority_and_sort_order) == 0:
        raise ValueError(f"No kernel header path found. Discarded paths and reasons: {discarded_paths}")

    # Only get paths with maximum priority, those are the ones that match the best.
    # Note that there might be multiple of them (e.g., the arch-specific and the common path)
    max_priority = max(prio for prio, _, _ in paths_with_priority_and_sort_order)
    unsorted_linux_headers = [
        (path, ord) for prio, ord, path in paths_with_priority_and_sort_order if prio == max_priority
    ]

    # Include sort order is important, ensure we respect the sort order we defined while
    # discovering the paths. Also, in case of equal sort order, sort by path name to ensure
    # a deterministic order (useful to stop ninja from rebuilding on reordering of headers).
    linux_headers = [path for path, _ in sorted(unsorted_linux_headers, key=lambda x: (x[1], x[0]))]

    # Now construct all subdirectories. Again, order is important, so keep the list
    subdirs = [
        "include",
        "include/uapi",
        "include/generated/uapi",
        f"arch/{arch.kernel_arch}/include",
        f"arch/{arch.kernel_arch}/include/uapi",
        f"arch/{arch.kernel_arch}/include/generated",
        f"arch/{arch.kernel_arch}/include/generated/uapi",
    ]

    dirs: list[Path] = []
    for d in linux_headers:
        for s in subdirs:
            dirs.append(d / s)

    return dirs


@task
def print_linux_include_paths(_: Context, arch: str | None = None):
    """
    Print the result of the linux header directories discovery. Useful for debugging the build process.
    """
    paths = get_linux_header_dirs(arch=Arch.from_str(arch or "local"))
    print("\n".join(str(p) for p in paths))


def get_ebpf_build_flags(unit_test=False, arch: Arch | None = None):
    flags = []
    flags.extend(
        [
            '-D__KERNEL__',
            '-DCONFIG_64BIT',
            '-D__BPF_TRACING__',
            '-DKBUILD_MODNAME=\\"ddsysprobe\\"',
            '-DCOMPILE_PREBUILT',
        ]
    )
    if arch is not None:
        if arch.kernel_arch is None:
            raise Exit(f"eBPF architecture not supported for {arch}")
        flags.append(f"-D__TARGET_ARCH_{arch.kernel_arch}")
        flags.append(f"-D__{arch.gcc_arch.replace('-', '_')}__")

    if unit_test:
        flags.extend(['-D__BALOUM__'])
    flags.extend(
        [
            '-Wno-unused-value',
            '-Wno-pointer-sign',
            '-Wno-compare-distinct-pointer-types',
            '-Wunused',
            '-Wall',
            '-Werror',
        ]
    )
    flags.extend(["-include pkg/ebpf/c/asm_goto_workaround.h"])
    flags.extend(["-O2"])
    flags.extend(
        [
            # Some linux distributions enable stack protector by default which is not available on eBPF
            '-fno-stack-protector',
            '-fno-color-diagnostics',
            '-fno-unwind-tables',
            '-fno-asynchronous-unwind-tables',
            '-fno-jump-tables',
            '-fmerge-all-constants',
        ]
    )
    flags.extend(["-Ipkg/ebpf/c"])
    return flags


def get_kernel_headers_flags(kernel_release=None, minimal_kernel_release=None, arch: Arch | None = None):
    return [
        f"-isystem{d}"
        for d in get_linux_header_dirs(
            kernel_release=kernel_release, minimal_kernel_release=minimal_kernel_release, arch=arch
        )
    ]


def check_for_inline(ctx):
    print("checking for invalid inline usage...")
    src_dirs = ["pkg/ebpf/c/", "pkg/network/ebpf/c/", "pkg/security/ebpf/c/"]
    grep_filter = "--include='*.c' --include '*.h'"
    grep_exclude = "--exclude='bpf_helpers.h'"
    pattern = "'^[^/]*\\binline\\b'"
    grep_res = ctx.run(f"grep -n {grep_filter} {grep_exclude} -r {pattern} {' '.join(src_dirs)}", warn=True, hide=True)
    if grep_res.ok:
        print(color_message("Use __always_inline instead of inline:", "red"))
        print(grep_res.stdout)
        raise Exit(code=1)


def setup_runtime_clang(
    ctx: Context, arch: Arch | None = None, target_dir: Path | str = "/opt/datadog-agent/embedded/bin"
) -> None:
    target_dir = Path(target_dir)
    needs_sudo = not is_root() and not os.access(target_dir, os.W_OK)

    if arch is None:
        arch = Arch.local()

    _bazel_install(
        ctx, f"@llvm_bpf_{arch.name}//:install", str(target_dir), sudo=needs_sudo, fips_backend=FipsBackend.none
    )


@task
def validate_object_file_metadata(ctx: Context, build_dir: str | Path = "pkg/ebpf/bytecode/build", verbose=True):
    build_dir = Path(build_dir)
    missing_metadata_files = 0
    total_metadata_files = 0
    print(f"Validating metadata of eBPF object files in {build_dir}...")

    for file in build_dir.glob("**/*.o"):
        total_metadata_files += 1
        res = ctx.run(f"readelf -p dd_metadata {file}", warn=True, hide=True)
        if res is None or not res.ok:
            print(color_message(f"- {file}: missing metadata", "red"))
            missing_metadata_files += 1
            continue

        groups = re.findall(r"<(?P<key>[^:]+):(?P<value>[^>]+)>", res.stdout)
        if groups is None or len(groups) == 0:
            print(color_message(f"- {file}: invalid metadata", "red"))
            missing_metadata_files += 1
            continue

        if verbose:
            metadata = ", ".join(f"{k}={v}" for k, v in groups)
            print(color_message(f"- {file}: {metadata}", "green"))

    if missing_metadata_files > 0:
        raise Exit(
            f"{missing_metadata_files} object files are missing metadata. Remember to include the bpf_metadata.h header in all eBPF programs"
        )
    else:
        print(f"All {total_metadata_files} object files have valid metadata")


# Installs eBPF objects into get_ebpf_build_dir(), runtime bundles into get_ebpf_runtime_dir(),
# and the targets below into the source tree.
_EBPF_INSTALL_TARGET = "//pkg/ebpf:install_object_files"
# Same, with the CWS objects built for Baloum unit tests.
_EBPF_BALOUM_INSTALL_TARGET = "//pkg/ebpf:install_object_files_baloum"

# DEBUG=1 variants of the ebpf_program_suite programs, installed only on request.
_EBPF_DEBUG_INSTALL_TARGET = "//pkg/ebpf:install_debug_object_files"
# The filegroups it installs, with their directory under get_ebpf_build_dir().
_EBPF_DEBUG_GROUPS = (("//pkg/ebpf:prebuilt_debug_objects", ""), ("//pkg/ebpf:co_re_debug_objects", "co-re"))

# Test-only eBPF objects and runtime sources, installed only on request.
_EBPF_TEST_INSTALL_TARGET = "//pkg/ebpf:install_test_object_files"
# The object filegroups it installs, with their directory under get_ebpf_build_dir().
_EBPF_TEST_GROUPS = (
    ("//pkg/ebpf:prebuilt_test_objects", ""),
    ("//pkg/ebpf:co_re_test_objects", "co-re"),
    ("//pkg/ebpf:dyninst_debug_objects", "co-re"),
)
# The runtime sources it installs into get_ebpf_runtime_dir().
_EBPF_TEST_RUNTIME_GROUP = "//pkg/ebpf:runtime_test_sources"


def _staged_objects(groups: tuple[tuple[str, str], ...]) -> list[str]:
    """Return the staging paths of the objects in groups, relative to the build dir."""
    paths = []
    for group, subdir in groups:
        labels = bazel("query", f"labels(srcs, {group})", capture_output=True).split()
        paths += [os.path.join(subdir, label.rsplit(":", 1)[1].removesuffix(".stripped") + ".o") for label in labels]
    return paths


def _staged_runtime_sources(group: str) -> list[str]:
    """Return the staging paths of the runtime sources in group, relative to the runtime dir."""
    outs = bazel("query", f"labels(outs, labels(srcs, {group}))", capture_output=True).split()
    return [os.path.basename(label.rsplit(":", 1)[1]) for label in outs]


# Targets installed into their own source directory, not build_dir/co-re/
_BAZEL_EBPF_INPLACE_TARGETS = {
    "//pkg/ebpf/kernelbugs:uprobe-trigger": "pkg/ebpf/kernelbugs/c",
    "//pkg/ebpf/kernelbugs:detect-seccomp-bug": "pkg/ebpf/kernelbugs/c",
}

# _gen targets produce the Go integrity hash files (pkg/ebpf/bytecode/runtime/<name>.go).
_BAZEL_RUNTIME_GEN_TARGETS = [
    "//pkg/ebpf/bytecode:oom-kill_gen",
    "//pkg/ebpf/bytecode:tcp-queue-length_gen",
    "//pkg/ebpf/bytecode:usm_gen",
    "//pkg/ebpf/bytecode:shared-libraries_gen",
    "//pkg/ebpf/bytecode:conntrack_gen",
    "//pkg/ebpf/bytecode:tracer_gen",
    "//pkg/ebpf/bytecode:offsetguess-test_gen",
    "//pkg/ebpf/bytecode:skb-parse-test_gen",
    "//pkg/ebpf/bytecode:runtime-security_gen",
    "//pkg/ebpf/bytecode:gpu_gen",
]


def ebpf_install_target(target: str, arch: Arch) -> str:
    """Return the install target that stages objects for `arch`.

    `--platforms` would build the installer for `arch` too, and it could not run here.
    """
    return f"{target}_{arch.bazel_cpu}" if arch.is_cross_compiling() else target


def _bazel_install(
    ctx: Context,
    target: str,
    destdir: str,
    *flags: str,
    sudo: bool = False,
    fips_backend: FipsBackend,
) -> None:
    """Run a pkg_install target's installer outside Bazel, so only the installer needs sudo."""
    with tempfile.NamedTemporaryFile(prefix="bazel-install-", suffix=".sh", delete=False) as tmp:
        script = tmp.name
    try:
        bazel("run", f"--script_path={script}", *flags, target, fips_backend=fips_backend)
        # Keep the Python launcher from creating root-owned bytecode in Bazel's user-owned runfiles.
        prefix = ["sudo", "env", "PYTHONDONTWRITEBYTECODE=1"] if sudo else ["env"]
        ctx.run(join_command([*prefix, script, f"--destdir={destdir}"]))
    finally:
        if os.path.exists(script):
            os.unlink(script)


def bazel_build_ebpf(
    ctx: Context,
    arch: Arch,
    *,
    verify: bool = False,
    debug: bool = False,
    tests: bool = False,
    extra_targets: list[str] | tuple[str, ...] = (),
    install_target: str = _EBPF_INSTALL_TARGET,
    fips_backend: FipsBackend = FipsBackend.none,
) -> None:
    """Build all eBPF artifacts in one Bazel invocation, then install them into the repository.

    With debug, the <name>-debug.o variants are built and installed as well.
    With tests, the test-only objects and runtime sources are built and installed as well.
    """
    install_targets = [install_target]
    if debug:
        install_targets.append(_EBPF_DEBUG_INSTALL_TARGET)
    if tests:
        install_targets.append(_EBPF_TEST_INSTALL_TARGET)
    install_targets = [ebpf_install_target(target, arch) for target in install_targets]
    targets = [*install_targets, *extra_targets]
    if verify:
        targets.append("//pkg/ebpf:verify_generated_files")
    bazel("test" if verify else "build", *targets, fips_backend=fips_backend)
    for target in install_targets:
        _bazel_install(ctx, target, os.getcwd(), fips_backend=fips_backend)


# Paths under bazel-bin -> repo-relative destinations (also removed by clean_object_files).
_BAZEL_WINDOWS_RESOURCE_COPIES = (
    ("pkg/util/winutil/messagestrings/messagestrings.syso", "pkg/util/winutil/messagestrings/messagestrings.syso"),
    ("pkg/util/winutil/messagestrings/messagestrings.h", "pkg/util/winutil/messagestrings/messagestrings.h"),
    ("cmd/system-probe/windows_resources/rsrc.syso", "cmd/system-probe/rsrc.syso"),
)


def bazel_build_windows_resources(
    ctx: Context,
    *,
    verify: bool = False,
    extra_flags: list[str] | tuple[str, ...] = (),
    fips_backend: FipsBackend,
) -> None:
    """Build Windows resource files (.syso) via Bazel and copy to the source tree.

    Replaces the ninja-based windmc/windres pipeline for system-probe.
    Produces:
      - pkg/util/winutil/messagestrings/messagestrings.syso + messagestrings.h  (shared message table)
      - cmd/system-probe/rsrc.syso                                              (system-probe versioninfo)
    """
    import shutil

    targets = [
        "//pkg/util/winutil/messagestrings:messagetable",
        "//cmd/system-probe/windows_resources:rsrc",
    ]
    if verify:
        targets.append("//pkg/ebpf:verify_generated_files")
    subcommand = "test" if verify else "build"
    download_flags = ("--remote_download_toplevel",) if verify else ()
    bazel_bin = bazel_build_with_bindir(subcommand, *download_flags, *extra_flags, *targets, fips_backend=fips_backend)

    copies = [(os.path.join(bazel_bin, bazel_rel), dst) for bazel_rel, dst in _BAZEL_WINDOWS_RESOURCE_COPIES]
    for src, dst in copies:
        os.makedirs(os.path.dirname(dst), exist_ok=True)
        shutil.copyfile(src, dst)

    print("Copied Windows resource files to source tree")


def _rust_install_targets(output_dir: Path | None = None, packages: list[str] | None = None) -> list[tuple[str, Path]]:
    if is_windows or is_macos:
        return []
    targets: list[tuple[str, Path]] = []
    for source_path in RUST_BINARIES:
        if packages and not any(source_path.startswith(package) for package in packages):
            continue
        install_dest = output_dir / source_path if output_dir else Path(source_path)
        targets.append((f"//{source_path}:install", install_dest))
    for source_path, lib_dest in RUST_STATIC_LIBS.items():
        if packages and not any(source_path.startswith(package) for package in packages):
            continue
        targets.append((f"//{source_path}:install_libs", Path(lib_dest)))
    return targets


@task(
    aliases=["object-files"],
    help={
        "debug": "Also build and stage the DEBUG=1 <name>-debug.o variants",
        "tests": "Also build and stage the test-only objects and runtime sources, and dyninst_event-debug.o",
    },
)
def build_object_files(
    ctx,
    arch: str = CURRENT_ARCH,
    debug: bool = False,
    tests: bool = False,
    fips_backend: FipsBackend = FipsBackend.none,
) -> None:
    arch_obj = Arch.from_str(arch)
    build_dir = get_ebpf_build_dir(arch_obj)
    runtime_dir = get_ebpf_runtime_dir()

    stale_objects = [] if debug or is_windows else _staged_objects(_EBPF_DEBUG_GROUPS)
    stale_sources = []
    if not tests and not is_windows:
        stale_objects += _staged_objects(_EBPF_TEST_GROUPS)
        stale_sources = _staged_runtime_sources(_EBPF_TEST_RUNTIME_GROUP)

    if not is_windows:
        check_for_inline(ctx)
        ctx.run(f"mkdir -p -m 0755 {runtime_dir}")
        ctx.run(f"mkdir -p -m 0755 {build_dir}/co-re")

        extra_targets = ["//bazel/toolchains/llvm_bpf:install"]
        if not arch_obj.is_cross_compiling():
            extra_targets.extend(t for t, _ in _rust_install_targets())

        bazel_build_ebpf(
            ctx,
            arch_obj,
            verify=True,
            debug=debug,
            tests=tests,
            extra_targets=extra_targets,
            fips_backend=fips_backend,
        )
        stale_paths = [os.path.join(build_dir, rel) for rel in stale_objects]
        stale_paths += [os.path.join(runtime_dir, name) for name in stale_sources]
        for stale in stale_paths:
            if os.path.exists(stale):
                os.remove(stale)

        # Install Bazel-managed LLVM BPF tools (needed for stripping and runtime compilation).
        # Keep Bazel unprivileged: its sandbox needs access to the caller's repository cache.
        needs_sudo = not is_root()
        sudo = "sudo" if needs_sudo else ""
        ctx.run(f"{sudo} mkdir -p /opt/datadog-agent/embedded/bin")
        _bazel_install(
            ctx,
            "//bazel/toolchains/llvm_bpf:install",
            "/opt/datadog-agent/embedded/bin",
            sudo=needs_sudo,
            fips_backend=fips_backend,
        )

    if is_windows:
        bazel_build_windows_resources(ctx, verify=True, fips_backend=fips_backend)

    validate_object_file_metadata(ctx, build_dir, verbose=False)

    build_rust_binaries(ctx, arch=arch_obj, fips_backend=fips_backend)

    if not is_windows:
        sudo = "" if is_root() else "sudo"
        ctx.run(f"{sudo} mkdir -p {EMBEDDED_SHARE_DIR}")
        if stale_objects or stale_sources:
            stale_paths = [os.path.join(EMBEDDED_SHARE_DIR, rel) for rel in stale_objects]
            stale_paths += [os.path.join(EMBEDDED_SHARE_DIR, "runtime", name) for name in stale_sources]
            ctx.run(f"{sudo} rm -f {' '.join(stale_paths)}")

        if ctx.run("command -v rsync >/dev/null 2>&1", warn=True, hide=True).ok:
            rsync_filter = "--filter='+ */' --filter='+ *.o' --filter='+ *.c' --filter='- *'"
            ctx.run(
                f"{sudo} rsync --chmod=F644 --chown=root:root -rvt {rsync_filter} {build_dir}/ {EMBEDDED_SHARE_DIR}"
            )
            ctx.run(
                f"{sudo} rsync --chmod=F644 --chown=root:root -rvt {rsync_filter} {runtime_dir}/ {EMBEDDED_SHARE_DIR}/runtime"
            )
        else:
            with ctx.cd(build_dir):

                def cp_cmd(out_dir):
                    dest = os.path.join(EMBEDDED_SHARE_DIR, out_dir)
                    return " ".join(
                        [
                            f"-execdir cp -vp {{}} {dest}/ \\;",
                            f"-execdir chown root:root {dest}/{{}} \\;",
                            f"-execdir chmod 0644 {dest}/{{}} \\;",
                        ]
                    )

                ctx.run(f"{sudo} find . -maxdepth 1 -type f -name '*.o' {cp_cmd('.')}")
                ctx.run(f"{sudo} mkdir -p {EMBEDDED_SHARE_DIR}/co-re")
                ctx.run(f"{sudo} find ./co-re -maxdepth 1 -type f -name '*.o' {cp_cmd('co-re')}")

            with ctx.cd(runtime_dir):
                ctx.run(f"{sudo} mkdir -p {EMBEDDED_SHARE_DIR}/runtime")
                ctx.run(f"{sudo} find ./ -maxdepth 1 -type f -name '*.c' {cp_cmd('runtime')}")


def build_rust_binaries(
    ctx: Context,
    arch: Arch,
    output_dir: Path | None = None,
    packages: list[str] | None = None,
    fips_backend: FipsBackend = FipsBackend.none,
):
    rust_targets = _rust_install_targets(output_dir=output_dir, packages=packages)
    if not rust_targets:
        return

    platform_map = {
        "x86_64": "//bazel/platforms:linux_x86_64",
        "arm64": "//bazel/platforms:linux_arm64",
    }

    platform_flags = []
    if arch.is_cross_compiling() and arch.kmt_arch in platform_map:
        platform_flags.append(f"--platforms={platform_map[arch.kmt_arch]}")

    for target, dest in rust_targets:
        bazel("run", *platform_flags, "--", f"@{target}", f"--destdir={dest}", fips_backend=fips_backend)


def build_cws_object_files(
    ctx,
    arch: str | Arch = CURRENT_ARCH,
    with_unit_test=False,
):
    install_target = _EBPF_BALOUM_INSTALL_TARGET if with_unit_test else _EBPF_INSTALL_TARGET
    bazel_build_ebpf(ctx, Arch.from_str(arch), verify=True, install_target=install_target)


def clean_object_files(ctx):
    build_root = Path("pkg/ebpf/bytecode/build")
    if build_root.exists():
        shutil.rmtree(build_root)

    for target, dest_dir in _BAZEL_EBPF_INPLACE_TARGETS.items():
        name = target.rsplit(":", 1)[1]
        for candidate in [Path(dest_dir) / f"{name}.o", Path(dest_dir) / name]:
            if candidate.exists():
                candidate.unlink()

    go_runtime = Path("pkg/ebpf/bytecode/runtime")
    for target in _BAZEL_RUNTIME_GEN_TARGETS:
        name = target.rsplit(":", 1)[1]
        bundle_name = name.removesuffix("_gen")
        candidate = go_runtime / f"{bundle_name}.go"
        if candidate.exists():
            candidate.unlink()

    for _, dst in _BAZEL_WINDOWS_RESOURCE_COPIES:
        p = Path(dst)
        if p.exists():
            p.unlink()


@task
def generate_lookup_tables(ctx):
    if is_windows:
        return

    lookup_table_generate_files = [
        "./pkg/network/go/goid/main.go",
        "./pkg/network/protocols/http/gotls/lookup/main.go",
    ]
    for file in lookup_table_generate_files:
        ctx.run(f"go generate {file}")


@task
def generate_gooffsets(ctx):
    """
    Generate the Go runtime offsets lookup table used to read Go pprof labels
    """
    if is_windows:
        return

    ctx.run("go generate ./pkg/security/resolvers/process/gooffsets/gooffsets.go")


def is_root():
    return os.getuid() == 0


def check_for_ninja(ctx):
    if is_windows:
        ctx.run("where ninja")
    else:
        ctx.run("which ninja")
    ctx.run("ninja --version")


def compute_go_parallelism(debug: bool = False, ci: bool | None = None) -> int:
    """
    Compute Go build parallelism.

    Uses platform-specific heuristics: macOS=1 (due to Go bugs), CI=4,
    local=(CPU_count/2)+1. Can be overridden with NINJA_GO_PARALLELISM env var.

    Args:
        debug: Enable debug logging
        ci: Force CI mode (conservative defaults)

    Returns:
        Number of parallel Go builds to run (>= 1)
    """

    def log(message: str):
        print(message, flush=True, file=sys.stderr)

    def debug_log(message: str):
        if debug:
            log(message)

    # We want to bound the number of go builds to run concurrently to be well
    # below the core count to avoid OOMing the system.
    env_override = os.environ.get("NINJA_GO_PARALLELISM")
    go_parallelism = None
    if env_override:
        try:
            go_parallelism = int(env_override)
            log(f"[+] Using parallelism of {go_parallelism} for Go builds (NINJA_GO_PARALLELISM)")
        except ValueError:
            log(f"Invalid value for NINJA_GO_PARALLELISM: {env_override}. Using parallelism of 1.")
            go_parallelism = 1
    else:
        if sys.platform == "darwin":
            # On macOS there's some bug with running Go builds in parallel.
            reason = "on macOS, see https://github.com/golang/go/issues/59657"
            go_parallelism = 1
        elif ci:
            # Arbitrary, but high enough for a win and low enough to not OOM.
            reason = "CI"
            go_parallelism = 4
        else:
            # This heuristic is okay but it runs into trouble in containers
            # in docker or k8s where the limits on CPU are much lower than the
            # host has cores. This is the situation in CI
            reason = "derived from host CPU count"
            go_parallelism = (os.cpu_count() / 2) + 1
        debug_log(
            f"[+] Using parallelism of {go_parallelism} for Go builds ({reason});"
            + " override with NINJA_GO_PARALLELISM"
        )
    return go_parallelism


@task
def save_test_dockers(ctx, output_dir, arch, use_crane=False):
    if is_windows:
        return

    # crane does not accept 'x86_64' as a valid architecture
    crane_arch = arch
    if arch == "x86_64":
        crane_arch = "amd64"

    vmconfig_paths = [
        "test/new-e2e/system-probe/config/vmconfig-system-probe.json",
        "test/new-e2e/system-probe/config/vmconfig-security-agent.json",
    ]
    urls = set()
    for vmconfig_path in vmconfig_paths:
        with open(vmconfig_path) as vmconfig:
            vmjson = json.load(vmconfig)
            if "vmsets" not in vmjson:
                continue

            for vmset in vmjson["vmsets"]:
                if "disks" not in vmset:
                    continue
                if vmset["arch"] != arch:
                    continue

                for disk in vmset["disks"]:
                    if "source" not in disk:
                        continue

                    root = disk["source"].removesuffix(f"/docker-{arch}.qcow2.xz")
                    urls.add(f"{root}/docker.ls")

    docker_ls = set()
    for u in urls:
        # only download images not present in preprepared vm disk
        resp = requests.get(u)

        # remove mirror prefixes as we might be downloading official images
        # from the AWS or DD mirror instead of dockerhub to avoid rate limits
        for line in resp.text.split('\n'):
            if not line.strip():
                continue

            docker_ls.add(
                line.removeprefix("public.ecr.aws/docker/library/")
                .removeprefix("registry.ddbuild.io/images/mirror/library/")
                .removeprefix("registry.ddbuild.io/images/mirror/")
            )

    images = _test_docker_image_list()
    for image in images - docker_ls:
        output_path = image.translate(str.maketrans('', '', string.punctuation))
        output_file = f"{os.path.join(output_dir, output_path)}.tar"
        if use_crane:
            ctx.run(f"crane pull --platform linux/{crane_arch} {image} {output_file}")
        else:
            ctx.run(f"docker pull --platform linux/{crane_arch} {image}")
            ctx.run(f"docker save {image} > {output_file}")


@task
def test_docker_image_list(_):
    images = _test_docker_image_list()
    print('\n'.join(images))


def _test_docker_image_list():
    import yaml

    docker_compose_paths = glob.glob("./pkg/network/protocols/**/*/docker-compose.yml", recursive=True)
    docker_compose_paths.extend(glob.glob("./pkg/network/usm/**/*/docker-compose.yml", recursive=True))
    docker_compose_paths.append("./pkg/network/protocols/tls/nodejs/testdata/docker-compose-ubuntu.yml")
    # Add relative docker-compose paths
    # For example:
    #   docker_compose_paths.append("./pkg/network/protocols/dockers/testdata/docker-compose.yml")

    images = set()
    for docker_compose_path in docker_compose_paths:
        with open(docker_compose_path) as f:
            docker_compose = yaml.safe_load(f.read())
        for component in docker_compose["services"]:
            images.add(docker_compose["services"][component]["image"])

    # Temporary: GoTLS monitoring inside containers tests are flaky in the CI, so at the meantime, the tests are
    # disabled, so we can skip downloading a redundant image.
    images.remove("public.ecr.aws/b1o7r7e0/usm-team/go-httpbin:https")

    # Add images used in docker run commands
    images.add("alpine:3.20.3")

    return images


@task
def save_build_outputs(ctx, destfile):
    if not destfile.endswith(".tar.xz"):
        raise Exit(message="destfile must be a .tar.xz file")

    absdest = os.path.abspath(destfile)
    count = 0
    outfiles = []
    with tempfile.TemporaryDirectory() as stagedir:
        arch = Arch.local()
        build_dir = get_ebpf_build_dir(arch)
        for subdir in ["", "co-re"]:
            src_dir = os.path.join(str(build_dir), subdir) if subdir else str(build_dir)
            for obj in glob.glob(os.path.join(src_dir, "*.o")):
                relpath = os.path.relpath(obj)
                filedir, _ = os.path.split(relpath)
                outdir = os.path.join(stagedir, filedir)
                os.makedirs(outdir, exist_ok=True)
                shutil.copy2(obj, outdir)
                outfiles.append(relpath)
                count += 1

        # Include inplace targets (e.g. uprobe-trigger.o, detect-seccomp-bug)
        # that live in their source directories rather than the central build dir.
        for target, dest_dir in _BAZEL_EBPF_INPLACE_TARGETS.items():
            name = target.rsplit(":", 1)[1]
            # eBPF targets produce .o files, native cc_binary targets produce bare binaries
            for candidate in [os.path.join(dest_dir, f"{name}.o"), os.path.join(dest_dir, name)]:
                if os.path.exists(candidate):
                    relpath = os.path.relpath(candidate)
                    filedir, _ = os.path.split(relpath)
                    outdir = os.path.join(stagedir, filedir)
                    os.makedirs(outdir, exist_ok=True)
                    shutil.copy2(candidate, outdir)
                    outfiles.append(relpath)
                    count += 1
                    break

        # Include runtime compilation flattened .c files (generated by Bazel,
        # consumed by omnibus packaging) in the tarball.
        runtime_dir = str(get_ebpf_runtime_dir())
        for cfile in glob.glob(os.path.join(runtime_dir, "*.c")):
            relpath = os.path.relpath(cfile)
            filedir, _ = os.path.split(relpath)
            outdir = os.path.join(stagedir, filedir)
            os.makedirs(outdir, exist_ok=True)
            shutil.copy2(cfile, outdir)
            outfiles.append(relpath)
            count += 1

        # Include runtime compilation Go integrity hash files (gitignored,
        # generated by Bazel) so the omnibus go build can find them.
        go_hash_dir = os.path.join("pkg", "ebpf", "bytecode", "runtime")
        for gofile in glob.glob(os.path.join(go_hash_dir, "*.go")):
            relpath = os.path.relpath(gofile)
            filedir, _ = os.path.split(relpath)
            outdir = os.path.join(stagedir, filedir)
            os.makedirs(outdir, exist_ok=True)
            shutil.copy2(gofile, outdir)
            outfiles.append(relpath)
            count += 1

        # Include Rust static libraries (built by build_rust_binaries) so that
        # downstream jobs running `build-sysprobe-binary` — which does not
        # invoke bazel — can still link cgo code that references them.
        for _, lib_dest in RUST_STATIC_LIBS.items():
            for afile in glob.glob(os.path.join(lib_dest, "*.a")):
                relpath = os.path.relpath(afile)
                filedir, _ = os.path.split(relpath)
                outdir = os.path.join(stagedir, filedir)
                os.makedirs(outdir, exist_ok=True)
                shutil.copy2(afile, outdir)
                outfiles.append(relpath)
                count += 1

        if count == 0:
            raise Exit(message="no build outputs captured")
        ctx.run(f"tar -C {stagedir} -cJf {absdest} .")

    outfiles.sort()
    for outfile in outfiles:
        ctx.run(f"sha256sum {outfile} >> {absdest}.sum")


def copy_ebpf_and_related_files(ctx: Context, target: Path | str, arch: Arch | None = None):
    if arch is None:
        arch = Arch.local()

    build_dir = get_ebpf_build_dir(arch)
    runtime_dir = get_ebpf_runtime_dir()
    ctx.run(f"cp {build_dir}/*.o {target}")
    ctx.run(f"mkdir {target}/co-re")
    ctx.run(f"cp {build_dir}/co-re/*.o {target}/co-re/")
    ctx.run(f"cp {runtime_dir}/*.c {target}")
    ctx.run(f"chmod 0444 {target}/*.o {target}/*.c {target}/co-re/*.o")
    ctx.run(f"cp /opt/datadog-agent/embedded/bin/clang-bpf {target}")


@task
def build_usm_debugger(
    ctx,
    arch: str = CURRENT_ARCH,
    strip_binary=False,
):
    build_object_files(ctx, debug=True)

    build_dir = os.path.join("pkg", "ebpf", "bytecode", "build", arch)

    # copy compilation artifacts to the debugger root directory for the purposes of embedding
    usm_programs = [
        os.path.join(build_dir, "co-re", "usm-debug.o"),
        os.path.join(build_dir, "co-re", "shared-libraries-debug.o"),
    ]

    embedded_dir = os.path.join(".", "pkg", "network", "usm", "debugger", "cmd")

    for p in usm_programs:
        print(p)
        shutil.copy(p, embedded_dir)

    arch_obj = Arch.from_str(arch)
    ldflags, gcflags, env = get_build_flags(ctx, arch=arch_obj)
    if strip_binary:
        ldflags += ' -s -w'

    go_build(
        ctx,
        "./pkg/network/usm/debugger/cmd/usm-debugger",
        build_tags=["bpf", "usm_debugger"],
        ldflags=ldflags,
        bin_path="bin/usm-debugger",
        env=env,
    )


@task
def build_gpu_event_viewer(ctx):
    build_dir = Path("pkg/gpu/probe/testutil/event-viewer")

    tags = get_default_build_tags("system-probe")
    if "test" not in tags:
        tags.append("test")

    binary = build_dir / "event-viewer"
    main_file = build_dir / "main.go"

    go_build(ctx, main_file, build_tags=tags, bin_path=binary)
    print(f"Built {binary}")


@task
def collect_gpu_events(ctx, output_dir: str, pod_name: str, event_count: int = 1000, namespace: str | None = None):
    """
    Collect GPU events from a node for a given duration.

    Args:
        output_dir (str): The directory to save the collected events.
        duration (int): The duration of the collection in seconds.
        node (str): The node to collect events from.
        namespace (str | None): The namespace where the agent pod is running.
    """
    ns_arg = f"-n {namespace}" if namespace else ""
    ctx.run(
        f'kubectl {ns_arg} exec {pod_name} -c system-probe -- /bin/bash -c "curl --unix-socket \\$DD_SYSPROBE_SOCKET http://unix/gpu/debug/collect-events?count={event_count} > /tmp/gpu-events.ndjson"'
    )

    ctx.run(f"mkdir -p {output_dir}")
    ctx.run(f"kubectl {ns_arg} cp {pod_name}:/tmp/gpu-events.ndjson -c system-probe {output_dir}/gpu-events.ndjson")


@task
def build_dyninst_test_programs(
    ctx: Context,
    output_root: Path = ".",
    debug: bool = False,
    ci: bool = False,
    toolchains: str = "",
    programs: str = "",
):
    """Build fixtures, optionally filtering comma-separated toolchains and programs."""
    nf_path = os.path.join(output_root, "system-probe-dyninst-test-programs.ninja")
    with open(nf_path, "w") as nf:
        nw = NinjaWriter(nf)
        go_parallelism = compute_go_parallelism(debug, ci=ci)
        nw.pool(name="gobuild", depth=go_parallelism)
        nw.rule(
            name="gobin",
            command="$chdir && $env $go build -o $out $extra_arguments $tags $ldflags $in $tool",
        )
        ninja_add_dyninst_test_programs(ctx, nw, output_root, "go", toolchains=toolchains, programs=programs)

    # TODO: remove once Bazel is used to build the Agent
    schema_codegen(ctx)

    ctx.run(f"ninja -d explain -v -f {nf_path}")


def ninja_add_dyninst_test_programs(
    ctx: Context,
    nw: NinjaWriter,
    output_root: Path,
    go_path: str,
    *,
    toolchains: str = "",
    programs: str = "",
):
    """
    This function is used to add the dyninst test programs to the ninja file.

    It is used to build the test programs for the dyninst test suite across
    the relevant architectures and go versions.
    """

    dd_module = "github.com/DataDog/datadog-agent"
    testprogs_path = "pkg/dyninst/testprogs"
    progs_path = f"{testprogs_path}/progs"
    progs_prefix = f"{dd_module}/{progs_path}/"
    output_base = f"{output_root}/{testprogs_path}/binaries"
    build_tags = ["test", "bpf"]

    # Find the dependencies of the test programs.
    tags_flag = f"-tags \"{','.join(build_tags)}\""
    list_format = "{{ .ImportPath }} {{ .Name }}: {{ join .Deps \" \" }}"
    # Run from within the progs directory so that the go list command can find
    # the go.mod file.
    with ctx.cd(progs_path):
        # Disable buildvcs to avoid attempting to invoke git, which can be
        # slow in VMs and we don't need it for our tests.
        list_cmd = f"go list -buildvcs=false -mod=readonly -test -f '{list_format}' {tags_flag} ./..."
        # Disable GOWORK because our testprogs go.mod isn't listed there.
        env = {"GOWORK": "off"}
        res = ctx.run(list_cmd, hide=True, env=env)
    if res.return_code != 0:
        raise Exit(message=f"Failed to list dependencies: {res.stderr}")
    pkg_deps = {}
    for line in res.stdout.splitlines():
        pkg_main, deps = line.split(": ", 1)
        pkg, name = pkg_main.split(" ", 1)
        pkg = pkg.removeprefix(progs_prefix)
        if name == "main":
            deps = (d for d in deps.split(" ") if d.startswith(progs_prefix))
            pkg_deps[pkg] = {d.removeprefix(progs_prefix) for d in deps}

    go_versions = (
        toolchains.split(",") if toolchains else ["go1.23.11", "go1.24.3", "go1.25.0", "go1.26rc1", "go1.27.3"]
    )
    if programs:
        selected = programs.split(",")
        unknown = set(selected) - pkg_deps.keys()
        if unknown:
            raise Exit(message=f"Unknown dyninst test programs: {sorted(unknown)}")
        pkg_deps = {pkg: pkg_deps[pkg] for pkg in selected}
    archs = ["amd64", "arm64"]

    # Avoiding cgo aids in reproducing the build environment. It's less good in
    # some ways because it's not likely that other folks build without CGO.
    # Eventually we're going to want a better story for how to test against a
    # variety of go binaries.
    outputs = set()
    for pkg, go_version, arch in itertools.product(
        pkg_deps.keys(),
        go_versions,
        archs,
    ):
        direct = glob.glob(f"{progs_path}/{pkg}/*.go")
        go_files = set(direct)
        go_files.add(f"{progs_path}/go.mod")
        for dep in pkg_deps[pkg]:
            dep_files = glob.glob(f"{progs_path}/{dep}/*.go")
            dep_files = [p for p in dep_files if not p.endswith("test.go")]
            go_files.update(os.path.abspath(p) for p in dep_files)
        config_str = f"arch={arch},toolchain={go_version}"
        output_path = f"{output_base}/{config_str}/{pkg}"
        output_path = os.path.abspath(output_path)
        outputs.add(output_path)
        pkg_path = os.path.abspath(f"./{progs_path}/{pkg}")
        nw.build(
            inputs=[pkg_path],
            outputs=[output_path],
            implicit=list(go_files),
            rule="gobin",
            pool="gobuild",
            variables={
                "go": go_path,
                "extra_arguments": " ".join(
                    [
                        # Trimpath is used so that the binaries have predictable
                        # source paths.
                        "-trimpath",
                        # Disable buildvcs to avoid attempting to invoke git, which can
                        # be slow in VMs and we don't need it for our tests.
                        "-buildvcs=false",
                    ]
                ),
                # Run from within the package directory so that the go build
                # command finds the go.mod file.
                "chdir": f"cd {pkg_path}",
                "tags": tags_flag,
                "ldflags": "-ldflags=\"-extldflags '-static'\"",
                "env": " ".join(
                    [
                        "CGO_ENABLED=0",
                        f"GOARCH={arch}",
                        "GOOS=linux",
                        f"GOTOOLCHAIN={go_version}",
                        "GOWORK=off",
                    ]
                ),
            },
        )

    # Filtered builds must not remove fixtures from other configurations.
    if toolchains or programs:
        return

    # Remove any previously built binaries that are no longer needed.
    for path in glob.glob(f"{output_base}/*/*"):
        path = os.path.abspath(path)
        if os.path.isfile(path) and path not in outputs:
            os.remove(path)
