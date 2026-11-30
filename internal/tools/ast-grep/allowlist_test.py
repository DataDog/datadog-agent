"""Fail if an allowlisted file is no longer owned by a Bazel Go test."""

import sys
from pathlib import Path


def main():
    labels = Path(sys.argv[1]).read_text(encoding="utf-8").splitlines()
    sources = {label.removeprefix("//").replace(":", "/", 1).lstrip("/") for label in labels}
    stale = sorted(set(sys.argv[2:]) - sources)
    for source in stale:
        print(f"{source}: no longer in a go_test's srcs; update allowlists/no_test_time_sleep.bzl", file=sys.stderr)
    return bool(stale)


if __name__ == "__main__":
    sys.exit(main())
