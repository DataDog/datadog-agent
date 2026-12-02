"""
secret_generic_connector namespaced tasks
"""

import os
import platform
import sys

from invoke import task

from tasks.build_tags import get_default_build_tags
from tasks.flavor import FipsBackend
from tasks.libs.build.bazel import build_binary_with_bazel
from tasks.libs.common.constants import CONTAINER_PLATFORM_MAPPING, REPO_PATH
from tasks.libs.common.go import go_build
from tasks.libs.common.utils import bin_name, get_build_flags, msgo_embedded_lib_rpath
from tasks.libs.releasing.version import get_version
from tasks.windows_resources import build_messagetable, build_rc, versioninfo_vars

BINARY_NAME = "secret-generic-connector"
BIN_DIR = os.path.join(".", "bin", "secret-generic-connector")
BIN_PATH = os.path.join(BIN_DIR, bin_name(BINARY_NAME))


@task
def build(
    ctx,
    rebuild=False,
    race=False,
    go_mod="readonly",
    output_bin=None,
    strip_binary=True,
    fips_backend=FipsBackend.none,
    arch_suffix=False,
    enable_bazel=False,
    install_path=None,
):
    """
    Build the secret-generic-connector binary.

    install_path is where the Agent is installed (default: /opt/datadog-agent). Linux msgo FIPS builds load OpenSSL from
    its embedded/lib. Bazel builds take it from INSTALL_DIR instead, as //:install_dir, a single value for the whole build.
    """
    if enable_bazel:
        if output_bin:
            raise NotImplementedError("--enable-bazel does not support --output-bin")
        if arch_suffix:
            raise NotImplementedError(
                "--enable-bazel does not support --arch-suffix yet. Ask agent-build about this need"
            )
        if race:
            raise NotImplementedError("--enable-bazel does not support --race. Use bazel build directly.")
        if install_path:
            raise NotImplementedError(
                "--enable-bazel does not support --install-path: Bazel takes it from INSTALL_DIR, for the whole build"
            )
        build_binary_with_bazel(
            "//cmd/secret-generic-connector:secret-generic-connector", bin_path=BIN_PATH, fips_backend=fips_backend
        )
        return

    version = get_version(ctx, include_git=True)

    # generate windows resources
    if sys.platform == 'win32':
        build_messagetable(ctx, fips_backend=fips_backend)
        vars = versioninfo_vars(ctx)
        build_rc(
            ctx,
            "cmd/secret-generic-connector/windows_resources/secret-generic-connector.rc",
            vars=vars,
            out="cmd/secret-generic-connector/rsrc.syso",
            fips_backend=fips_backend,
        )

    ldflags, gcflags, env = get_build_flags(ctx)

    # ldflags: -s -w to reduce binary size, -s not compatible with FIPS
    # https://github.com/DataDog/datadog-secret-backend/blob/v1/.github/workflows/release.yaml
    ldflags += f" -X main.appVersion={version}"
    if strip_binary:
        if fips_backend == FipsBackend.none:
            ldflags += " -s -w"
        else:
            ldflags += " -w"

    # Linux msgo builds dlopen OpenSSL, so point them to the Agent's embedded one, as Bazel's dd_agent_go_binary does
    # with EMBEDDED_LIB_DIRS. Only omnibus FIPS builds need this here: drop it, with install_path, once they build the
    # connector with Bazel.
    target_os = env.get("GOOS") or os.getenv("GOOS") or platform.system().lower()
    if fips_backend == FipsBackend.msgo and target_os == "linux":
        ldflags += f" -r {msgo_embedded_lib_rpath(install_path or '/opt/datadog-agent')}"

    # gcflags: -l disables inlining to reduce binary size.
    # get_build_flags() only sets gcflags for DELVE/NO_GO_OPT, and both already disable inlining,
    # so only fall back to our own flag when it left gcflags empty.
    # https://github.com/DataDog/datadog-secret-backend/blob/v1/.github/workflows/release.yaml
    if not gcflags:
        gcflags = "all=-l"

    # FIPS mode requires CGO for BoringCrypto bindings
    # Non-FIPS builds use CGO_ENABLED=0 for static binary
    env["CGO_ENABLED"] = "0" if fips_backend == FipsBackend.none else "1"
    build_tags = get_default_build_tags(build="secret-generic-connector", flavor=fips_backend.agent_flavor())
    bin_path = output_bin or BIN_PATH

    if arch_suffix:
        arch = CONTAINER_PLATFORM_MAPPING.get(platform.machine().lower())
        bin_path = f'{bin_path}.{arch}'

    go_build(
        ctx,
        f"{REPO_PATH}/cmd/secret-generic-connector",
        mod=go_mod,
        race=race,
        rebuild=rebuild,
        gcflags=gcflags,
        ldflags=ldflags,
        build_tags=build_tags,
        bin_path=bin_path,
        env=env,
        check_deadcode=os.getenv("DEPLOY_AGENT") == "true",
        fips_backend=fips_backend,
    )


@task
def clean(ctx):
    """
    Remove artifacts for secret-generic-connector
    """
    print("Removing secret-generic-connector binary artifacts")
    ctx.run(f"rm -rf {BIN_DIR}")
