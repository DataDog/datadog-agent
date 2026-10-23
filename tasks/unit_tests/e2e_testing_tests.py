import datetime
import json
import os
import unittest
from pathlib import Path
from tempfile import TemporaryDirectory
from unittest.mock import MagicMock, patch

from invoke.context import Context
from invoke.exceptions import Exit

from tasks.flavor import AgentFlavor
from tasks.libs.common.gomodules import GoModule
from tasks.libs.testing.e2e import create_test_selection_gotest_regex, filter_only_leaf_tests
from tasks.new_e2e_tests import (
    DEFAULT_GO_TEST_TIMEOUT,
    GO_TEST_MIN_TIMEOUT_SECONDS,
    _compute_go_test_timeout,
    _format_go_duration,
    post_process_output,
    pretty_print_logs,
    run,
    write_result_to_log_files,
)
from tasks.test_core import TestResult


class TestE2ETesting(unittest.TestCase):
    @patch("tasks.new_e2e_tests.pretty_print_test_logs")
    @patch("tasks.libs.common.utils.running_in_ci", new=MagicMock(return_value=True))
    def test_pretty_print(self, p):
        flakes_file = "tasks/unit_tests/testdata/flakes_2.yaml"
        path = "tasks/unit_tests/testdata/test_output_failure_marker.json"

        pretty_print_logs(path, post_process_output(path), flakes_files=[flakes_file])

        # Failing / flaky, successful / non flaky
        self.assertEqual(p.call_count, 2)
        args1 = p.call_args_list[0][0][0]
        args2 = p.call_args_list[1][0][0]
        self.assertEqual({name for (_, name) in args1.keys()}, {"TestGetPayload"})
        self.assertEqual(
            {name for (_, name) in args2.keys()},
            {"TestGetPayloadContainerized", "TestGetPayloadContainerizedWithDocker0"},
        )

    @patch("tasks.new_e2e_tests.pretty_print_test_logs")
    @patch("tasks.libs.common.utils.running_in_ci", new=MagicMock(return_value=True))
    def test_pretty_print2(self, p=None):
        flakes_file = "tasks/unit_tests/testdata/flakes_1.yaml"
        path = "tasks/unit_tests/testdata/test_output_failure_no_marker.json"

        pretty_print_logs(path, post_process_output(path), flakes_files=[flakes_file])

        # Failing / flaky, successful / non flaky
        self.assertEqual(p.call_count, 2)
        args1 = p.call_args_list[0][0][0]
        args2 = p.call_args_list[1][0][0]
        self.assertEqual({name for (_, name) in args1.keys()}, {"TestGetPayload"})
        self.assertEqual(
            {name for (_, name) in args2.keys()},
            {
                "TestFilterDev",
                "TestAsJSON",
                "TestCollectInfo",
                "TestGetTimeout",
                "TestGetPayloadContainerized",
                "TestGetPayloadContainerizedWithDocker0",
            },
        )

    @patch("tasks.new_e2e_tests.pretty_print_test_logs")
    @patch("tasks.libs.common.utils.running_in_ci", new=MagicMock(return_value=True))
    def test_pretty_print_inner_depth1(self, p=None):
        flakes_file = "tasks/unit_tests/testdata/flakes_1.yaml"
        path = "tasks/unit_tests/testdata/test_output_inner.json"

        pretty_print_logs(path, post_process_output(path), flakes_files=[flakes_file], test_depth=1)

        # Successful / non flaky, successful / flaky
        self.assertEqual(p.call_count, 2)
        args1 = p.call_args_list[0][0][0]
        args2 = p.call_args_list[1][0][0]

        # TestParent contains both flaky and not flaky tests
        self.assertEqual({name for (_, name) in args1.keys()}, {"TestParent"})
        self.assertEqual({name for (_, name) in args2.keys()}, {"TestParent", "TestParentFlaky"})

    @patch("tasks.new_e2e_tests.pretty_print_test_logs")
    @patch("tasks.libs.common.utils.running_in_ci", new=MagicMock(return_value=True))
    def test_pretty_print_inner_depth2(self, p=None):
        flakes_file = "tasks/unit_tests/testdata/flakes_1.yaml"
        path = "tasks/unit_tests/testdata/test_output_inner.json"

        pretty_print_logs(path, post_process_output(path), flakes_files=[flakes_file], test_depth=2)

        # Successful / non flaky, successful / flaky
        self.assertEqual(p.call_count, 2)
        args1 = p.call_args_list[0][0][0]
        args2 = p.call_args_list[1][0][0]

        # Both have at least one test with this state
        self.assertEqual({name for (_, name) in args1.keys()}, {"TestParent", "TestParent/Child"})
        self.assertEqual(
            {name for (_, name) in args2.keys()}, {"TestParentFlaky", "TestParentFlaky/Child", "TestParent/Child2"}
        )


