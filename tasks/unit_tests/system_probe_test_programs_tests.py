import os
import tempfile
import unittest
from pathlib import Path
from unittest.mock import patch

from invoke.exceptions import Exit

from tasks.system_probe import build_dyninst_test_programs_with_bazel


class TestDyninstBazelFixtures(unittest.TestCase):
    def setUp(self):
        self.directory = tempfile.TemporaryDirectory()
        self.addCleanup(self.directory.cleanup)
        self.root = Path(self.directory.name).resolve()
        self.execroot = self.root / 'execroot'
        self.output = self.root / 'staging'
        self.binaries = self.output / 'pkg/dyninst/testprogs/binaries'
        self.paths = []
        for arch in ['amd64', 'arm64']:
            relative = (
                f'bazel-out/config/bin/pkg/dyninst/testprogs/progs/binaries/arch={arch},toolchain=go1.27.3/simple'
            )
            source = self.execroot / relative
            source.parent.mkdir(parents=True)
            source.write_bytes(arch.encode())
            source.chmod(0o555)
            self.paths.append(relative)
        self.stale = self.binaries / 'arch=amd64,toolchain=go1.0.0/old'
        self.stale.parent.mkdir(parents=True)
        self.stale.write_bytes(b'old fixture')
        self.calls = []

    def bazel(self, command, *args, **kwargs):
        self.assertEqual(Path.cwd(), self.root)
        self.calls.append((command, args, kwargs))
        if command == 'cquery':
            return '\n'.join(self.paths)
        if command == 'info':
            return str(self.execroot) + '\n'
        self.assertEqual(command, 'build')
        return ''

    def build(self, **filters):
        with (
            patch('tasks.system_probe.bazel', side_effect=self.bazel),
            patch('tasks.system_probe.get_repo_root', return_value=self.root),
        ):
            build_dyninst_test_programs_with_bazel(self.output, **filters)

    def test_default_build_stages_both_architectures_and_prunes_stale_fixtures(self):
        previous_cwd = Path.cwd()
        self.build()
        self.assertEqual(Path.cwd(), previous_cwd)
        for arch in ['amd64', 'arm64']:
            staged = self.binaries / f'arch={arch},toolchain=go1.27.3/simple'
            self.assertEqual(staged.read_bytes(), arch.encode())
            self.assertTrue(os.access(staged, os.X_OK))
        self.assertFalse(self.stale.exists())
        self.assertIn('//pkg/dyninst/testprogs/progs:testprogs_binaries_files', self.calls[0][1])
        self.assertIn('--remote_download_outputs=toplevel', self.calls[0][1])
        for _, args, _ in self.calls:
            self.assertIn('--repo_env=DYNINST_GO_TOOLCHAINS=', args)

    def test_repeated_build_replaces_read_only_fixtures(self):
        self.build()
        staged = self.binaries / 'arch=amd64,toolchain=go1.27.3/simple'
        staged.chmod(0o555)
        self.build()
        self.assertEqual(staged.read_bytes(), b'amd64')
        self.assertEqual(staged.stat().st_mode & 0o777, 0o755)

    def test_copy_failure_preserves_existing_fixture_and_removes_temporary_file(self):
        self.build()
        staged = self.binaries / 'arch=amd64,toolchain=go1.27.3/simple'
        with patch('tasks.system_probe.shutil.copy2', side_effect=OSError('copy failed')):
            with self.assertRaisesRegex(OSError, 'copy failed'):
                self.build()
        self.assertEqual(staged.read_bytes(), b'amd64')
        self.assertEqual(list(staged.parent.glob('.dyninst-*')), [])

    def test_toolchain_override_is_forwarded_without_a_python_manifest_reader(self):
        # Includes a compiler not in the manifest: Bazel owns selection and validation.
        self.build(toolchains='go1.25.1,go1.27.3')
        for _, args, _ in self.calls:
            self.assertIn('--repo_env=DYNINST_GO_TOOLCHAINS=go1.25.1,go1.27.3', args)
        self.assertTrue(self.stale.exists())

    def test_program_filter_selects_targets_and_preserves_other_fixtures(self):
        self.build(programs='simple,sample,simple')
        self.assertEqual(
            self.calls[0][1][1:-1],
            (
                '//pkg/dyninst/testprogs/progs:testprogs_binaries_simple',
                '//pkg/dyninst/testprogs/progs:testprogs_binaries_sample',
            ),
        )
        self.assertTrue(self.stale.exists())

    def test_invalid_program_names_fail_before_build(self):
        for programs in ['simple,', '../other', 'simple --config=other']:
            with self.subTest(programs=programs), self.assertRaisesRegex(Exit, 'Invalid dyninst'):
                self.build(programs=programs)
        self.assertEqual(self.calls, [])

    def test_failed_build_does_not_prune_existing_fixtures(self):
        with patch('tasks.system_probe.bazel', side_effect=SystemExit(1)), self.assertRaises(SystemExit):
            build_dyninst_test_programs_with_bazel(self.output)
        self.assertEqual(self.stale.read_bytes(), b'old fixture')

    def test_empty_outputs_fail_without_pruning(self):
        self.paths = []
        with self.assertRaisesRegex(Exit, 'no dyninst test programs'):
            self.build()
        self.assertTrue(self.stale.exists())

    def test_unexpected_output_fails_without_pruning(self):
        self.paths = ['bazel-out/config/bin/unexpected']
        with self.assertRaisesRegex(Exit, 'Unexpected dyninst fixture output'):
            self.build()
        self.assertTrue(self.stale.exists())
