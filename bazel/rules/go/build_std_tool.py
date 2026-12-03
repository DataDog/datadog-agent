# Unless explicitly stated otherwise all files in this repository are licensed
# under the Apache License Version 2.0.
# This product includes software developed at Datadog (https://www.datadoghq.com/).
# Copyright 2026-present Datadog, Inc.

"""Build a Go standard library cmd/<tool> executable hermetically."""

import argparse
import os
import subprocess
import sys
import tempfile


def main(argv: list[str]) -> int:
    parser = argparse.ArgumentParser()
    parser.add_argument("--go", required=True)
    parser.add_argument("--goroot", required=True)
    parser.add_argument("--out", required=True)
    parser.add_argument("--tool", required=True)
    args = parser.parse_args(argv)

    with tempfile.TemporaryDirectory(prefix="go-std-tool-") as tmp:
        env = os.environ.copy()
        env["GOROOT"] = os.path.abspath(args.goroot)
        env["GOCACHE"] = os.path.join(tmp, "gocache")
        env["GOPATH"] = os.path.join(tmp, "gopath")
        env["HOME"] = tmp
        env["USERPROFILE"] = tmp
        env["LOCALAPPDATA"] = os.path.join(tmp, "localappdata")
        env["APPDATA"] = os.path.join(tmp, "appdata")

        result = subprocess.run(
            [
                os.path.abspath(args.go),
                "build",
                "-trimpath",
                "-ldflags=-buildid= -s -w",
                "-o",
                os.path.abspath(args.out),
                f"cmd/{args.tool}",
            ],
            env=env,
            check=False,
        )
        return result.returncode


if __name__ == "__main__":
    sys.exit(main(sys.argv[1:]))