class TestWriteResultToLogFiles(unittest.TestCase):
    def test_depth1(self):
        logs_per_test = [
            ('mypackage', 'garfield', ['line1', 'line2']),
            ('mypackage', 'bd/tomtom', ['line0', 'line1']),
            ('mypackage', 'bd/nana', ['line10', 'line11']),
        ]

        with TemporaryDirectory() as tmpdir:
            write_result_to_log_files(logs_per_test, tmpdir, test_depth=1)

            files = set(os.listdir(tmpdir))
            self.assertSetEqual(files, {'mypackage.garfield.log', 'mypackage.bd.log'})

    def test_depth2(self):
        logs_per_test = [
            ('mypackage', 'garfield', ['line1', 'line2']),
            ('mypackage', 'bd/tomtom', ['line0', 'line1']),
            ('mypackage', 'bd/nana', ['line10', 'line11']),
        ]

        with TemporaryDirectory() as tmpdir:
            write_result_to_log_files(logs_per_test, tmpdir, test_depth=2)

            files = set(os.listdir(tmpdir))
            self.assertSetEqual(files, {'mypackage.garfield.log', 'mypackage.bd_tomtom.log', 'mypackage.bd_nana.log'})


class TestFilterOnlyLeafTests(unittest.TestCase):
    def test_basic(self):
        tests = {
            ("mypackage", "TestParent"),
            ("mypackage", "TestParent/Child1"),
            ("mypackage", "TestParent/Child2"),
            ("mypackage", "TestParent/SubParent"),
            ("mypackage", "TestParent/SubParent/GrandChild"),
        }

        leaf_tests = filter_only_leaf_tests(tests)
        expected_leaf_tests = {
            ("mypackage", "TestParent/Child1"),
            ("mypackage", "TestParent/Child2"),
            ("mypackage", "TestParent/SubParent/GrandChild"),
        }
        self.assertSetEqual(leaf_tests, expected_leaf_tests)

    def test_multiple_packages(self):
        tests = {
            ("mypackage", "TestParent"),
            ("mypackage", "TestParent/Child"),
            ("otherpackage", "TestParent"),
            ("otherpackage", "TestParent/Child"),
        }
        leaf_tests = filter_only_leaf_tests(tests)
        expected_leaf_tests = {
            ("mypackage", "TestParent/Child"),
            ("otherpackage", "TestParent/Child"),
        }
        self.assertSetEqual(leaf_tests, expected_leaf_tests)

    def test_deep_hierarchy(self):
        tests = {
            ("mypackage", "TestParent"),
            ("mypackage", "TestParent/Child1"),
            ("mypackage", "TestParent/Child1/GrandChild"),
            ("mypackage", "TestParent/Child1/GrandChild/GrandGrandChild"),
            ("mypackage", "TestParent/Child2"),
            ("mypackage", "TestParent/Child3"),
            ("mypackage", "TestParent/Child3/GrandChild"),
        }
        leaf_tests = filter_only_leaf_tests(tests)
        expected_leaf_tests = {
            ("mypackage", "TestParent/Child1/GrandChild/GrandGrandChild"),
            ("mypackage", "TestParent/Child3/GrandChild"),
            ("mypackage", "TestParent/Child2"),
        }
        self.assertSetEqual(leaf_tests, expected_leaf_tests)


