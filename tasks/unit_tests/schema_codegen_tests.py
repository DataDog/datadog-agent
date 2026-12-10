import filecmp
import os
import re
import shutil
import tempfile
import unittest

import yaml

import tasks.schema.codegen_init_settings as codegen
from tasks.schema.codegen_init_settings import as_go_value, try_parse_duration
from tasks.schema.generate import _remove_legacy_setup_files

TESTDATA = os.path.join(os.path.dirname(__file__), "testdata", "schema_codegen")


def fixture(name):
    return os.path.join(TESTDATA, name)


class TestCodegenInitSettings(unittest.TestCase):
    def setUp(self):
        self.tmpdir = tempfile.mkdtemp()

    def tearDown(self):
        shutil.rmtree(self.tmpdir)

    def validate_generated_code(self, golden_file):
        ents = os.listdir(self.tmpdir)
        self.assertEqual(len(ents), 1, 'expected only 1 generated source file')
        actual_file = os.path.join(self.tmpdir, ents[0])
        self.assertTrue(filecmp.cmp(actual_file, golden_file))

    def test_basic_codegen(self):
        with open(fixture('basic_schema.yaml')) as f:
            schema = yaml.safe_load(f)
        codegen.run_codegen(schema, self.tmpdir)
        self.validate_generated_code(fixture('basic_settings.gen'))

    def test_codegen_full_agent_setting(self):
        with open(fixture('basic_full_agent_schema.yaml')) as f:
            schema = yaml.safe_load(f)
        codegen.run_codegen(schema, self.tmpdir)
        self.validate_generated_code(fixture('basic_full_agent_settings.gen'))

    def test_optional_string_default(self):
        # Preserve the distinction between an unset value and an explicit empty string
        # when downstream processes compute their own defaults from the config stream.
        for default, expected in ((None, 'nil'), ('', '""'), ('/plugins', '"/plugins"')):
            with self.subTest(default=default):
                node = {'node_type': 'setting', 'type': 'string', 'default': default}
                self.assertEqual(
                    codegen.setting_sourcecode('optional_path', node),
                    [f'\tconfig.BindEnvAndSetDefault("optional_path", {expected})'],
                )

    def test_codegen_renamed_from(self):
        # Settings with 'renamed_from' bind their former names as deprecated ones, whether they sit
        # at the root or inside a section, and whichever init function they land in.
        with open(fixture('renamed_from_schema.yaml')) as f:
            schema = yaml.safe_load(f)
        codegen.run_codegen(schema, self.tmpdir)
        self.validate_generated_code(fixture('renamed_from_settings.gen'))

    def test_deprecated_names_sorted_by_version(self):
        # Former names are emitted oldest deprecation first, whatever order the schema declares them
        # in: the config gives earlier names priority. Versions compare numerically, so 7.9.0
        # precedes 7.10.0. `dda inv schema.lint` guarantees each name has a distinct version.
        node = {'renamed_from': {'newer': '7.10.0', 'older': '7.9.0', 'newest': '7.10.2'}}
        self.assertEqual(codegen.deprecated_names(node), ['older', 'newer', 'newest'])

    def test_renamed_from_ignored_on_section(self):
        # 'renamed_from' is a setting-only keyword (enforced by `dda inv schema.lint`): a section
        # carrying one must not leak a deprecated name onto the settings it contains.
        schema = {
            'properties': {
                'my_section': {
                    'node_type': 'section',
                    'renamed_from': {'old_section': '7.71.0'},
                    'properties': {'child': {'node_type': 'setting', 'type': 'string', 'default': 'abc'}},
                }
            }
        }
        codegen.run_codegen(schema, self.tmpdir)
        with open(os.path.join(self.tmpdir, 'all_settings.go')) as f:
            generated = f.read()
        self.assertIn('config.BindEnvAndSetDefault("my_section.child", "abc")', generated)
        self.assertNotIn('old_section', generated)

    def test_sensitive_setting(self):
        node = {'node_type': 'setting', 'type': 'string', 'default': '', 'sensitive': True}
        self.assertEqual(
            codegen.setting_sourcecode('logs_config.api_key', node),
            [
                '\tconfig.BindEnvAndSetDefault("logs_config.api_key", "")',
                '\tconfig.SetSensitive("logs_config.api_key")',
            ],
        )
        node['sensitive'] = False
        self.assertEqual(
            codegen.setting_sourcecode('logs_config.api_key', node),
            ['\tconfig.BindEnvAndSetDefault("logs_config.api_key", "")'],
        )

    def test_platform_default(self):
        # Settings with a 'platform_default' resolve it at runtime through pkg/config/env, which must be imported
        schema = {
            'properties': {
                'my_setting': {
                    'node_type': 'setting',
                    'type': 'string',
                    'platform_default': {'windows': 'w', 'other': 'o'},
                }
            }
        }
        codegen.run_codegen(schema, self.tmpdir)
        with open(os.path.join(self.tmpdir, 'all_settings.go')) as f:
            generated = f.read()
        self.assertIn('\tpkgconfigenv "github.com/DataDog/datadog-agent/pkg/config/env"\n', generated)
        self.assertIn('config.BindEnvAndSetDefault("my_setting", pkgconfigenv.GetPlatformDefault(', generated)

    def test_remove_legacy_setup_files(self):
        # Settings files codegen used to write into pkg/config/setup are removed, but a hand-written file is kept
        legacy = os.path.join(self.tmpdir, 'all_settings.go')
        with open(legacy, 'w') as f:
            f.write(codegen.file_header)
        handwritten = os.path.join(self.tmpdir, 'generated.go')
        with open(handwritten, 'w') as f:
            f.write('package setup\n')
        _remove_legacy_setup_files(self.tmpdir)
        self.assertFalse(os.path.exists(legacy))
        self.assertTrue(os.path.exists(handwritten))

    def test_as_go_value(self):
        cases = [
            {
                "describe": "list conversion",
                "split_lines": False,
                "input": "['a', 'b', 'c']",
                "expect": "{\"a\", \"b\", \"c\"}",
            },
            {
                "describe": "quoted string",
                "split_lines": False,
                "input": "['datadoghq.com']",
                "expect": "{\"datadoghq.com\"}",
            },
            {
                "describe": "map with bool values",
                "split_lines": False,
                "input": "{'linux': True, 'other': False}",
                "expect": "{\"linux\": true, \"other\": false}",
            },
            {"describe": "string containing comma", "split_lines": False, "input": "['a,b']", "expect": "{\"a,b\"}"},
            {
                "describe": "map conversion",
                "split_lines": False,
                "input": "{'a': 'apple', 'b': 'banana'}",
                "expect": "{\"a\": \"apple\", \"b\": \"banana\"}",
            },
            {
                "describe": "regex",
                "split_lines": False,
                "input": "['^ad\\.datadoghq\\.com\\/([[:alnum:]]+\\.)$']",
                "expect": "{`^ad\\.datadoghq\\.com\\/([[:alnum:]]+\\.)$`}",
            },
            {
                "describe": "map with split lines",
                "split_lines": True,
                "input": "{'a': 'apple', 'b': 'banana'}",
                "expect": "{\n\t\t\"a\": \"apple\",\n\t\t\"b\": \"banana\",\n\t}",
            },
        ]
        for c in cases:
            with self.subTest(service=c['describe']):
                actual = as_go_value(c['input'], split_lines=c['split_lines'])
                self.assertEqual(c['expect'], actual, c['describe'])

    def test_try_parse_duration(self):
        cases = [
            {
                "describe": "10 seconds",
                "input": "10s",
                "expect": "10*time.Second",
            },
            {
                "describe": "4 minutes, 30 seconds",
                "input": "4m30s",
                "expect": "4*time.Minute + 30*time.Second",
            },
            {
                "describe": "100 microseconds",
                "input": "100µs",
                "expect": "100*time.Microsecond",
            },
            {
                "describe": "4 nanoseconds",
                "input": "4ns",
                "expect": "4*time.Nanosecond",
            },
            {
                "describe": "-1 nanoseconds",
                "input": "-1ns",
                "expect": "-1*time.Nanosecond",
            },
            {
                "describe": "-2 hours and 400 milliseconds",
                "input": "-2h400ms",
                "expect": "-(2*time.Hour + 400*time.Millisecond)",
            },
        ]
        for c in cases:
            with self.subTest(service=c['describe']):
                actual = try_parse_duration(c['input'])
                self.assertEqual(c['expect'], actual, c['describe'])


