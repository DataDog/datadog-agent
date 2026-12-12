import io
import tempfile
import unittest
from pathlib import Path
from unittest.mock import MagicMock, patch

from invoke import MockContext
from invoke.exceptions import Exit

from tasks.libs.build.ninja import NinjaWriter
from tasks.system_probe import (
    _DYNINST_TESTPROGS_INSTALL_TARGET,
    build_dyninst_test_programs,
    ninja_add_dyninst_test_programs,
)


class TestDyninstTestProgramFilters(unittest.TestCase):
    def generate(self, existing=False, **filters):
        ctx = MagicMock()
        prefix = 'github.com/DataDog/datadog-agent/pkg/dyninst/testprogs/progs/'
        ctx.run.return_value.return_code = 0
        ctx.run.return_value.stdout = f'{prefix}simple main: fmt\n{prefix}sample main: fmt\n'
        output = io.StringIO()
        with patch('tasks.system_probe.glob.glob', return_value=['/tmp/unused-fixture'] if existing else []):
            ninja_add_dyninst_test_programs(ctx, NinjaWriter(output), '.', 'go', **filters)
        return output.getvalue()

    def test_defaults_preserved(self):
        output = self.generate()
        for toolchain in ['go1.23.11', 'go1.24.3', 'go1.25.0', 'go1.26rc1', 'go1.27.3']:
            self.assertIn(f'GOTOOLCHAIN={toolchain}', output)
        self.assertEqual(output.count('build '), 20)

    def test_filtered_matrix(self):
        output = self.generate(toolchains='go1.27.2,go1.27.3', programs='simple')
        self.assertIn('GOTOOLCHAIN=go1.27.2', output)
        self.assertIn('GOTOOLCHAIN=go1.27.3', output)
        self.assertIn('GOARCH=amd64', output)
        self.assertIn('GOARCH=arm64', output)
        self.assertNotIn('/sample', output)
        self.assertEqual(output.count('build '), 4)

    def test_unknown_program(self):
        with self.assertRaises(Exit) as error:
            self.generate(programs='unknown')
        self.assertIn('Unknown dyninst test programs', error.exception.message)

    @patch('tasks.system_probe.os.path.isfile', return_value=True)
    @patch('tasks.system_probe.os.remove')
    def test_filtered_build_preserves_other_fixtures(self, remove, _isfile):
        self.generate(existing=True, programs='simple')
        remove.assert_not_called()


class TestBuildDyninstTestPrograms(unittest.TestCase):
    def test_linux_unfiltered_stages_and_swaps_binaries(self):
        with tempfile.TemporaryDirectory() as tmpdir:
            testprogs_dir = Path(tmpdir) / 'pkg/dyninst/testprogs'
            stale_file = testprogs_dir / 'binaries/stale-toolchain/simple'
            stale_file.parent.mkdir(parents=True)
            stale_file.write_text('stale')

            def fake_bazel(*args):
                destdir = Path(args[-1].removeprefix('--destdir='))
                new_file = destdir / 'binaries/arch=amd64,toolchain=go1.25.0/simple'
                new_file.parent.mkdir(parents=True)
                new_file.write_text('fresh')

            with (
                patch('tasks.system_probe.sys.platform', 'linux'),
                patch('tasks.system_probe.bazel', side_effect=fake_bazel) as mock_bazel,
            ):
                build_dyninst_test_programs(MockContext(), output_root=tmpdir)

            mock_bazel.assert_called_once()
            args = mock_bazel.call_args.args
            self.assertEqual(args[:3], ('run', _DYNINST_TESTPROGS_INSTALL_TARGET, '--'))
            self.assertTrue(args[3].startswith(f'--destdir={testprogs_dir}/.binaries-staging-'))
            self.assertFalse(stale_file.exists())
            self.assertEqual((testprogs_dir / 'binaries/arch=amd64,toolchain=go1.25.0/simple').read_text(), 'fresh')
            self.assertEqual(list(testprogs_dir.glob('.binaries-staging-*')), [])

    def test_linux_missing_staged_binaries_preserves_existing(self):
        with tempfile.TemporaryDirectory() as tmpdir:
            testprogs_dir = Path(tmpdir) / 'pkg/dyninst/testprogs'
            existing_file = testprogs_dir / 'binaries/existing/simple'
            existing_file.parent.mkdir(parents=True)
            existing_file.write_text('keep')

            with (
                patch('tasks.system_probe.sys.platform', 'linux'),
                patch('tasks.system_probe.bazel') as mock_bazel,
            ):
                with self.assertRaises(RuntimeError):
                    build_dyninst_test_programs(MockContext(), output_root=tmpdir)

            mock_bazel.assert_called_once()
            self.assertEqual(existing_file.read_text(), 'keep')
            self.assertEqual(list(testprogs_dir.glob('.binaries-staging-*')), [])

    def test_linux_bazel_failure_preserves_existing(self):
        with tempfile.TemporaryDirectory() as tmpdir:
            testprogs_dir = Path(tmpdir) / 'pkg/dyninst/testprogs'
            existing_file = testprogs_dir / 'binaries/existing/simple'
            existing_file.parent.mkdir(parents=True)
            existing_file.write_text('keep')

            with (
                patch('tasks.system_probe.sys.platform', 'linux'),
                patch('tasks.system_probe.bazel', side_effect=RuntimeError('bazel failed')),
            ):
                with self.assertRaises(RuntimeError):
                    build_dyninst_test_programs(MockContext(), output_root=tmpdir)

            self.assertEqual(existing_file.read_text(), 'keep')
            self.assertEqual(list(testprogs_dir.glob('.binaries-staging-*')), [])

    def test_non_linux_falls_back_to_ninja(self):
        with tempfile.TemporaryDirectory() as tmpdir:
            ctx = MockContext()
            with (
                patch('tasks.system_probe.sys.platform', 'darwin'),
                patch('tasks.system_probe.bazel') as mock_bazel,
                patch('tasks.system_probe.ninja_add_dyninst_test_programs') as mock_ninja,
                patch('tasks.system_probe.schema_codegen') as mock_schema,
                patch.object(ctx, 'run') as mock_run,
            ):
                build_dyninst_test_programs(ctx, output_root=tmpdir)

            mock_bazel.assert_not_called()
            mock_ninja.assert_called_once()
            mock_schema.assert_called_once_with(ctx)
            mock_run.assert_called_once_with(
                f'ninja -d explain -v -f {tmpdir}/system-probe-dyninst-test-programs.ninja'
            )
