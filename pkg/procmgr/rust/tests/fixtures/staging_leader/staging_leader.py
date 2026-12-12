# Unless explicitly stated otherwise all files in this repository are licensed
# under the Apache License Version 2.0.
# This product includes software developed at Datadog (https://www.datadoghq.com/).
# Copyright 2026-present Datadog, Inc.

"""Leader for the staging e2e tests whose member outlives it.

It forks one member into the leader's process group, then exits at once. The member publishes
`staging-member-ready` and waits for `staging-member-release`. The test writes that file only after
the daemon has started waiting for the member's group. Only then does the member check whether the
staging directory is still present, record `present` or `absent` in `staging-member-record`, and
exit.

Argument 1 is the test root. Argument 2 is the staging directory name under it.

Uses os.fork so we never call sys.executable (empty under Bazel runfiles).
"""

import os
import sys
import time

root = sys.argv[1]
staging = sys.argv[2]


def path(name):
    return os.path.join(root, name)


def publish(name, text):
    # A rename, so a reader never sees a partial file.
    tmp = path(name + ".tmp")
    with open(tmp, "w", encoding="utf-8") as f:
        f.write(text)
    os.replace(tmp, path(name))


def wait_for(name, timeout=60.0):
    # The cap keeps a failed test from leaking the member.
    deadline = time.monotonic() + timeout
    while not os.path.exists(path(name)):
        if time.monotonic() >= deadline:
            os._exit(1)
        time.sleep(0.02)


member = os.fork()
if member == 0:
    # A fork keeps the leader's process group. Stdio goes to /dev/null, so the member never holds a
    # pipe that belongs to the daemon.
    devnull = os.open(os.devnull, os.O_RDWR)
    for fd in (0, 1, 2):
        os.dup2(devnull, fd)
    if devnull > 2:
        os.close(devnull)
    publish("staging-member-ready", "ready")
    wait_for("staging-member-release")
    present = os.path.isdir(path(staging))
    publish("staging-member-record", "present" if present else "absent")
    os._exit(0)

sys.exit(0)