class TestCreateTestSelectionGotestRegex(unittest.TestCase):
    def test_empty(self):
        self.assertEqual(create_test_selection_gotest_regex([]), "")

    def test_single(self):
        self.assertEqual(create_test_selection_gotest_regex(["TestFoo"]), '^(?:TestFoo)$')

    def test_multiple_flat(self):
        self.assertEqual(create_test_selection_gotest_regex(["TestFoo", "TestBar"]), '^(?:TestBar|TestFoo)$')

    def test_nested(self):
        self.assertEqual(
            create_test_selection_gotest_regex(["TestFoo", "TestBar/Baz"]), '^(?:TestBar|TestFoo)$/^(?:Baz)$'
        )

    def test_multiple_nested(self):
        self.assertEqual(
            create_test_selection_gotest_regex(["TestFoo", "TestBar/Ba", "TestBar/Baz"]),
            '^(?:TestBar|TestFoo)$/^(?:Ba|Baz)$',
        )

    def test_deep_nesting(self):
        self.assertEqual(
            create_test_selection_gotest_regex(["TestA/B/C", "TestA/B/D", "TestX/Y"]),
            '^(?:TestA|TestX)$/^(?:B|Y)$/^(?:C|D)$',
        )

    def test_segments_with_overlap(self):
        self.assertEqual(
            create_test_selection_gotest_regex(["TestA/B", "TestA/C", "TestB/B"]), '^(?:TestA|TestB)$/^(?:B|C)$'
        )


