import hashlib
import json
import os
import shlex
import tempfile
import unittest
from io import StringIO
from pathlib import Path
from types import SimpleNamespace
from unittest.mock import Mock, patch

from invoke.exceptions import Exit

from tasks.anomalydetection import (
    AWS_VAULT_PROFILE,
    _build_testbench,
    _local_aws_command,
    _local_ddeval_command,
    eval_ddeval,
)
from tasks.libs.anomalydetection.datasets import DEFAULT_DATASET, DEFAULT_PROJECT
from tasks.libs.anomalydetection.ddeval import (
    ARTIFACT_PREFIX,
    RedactingWriter,
    artifact_metadata_matches,
    build_experiment_config,
    local_testbench_key,
    redacted_presigned_url,
    sha256_file,
    validate_linux_amd64_executable,
    validate_presigned_artifact_url,
    workflow_run_args,
)

TESTBENCH_SHA256 = hashlib.sha256(b"testbench").hexdigest()
PRESIGNED_URL = (
    "https://qbranch-gensim-recordings.s3.amazonaws.com/"
    f"{ARTIFACT_PREFIX}/build/anomalydetection-testbench"
    "?X-Amz-Credential=temporary&X-Amz-Signature=secret"
)


class TestLocalDDEvalArtifacts(unittest.TestCase):
    @patch.dict("os.environ", {"AWS_PROFILE": "legacy-profile"})
    def test_default_aws_command_ignores_ambient_profile(self):
        self.assertEqual(_local_aws_command(""), ["aws-vault", "exec", AWS_VAULT_PROFILE, "--", "aws"])

    def test_custom_aws_profile_bypasses_aws_vault(self):
        self.assertEqual(_local_aws_command("custom-profile"), ["aws", "--profile", "custom-profile"])

    def test_custom_testbench_binary_requires_no_build(self):
        with self.assertRaisesRegex(Exit, "custom --testbench-binary requires --no-build"):
            eval_ddeval.body(None, testbench_binary="/tmp/custom-testbench")

    def test_custom_ddeval_executable_is_not_shell_parsed(self):
        executable = r"C:\Program Files\DDEval\ddeval.exe"

        command, command_dir = _local_ddeval_command(executable, "")

        self.assertEqual(command, [executable])
        self.assertIsNone(command_dir)

    @patch.dict("os.environ", {"DDEVAL_EXECUTABLE": ""})
    def test_installed_ddeval_is_used_by_default(self):
        with (
            patch("tasks.anomalydetection.shutil.which", return_value="/opt/dogbrew/bin/ddeval"),
            patch("tasks.anomalydetection._find_dd_source_root", return_value=Path("/tmp/dd-source")),
        ):
            command, command_dir = _local_ddeval_command("", "")

        self.assertEqual(command, ["/opt/dogbrew/bin/ddeval"])
        self.assertEqual(command_dir, Path("/tmp/dd-source"))

    @patch.dict("os.environ", {"DDEVAL_EXECUTABLE": ""})
    def test_relative_ddeval_path_is_made_absolute(self):
        with (
            patch("tasks.anomalydetection.shutil.which", return_value=".venv/bin/ddeval"),
            patch("tasks.anomalydetection._find_dd_source_root", return_value=Path("/tmp/dd-source")),
        ):
            command, _ = _local_ddeval_command("", "")

        self.assertEqual(command, [os.path.abspath(".venv/bin/ddeval")])
        self.assertTrue(os.path.isabs(command[0]))

    @patch.dict("os.environ", {"DDEVAL_EXECUTABLE": ""})
    def test_ddsource_is_used_when_ddeval_is_missing(self):
        with (
            patch("tasks.anomalydetection.shutil.which", return_value=None),
            patch("tasks.anomalydetection._find_dd_source_root", return_value=Path("/tmp/dd-source")),
        ):
            command, command_dir = _local_ddeval_command("", "")

        self.assertEqual(command, ["bzl", "run", "//domains/ai_platform/shared/libs/ddeval/cli:ddeval", "--"])
        self.assertEqual(command_dir, Path("/tmp/dd-source"))

    @patch.dict("os.environ", {"DDEVAL_EXECUTABLE": ""})
    def test_missing_ddsource_reports_a_clear_error(self):
        with self.assertRaisesRegex(ValueError, "dd-source checkout does not contain"):
            _local_ddeval_command("", "/tmp/does-not-exist")

    def test_sha256_file_streams_file(self):
        with tempfile.NamedTemporaryFile() as testbench:
            testbench.write(b"testbench")
            testbench.flush()
            self.assertEqual(sha256_file(testbench.name), TESTBENCH_SHA256)

    def test_binary_must_target_linux_amd64(self):
        elf_header = bytearray(20)
        elf_header[:6] = b"\x7fELF\x02\x01"
        elf_header[18:20] = (62).to_bytes(2, "little")
        with tempfile.NamedTemporaryFile() as testbench:
            testbench.write(elf_header)
            testbench.flush()
            validate_linux_amd64_executable(testbench.name)

        with tempfile.NamedTemporaryFile() as testbench:
            testbench.write(b"native macOS binary")
            testbench.flush()
            with self.assertRaisesRegex(ValueError, "Linux/amd64"):
                validate_linux_amd64_executable(testbench.name)

    def test_local_testbench_key_is_content_addressed(self):
        key = local_testbench_key(TESTBENCH_SHA256)

        self.assertEqual(
            key,
            f"{ARTIFACT_PREFIX}/sha256/{TESTBENCH_SHA256}/anomalydetection-testbench",
        )

    def test_artifact_metadata_must_match_digest_and_size(self):
        head_object = {"ContentLength": 9, "Metadata": {"sha256": TESTBENCH_SHA256}}

        self.assertTrue(artifact_metadata_matches(head_object, TESTBENCH_SHA256, 9))
        self.assertFalse(artifact_metadata_matches(head_object, "0" * 64, 9))
        self.assertFalse(artifact_metadata_matches(head_object, TESTBENCH_SHA256, 10))

    def test_experiment_config_preserves_settings_and_replaces_artifacts(self):
        base_config = {
            "input_parameters": {"existing": True},
            "executor_config": {
                "sigma": 30,
                "binary_artifacts": {"scorer": {"uri": "s3://legacy/scorer"}},
            },
            "evaluator_config": {"threshold": 0.5},
        }
        component_config = {"components": {"bocpd": {"enabled": True}}}

        config = build_experiment_config(
            base_config,
            testbench_url=PRESIGNED_URL,
            testbench_sha256=TESTBENCH_SHA256,
            testbench_config=component_config,
        )

        self.assertEqual(config["executor_config"]["sigma"], 30)
        self.assertEqual(
            config["executor_config"]["binary_artifacts"],
            {
                "testbench": {
                    "uri": PRESIGNED_URL,
                    "sha256": TESTBENCH_SHA256,
                    "filename": "anomalydetection-testbench",
                }
            },
        )
        self.assertEqual(config["input_parameters"]["testbench_config"], component_config)
        self.assertEqual(config["evaluator_config"], {"threshold": 0.5})
        self.assertNotIn("testbench_config", base_config["input_parameters"])

    def test_presigned_url_validation_is_restricted_to_local_artifacts(self):
        validate_presigned_artifact_url(PRESIGNED_URL)

        invalid_urls = [
            PRESIGNED_URL.replace("https://", "http://"),
            PRESIGNED_URL.replace("qbranch-gensim-recordings", "another-bucket"),
            PRESIGNED_URL.replace(f"{ARTIFACT_PREFIX}/", "another-prefix/"),
            PRESIGNED_URL.split("?")[0],
        ]
        for url in invalid_urls:
            with self.subTest(url=url), self.assertRaises(ValueError):
                validate_presigned_artifact_url(url)

    def test_redacting_writer_handles_a_secret_split_across_writes(self):
        output = StringIO()
        replacement = redacted_presigned_url(PRESIGNED_URL)
        writer = RedactingWriter(output, PRESIGNED_URL, replacement)

        split = len(PRESIGNED_URL) // 2
        writer.write(f"artifact={PRESIGNED_URL[:split]}")
        writer.write(f"{PRESIGNED_URL[split:]} done\n")
        writer.finish()

        rendered = output.getvalue()
        self.assertEqual(rendered, f"artifact={replacement} done\n")
        self.assertNotIn("X-Amz-Signature", rendered)
        self.assertNotIn("secret", rendered)

    def test_redacting_writer_does_not_flush_a_partial_secret(self):
        output = StringIO()
        replacement = redacted_presigned_url(PRESIGNED_URL)
        writer = RedactingWriter(output, PRESIGNED_URL, replacement)

        writer.write(PRESIGNED_URL[:-3])
        writer.finish()

        self.assertNotIn("X-Amz-Signature", output.getvalue())

    def test_workflow_args_target_ddbuild_without_a_test_drive(self):
        args = workflow_run_args(
            ["ddeval"],
            service="eval_worker_agent_aad",
            project="observer-log-ad",
            dataset="dataset",
            dataset_version=6,
            config_path="/tmp/config.json",
            jobs=20,
            max_attempts=1,
            limit=2,
            where_in="metadata.record_id=a,b",
        )

        self.assertIn("ddbuild", args)
        self.assertIn("eval_worker_agent_aad", args)
        self.assertEqual(args[args.index("--dataset-version") + 1], "6")
        self.assertIn("metadata.record_id=a,b", args)
        self.assertNotIn("--workflow-test-drive", args)
        self.assertNotIn("--data-env", args)


