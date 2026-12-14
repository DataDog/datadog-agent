"""Tests for Dockerfiles/agent/common-root.sh, which the image scripts source to follow DD_COMMON_ROOT.

The expected directories mirror commonRootOrPath in pkg/util/defaultpaths/path_nix.go.
"""

import os
import subprocess
import tempfile
import unittest
from pathlib import Path

REPO_ROOT = Path(__file__).resolve().parents[2]
AGENT_DIR = REPO_ROOT / 'Dockerfiles/agent'
HELPER = AGENT_DIR / 'common-root.sh'


def base_env(**extra):
    env = {k: v for k, v in os.environ.items() if not k.startswith('DD_')}
    env.update(extra)
    return env


def run(args, **extra):
    return subprocess.run(args, env=base_env(**extra), check=True, capture_output=True, text=True).stdout


class TestCommonRootDirs(unittest.TestCase):
    CASES = [
        # DD_COMMON_ROOT (None: unset), conf, log, run
        (None, '/etc/datadog-agent', '/var/log/datadog', '/opt/datadog-agent/run'),
        ('', '/opt/datadog-agent/etc', '/opt/datadog-agent/logs', '/opt/datadog-agent/run'),
        ('/opt/datadog-agent', '/opt/datadog-agent/etc', '/opt/datadog-agent/logs', '/opt/datadog-agent/run'),
        ('/custom/root//', '/custom/root/etc', '/custom/root/logs', '/custom/root/run'),
        ('/', '/etc', '/logs', '/run'),
    ]

    def test_executed(self):
        for root, conf, log, run_dir in self.CASES:
            extra = {} if root is None else {'DD_COMMON_ROOT': root}
            for kind, expected in (('conf', conf), ('log', log), ('run', run_dir)):
                with self.subTest(root=root, kind=kind):
                    self.assertEqual(run(['sh', str(HELPER), kind], **extra), expected + '\n')

    def test_executed_rejects_unknown_kind(self):
        result = subprocess.run(['sh', str(HELPER), 'bin'], env=base_env(), capture_output=True, text=True)
        self.assertEqual(result.returncode, 2)

    def test_sourced_sets_unexported_variables(self):
        script = f'. "{HELPER}"; printf "%s|%s|%s\\n" "$DD_CONF_DIR" "$DD_LOG_DIR" "$DD_RUN_DIR"; env | grep "^DD_[A-Z]*_DIR=" || true'
        for shell in ('sh', 'bash'):
            for root, conf, log, run_dir in self.CASES:
                extra = {} if root is None else {'DD_COMMON_ROOT': root}
                with self.subTest(shell=shell, root=root):
                    self.assertEqual(run([shell, '-c', script], **extra), f'{conf}|{log}|{run_dir}\n')

    def test_sourced_under_nounset(self):
        script = f'set -euo pipefail; . "{HELPER}"; echo "$DD_CONF_DIR"'
        self.assertEqual(run(['bash', '-c', script]), '/etc/datadog-agent\n')