class TestE2ERetries(unittest.TestCase):
    PACKAGE = "github.com/DataDog/datadog-agent/test/new-e2e/tests/installer/script"

    def setUp(self):
        self.tmpdir = Path(self.enterContext(TemporaryDirectory()))
        self.result_json = self.tmpdir / "results.json"
        self.logs_folder = self.tmpdir / "logs"
        self.ctx = Context()
        self.enterContext(patch("tasks.new_e2e_tests.shutil.which", return_value="/usr/bin/pulumi"))
        self.enterContext(patch("tasks.new_e2e_tests.running_in_ci", return_value=True))
        self.enterContext(patch("tasks.new_e2e_tests._stacks_cleaned_up_by_job", return_value=True))
        self.enterContext(patch("tasks.new_e2e_tests.tool.pulumi_env", return_value={}))
        self.enterContext(patch("tasks.new_e2e_tests.tool.install_pulumi"))
        self.enterContext(patch("tasks.new_e2e_tests.schema_codegen"))
        self.enterContext(patch("tasks.new_e2e_tests.get_commit_sha", return_value="abcdef42"))
        self.enterContext(
            patch("tasks.new_e2e_tests.get_default_modules", return_value={"test/new-e2e": GoModule("test/new-e2e")})
        )
        self.test_flavor = self.enterContext(patch("tasks.new_e2e_tests._test_flavor", side_effect=self._test_flavor))
        self.process_result = self.enterContext(patch("tasks.new_e2e_tests.process_test_result"))
        self.pretty_print = self.enterContext(patch("tasks.new_e2e_tests.pretty_print_logs"))

    def _event(self, action, output=None, test="TestInstall/Fail", package=None):
        event = {"Time": "2026-11-24T10:00:00Z", "Action": action, "Package": package or self.PACKAGE}
        if output is not None:
            event["Output"] = output
        if test is not None:
            event["Test"] = test
        return event

    def _failure(self, output="install failed\n"):
        return [self._event("output", output), self._event("fail"), self._event("fail", test=None)]

    def _test_flavor(self, label, *args, env, gotestsum_format, result_junit, result_json):
        attempt = len(self.results)
        self.selections.append((label, args[args.index("-test.run") + 1] if "-test.run" in args else ""))
        with open(result_json, "w") as f:
            for event in self.outputs[attempt]:
                f.write(json.dumps(event) + "\n")
        result = TestResult(".")
        result.result_json_path = result_json
        result.failed = any(event["Action"] == "fail" for event in self.outputs[attempt])
        self.results.append(result)
        return result

    def _run_e2e(self, outputs, *, success=False, max_retries=2, target="./tests/installer/script"):
        self.outputs = outputs
        self.results = []
        self.selections = []
        self.test_flavor.reset_mock()
        self.process_result.reset_mock()
        self.pretty_print.reset_mock()
        self.process_result.return_value = success
        kwargs = {
            "targets": [target],
            "result_json": str(self.result_json),
            "junit_tar": "junit.tar.gz",
            "logs_post_processing": True,
            "logs_folder": str(self.logs_folder),
            "max_retries": max_retries,
            "timeout": "10m",
        }
        if success:
            run(self.ctx, **kwargs)
        else:
            with self.assertRaises(Exit) as error:
                run(self.ctx, **kwargs)
            self.assertEqual(error.exception.code, 1)

        attempts = self.test_flavor.call_count
        with self.result_json.open() as f:
            self.assertEqual(
                [json.loads(line) for line in f], [event for events in outputs[:attempts] for event in events]
            )
        self.process_result.assert_called_once_with(
            self.ctx,
            self.results[-1],
            "junit.tar.gz",
            [f"junit-out-AgentFlavor.base-{attempt}.xml" for attempt in range(attempts)],
            AgentFlavor.base,
            False,
            test_system="e2e",
        )
        self.pretty_print.assert_called_once()
        self.assertEqual(self.pretty_print.call_args.args[0], self.results[-1].result_json_path)
        self.assertTrue(list(self.logs_folder.glob("*.log")))

    def test_timeout_stops_all_retries_and_preserves_reports(self):
        for test_name in (None, "TestOther"):
            with self.subTest(test=test_name):
                events = self._failure() + [
                    self._event(
                        "output",
                        "panic: test timed out after 10m0s\nrunning tests:\n",
                        test=test_name,
                        package="github.com/DataDog/datadog-agent/test/new-e2e/tests/other",
                    )
                ]
                self._run_e2e([events, self._failure(), self._failure()])
                self.test_flavor.assert_called_once()

    def test_timeout_during_retry_preserves_previous_attempt_results(self):
        self._run_e2e(
            [self._failure(), self._failure("panic: test timed out after 5m0s\n"), self._failure(), self._failure()],
            max_retries=3,
        )
        self.assertEqual(self.test_flavor.call_count, 2)

    def test_timeout_header_duration_formats(self):
        for output in (
            "panic: test timed out after 30s\n",
            "panic: test timed out after 1h55m0s\nrunning tests:\n",
            "panic: test timed out after 1.5s\n",
            "panic: test timed out after 1ms\n",
            "panic: test timed out after 1µs\n",
            "panic: test timed out after 1ns\n",
            "setup output\npanic: test timed out after 30s\r\nrunning tests:\n",
        ):
            with self.subTest(output=output):
                self._run_e2e([self._failure(output), self._failure(), self._failure()])
                self.test_flavor.assert_called_once()

    def test_logged_timeout_text_does_not_suppress_unrelated_retries(self):
        for output in (
            "remote stderr: panic: test timed out after 30s\n",
            " panic: test timed out after 30s\n",
            "panic: test timed out after a while\n",
            "panic: test timed out after 30\n",
            "panic: test timed out after 30d\n",
            "panic: test timed out after 30seconds\n",
            "panic: test timed out after 30s (remote stderr)\n",
        ):
            with self.subTest(output=output):
                events = self._failure() + [
                    self._event("output", output, test="TestRemote"),
                    self._event("pass", test="TestRemote"),
                ]
                self._run_e2e(
                    [events, [self._event("output", "install succeeded\n"), self._event("pass")]], success=True
                )
                self.assertEqual(self.test_flavor.call_count, 2)
                self.assertEqual(
                    self.selections[1],
                    ("@go_e2e//test/new-e2e/tests/installer/script:recursive", '^(?:TestInstall)$/^(?:Fail)$'),
                )

    def test_other_failures_are_retried(self):
        for output in ("install failed\n", "panic: unexpected failure\n", "command timed out after 30s\n"):
            with self.subTest(output=output):
                self._run_e2e(
                    [self._failure(output), [self._event("output", "install succeeded\n"), self._event("pass")]],
                    success=True,
                )
                self.assertEqual(self.test_flavor.call_count, 2)
                self.assertEqual(
                    self.selections[1],
                    ("@go_e2e//test/new-e2e/tests/installer/script:recursive", '^(?:TestInstall)$/^(?:Fail)$'),
                )

    def test_retry_limit_is_preserved(self):
        self._run_e2e([self._failure()] * 3)
        self.assertEqual(self.test_flavor.call_count, 3)

    def test_known_flaky_failures_are_not_retried(self):
        self._run_e2e([self._failure("flakytest: this is a known flaky test\n")], success=True)
        self.test_flavor.assert_called_once()

    def test_timeout_without_retries_preserves_reports(self):
        self._run_e2e([self._failure("panic: test timed out after 10m0s\n")], max_retries=0)
        self.test_flavor.assert_called_once()

    def test_recursive_target_runs_the_directory_runner(self):
        self._run_e2e(
            [[self._event("output", "install succeeded\n"), self._event("pass")]],
            success=True,
            target="./tests/installer/script/...",
        )
        self.assertEqual(self.selections, [("@go_e2e//test/new-e2e/tests/installer/script:recursive", "")])


