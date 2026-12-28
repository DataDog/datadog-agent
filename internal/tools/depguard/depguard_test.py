# Unless explicitly stated otherwise all files in this repository are licensed
# under the Apache License Version 2.0.
# This product includes software developed at Datadog (https://www.datadoghq.com/).
# Copyright 2026-present Datadog, Inc.

"""Exercise the repository's depguard configuration through golangci-lint."""

import argparse
import os
import subprocess
import tempfile
import unittest
from pathlib import Path


class DepguardTest(unittest.TestCase):
    def setUp(self):
        self.directory = tempfile.TemporaryDirectory()
        self.addCleanup(self.directory.cleanup)
        self.root = Path(self.directory.name)
        self.config = self.root / '.golangci.yml'
        self.config.write_bytes(CONFIG.read_bytes())
        self.write('go.mod', 'module github.com/DataDog/datadog-agent\n\ngo 1.27\n')
        self.write('pkg/config/setup/setup.go', 'package setup\nfunc Datadog() bool { return true }\n')
        self.write('pkg/config/model/model.go', 'package model\ntype Reader interface { GetBool(string) bool }\n')
        self.environment = {
            **os.environ,
            'PATH': str(GO.parent) + os.pathsep + os.environ.get('PATH', ''),
            'GOROOT': str(GO.parent.parent),
            'GOWORK': 'off',
            'GOTOOLCHAIN': 'local',
            'GOPROXY': 'off',
            'GOSUMDB': 'off',
            'GOCACHE': str(self.root / 'go-cache'),
            'GOLANGCI_LINT_CACHE': str(self.root / 'lint-cache'),
        }

    def write(self, name, contents):
        path = self.root / name
        path.parent.mkdir(parents=True, exist_ok=True)
        path.write_text(contents)

    def lint(self, directory, config=None):
        return subprocess.run(
            [str(LINTER), 'run', '--config', str(config or self.config), '--enable-only=depguard', './' + directory],
            cwd=self.root,
            env=self.environment,
            capture_output=True,
            text=True,
            timeout=60,
            check=False,
        )

    def test_injected_reader_is_accepted(self):
        for directory in ['comp/example', 'pkg/cli/subcommands/example', 'pkg/flare', 'pkg/flare/clusteragent']:
            with self.subTest(directory=directory):
                self.write(
                    directory + '/example.go',
                    'package example\nimport "github.com/DataDog/datadog-agent/pkg/config/model"\n'
                    'func Enabled(cfg model.Reader) bool { return cfg.GetBool("enabled") }\n',
                )
                result = self.lint(directory)
                self.assertEqual(result.returncode, 0, result.stdout + result.stderr)

    def test_global_setup_is_rejected_with_any_alias(self):
        for directory in ['comp/example', 'pkg/cli/subcommands/example', 'pkg/flare', 'pkg/flare/clusteragent']:
            with self.subTest(directory=directory):
                self.write(
                    directory + '/example.go',
                    'package example\nimport globalconfig "github.com/DataDog/datadog-agent/pkg/config/setup"\n'
                    'func Enabled() bool { return globalconfig.Datadog() }\n',
                )
                result = self.lint(directory)
                self.assertEqual(result.returncode, 1, result.stdout + result.stderr)
                self.assertIn('pkgconfigusage', result.stdout + result.stderr)
                self.assertIn(directory + '/example.go', result.stdout + result.stderr)

    def test_other_packages_keep_the_existing_scope(self):
        self.write(
            'pkg/example/example.go',
            'package example\nimport "github.com/DataDog/datadog-agent/pkg/config/setup"\n'
            'func Enabled() bool { return setup.Datadog() }\n',
        )
        result = self.lint('pkg/example')
        self.assertEqual(result.returncode, 0, result.stdout + result.stderr)

    def test_missing_config_is_rejected(self):
        result = self.lint('pkg/config/model', self.root / 'missing.yml')
        self.assertNotEqual(result.returncode, 0, result.stdout + result.stderr)

    def test_unreadable_config_is_rejected(self):
        result = self.lint('pkg/config/model', self.root)
        self.assertNotEqual(result.returncode, 0, result.stdout + result.stderr)

    def test_invalid_config_is_rejected(self):
        self.config.write_text('invalid: [\n')
        result = self.lint('pkg/config/model')
        self.assertNotEqual(result.returncode, 0, result.stdout + result.stderr)


if __name__ == '__main__':
    parser = argparse.ArgumentParser()
    parser.add_argument('linter', type=Path)
    parser.add_argument('go', type=Path)
    parser.add_argument('config', type=Path)
    args = parser.parse_args()
    # Preserve the SDK's runfiles layout when deriving GOROOT from bin/go.
    LINTER = args.linter.absolute()
    GO = args.go.absolute()
    CONFIG = args.config.absolute()
    unittest.main(argv=[__file__])
