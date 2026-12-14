#!/opt/datadog-agent/embedded/bin/python

import ctypes
import grp
import os
import os.path
import pwd
import stat
import subprocess
import unittest
from hashlib import sha256

from six import iteritems

EXPECTED_PRESENT = [
    "/etc/datadog-agent/datadog-docker.yaml",
    "/etc/datadog-agent/datadog-kubernetes.yaml",
    "/etc/datadog-agent/datadog-ecs.yaml",
    "/etc/datadog-agent/datadog-ci.yaml",
    "/etc/datadog-agent/install_info",
]

EXPECTED_ABSENT = [
    # This will be symlinked by an entrypoint script if no set by user
    "/etc/datadog-agent/datadog.yaml",
    # Same under the common root, which a cont-init script seeds from /etc/datadog-agent
    "/opt/datadog-agent/etc/datadog.yaml",
]

# Where the Agent writes when DD_COMMON_ROOT is set. Group-writable for OpenShift random UIDs.
COMMON_ROOT_DIRS = [
    "/opt/datadog-agent/etc",
    "/opt/datadog-agent/logs",
    "/opt/datadog-agent/run",
]

EXPECTED_CHECKSUMS = {
    # See https://github.com/DataDog/datadog-agent/pull/1337
    # and https://github.com/DataDog/datadog-agent/pull/5362
    "/etc/s6/init/init-stage3": "ea2d995df5a28709b2a040d2a212ebaa1e351c8233cc26cd4803fdc6df52d2b3",
    "/etc/s6/init/init-stage3-host-pid": "710c5b63d7bf1d23897991cba43b8de68aef163e570a2a676db2d897bb09baf7",
}


class TestFiles(unittest.TestCase):
    def test_malloc_conf(self):
        self.assertNotIn("MALLOC_CONF", os.environ)
        mallctl = ctypes.CDLL(None).mallctl
        mallctl.argtypes = [
            ctypes.c_char_p,
            ctypes.c_void_p,
            ctypes.POINTER(ctypes.c_size_t),
            ctypes.c_void_p,
            ctypes.c_size_t,
        ]
        mallctl.restype = ctypes.c_int
        for name, value_type, expected in [
            (b"config.malloc_conf", ctypes.c_char_p, b"background_thread:true,dirty_decay_ms:5000"),
            (b"opt.background_thread", ctypes.c_bool, True),
            (b"opt.dirty_decay_ms", ctypes.c_ssize_t, 5000),
        ]:
            with self.subTest(option=name):
                value = value_type()
                size = ctypes.c_size_t(ctypes.sizeof(value))
                self.assertEqual(mallctl(name, ctypes.byref(value), ctypes.byref(size), None, 0), 0)
                self.assertEqual(value.value, expected)

    def test_preloaded_libraries(self):
        libraries = [
            "/opt/lib/nosys.so",
            "/opt/datadog-agent/embedded/lib/libjemalloc.so.2",
        ]
        self.assertEqual(os.environ.get("LD_PRELOAD"), ":".join(libraries))
        with open("/proc/self/maps") as f:
            mappings = f.read()
        for library in libraries:
            self.assertTrue(os.path.isfile(library), library + " should be present")
            self.assertIn(os.path.realpath(library), mappings, library + " should be loaded")

    def test_files_present(self):
        for file in EXPECTED_PRESENT:
            self.assertTrue(os.path.isfile(file), file + " should be present")

    def test_files_absent(self):
        for file in EXPECTED_ABSENT:
            self.assertFalse(os.path.isfile(file), file + " should NOT be present")

    def test_files_checksums(self):
        for file, digest in iteritems(EXPECTED_CHECKSUMS):
            sha = sha256()
            with open(file, "rb") as f:
                for chunk in iter(lambda: f.read(4096), b""):
                    sha.update(chunk)
            self.assertEqual(sha.hexdigest(), digest, file + " checksum mismatch")

    def test_dd_agent_identity_marker(self):
        marker = "/opt/datadog-agent/.dd-agent-identity"
        marker_stat = os.stat(marker)
        dd_agent = pwd.getpwnam("dd-agent")

        self.assertEqual(marker_stat.st_uid, dd_agent.pw_uid)
        self.assertEqual(marker_stat.st_gid, dd_agent.pw_gid)
        self.assertEqual(stat.S_IMODE(marker_stat.st_mode), 0o440)

    def test_common_root_dirs(self):
        dd_agent = pwd.getpwnam("dd-agent")
        for path in COMMON_ROOT_DIRS:
            path_stat = os.stat(path)
            self.assertTrue(stat.S_ISDIR(path_stat.st_mode), path + " should be a directory")
            self.assertEqual(path_stat.st_uid, dd_agent.pw_uid, path)
            self.assertEqual(path_stat.st_gid, 0, path)
            self.assertEqual(stat.S_IMODE(path_stat.st_mode) & 0o070, 0o070, path + " should be group rwx")

    def test_common_root_helper(self):
        env = {k: v for k, v in os.environ.items() if k != "DD_COMMON_ROOT"}
        expected = [
            ({}, "/etc/datadog-agent"),
            ({"DD_COMMON_ROOT": ""}, "/opt/datadog-agent/etc"),
        ]
        for extra, conf_dir in expected:
            with self.subTest(env=extra):
                out = subprocess.run(
                    ["/common-root.sh", "conf"], env={**env, **extra}, check=True, capture_output=True, text=True
                ).stdout
                self.assertEqual(out, conf_dir + "\n")

    def test_processes_d_is_traversable_and_readable(self):
        root = "/opt/datadog-agent/processes.d"
        yaml_files = 0
        for current, dirs, files in os.walk(root, onerror=self.fail):
            mode = stat.S_IMODE(os.stat(current).st_mode)
            self.assertEqual(mode, 0o755, current)
            for name in files:
                if name.endswith(".yaml"):
                    path = os.path.join(current, name)
                    # os.stat follows the symlinks from the top level into aio/.
                    self.assertEqual(stat.S_IMODE(os.stat(path).st_mode), 0o644, path)
                    yaml_files += 1
        self.assertGreater(yaml_files, 0)

    def test_files_permissions(self):
        for root, dirs, files in os.walk("/"):
            dirs[:] = filter(
                lambda dir: not os.path.ismount(os.path.join(root, dir)), dirs
            )

            for name in dirs + files:
                f = os.path.join(root, name)

                try:
                    s = os.stat(f)
                except FileNotFoundError:
                    pass
                except Exception as e:
                    self.fail(f"Failed to stat {f}: {e}")
                self.assertFalse(
                    s.st_mode & (stat.S_IWOTH | stat.S_ISVTX) == stat.S_IWOTH,
                    f"{f} should not be world-writable",
                )

                try:
                    pwd.getpwuid(s.st_uid)
                except KeyError:
                    self.fail(f"Unknown user {s.st_uid} for {f}")

                try:
                    grp.getgrgid(s.st_gid)
                except KeyError:
                    self.fail(f"Unknown group {s.st_gid} for {f}")


if __name__ == "__main__":
    unittest.main()