class TestSeedConfDir(unittest.TestCase):
    def setUp(self):
        tmp = tempfile.TemporaryDirectory()
        self.addCleanup(tmp.cleanup)
        self.tmp = Path(tmp.name)
        self.shipped = self.tmp / 'shipped'
        (self.shipped / 'conf.d/disk.d').mkdir(parents=True)
        (self.shipped / 'datadog-kubernetes.yaml').write_text('shipped kubernetes\n')
        (self.shipped / 'datadog.yaml').write_text('shipped datadog\n')
        (self.shipped / 'conf.d/disk.d/conf.yaml.default').write_text('shipped disk\n')
        self.root = self.tmp / 'root'

    def seed(self, **extra):
        return run(['bash', '-c', f'set -euo pipefail; . "{HELPER}"; dd_seed_conf_dir "{self.shipped}"'], **extra)

    def test_unset_root_copies_nothing(self):
        self.seed()
        self.assertFalse(self.root.exists())

    def test_copies_without_clobbering(self):
        conf = self.root / 'etc'
        (conf / 'conf.d').mkdir(parents=True)
        (conf / 'datadog.yaml').write_text('mounted by the user\n')
        os.symlink('datadog-kubernetes.yaml', conf / 'system-probe.yaml')

        self.seed(DD_COMMON_ROOT=str(self.root))

        self.assertEqual((conf / 'datadog.yaml').read_text(), 'mounted by the user\n')
        self.assertEqual((conf / 'datadog-kubernetes.yaml').read_text(), 'shipped kubernetes\n')
        self.assertEqual((conf / 'conf.d/disk.d/conf.yaml.default').read_text(), 'shipped disk\n')
        self.assertEqual(os.readlink(conf / 'system-probe.yaml'), 'datadog-kubernetes.yaml')

    @unittest.skipIf(os.geteuid() == 0, 'root can write to any directory')
    def test_unwritable_conf_dir_fails(self):
        conf = self.root / 'etc'
        conf.mkdir(parents=True)
        conf.chmod(0o555)
        self.addCleanup(conf.chmod, 0o755)
        result = subprocess.run(
            ['bash', '-c', f'set -euo pipefail; . "{HELPER}"; dd_seed_conf_dir "{self.shipped}"'],
            env=base_env(DD_COMMON_ROOT=str(self.root)),
            capture_output=True,
            text=True,
        )
        self.assertEqual(result.returncode, 1)
        self.assertIn('is not writable', result.stderr)

    def test_seeding_again_keeps_changes(self):
        conf = self.root / 'etc'
        self.seed(DD_COMMON_ROOT=str(self.root))
        (conf / 'conf.d/disk.d/conf.yaml.default').unlink()
        (conf / 'datadog-kubernetes.yaml').write_text('edited\n')

        self.seed(DD_COMMON_ROOT=str(self.root))

        self.assertEqual((conf / 'datadog-kubernetes.yaml').read_text(), 'edited\n')
        # A shipped file that a cont-init script removed stays removed, as in the image layer.
        self.assertFalse((conf / 'conf.d/disk.d/conf.yaml.default').exists())

    def test_new_shipped_files_arrive_after_an_image_change(self):
        conf = self.root / 'etc'
        self.seed(DD_COMMON_ROOT=str(self.root))
        (conf / 'datadog-kubernetes.yaml').write_text('edited\n')
        # A newer image ships another integration.
        (self.shipped / 'conf.d/new.d').mkdir()
        (self.shipped / 'conf.d/new.d/conf.yaml.default').write_text('new integration\n')

        self.seed(DD_COMMON_ROOT=str(self.root))

        self.assertEqual((conf / 'conf.d/new.d/conf.yaml.default').read_text(), 'new integration\n')
        self.assertEqual((conf / 'datadog-kubernetes.yaml').read_text(), 'edited\n')


class TestContInitScripts(unittest.TestCase):
    """Runs cont-init scripts with /common-root.sh pointing at the repository copy."""

    def setUp(self):
        tmp = tempfile.TemporaryDirectory()
        self.addCleanup(tmp.cleanup)
        self.tmp = Path(tmp.name)
        self.conf = self.tmp / 'etc'
        (self.conf / 'conf.d/kubernetes_apiserver.d').mkdir(parents=True)
        (self.conf / 'datadog-kubernetes.yaml').write_text('kubernetes\n')
        (self.conf / 'conf.d/kubernetes_apiserver.d/conf.yaml.example').write_text('apiserver\n')

    def run_script(self, name, **extra):
        text = (AGENT_DIR / 'cont-init.d' / name).read_text().replace('. /common-root.sh', f'. "{HELPER}"')
        script = self.tmp / name
        script.write_text(text)
        return run(['bash', str(script)], DD_COMMON_ROOT=str(self.tmp), **extra)

    def test_kubernetes_links_datadog_yaml_inside_the_root(self):
        self.run_script('50-kubernetes.sh', KUBERNETES='yes', DD_LEADER_ELECTION='true')
        link = self.conf / 'datadog.yaml'
        self.assertEqual(os.readlink(link), str(self.conf / 'datadog-kubernetes.yaml'))
        self.assertEqual(link.read_text(), 'kubernetes\n')
        self.assertTrue((self.conf / 'conf.d/kubernetes_apiserver.d/conf.yaml.default').exists())

    def test_defaults_creates_datadog_yaml_inside_the_root(self):
        self.run_script('59-defaults.sh')
        self.assertEqual((self.conf / 'datadog.yaml').read_text(), '')


if __name__ == '__main__':
    unittest.main()
