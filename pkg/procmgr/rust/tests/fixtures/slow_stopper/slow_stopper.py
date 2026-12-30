"""Long-running process that takes a second to stop, for the daemon shutdown e2e tests.

Argument 1 is the test root. The process publishes a ready file there once it handles SIGTERM.
On SIGTERM it waits, records whether the daemon that started it is still running, and exits. A
daemon that exits without waiting leaves this process running or recording that the daemon is gone.
"""

import os
import signal
import sys
import time

root = sys.argv[1]
daemon_pid = os.getppid()


def publish(name, content):
    """Write through a rename, so a file that exists is complete."""
    path = os.path.join(root, name)
    with open(path + ".tmp", "w") as f:
        f.write(content)
    os.replace(path + ".tmp", path)


def on_sigterm(signum, frame):
    time.sleep(1)
    # The parent PID changes once the daemon has exited.
    publish("slow-stopper-record", f"daemon_running={str(os.getppid() == daemon_pid).lower()}\n")
    sys.exit(0)


signal.signal(signal.SIGTERM, on_sigterm)
publish("slow-stopper-ready", "ready\n")
time.sleep(300)
