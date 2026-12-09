import io
import json
import tempfile
import unittest
from pathlib import Path
from unittest.mock import MagicMock, patch

from invoke.exceptions import Exit

from tasks.libs.build.dyninst import default_toolchains
from tasks.libs.build.ninja import NinjaWriter
from tasks.system_probe import ninja_add_dyninst_test_programs


class TestDyninstToolchainManifest(unittest.TestCase):
    def test_default_selection(self):
        with tempfile.TemporaryDirectory() as directory:
            path = Path(directory) / 'toolchains.json'
            path.write_text(
                json.dumps(
                    [
                        {'version': 'go1.25.0', 'default': True},
                        {'version': 'go1.25.1', 'default': False},
                        {'version': 'go1.26rc1', 'default': True},
                    ]
                ),
                encoding='utf-8',
            )
            self.assertEqual(default_toolchains(path), ['go1.25.0', 'go1.26rc1'])

    def test_invalid_manifest(self):
        inputs = [
            'not json',
            '[]',
            '[{"version":"not-go","default":true}]',
            '[{"version":"go1.25.0","default":false}]',
            '[{"version":"go1.25.0","default":true},{"version":"go1.25.0","default":true}]',
        ]
        with tempfile.TemporaryDirectory() as directory:
            path = Path(directory) / 'toolchains.json'
            for content in inputs:
                with self.subTest(content=content):
                    path.write_text(content, encoding='utf-8')
                    with self.assertRaises(ValueError):
                        default_toolchains(path)
            path.unlink()
            with self.assertRaises(FileNotFoundError):
                default_toolchains(path)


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
        toolchains = default_toolchains()
        for toolchain in toolchains:
            self.assertIn(f'GOTOOLCHAIN={toolchain}', output)
        self.assertNotIn('GOTOOLCHAIN=go1.26.10 ', output)
        self.assertNotIn('GOTOOLCHAIN=go1.27.2 ', output)
        self.assertEqual(output.count('build '), 2 * 2 * len(toolchains))

    @patch('tasks.system_probe.default_toolchains', return_value=['go1.25.1'])
    def test_default_matrix_comes_from_manifest(self, _toolchains):
        output = self.generate()
        self.assertIn('GOTOOLCHAIN=go1.25.1', output)
        self.assertNotIn('GOTOOLCHAIN=go1.23.11', output)
        self.assertEqual(output.count('build '), 4)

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
