"""Graceful-stop probe for the staging cleanup e2e tests.

Argument 1 is the test root and argument 2 is the staging directory name under it. On SIGTERM
the probe records whether the staging directory is present, waits briefly, records again, and
exits. The test reads the record after the daemon has exited.
"""

import os
import signal
import sys
import time

root, staging = sys.argv[1], sys.argv[2]
staging_path = os.path.join(root, staging)
record_path = os.path.join(root, "staging-probe-record")
ready_path = os.path.join(root, "staging-probe-ready")


def on_sigterm(signum, frame):
    at_stop = os.path.isdir(staging_path)
    time.sleep(0.5)
    after_wait = os.path.isdir(staging_path)
    with open(record_path, "w") as record:
        record.write(f"at_stop={str(at_stop).lower()} after_wait={str(after_wait).lower()}\n")
    sys.exit(0)


signal.signal(signal.SIGTERM, on_sigterm)
with open(ready_path, "w") as ready:
    ready.write("ready\n")
time.sleep(300)
