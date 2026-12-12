import os
import shutil
import tempfile
import unittest

import yaml

from tasks.collector import YAMLValidationError, strip_invalid_components, update_go_mod_file, validate_manifest

# Unit tests to check collector tasks for converged agent


class TestStripComponents(unittest.TestCase):
    def setUp(self):
        self.test_dir = tempfile.mkdtemp()
        self.test_file_path = f"{self.test_dir}/manifest.yaml"

    def tearDown(self):
        shutil.rmtree(self.test_dir)

    def test_remove_datadogconnector(self):
        shutil.copyfile("./tasks/unit_tests/testdata/collector/datadogconnector_manifest.yaml", self.test_file_path)
        strip_invalid_components(self.test_file_path, ["datadogconnector"])
        with open(self.test_file_path) as file:
            for line in file:
                if "datadogconnector" in line:
                    self.fail("datadogconnector was not successfully removed")

    def test_remove_datadogexporter(self):
        shutil.copyfile("./tasks/unit_tests/testdata/collector/datadogexporter_manifest.yaml", self.test_file_path)
        strip_invalid_components(self.test_file_path, ["datadogexporter"])
        with open(self.test_file_path) as file:
            for line in file:
                if "datadogexporter" in line:
                    self.fail("datadogexporter was not successfully removed")

    def test_remove_awscontainerinsightreceiver(self):
        shutil.copyfile(
            "./tasks/unit_tests/testdata/collector/awscontainerinsightreceiver_manifest.yaml", self.test_file_path
        )
        strip_invalid_components(self.test_file_path, ["awscontainerinsightreceiver"])
        with open(self.test_file_path) as file:
            for line in file:
                if "awscontainerinsightreceiver" in line:
                    self.fail("awscontainerinsightreceiver was not successfully removed")


class TestValidateYAML(unittest.TestCase):
    def setUp(self):
        self.test_dir = tempfile.mkdtemp()
        self.test_file_path = f"{self.test_dir}/manifest.yaml"

    def tearDown(self):
        shutil.rmtree(self.test_dir)

    def test_valid_manifest(self):
        with open("./tasks/unit_tests/testdata/collector/valid_datadog_manifest.yaml") as mock_file:
            mock_manifest = yaml.safe_load(mock_file)
            self.assertEqual(validate_manifest(mock_manifest), [])

    def test_no_specified_version(self):
        with open("./tasks/unit_tests/testdata/collector/valid_manifest_without_specified_version.yaml") as mock_file:
            mock_manifest = yaml.safe_load(mock_file)
            self.assertEqual(validate_manifest(mock_manifest), [])

    def test_outdated_version(self):
        with open("./tasks/unit_tests/testdata/collector/outdated_version_manifest.yaml") as mock_file:
            mock_manifest = yaml.safe_load(mock_file)
            with self.assertRaises(YAMLValidationError):
                validate_manifest(mock_manifest)

    def test_mismatched_versions(self):
        with open("./tasks/unit_tests/testdata/collector/mismatched_versions_manifest.yaml") as mock_file:
            mock_manifest = yaml.safe_load(mock_file)
            with self.assertRaises(YAMLValidationError):
                validate_manifest(mock_manifest)

    def test_healthcheckextension(self):
        with open("./tasks/unit_tests/testdata/collector/healthcheckextension_manifest.yaml") as mock_file:
            mock_manifest = yaml.safe_load(mock_file)
            with self.assertRaises(YAMLValidationError):
                validate_manifest(mock_manifest)

    def test_pprofextension(self):
        with open("./tasks/unit_tests/testdata/collector/pprofextension_manifest.yaml") as mock_file:
            mock_manifest = yaml.safe_load(mock_file)
            with self.assertRaises(YAMLValidationError):
                validate_manifest(mock_manifest)

    def test_prometheusreceiver(self):
        with open("./tasks/unit_tests/testdata/collector/prometheusreceiver_manifest.yaml") as mock_file:
            mock_manifest = yaml.safe_load(mock_file)
            with self.assertRaises(YAMLValidationError):
                validate_manifest(mock_manifest)

    def test_zpagesextension(self):
        with open("./tasks/unit_tests/testdata/collector/zpagesextension_manifest.yaml") as mock_file:
            mock_manifest = yaml.safe_load(mock_file)
            with self.assertRaises(YAMLValidationError):
                validate_manifest(mock_manifest)

    def test_datadogconnector(self):
        with open("./tasks/unit_tests/testdata/collector/datadogconnector_manifest.yaml") as mock_file:
            mock_manifest = yaml.safe_load(mock_file)
            self.assertEqual(validate_manifest(mock_manifest), ["datadogconnector"])

    def test_datadogexporter(self):
        with open("./tasks/unit_tests/testdata/collector/datadogexporter_manifest.yaml") as mock_file:
            mock_manifest = yaml.safe_load(mock_file)
            self.assertEqual(validate_manifest(mock_manifest), ["datadogexporter"])

    def test_awscontainerinsightreceiver(self):
        with open("./tasks/unit_tests/testdata/collector/awscontainerinsightreceiver_manifest.yaml") as mock_file:
            mock_manifest = yaml.safe_load(mock_file)
            self.assertEqual(validate_manifest(mock_manifest), ["awscontainerinsightreceiver"])


class TestUpdateGoModFile(unittest.TestCase):
    def setUp(self):
        self.tmpdir = tempfile.mkdtemp()
        self.go_mod = os.path.join(self.tmpdir, "go.mod")

    def tearDown(self):
        shutil.rmtree(self.tmpdir)

    def _update(self, content, module_versions):
        with open(self.go_mod, "w") as f:
            f.write(content)
        update_go_mod_file(self.go_mod, module_versions)
        with open(self.go_mod) as f:
            return f.read()

    def test_keeps_indentation_and_indirect_comment(self):
        content = (
            "module example.com/m\n\n"
            "go 1.25\n\n"
            "require go.opentelemetry.io/collector/component v1.72.0\n\n"
            "require (\n"
            "\tgo.opentelemetry.io/collector/confmap v1.72.0\n"
            "\tgo.opentelemetry.io/collector/filter v0.166.0 // indirect\n"
            "\tgo.opentelemetry.io/collector/filterx v0.166.0 // indirect\n"
            "\tgithub.com/stretchr/testify v1.11.1\n"
            ")\n"
        )
        updated = self._update(
            content,
            {
                "go.opentelemetry.io/collector/component": "v1.73.0",
                "go.opentelemetry.io/collector/confmap": "v1.73.0",
                "go.opentelemetry.io/collector/filter": "v0.167.0",
            },
        )
        self.assertEqual(
            updated,
            "module example.com/m\n\n"
            "go 1.25\n\n"
            "require go.opentelemetry.io/collector/component v1.73.0\n\n"
            "require (\n"
            "\tgo.opentelemetry.io/collector/confmap v1.73.0\n"
            "\tgo.opentelemetry.io/collector/filter v0.167.0 // indirect\n"
            "\tgo.opentelemetry.io/collector/filterx v0.166.0 // indirect\n"
            "\tgithub.com/stretchr/testify v1.11.1\n"
            ")\n",
        )

    def test_no_change_leaves_file_untouched(self):
        content = "module example.com/m\n\nrequire (\n\tgo.opentelemetry.io/collector/filter v0.167.0 // indirect\n)\n"
        updated = self._update(content, {"go.opentelemetry.io/collector/filter": "v0.167.0"})
        self.assertEqual(updated, content)
