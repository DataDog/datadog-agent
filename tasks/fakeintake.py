"""
Build or use the fake intake client CLI
"""

from invoke import task

from tasks.libs.build.bazel import bazel
from tasks.libs.common.color import color_message


@task
def build(_):
    """
    Build the fake intake
    """
    print(
        color_message(
            "DEPRECATED - use `bazel run //test:fakeintake` or `bazel run //test:fakeintakectl` instead", "orange"
        )
    )
    bazel("build", "//test:fakeintake", "//test:fakeintakectl")


@task
def test(_):
    """
    Run the fake intake tests
    """
    print(color_message("DEPRECATED - use `bazel test //test/fakeintake/...` instead", "orange"))
    bazel("test", "//test/fakeintake/...")


@task
def check_version_bump(_):
    print(color_message("DEPRECATED - use `bazel test //test/fakeintake/version:write_version_test` instead", "orange"))
    bazel("test", "//test/fakeintake/version:write_version_test")
