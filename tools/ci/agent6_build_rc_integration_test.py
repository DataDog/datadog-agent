#!/usr/bin/env python3
"""Exercise main's actual build-rc task without touching a remote or creating tags."""

import os
import shutil
import subprocess
import sys
import tempfile
from pathlib import Path


# Replace the Invoke collection in an isolated copy, not in the real main clone.
# Keep build_rc, its branch checks and confirmation intact. Stop at the first
# tagging call; the worktree setup, version lookup and GitLab API are stubbed.
COLLECTION = """\
from contextlib import contextmanager
from invoke import Collection
from tasks import release

@contextmanager
def local_agent_context(ctx, branch):
    assert branch == "6.53.x"
    yield

class Version:
    def __str__(self):
        return "6.53.3-rc.8"

    def branch(self):
        return "6.53.x"

def stop_before_tagging(*args, **kwargs):
    print("SAFE TEST: reached tag_version without creating a tag", flush=True)
    raise SystemExit(0)

release.agent_context = local_agent_context
release.get_gitlab_repo = lambda: object()
release.next_rc_version = lambda *args: Version()
release.tag_version = stop_before_tagging
ns = Collection()
release_collection = Collection("release")
release_collection.add_task(release.build_rc, name="build-rc")
ns.add_collection(release_collection)
"""
MARKER = "SAFE TEST: reached tag_version without creating a tag"


def main(main_checkout):
    helper = Path(__file__).with_name("agent6_build_rc.py").resolve()
    with tempfile.TemporaryDirectory(prefix="agent6-build-rc-test-") as directory:
        root = Path(directory)
        shutil.copytree(Path(main_checkout) / "tasks", root / "tasks", ignore=shutil.ignore_patterns("__pycache__"))
        source = Path(__file__).resolve().parents[2]
        unit_task = f"""
import subprocess
import sys
from invoke import task

@task
def confirmation_unit_tests(c):
    subprocess.run([sys.executable, "-m", "unittest", "discover", "-s", "tasks/unit-tests",
                    "-p", "agent6_build_rc_tests.py", "-v"], cwd={str(source)!r}, check=True)

ns.add_task(confirmation_unit_tests, name="confirmation-unit-tests")
"""
        (root / "tasks" / "__init__.py").write_text(COLLECTION + unit_task)
        subprocess.run(["git", "init", "-q", "-b", "6.53.x"], cwd=root, check=True)
        subprocess.run(
            [
                "git",
                "-c",
                "user.name=Test",
                "-c",
                "user.email=test@example.invalid",
                "commit",
                "-q",
                "--allow-empty",
                "-m",
                "[release] Update release.json and Go modules for 6.53.3-rc.8",
            ],
            cwd=root,
            check=True,
        )
        env = os.environ.copy()
        fixture_sha = subprocess.run(
            ["git", "rev-parse", "HEAD"], cwd=root, check=True, capture_output=True, text=True
        ).stdout.strip()
        # dda's legacy-tasks dependencies were synced by the job already.
        env.update(
            UV_OFFLINE="1",
            CI="true",
            GITLAB_CI="true",
            CI_COMMIT_SHA=fixture_sha,
            CI_COMMIT_TITLE="[release] Update release.json and Go modules for 6.53.3-rc.8",
        )
        for key in ("GITHUB_TOKEN", "GITLAB_TOKEN", "DDOCTOSTS_ID_TOKEN"):
            env.pop(key, None)
        # Run the unit tests in the same legacy Invoke environment as the job.
        subprocess.run(
            ["dda", "inv", "--", "-e", "confirmation-unit-tests"], cwd=root, env=env, check=True, timeout=180
        )
        result = subprocess.run(
            [sys.executable, str(helper)], cwd=root, env=env, text=True, capture_output=True, timeout=180
        )
        print(result.stdout, end="")
        print(result.stderr, end="", file=sys.stderr)
        if result.returncode or MARKER not in result.stdout:
            raise SystemExit("Agent 6 build-rc confirmation integration test failed")
        tags = subprocess.run(["git", "tag", "--list"], cwd=root, check=True, capture_output=True, text=True)
        if tags.stdout:
            raise SystemExit("Integration test unexpectedly created a tag")
        print("Agent 6 build-rc confirmation integration test passed")


if __name__ == "__main__":
    if len(sys.argv) != 2:
        raise SystemExit("Usage: agent6_build_rc_integration_test.py <main-checkout>")
    main(sys.argv[1])
