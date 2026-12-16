import os
import re
import shutil
import sys

from invoke import task
from invoke.exceptions import Exit

from tasks.build_tags import get_default_build_tags
from tasks.flavor import AgentFlavor
from tasks.libs.build.bazel import build_binary_with_bazel
from tasks.libs.common.go import go_build
from tasks.libs.common.utils import REPO_PATH, bin_name, get_build_flags
from tasks.windows_resources import build_messagetable, build_rc, versioninfo_vars

BIN_NAME = "otel-agent"
CFG_NAME = "otel-config.yaml"
BIN_DIR = os.path.join(".", "bin", "otel-agent")
BIN_PATH = os.path.join(BIN_DIR, bin_name("otel-agent"))
DDOT_AGENT_IMAGE_NAME = "datadog/agent"
DDOT_AGENT_TAG = "main-ddot"
DDOT_BYOC_DOCKERFILE = os.path.join("Dockerfiles", "agent-ddot", "Dockerfile.agent-otel")


@task
def byoc_release(ctx, version: str):
    """
    Modify dockerfile
    """
    with open(DDOT_BYOC_DOCKERFILE) as file:
        contents = file.readlines()

    with open(DDOT_BYOC_DOCKERFILE, 'w') as file:
        for line in contents:
            if re.search("^ARG AGENT_VERSION=.*$", line):
                line = f"ARG AGENT_VERSION={version}\n"
            file.write(line)


@task
def build(ctx, byoc=False, flavor=AgentFlavor.base.name, enable_bazel=False, install_path=None):
    """
    Build the otel agent
    """

    # When cross-compiling for Windows on Linux, bin_name() returns "otel-agent"
    # (no .exe) because it checks sys.platform, not GOOS. Compute the correct
    # output path here so Go writes otel-agent.exe for Windows targets.
    cross_compiling_windows = sys.platform != 'win32' and os.environ.get('GOOS') == 'windows'
    if cross_compiling_windows:
        bin_path = os.path.join(BIN_DIR, "otel-agent.exe")
    else:
        bin_path = BIN_PATH

    if os.path.exists(bin_path):
        os.remove(bin_path)

    flavor = AgentFlavor[flavor]

    if enable_bazel:
        if byoc:
            raise NotImplementedError("--enable-bazel does not support --byoc.")
        if cross_compiling_windows:
            raise NotImplementedError("--enable-bazel does not support cross compiling.")
        if install_path is not None:
            raise NotImplementedError("--enable-bazel does not support --install-path.")
        build_binary_with_bazel("//cmd/otel-agent:otel-agent", bin_path=bin_path, fips_backend=flavor.fips_backend())
    else:
        ldflags, gcflags, env = get_build_flags(ctx)
        build_tags = get_default_build_tags(build="otel-agent", flavor=flavor)
        ldflags += f' -X github.com/DataDog/datadog-agent/cmd/otel-agent/command.BYOC={byoc}'

        # generate windows resources
        if sys.platform == 'win32' or cross_compiling_windows:
            build_messagetable(ctx, fips_backend=flavor.fips_backend())
            vars = versioninfo_vars(ctx)
            build_rc(
                ctx,
                "cmd/otel-agent/windows_resources/otel-agent.rc",
                vars=vars,
                out="cmd/otel-agent/rsrc.syso",
                fips_backend=flavor.fips_backend(),
            )

        go_build(
            ctx,
            f"{REPO_PATH}/cmd/otel-agent",
            mod="readonly",
            build_tags=build_tags,
            ldflags=ldflags,
            gcflags=gcflags,
            bin_path=bin_path,
            check_deadcode=os.getenv("DEPLOY_AGENT") == "true",
            coverage=os.getenv("E2E_COVERAGE_PIPELINE") == "true",
            env=env,
            fips_backend=flavor.fips_backend(),
            install_path=install_path,
        )

    dist_folder = os.path.join(BIN_DIR, "dist")
    if os.path.exists(dist_folder):
        shutil.rmtree(dist_folder)
    os.mkdir(dist_folder)

    shutil.copy("./cmd/otel-agent/dist/otel-config.yaml", os.path.join(dist_folder, "otel-config.yaml"))


@task
def image_build(ctx, arch='amd64', base_version='latest', tag=DDOT_AGENT_TAG, push=False, no_cache=False):
    """
    Build the otel agent container image
    """

    build_context = os.path.join("Dockerfiles", "agent")
    dockerfile = os.path.join("Dockerfiles", "agent-ddot", "Dockerfile")

    otel_binary = os.path.join(BIN_DIR, BIN_NAME)
    config_file = os.path.join(BIN_DIR, "dist", CFG_NAME)

    if (not os.path.exists(otel_binary)) or (not os.path.exists(config_file)):
        print("Please run otel-agent.build")
        raise Exit(code=1)

    shutil.copy2(otel_binary, build_context)
    shutil.copy2(config_file, build_context)

    common_build_opts = (
        f"-t {DDOT_AGENT_IMAGE_NAME}:{tag} -f {dockerfile} --build-arg=\"BASE_IMAGE_DD_VERSION={base_version}\""
    )
    if no_cache:
        common_build_opts = f"{common_build_opts} --no-cache"
    ctx.run(f"docker build {common_build_opts} --platform linux/{arch} {build_context}")
    if push:
        ctx.run(f"docker push {tag}")

    os.remove(os.path.join(build_context, BIN_NAME))
    os.remove(os.path.join(build_context, CFG_NAME))
