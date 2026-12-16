"""The container par-control definitions must use the same restart policy as the host templates.

A bootstrap failure (for example an executor configuration error) exits within a few seconds.
Without runtime_success_sec, each short run resets the restart delay to restart_sec, so
par-control restarts forever instead of backing off.
"""

import unittest
from pathlib import Path

import yaml

REPO_ROOT = Path(__file__).resolve().parents[2]
CONTAINER_DEFINITIONS = (
    REPO_ROOT / 'Dockerfiles/agent/processes.d/datadog-agent-par-control.yaml',
    REPO_ROOT / 'Dockerfiles/agent/processes.d/aio/datadog-agent-par-control.yaml',
)
HOST_TEMPLATES = (
    REPO_ROOT / 'pkg/fleet/installer/packages/embedded/tmpl/datadog-agent-par-control.yaml.tmpl',
    REPO_ROOT / 'pkg/fleet/installer/packages/embedded/tmpl/datadog-agent-par-control-windows.yaml.tmpl',
)
RESTART_KEYS = (
    'restart',
    'restart_sec',
    'restart_max_delay_sec',
    'runtime_success_sec',
    'start_limit_burst',
    'start_limit_interval_sec',
)


def restart_policy(path):
    definition = yaml.safe_load(path.read_text())
    return {key: definition.get(key) for key in RESTART_KEYS}


class ParControlRestartPolicyTests(unittest.TestCase):
    def test_host_templates_set_every_restart_key(self):
        for host in HOST_TEMPLATES:
            with self.subTest(host=host.name):
                policy = restart_policy(host)
                self.assertEqual(
                    {key: value for key, value in policy.items() if value is None},
                    {},
                    'host template must set every restart key',
                )
                self.assertGreaterEqual(policy['runtime_success_sec'], 60)

    def test_container_definitions_match_host_restart_policy(self):
        for host in HOST_TEMPLATES:
            expected = restart_policy(host)
            for container in CONTAINER_DEFINITIONS:
                with self.subTest(container=str(container.relative_to(REPO_ROOT)), host=host.name):
                    self.assertEqual(restart_policy(container), expected)


if __name__ == '__main__':
    unittest.main()
