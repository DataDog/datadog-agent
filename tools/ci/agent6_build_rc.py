#!/usr/bin/env python3
"""Answer only the Agent 6 release-tag confirmation, after it is displayed.

The release task runs Git commands before prompting. Some use a fresh Invoke
Context, which reads from stdin even when INVOKE_RUN_IN_STREAM is set on the
outer task. Sending the answer in advance therefore loses it to those commands.
"""

import os
import re
import selectors
import signal
import subprocess
import sys
import time


PROMPT = re.compile(
    rb"(?m)^This task will create tags for (6\.53\.\d+-rc\.\d+) on the current commit: "
    rb"([0-9a-f]{7,64})(?: [^\r\n]{0,1000})?\. Is this OK\? \[y/N\] "
)
RELEASE_TITLE = re.compile(r"^\[release\] Update release\.json and Go modules for (6\.53\.\d+-rc\.\d+)")
ANSI_ESCAPE = re.compile(rb"\x1b\[[0-9;]*[A-Za-z]")
COMMAND = ["dda", "inv", "--", "-e", "release.build-rc", "-r", "6.53.x", "--patch-version"]
PROMPT_TIMEOUT = 60 * 60


def run(command, timeout=PROMPT_TIMEOUT):
    """Stream output and answer the expected prompt once; fail closed otherwise."""
    env = os.environ.copy()
    env.update(INVOKE_RUN_IN_STREAM="", PYTHONUNBUFFERED="1")
    process = subprocess.Popen(
        command,
        stdin=subprocess.PIPE,
        stdout=subprocess.PIPE,
        stderr=subprocess.STDOUT,
        env=env,
        start_new_session=True,
    )
    answered = False
    output_tail = b""
    deadline = time.monotonic() + timeout
    try:
        with selectors.DefaultSelector() as selector:
            selector.register(process.stdout, selectors.EVENT_READ)
            while True:
                remaining = max(0, deadline - time.monotonic()) if not answered else None
                if not selector.select(remaining):
                    print("Timed out waiting for the Agent 6 tag confirmation", file=sys.stderr)
                    return 1
                chunk = os.read(process.stdout.fileno(), 4096)
                if not chunk:
                    break
                sys.stdout.buffer.write(chunk)
                sys.stdout.buffer.flush()
                if not answered:
                    output_tail = (output_tail + chunk)[-8192:]
                    match = PROMPT.search(ANSI_ESCAPE.sub(b"", output_tail))
                    if match:
                        version, commit = (part.decode("ascii") for part in match.groups())
                        expected_commit = env.get("CI_COMMIT_SHA")
                        title = RELEASE_TITLE.match(env.get("CI_COMMIT_TITLE", ""))
                        if expected_commit and not expected_commit.startswith(commit):
                            print(f"Refusing to tag {commit}: job commit is {expected_commit}", file=sys.stderr)
                            return 1
                        if title and version != title.group(1):
                            print(f"Refusing to tag {version}: job release is {title.group(1)}", file=sys.stderr)
                            return 1
                        try:
                            process.stdin.write(b"y\n")
                            process.stdin.close()
                        except BrokenPipeError:
                            print("Release task closed stdin before confirmation", file=sys.stderr)
                            return 1
                        answered = True
        status = process.wait()
        if not answered and status == 0:
            print("Release task exited without the expected tag confirmation", file=sys.stderr)
            return 1
        return status if status >= 0 else 128 - status
    finally:
        if process.poll() is None:
            try:
                os.killpg(process.pid, signal.SIGKILL)
            except ProcessLookupError:
                pass
            process.wait()


if __name__ == "__main__":
    sys.exit(run(COMMAND))