class TestComputeGoTestTimeout(unittest.TestCase):
    _CI_VARS = ("CI_JOB_TIMEOUT", "CI_JOB_STARTED_AT")

    def setUp(self):
        self._saved = {var: os.environ.pop(var, None) for var in self._CI_VARS}

    def tearDown(self):
        for var, value in self._saved.items():
            if value is None:
                os.environ.pop(var, None)
            else:
                os.environ[var] = value

    @staticmethod
    def _utc(year, month, day, hour=0, minute=0, second=0):
        return datetime.datetime(year, month, day, hour, minute, second, tzinfo=datetime.timezone.utc)

    def test_explicit_argument_wins_over_env(self):
        os.environ["CI_JOB_TIMEOUT"] = "7200"
        self.assertEqual(_compute_go_test_timeout("30m"), "30m")

    def test_ci_env_no_started_at_uses_full_budget(self):
        os.environ["CI_JOB_TIMEOUT"] = "7200"
        # Without CI_JOB_STARTED_AT, elapsed is treated as 0.
        self.assertEqual(_compute_go_test_timeout(""), "1h55m0s")

    def test_ci_env_with_started_at_subtracts_elapsed(self):
        os.environ["CI_JOB_TIMEOUT"] = "7200"
        os.environ["CI_JOB_STARTED_AT"] = "2026-05-12T10:00:00Z"
        now = self._utc(2026, 5, 12, 10, 10, 0)  # 10 min elapsed
        # 7200 - 600 - 300 = 6300s = 1h45m
        self.assertEqual(_compute_go_test_timeout("", now=now), "1h45m0s")

    def test_remaining_too_small_clamps_to_minimum(self):
        os.environ["CI_JOB_TIMEOUT"] = "60"
        result = _compute_go_test_timeout("")
        # 60s budget - 300s buffer = -240s → clamped to GO_TEST_MIN_TIMEOUT_SECONDS
        self.assertEqual(result, _format_go_duration(GO_TEST_MIN_TIMEOUT_SECONDS))

    def test_ci_env_not_integer_falls_back_to_default(self):
        os.environ["CI_JOB_TIMEOUT"] = "not-a-number"
        self.assertEqual(_compute_go_test_timeout(""), DEFAULT_GO_TEST_TIMEOUT)

    def test_invalid_started_at_treated_as_no_elapsed(self):
        os.environ["CI_JOB_TIMEOUT"] = "7200"
        os.environ["CI_JOB_STARTED_AT"] = "not-a-date"
        self.assertEqual(_compute_go_test_timeout(""), "1h55m0s")

    def test_no_ci_env_returns_default(self):
        self.assertEqual(_compute_go_test_timeout(""), DEFAULT_GO_TEST_TIMEOUT)

    def test_format_go_duration(self):
        self.assertEqual(_format_go_duration(6900), "1h55m0s")
        self.assertEqual(_format_go_duration(60), "0h1m0s")
        self.assertEqual(_format_go_duration(0), "0h0m0s")
        self.assertEqual(_format_go_duration(-10), "0h0m0s")
