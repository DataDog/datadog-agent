import io
import subprocess
import sys
import tempfile
import unittest
from contextlib import redirect_stderr, redirect_stdout
from pathlib import Path
from unittest.mock import patch

from invoke import Context
from invoke.exceptions import Exit

from tasks.libs.linter.healthplatform_imports import HEALTHPLATFORM, REPO_ROOT
from tasks.linter import healthplatform_imports


class TestHealthplatformImports(unittest.TestCase):
    def setUp(self):
        temporary = tempfile.TemporaryDirectory()
        self.addCleanup(temporary.cleanup)
        self.root = Path(temporary.name).resolve()
        for directory in ("cmd", "comp", "pkg"):
            self.write(f"{directory}/placeholder.go", "package placeholder\n")

    def write(self, file, source):
        path = self.root / file
        path.parent.mkdir(parents=True, exist_ok=True)
        path.write_text(source, encoding="utf-8")
        return path

    def run_task(self, paths=None):
        output = io.StringIO()
        with (
            patch("tasks.linter.HEALTHPLATFORM_IMPORTS_ROOT", self.root),
            redirect_stdout(output),
            redirect_stderr(output),
        ):
            try:
                healthplatform_imports(Context(), path=paths)
            except Exit as error:
                return error.code, output.getvalue() + str(error)
        return 0, output.getvalue()

    def check_source(self, source, rejected, file="pkg/reporter/report.go", message=None):
        path = self.write(file, source)
        code, output = self.run_task([str(path)])
        self.assertEqual(code, 1 if rejected else 0, output)
        if message:
            self.assertIn(message, output)
        if rejected:
            self.assertIn(file, output)

    def test_accepts_interface_injection(self):
        self.write(
            "pkg/reporter/report.go",
            f'package reporter\nimport store "{HEALTHPLATFORM}/store/def"\n'
            "type Reporter struct { store store.Component }\n"
            "func New(store store.Component) *Reporter { return &Reporter{store: store} }\n",
        )
        self.write(
            "comp/reporter/impl/reporter.go",
            f'package reporter\nimport runner "{HEALTHPLATFORM}/runner/def"\n'
            "type Requires struct { Runner runner.Component }\n",
        )
        code, output = self.run_task()
        self.assertEqual(code, 0, output)

    def test_rejects_bundle_fx_and_implementation_imports(self):
        for suffix in ("", "/store/fx", "/store/impl", "/store/remote/fx-noop", "/noop-impl", "/fx-noop"):
            for alias in ("", "hp ", "_ ", ". "):
                with self.subTest(suffix=suffix, alias=alias):
                    self.check_source(
                        f'package reporter\nimport {alias}"{HEALTHPLATFORM}{suffix}"\n',
                        rejected=True,
                        message="report.go:2:",
                    )

    def test_import_blocks_raw_strings_and_escaped_paths(self):
        for literal in (f'"{HEALTHPLATFORM}"', f"`{HEALTHPLATFORM}`", '"' + HEALTHPLATFORM.replace("/", r"\x2f") + '"'):
            with self.subTest(literal=literal):
                self.check_source(
                    f"package reporter\nimport (\n hp {literal}\n)\n", rejected=True, message="report.go:3:"
                )

    def test_import_locations_ignore_line_directives(self):
        self.check_source(
            f'package reporter\n//line other.go:100\nimport hp "{HEALTHPLATFORM}"\n',
            rejected=True,
            message="pkg/reporter/report.go:3:",
        )

    def test_comments_and_strings_are_not_imports(self):
        self.check_source(
            f'package reporter\n// import "{HEALTHPLATFORM}"\nvar text = `import "{HEALTHPLATFORM}/store/impl"`\n',
            rejected=False,
        )

    def test_checks_every_platform_and_build_constraint(self):
        for constraint in ("windows", "linux && docker", "!linux", "test || linux", "!test", "!(linux && test)"):
            with self.subTest(constraint=constraint):
                self.check_source(
                    f'//go:build {constraint}\n\npackage reporter\nimport "{HEALTHPLATFORM}"\n',
                    rejected=True,
                    file="pkg/reporter/report_windows.go",
                )

    def test_accepts_composition_roots_and_internal_wiring(self):
        for file in (
            "cmd/agent/subcommands/run/command.go",
            "cmd/serverless-init/main.go",
            "pkg/cli/subcommands/check/command.go",
            "comp/healthplatform/bundle.go",
            "comp/healthplatform/store/fx/fx.go",
            "comp/healthplatform/store/impl/store.go",
        ):
            with self.subTest(file=file):
                self.check_source(f'package wiring\nimport "{HEALTHPLATFORM}/store/impl"\n', rejected=False, file=file)

    def test_issue_modules_and_similarly_named_paths_are_reporters(self):
        for file in ("comp/healthplatform/issues/example/check.go", "pkg/cli/subcommands/checker/report.go"):
            with self.subTest(file=file):
                self.check_source(f'package reporter\nimport "{HEALTHPLATFORM}/store/impl"\n', rejected=True, file=file)

    def test_reporting_interfaces_cannot_pull_in_implementations(self):
        for component in ("store", "runner"):
            for dependency in (
                HEALTHPLATFORM,
                f"{HEALTHPLATFORM}/store/impl",
                f"{HEALTHPLATFORM}/issues/docker",
                f"{HEALTHPLATFORM}/issueregistry/def",
                "github.com/DataDog/datadog-agent/comp/core/log/impl",
                "github.com/DataDog/datadog-agent/comp/api/grpcserver/impl-agent",
                "github.com/DataDog/datadog-agent/pkg/util/fxutil",
                "go.uber.org/fx",
            ):
                with self.subTest(component=component, dependency=dependency):
                    self.check_source(
                        f'package api\nimport "{dependency}"\n',
                        rejected=True,
                        file=f"comp/healthplatform/{component}/def/component.go",
                        message="reporting interfaces must not depend",
                    )

    def test_protected_interface_rule_takes_precedence_over_test_exemption(self):
        self.check_source(
            f'//go:build test\n\npackage api\nimport "{HEALTHPLATFORM}/store/impl"\n',
            rejected=True,
            file="comp/healthplatform/store/def/component_test.go",
        )

    def test_accepts_payload_and_reporting_interface_types(self):
        self.check_source(
            f'package api\nimport ("errors"; "github.com/DataDog/agent-payload/v5/healthplatform"; "{HEALTHPLATFORM}/runner/def")\n',
            rejected=False,
            file="comp/healthplatform/store/def/component.go",
        )

    def test_test_code_can_construct_real_store(self):
        for file, header in (
            ("pkg/reporter/report_test.go", ""),
            ("pkg/collector/python/test_datadog_agent.go", "//go:build python && test\n\n"),
            ("comp/core/autodiscovery/mock/autoconfig_mock.go", "//go:build test\n\n"),
        ):
            with self.subTest(file=file):
                self.check_source(
                    header + f'package reporter\nimport "{HEALTHPLATFORM}/store/impl"\n', rejected=False, file=file
                )

    def test_only_actual_line_comments_can_require_test_tag(self):
        for header, rejected in (
            ("/*\n//go:build test\n*/\n\n", True),
            ("/* comment */ //go:build test\n\n", True),
            ("//go:build test\n\n", False),
        ):
            with self.subTest(header=header):
                self.check_source(header + f'package reporter\nimport "{HEALTHPLATFORM}"\n', rejected=rejected)

    def test_indented_test_only_helpers_can_construct_real_store(self):
        for indent in (" ", "\t", " \t"):
            for constraint in ("test", "python && test"):
                with self.subTest(indent=indent, constraint=constraint):
                    self.check_source(
                        f'{indent}//go:build {constraint}\n\npackage reporter\nimport "{HEALTHPLATFORM}/store/impl"\n',
                        rejected=False,
                        file="pkg/reporter/helper.go",
                    )

    def test_indented_constraints_do_not_exempt_production_or_protected_interfaces(self):
        for file, constraint in (
            ("pkg/reporter/helper.go", "test || linux"),
            ("pkg/reporter/helper.go", "!test"),
            ("comp/healthplatform/store/def/helper.go", "test"),
            ("comp/healthplatform/runner/def/helper_test.go", "test"),
        ):
            with self.subTest(file=file, constraint=constraint):
                self.check_source(
                    f' \t//go:build {constraint}\n\npackage reporter\nimport "{HEALTHPLATFORM}/store/impl"\n',
                    rejected=True,
                    file=file,
                )

    def test_build_constraints_use_original_comment_text(self):
        for header, message in (
            (" //go:bui\rld test\n\n", "construct Health Platform only in composition roots"),
            (" //go:build te\rst\n\n", "cannot parse build constraint"),
        ):
            with self.subTest(header=header):
                self.check_source(
                    header + f'package reporter\nimport "{HEALTHPLATFORM}/store/impl"\n',
                    rejected=True,
                    message=message,
                )

    def test_accepts_crlf_build_constraints(self):
        self.check_source(
            f' \t//go:build python && test\r\n\r\npackage reporter\r\nimport "{HEALTHPLATFORM}/store/impl"\r\n',
            rejected=False,
        )

    def test_fails_on_malformed_build_constraints_before_exemptions(self):
        for file in ("pkg/reporter/report_windows.go", "pkg/reporter/report_test.go", "cmd/agent/main.go"):
            for constraint in ("", "test &&", "(test", "test linux", "test & linux"):
                with self.subTest(file=file, constraint=constraint):
                    self.check_source(
                        f" \t//go:build {constraint}\n\npackage reporter\n",
                        rejected=True,
                        file=file,
                        message="cannot parse build constraint",
                    )

    def test_fails_on_duplicate_build_constraints_before_exemptions(self):
        for file in ("pkg/reporter/helper.go", "pkg/reporter/report_test.go", "cmd/agent/main.go"):
            for header in (
                "//go:build test\n//go:build linux\n\n",
                " //go:build linux\n\t//go:build test\n\n",
                "//go:build test\n//go:build test\n\n",
            ):
                with self.subTest(file=file, header=header):
                    self.check_source(
                        header + "package reporter\n",
                        rejected=True,
                        file=file,
                        message="multiple //go:build",
                    )

    def test_test_filename_prefix_alone_does_not_exempt_production(self):
        self.check_source(
            f'package reporter\nimport "{HEALTHPLATFORM}"\n', rejected=True, file="pkg/reporter/test_report.go"
        )

    def test_fails_on_missing_selected_input(self):
        code, output = self.run_task([str(self.root / "pkg/missing.go")])
        self.assertEqual(code, 1)
        self.assertIn("input does not exist", output)

    def test_fails_on_missing_default_root(self):
        (self.root / "cmd/placeholder.go").unlink()
        (self.root / "cmd").rmdir()
        code, output = self.run_task()
        self.assertEqual(code, 1)
        self.assertIn("input does not exist", output)

    def test_fails_on_empty_directory_or_non_go_input(self):
        (self.root / "empty").mkdir()
        self.write("notes.md", "No Go input")
        for file in ("empty", "notes.md"):
            with self.subTest(file=file):
                code, output = self.run_task([str(self.root / file)])
                self.assertEqual(code, 1, output)

    def test_fails_on_input_outside_repository(self):
        code, output = self.run_task([str(self.root.parent)])
        self.assertEqual(code, 1)
        self.assertIn("input must be inside", output)

    def test_fails_on_unreadable_go_file(self):
        with patch.object(Path, "read_bytes", side_effect=PermissionError("unreadable Go input")):
            code, output = self.run_task()
        self.assertEqual(code, 1)
        self.assertIn("unreadable Go input", output)

    def test_fails_on_directory_traversal_error(self):
        def unreadable_walk(path, onerror):
            onerror(PermissionError(f"{path}: cannot list directory"))

        with patch("tasks.libs.linter.healthplatform_imports.os.walk", side_effect=unreadable_walk):
            code, output = self.run_task()
        self.assertEqual(code, 1)
        self.assertIn("cannot list directory", output)

    def test_fails_on_invalid_go_even_without_healthplatform_imports(self):
        for source in (
            "",
            "// only a comment\n",
            "package reporter\nfunc Broken( {",
            "package reporter\nimport (\n",
            'package reporter\nvar x = 1\nimport "fmt"\n',
            'package reporter\nvar s = "\\q"\n',
        ):
            with self.subTest(source=source):
                self.check_source(source, rejected=True)

    def test_fails_on_invalid_test_and_wiring_files(self):
        for file in ("pkg/reporter/report_test.go", "cmd/agent/main.go"):
            for source in (
                "package reporter\nfunc Broken( {",
                'package reporter\nvar x = 1\nimport "fmt"\n',
                'package reporter\nvar s = "\\q"\n',
            ):
                with self.subTest(file=file, source=source):
                    self.check_source(source, rejected=True, file=file, message="cannot parse Go input")

    def test_go126_new_expressions_preserve_import_checks(self):
        for dependency, rejected in ((HEALTHPLATFORM + "/store/def", False), (HEALTHPLATFORM, True)):
            for expression in (
                "new(int64(4))",
                "new(1)",
                "new(struct{X int})",
                "new(1+2)",
                "new(new(1))",
                "new(&struct{}{})",
            ):
                with self.subTest(dependency=dependency, expression=expression):
                    self.check_source(
                        f'package reporter\nimport "{dependency}"\nvar a = {expression}\n',
                        rejected=rejected,
                        message="construct Health Platform only in composition roots" if rejected else None,
                    )

    def test_malformed_new_expressions_still_fail(self):
        for expression in ("new(1 +)", "new(int64(4)", "new(,value)"):
            with self.subTest(expression=expression):
                self.check_source(
                    f"package reporter\nvar a = {expression}\n", rejected=True, message="cannot parse Go input"
                )

    def test_fails_on_non_utf8_go(self):
        path = self.root / "pkg/placeholder.go"
        path.write_bytes(b"package reporter\n// \xff\n")
        code, output = self.run_task()
        self.assertEqual(code, 1)
        self.assertIn("utf-8", output)

    def test_fails_when_go_parser_is_unavailable(self):
        with patch(
            "tasks.libs.linter.healthplatform_imports.subprocess.run", side_effect=FileNotFoundError("go not found")
        ):
            code, output = self.run_task()
        self.assertEqual(code, 1, output)
        self.assertIn("go not found", output)

    def test_fails_when_go_parser_fails(self):
        result = subprocess.CompletedProcess(args=[], returncode=1, stdout="", stderr="parser failure")
        with patch("tasks.libs.linter.healthplatform_imports.subprocess.run", return_value=result):
            code, output = self.run_task()
        self.assertEqual(code, 1, output)
        self.assertIn("parser failure", output)

    def test_fails_when_go_parser_output_is_invalid_or_incomplete(self):
        for stdout in ("not JSON", "", '{"Imports": [], "Comments": []}\n'):
            with self.subTest(stdout=stdout):
                result = subprocess.CompletedProcess(args=[], returncode=0, stdout=stdout, stderr="")
                with patch("tasks.libs.linter.healthplatform_imports.subprocess.run", return_value=result):
                    code, output = self.run_task()
                self.assertEqual(code, 1, output)

    def test_linter_import_does_not_require_optional_go_ast_dependencies(self):
        code = (
            "import sys; sys.modules['tree_sitter'] = None; sys.modules['tree_sitter_go'] = None; import tasks.linter"
        )
        subprocess.run([sys.executable, "-c", code], cwd=REPO_ROOT, check=True)