class TestGenerateConst(unittest.TestCase):
    @staticmethod
    def _setting(default, const, type_='string'):
        return {'node_type': 'setting', 'type': type_, 'default': default, 'tags': [f'generate_const:{const}']}

    def test_dedup_agreeing_refs_across_schemas(self):
        # DefaultSite is referenced by two core settings and one system-probe setting, all agreeing.
        core = {
            'properties': {
                'site': self._setting('datadoghq.com', 'DefaultSite'),
                'security_agent': {
                    'node_type': 'section',
                    'properties': {
                        'internal_profiling': {
                            'node_type': 'section',
                            'properties': {'site': self._setting('datadoghq.com', 'DefaultSite')},
                        },
                        'cmd_port': self._setting(5010, 'DefaultSecurityAgentCmdPort', 'integer'),
                    },
                },
            }
        }
        sysprobe = {
            'properties': {
                'system_probe_config': {
                    'node_type': 'section',
                    'properties': {'internal_profiling': {'node_type': 'section', 'properties': {}}},
                }
            }
        }
        lines = codegen.gen_generate_const(core, sysprobe)

        # Remove white space added by codegen's formatter
        contents = re.sub(' +', ' ', '\n'.join(lines))
        # DefaultSite is emitted exactly once despite three references, and the block is valid Go.
        self.assertEqual(contents.count('DefaultSite ='), 1)
        self.assertIn('DefaultSecurityAgentCmdPort = 5010', contents)
        self.assertIn('DefaultSite = "datadoghq.com"', contents)

    def test_conflicting_defaults_raise(self):
        # Same constant tagged on two settings with different defaults must fail codegen.
        core = {
            'properties': {
                'a': self._setting(23, 'DefaultAuditorTTL', 'integer'),
                'b': self._setting(22, 'DefaultAuditorTTL', 'integer'),
            }
        }
        with self.assertRaises(RuntimeError) as ctx:
            codegen.gen_generate_const(core, {'properties': {}})
        self.assertIn('DefaultAuditorTTL', str(ctx.exception))

    def test_no_tags_emits_nothing(self):
        core = {'properties': {'a': {'node_type': 'setting', 'type': 'string', 'default': 'x'}}}
        self.assertIsNone(codegen.gen_generate_const(core, {'properties': {}}))

    def test_to_vartype(self):
        # Array without a per-elemenet type
        obj = {
            'node_type': 'setting',
            'type': 'array',
            'visibility': 'public',
            'description': 'Test',
        }
        self.assertEqual(codegen.to_vartype(obj, '{}'), '[]interface{}{}')

        # Array of a given type
        obj = {
            'node_type': 'setting',
            'type': 'array',
            'items': {'type': 'string'},
            'visibility': 'public',
            'description': 'Test',
        }
        self.assertEqual(codegen.to_vartype(obj, '{}'), '[]string{}')

        # Scalar elements just return None
        obj = {
            'node_type': 'setting',
            'type': 'boolean',
            'visibility': 'public',
            'description': 'Test',
        }
        self.assertEqual(codegen.to_vartype(obj, ''), 'None')

        # Map element
        obj = {
            'node_type': 'setting',
            'type': 'object',
            'env_parser': 'json',
            'visibility': 'public',
            'description': 'Test',
        }
        self.assertEqual(codegen.to_vartype(obj, '{}'), 'map[string]interface{}{}')

    def test_dict_to_gotype(self):
        res = codegen.dict_to_gotype({'type': 'integer'})
        self.assertEqual(res, 'int')

        res = codegen.dict_to_gotype({'type': 'number'})
        self.assertEqual(res, 'float64')

        res = codegen.dict_to_gotype({'type': 'string'})
        self.assertEqual(res, 'string')

        res = codegen.dict_to_gotype({'type': 'array'})
        self.assertEqual(res, '[]interface{}')

        res = codegen.dict_to_gotype({'type': 'array', 'items': {'type': 'integer'}})
        self.assertEqual(res, '[]int')

        res = codegen.dict_to_gotype({'type': 'array', 'items': {'type': 'string'}})
        self.assertEqual(res, '[]string')

        res = codegen.dict_to_gotype({'type': 'object'})
        self.assertEqual(res, 'map[string]interface{}')

        res = codegen.dict_to_gotype({'type': 'object', 'additionalProperties': False})
        self.assertEqual(res, 'map[string]interface{}')

        res = codegen.dict_to_gotype({'type': 'object', 'additionalProperties': {'type': 'integer'}})
        self.assertEqual(res, 'map[string]int')

        res = codegen.dict_to_gotype({'type': 'object', 'additionalProperties': {'type': 'string'}})
        self.assertEqual(res, 'map[string]string')

        res = codegen.dict_to_gotype(
            {'type': 'object', 'additionalProperties': {'type': 'object', 'additionalProperties': {'type': 'integer'}}}
        )
        self.assertEqual(res, 'map[string]map[string]int')


if __name__ == "__main__":
    unittest.main()