class TestDDEvalAlignment(unittest.TestCase):
    def submit(self, *, config_flag="config", **kwargs):
        with tempfile.TemporaryDirectory() as temporary:
            directory = Path(temporary)
            binary = directory / "testbench"
            elf_header = bytearray(20)
            elf_header[:6] = b"\x7fELF\x02\x01"
            elf_header[18:20] = (62).to_bytes(2, "little")
            binary.write_bytes(elf_header)
            params = directory / "params.json"
            params.write_text(json.dumps({"components": {"bocpd": {"enabled": True}}}))
            submitted = {}

            def run(command, **_kwargs):
                args = shlex.split(command)
                stdout = ""
                if args[:2] == ["git", "rev-parse"]:
                    stdout = "commit"
                elif "head-object" in args:
                    stdout = json.dumps(
                        {"ContentLength": binary.stat().st_size, "Metadata": {"sha256": sha256_file(binary)}}
                    )
                elif "presign" in args:
                    stdout = PRESIGNED_URL
                elif args[:3] == ["ddeval", "workflow", "run"]:
                    submitted["args"] = args
                    submitted["config"] = json.loads(Path(args[args.index("-f") + 1]).read_text())
                else:
                    raise AssertionError(f"Unexpected command: {args}")
                return SimpleNamespace(ok=True, failed=False, exited=0, stdout=stdout, stderr="")

            ctx = Mock()
            ctx.run.side_effect = run
            with patch("tasks.anomalydetection._local_ddeval_command", return_value=(["ddeval"], None)):
                eval_ddeval.body(ctx, build=False, testbench_binary=str(binary), **{config_flag: str(params)}, **kwargs)
            return submitted

    def test_defaults_select_shared_dataset_and_production_worker(self):
        submitted = self.submit()
        args = submitted["args"]
        self.assertEqual(args[args.index("-d") + 1], DEFAULT_DATASET)
        self.assertEqual(args[args.index("-p") + 1], DEFAULT_PROJECT)
        self.assertEqual(args[args.index("--env") + 1], "ddbuild")
        self.assertNotIn("--data-env", args)
        self.assertNotIn("--dataset-version", args)
        self.assertEqual(
            submitted["config"]["input_parameters"]["testbench_config"],
            {"components": {"bocpd": {"enabled": True}}},
        )

    def test_legacy_config_alias_and_explicit_selection_still_work(self):
        submitted = self.submit(
            config_flag="testbench_config", dataset="another-dataset", project="another-project", data_env="prod"
        )
        args = submitted["args"]
        self.assertEqual(args[args.index("-d") + 1], "another-dataset")
        self.assertEqual(args[args.index("-p") + 1], "another-project")
        self.assertNotIn("--data-env", args)
        self.assertEqual(
            submitted["config"]["input_parameters"]["testbench_config"],
            {"components": {"bocpd": {"enabled": True}}},
        )

    def test_unsupported_sites_fail_before_build_or_upload(self):
        for kwargs in ({"site": "datad0g.com"}, {"site": "datadoghq.eu"}, {"data_env": "staging"}):
            with self.subTest(kwargs=kwargs), self.assertRaisesRegex(Exit, "production LLMObs"):
                eval_ddeval.body(None, **kwargs)

    def test_staging_submits_to_named_test_drive_with_pinned_artifact(self):
        submitted = self.submit(env="staging", workflow_test_drive="aad165-scorer-v3", limit=1)
        args = submitted["args"]
        self.assertEqual(args[args.index("--env") + 1], "staging")
        self.assertEqual(args[args.index("--workflow-test-drive") + 1], "aad165-scorer-v3")
        self.assertEqual(args[args.index("--limit") + 1], "1")
        self.assertNotIn("--data-env", args)
        executor_config = submitted["config"]["executor_config"]
        self.assertEqual(executor_config["binary_artifacts"]["testbench"]["uri"], PRESIGNED_URL)
        self.assertFalse(executor_config["score_timeout_as_zero"])
        self.assertNotIn("time_mode", executor_config)

    def test_invalid_remote_targets_fail_before_build_or_upload(self):
        for kwargs, message in (
            ({"env": "prod"}, "--env must be"),
            ({"env": "staging", "workflow_test_drive": " "}, "requires --workflow-test-drive"),
            ({"workflow_test_drive": "my-drive"}, "requires --env staging"),
        ):
            with self.subTest(kwargs=kwargs), self.assertRaisesRegex(Exit, message):
                eval_ddeval.body(None, **kwargs)

    def test_conflicting_config_aliases_fail_before_build_or_upload(self):
        with self.assertRaisesRegex(Exit, "must not specify different files"):
            eval_ddeval.body(None, config="one.json", testbench_config="two.json")

    def test_build_testbench_stamps_git_commit_ldflags(self):
        sha = "a" * 40
        base = "d" * 40
        ctx = Mock()
        ctx.run.side_effect = [
            SimpleNamespace(ok=True, stdout=f"{sha}\n"),
            SimpleNamespace(ok=True, stdout=""),
            SimpleNamespace(ok=True, stdout=f"{base}\n"),
            SimpleNamespace(ok=True),
        ]
        with (
            patch("tasks.anomalydetection.schema_codegen"),
            patch.dict("os.environ", {"CI_COMMIT_SHA": ""}, clear=False),
        ):
            _build_testbench(ctx)
        build_cmd = shlex.split(ctx.run.call_args_list[-1].args[0])
        self.assertIn("-ldflags", build_cmd)
        self.assertEqual(
            build_cmd[build_cmd.index("-ldflags") + 1],
            (
                f"-X github.com/DataDog/datadog-agent/pkg/version.FullCommit={sha} "
                f"-X github.com/DataDog/datadog-agent/internal/anomalydetection/testbench/bench.MainBaseCommit={base}"
            ),
        )

    def test_build_testbench_marks_dirty_working_tree_and_falls_back_to_local_main(self):
        sha = "c" * 40
        base = "e" * 40
        ctx = Mock()
        ctx.run.side_effect = [
            SimpleNamespace(ok=True, stdout=f"{sha}\n"),
            SimpleNamespace(ok=True, stdout=" M comp/anomalydetection/observer/impl/observer.go\n"),
            SimpleNamespace(ok=False, stdout=""),
            SimpleNamespace(ok=True, stdout=f"{base}\n"),
            SimpleNamespace(ok=True),
        ]
        with (
            patch("tasks.anomalydetection.schema_codegen"),
            patch.dict("os.environ", {"CI_COMMIT_SHA": ""}, clear=False),
        ):
            _build_testbench(ctx)
        build_cmd = shlex.split(ctx.run.call_args_list[-1].args[0])
        self.assertEqual(
            build_cmd[build_cmd.index("-ldflags") + 1],
            (
                f"-X github.com/DataDog/datadog-agent/pkg/version.FullCommit={sha}-dirty "
                f"-X github.com/DataDog/datadog-agent/internal/anomalydetection/testbench/bench.MainBaseCommit={base}"
            ),
        )

    def test_build_testbench_prefers_ci_commit_sha_and_omits_unavailable_main_base(self):
        sha = "b" * 40
        ctx = Mock()
        ctx.run.side_effect = [
            SimpleNamespace(ok=False, stdout=""),
            SimpleNamespace(ok=False, stdout=""),
            SimpleNamespace(ok=True),
        ]
        with (
            patch("tasks.anomalydetection.schema_codegen"),
            patch.dict("os.environ", {"CI_COMMIT_SHA": sha}, clear=False),
        ):
            _build_testbench(ctx)
        self.assertEqual(ctx.run.call_count, 3)
        build_cmd = shlex.split(ctx.run.call_args_list[-1].args[0])
        self.assertEqual(
            build_cmd[build_cmd.index("-ldflags") + 1],
            f"-X github.com/DataDog/datadog-agent/pkg/version.FullCommit={sha}",
        )

    def test_scoped_flag_sets_executor_config(self):
        submitted = self.submit(
            env="staging",
            workflow_test_drive="aad-scoped-test",
            limit=1,
            scoped=True,
            scoped_host_and_workload=False,
            scoped_host_max_severity="medium",
        )
        executor_config = submitted["config"]["executor_config"]
        self.assertTrue(executor_config["scoped"])
        self.assertFalse(executor_config["scoped_host_and_workload"])
        self.assertEqual(executor_config["scoped_host_max_severity"], "medium")
        self.assertEqual(
            submitted["config"]["notification_labels"]["Scoring"],
            "scoped-high-severity-onset-recovery-v1",
        )

    def test_default_run_sets_global_scoring_notification_label(self):
        submitted = self.submit(env="staging", workflow_test_drive="aad-global-test", limit=1)
        self.assertEqual(
            submitted["config"]["notification_labels"]["Scoring"],
            "high-severity-onset-recovery-v3",
        )

    def test_invalid_scoped_host_max_severity_fails_before_build(self):
        with self.assertRaisesRegex(Exit, "--scoped-host-max-severity"):
            eval_ddeval.body(None, scoped=True, scoped_host_max_severity="critical")


if __name__ == "__main__":
    unittest.main()
