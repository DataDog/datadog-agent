import unittest
from unittest.mock import MagicMock, patch

from invoke.context import Context
from invoke.exceptions import Exit

from tasks import system_probe


class TestSystemProbeTestMacos(unittest.TestCase):
    @patch("tasks.system_probe.bazel")
    @patch.object(system_probe, "is_macos", True)
    def test_default_runs_macos_suite_and_binary_without_gopath_or_sudo(self, mock_bazel):
        ctx = MagicMock(spec=Context)
        with patch.dict("os.environ", {}, clear=True):
            system_probe.test(ctx)
        mock_bazel.assert_called_once_with(
            "test", "--test_output=errors", "//cmd/system-probe:macos_tests", "//cmd/system-probe:system-probe"
        )
        ctx.run.assert_not_called()

    @patch("tasks.system_probe.bazel")
    @patch.object(system_probe, "is_macos", True)
    def test_flags_and_functional_map_to_bazel_argv(self, mock_bazel):
        system_probe.test(
            MagicMock(spec=Context),
            packages="./pkg/network/dns ./pkg/network/filter/...",
            run="^TestParseDNSServers$",
            failfast=True,
            timeout=" 2m ",
            extra_arguments="-short --count=1 -custom=foo",
            functional=True,
            bazel_args="--config=gorace --test_output=streamed",
        )
        expected = (
            "test --test_output=errors --build_tests_only"
            " --test_arg=-test.run=^TestParseDNSServers$ --test_arg=-test.failfast --notest_keep_going"
            " --test_arg=-test.timeout=2m --test_timeout=120"
            " --test_arg=-test.short --test_arg=-test.count=1 --test_arg=-custom=foo"
            " --test_env=RUN_NSTAT_FUNCTIONAL_TEST=1 --nocache_test_results"
            " --config=gorace --test_output=streamed //pkg/network/dns:all //pkg/network/filter/..."
        ).split()
        mock_bazel.assert_called_once_with(*expected)

    @patch("tasks.system_probe.bazel")
    @patch.object(system_probe, "is_macos", True)
    def test_count_flag_disables_bazel_cache(self, mock_bazel):
        system_probe.test(MagicMock(spec=Context), extra_arguments="-count=1")
        args = mock_bazel.call_args.args
        self.assertIn("--test_arg=-test.count=1", args)
        self.assertEqual(args.count("--nocache_test_results"), 1)

    @patch("tasks.system_probe.bazel")
    def test_invalid_options_fail_closed(self, mock_bazel):
        ctx = MagicMock(spec=Context)
        cases = (
            (True, {"output_path": "/tmp/out"}),
            (True, {"bundle_ebpf": True}),
            (True, {"timeout": "not-a-duration"}),
            (False, {"functional": True}),
            (False, {"bazel_args": "--config=gorace"}),
        )
        for is_macos, kwargs in cases:
            with self.subTest(is_macos=is_macos, kwargs=kwargs), patch.object(system_probe, "is_macos", is_macos):
                with self.assertRaises(Exit):
                    system_probe.test(ctx, **kwargs)
        mock_bazel.assert_not_called()
