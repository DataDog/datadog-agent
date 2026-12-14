"""
Build or use the fake intake client CLI
"""

import os
import re

from invoke import task
from invoke.exceptions import Exit

from tasks.libs.build.bazel import bazel
from tasks.libs.common.color import color_message
from tasks.libs.common.git import get_ancestor_base_branch, get_changed_files, get_common_ancestor

VERSION_FILE = "test/fakeintake/version/VERSION"

# Paths that rebuild the published image (client/CLI/docs don't).
# Keep in sync with .fakeintake_server_paths in .gitlab-ci.yml.
SERVER_PATH_PREFIXES = (
    "test/fakeintake/cmd/server/",
    "test/fakeintake/server/",
    "test/fakeintake/aggregator/",
    "test/fakeintake/api/",
    "pkg/zstd/",
)
SERVER_FILES = (
    "test/fakeintake/go.mod",
    "test/fakeintake/go.sum",
    "pkg/zstd/go.mod",
    "pkg/zstd/go.sum",
    "test/fakeintake/BUILD.bazel",
    "deps/cacerts/cacerts.MODULE.bazel",
    "deps/images/images.MODULE.bazel",
)


def _is_server_file(path: str) -> bool:
    """True if changing `path` rebuilds the fakeintake image (needs a VERSION bump)."""
    if path in SERVER_FILES:
        return True
    # Test fixtures under the server paths don't affect the image.
    return path.endswith(".go") and path.startswith(SERVER_PATH_PREFIXES)


@task
def build(_):
    """
    Build the fake intake
    """
    print(
        color_message(
            """This command is deprecated, please use one of the following instead:
- bazel run //test:fakeintake
- bazel run //test:fakeintakectl""",
            "orange",
        )
    )
    bazel("build", "//test:fakeintake", "//test:fakeintakectl")


@task
def test(_):
    """
    Run the fake intake tests
    """
    print(color_message("This command is deprecated, please use `bazel test //test/fakeintake/...` instead", "orange"))
    bazel("test", "//test/fakeintake/...")


def _parse_version(raw: str) -> int:
    version = raw.strip()
    if not version.startswith("v") or not version[1:].isdigit():
        raise Exit(
            code=1,
            message=color_message(
                f"Invalid {VERSION_FILE} content {raw!r}: expected a 'v<int>' tag (e.g. 'v1')", "red"
            ),
        )
    return int(version[1:])


# Release branches (7.x.x) and PRs targeting them: the pinned fakeintake tag is
# published from main only, so their VERSION must never exceed main's.
_RELEASE_BRANCH = re.compile(r"^\d+\.\d+\.x$")


def _is_release_branch(name: str | None) -> bool:
    return bool(name and _RELEASE_BRANCH.match(name))


def _version_on_ref(ctx, ref: str) -> int | None:
    """Parse the VERSION file content on `ref`; None if unreadable or absent."""
    result = ctx.run(f"git show {ref}:{VERSION_FILE}", hide=True, warn=True)
    return _parse_version(result.stdout) if result.ok else None


def _check_version_not_bumped_off_main(ctx, branch: str):
    """
    Fail if the pinned tag on a release branch (or a PR targeting one) exceeds main's.

    publish_fakeintake_pinned publishes the pinned tag from main only, so a value
    greater than main's references an image that will never exist and breaks e2e
    on that branch (its pin is resolved directly by the e2e framework). Values
    already published from main are safe, e.g. a backport carrying main's current
    value alongside a fakeintake fix.
    """
    main_version = _version_on_ref(ctx, "origin/main")
    if main_version is None:
        # CI does full clones (GIT_DEPTH: 0), but local runs may not have origin/main.
        ctx.run("git fetch origin main", hide=True, warn=True)
        main_version = _version_on_ref(ctx, "origin/main")
    if main_version is None:
        raise Exit(
            code=1,
            message=color_message(
                f"Cannot read {VERSION_FILE} on origin/main to verify the pin on {branch}, failing closed", "red"
            ),
        )

    with open(VERSION_FILE) as f:
        version = _parse_version(f.read())

    if version > main_version:
        raise Exit(
            code=1,
            message=color_message(
                f"{VERSION_FILE} is 'v{version}' on {branch} but main has only published up to 'v{main_version}': "
                f"the pinned tag is published from main only, so 'v{version}' will never exist and e2e on "
                f"{branch} would fail to pull it. Never bump fakeintake outside main — revert the VERSION change.",
                "red",
            ),
        )

    print(
        color_message(
            f"OK: 'v{version}' on {branch} references a tag published from main (main is at 'v{main_version}')",
            "green",
        )
    )


@task
def check_version_bump(ctx):
    """
    Ensure test/fakeintake/version/VERSION is bumped whenever the fakeintake image changes.

    The pinned tag in VERSION is what e2e-framework's fakeintake defaults resolve to
    (see test/fakeintake/version). Only server-side changes rebuild the published image
    (see _is_server_file); such a merge must ship a strictly greater VERSION than its base
    branch so the newly published image gets a unique, immutable tag (see
    test/fakeintake/AGENTS.md). Client/CLI/docs changes don't touch the image, so they
    don't require a bump.

    On release branches and PRs targeting them, the pin must instead never exceed
    main's: publish_fakeintake_pinned publishes from main only, so a greater value
    references an image that will never exist and would break e2e on that branch
    (see _check_version_not_bumped_off_main).
    """
    base_branch = os.environ.get("COMPARE_TO_BRANCH") or get_ancestor_base_branch()

    commit_branch = os.environ.get("CI_COMMIT_BRANCH", "")
    if _is_release_branch(commit_branch) or _is_release_branch(base_branch):
        _check_version_not_bumped_off_main(ctx, commit_branch or base_branch)
        return

    # Resolve the merge-base as a concrete commit. get_common_ancestor fetches the
    # base ref when it is missing (CI does shallow clones with S3 caching), which a
    # raw `git diff <base>...HEAD` cannot do — that fails with "unknown revision".
    merge_base = get_common_ancestor(ctx, "HEAD", base_branch)

    changed_files = [f.strip() for f in get_changed_files(ctx, base=merge_base) if f.strip()]
    server_changes = [f for f in changed_files if _is_server_file(f)]

    if not server_changes:
        print(color_message("No fakeintake image (server) changes detected, VERSION bump not required", "green"))
        return

    with open(VERSION_FILE) as f:
        new_version_raw = f.read()
    new_version = _parse_version(new_version_raw)

    # VERSION may not exist at the merge-base (bootstrap PR / baseline reset), so
    # warn=True and treat a missing base file as version 0 instead of crashing.
    base_version_result = ctx.run(f"git show {merge_base}:{VERSION_FILE}", hide=True, warn=True)
    base_version = _parse_version(base_version_result.stdout) if base_version_result.ok else 0

    if new_version <= base_version:
        raise Exit(
            code=1,
            message=color_message(
                f"fakeintake image changed ({len(server_changes)} server file(s), e.g. {server_changes[0]}) but "
                f"{VERSION_FILE} was not bumped: it is 'v{new_version}', which must be strictly greater than "
                f"{base_branch}'s 'v{base_version}'. Bump {VERSION_FILE} to at least 'v{base_version + 1}' in this PR.",
                "red",
            ),
        )

    print(
        color_message(
            f"{VERSION_FILE} bumped from 'v{base_version}' to 'v{new_version}', OK",
            "green",
        )
    )
