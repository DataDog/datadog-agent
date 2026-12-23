import subprocess
import unittest
from unittest.mock import MagicMock, patch

from invoke import Context, Exit

from tasks import install_tasks


class _InProcessPool:
    """Stand-in for multiprocessing.Pool that runs the workers in this process, so mocks apply."""

    def __init__(self, *_args, **_kwargs):
        pass

    def __enter__(self):
        return self

    def __exit__(self, *_exc):
        return False

    def map(self, func, iterable):
        return [func(item) for item in iterable]


@patch('tasks.install_tasks.get_gobin', new=MagicMock(return_value='/nonexistent-gobin'))
@patch('tasks.install_tasks.multiprocessing.Pool', new=_InProcessPool)
class TestInstallTools(unittest.TestCase):
    def _run(self, run_side_effect):
        calls = []

        def fake_run(cmd, **kwargs):
            calls.append((cmd, kwargs))
            return run_side_effect(cmd)

        with patch('tasks.install_tasks.subprocess.run', side_effect=fake_run):
            install_tasks.install_tools(Context(), max_retry=1)
        return calls

    def test_prebuilds_std_once_before_tool_installs(self):
        calls = self._run(lambda cmd: subprocess.CompletedProcess(cmd, 0, '', ''))

        commands = [cmd for cmd, _ in calls]
        tools = [tool for tools in install_tasks.TOOLS.values() for tool in tools]
        self.assertEqual(commands[0], ['go', 'build', 'std'])
        self.assertEqual(commands[1:], [['go', 'install', tool] for tool in tools])

        # The prebuild must share the installs' directory and environment, or they won't hit its cache entries.
        prebuild_kwargs = calls[0][1]
        for _, install_kwargs in calls[1:]:
            self.assertEqual(prebuild_kwargs['cwd'], install_kwargs['cwd'])
            self.assertEqual(prebuild_kwargs['env'], install_kwargs['env'])

    def test_prebuild_failure_does_not_stop_tool_installs(self):
        def run(cmd):
            return subprocess.CompletedProcess(cmd, 1 if cmd[:2] == ['go', 'build'] else 0, '', '')

        calls = self._run(run)

        tools = [tool for tools in install_tasks.TOOLS.values() for tool in tools]
        self.assertEqual([cmd for cmd, _ in calls[1:]], [['go', 'install', tool] for tool in tools])

    def test_tool_install_failure_still_fails_the_task(self):
        def run(cmd):
            return subprocess.CompletedProcess(cmd, 1 if cmd[:2] == ['go', 'install'] else 0, '', 'boom')

        with self.assertRaises(Exit):
            self._run(run)


if __name__ == '__main__':
    unittest.main()
