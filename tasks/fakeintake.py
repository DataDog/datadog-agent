"""
Build or use the fake intake client CLI
"""

from invoke import task

from tasks.libs.build.bazel import bazel
from tasks.libs.common.color import color_message
from tasks.libs.common.go import go_build
from tasks.schema.generate import schema_codegen


@task
def build(ctx):
    """
    Build the fake intake
    """
    go_build(ctx, "test/fakeintake/cmd/server/main.go", bin_path="test/fakeintake/build/fakeintake")
    go_build(ctx, "test/fakeintake/cmd/client/main.go", bin_path="test/fakeintake/build/fakeintakectl")


@task
def test(ctx):
    """
    Run the fake intake tests
    """
    # TODO: remove once Bazel is used to build the Agent
    schema_codegen(ctx)

    with ctx.cd("test/fakeintake"):
        ctx.run("go test ./...")


@task
def check_version_bump(_):
    print(color_message("DEPRECATED - use `bazel test //test/fakeintake/version:write_version_test` instead", "orange"))
    bazel("test", "//test/fakeintake/version:write_version_test")
