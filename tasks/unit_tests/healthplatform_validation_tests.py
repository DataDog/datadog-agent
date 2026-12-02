import contextlib
import copy
import io
import json
import subprocess
import tempfile
import unittest
from pathlib import Path
from unittest.mock import patch

from invoke import Context
from invoke.exceptions import Exit
from invoke.parser import Parser

from tasks import healthplatform, ns
from tasks.libs.healthplatform import validation


class TestHealthplatformValidation(unittest.TestCase):
    REVISION = "a" * 40
    ISSUE = "docker_socket_permission"
    PACKAGE = "github.com/DataDog/datadog-agent/test/new-e2e/tests/agent-health"
    SUITE = "TestDockerPermissionSuite"
    TEST = "TestDockerPermissionIssueLifecycle"

    def setUp(self):
        self.root = Path(self.enterContext(tempfile.TemporaryDirectory(prefix="healthplatform-validation-"))).resolve()
        (self.root / "test/new-e2e/tests/agent-health").mkdir(parents=True)
        self.plan_count = 0
        self.identity = {
            "name": "Docker Socket Permission",
            "type": self.ISSUE,
            "id_prefix": "docker-socket-permissions",
        }
        self.classification = {
            "schema_version": 1,
            "revision": {"commit": self.REVISION, "dirty": False},
            "status": "matched",
            "candidates": [
                {
                    "identity": copy.deepcopy(self.identity),
                    "mechanism": "health_check",
                    "triggers": ["scheduler"],
                    "transports": ["direct"],
                    "paths": [],
                    "evidence": [],
                }
            ],
        }
        self.contract = {
            "schema_version": 1,
            "issue": copy.deepcopy(self.identity),
            "expected": {
                "severity": "WARNING",
                "category": "permissions",
                "source": "agent",
                "location": "logs-agent",
                "resource_type": "host",
                "extra": {"socket_path": "/var/run/docker.sock"},
                "remediation": True,
            },
            "trigger": "Restrict the Docker socket to deny Agent access",
            "remediation": "Restore socket permissions",
            "negative_control": "An accessible socket produces no permission issue",
            "cadence": "Await the scheduled detector and forwarder",
            "config_prerequisites": ["health_platform.enabled: true"],
        }

    def prepare(self, **overrides):
        self.plan_count += 1
        options = {
            "issue": self.ISSUE,
            "classification": self.classification,
            "contract": self.contract,
            "revision": self.REVISION,
            "pipeline_id": "12345",
            "target": "aws-host",
            "account": "aws/agent-sandbox",
            "cleanup": "destroy",
            "output_dir": str(self.root / f"output-{self.plan_count}"),
        }
        options.update(overrides)
        return validation.prepare_validation(self.root, **options)

    def event(self, action, *, output=None, test=None, package=None):
        event = {"Action": action, "Package": package or self.PACKAGE}
        if test is not None:
            event["Test"] = test
        if output is not None:
            event["Output"] = output
        return event

    def marker(self, evidence, *, test=None, package=None):
        return self.event(
            "output",
            test=test or f"{self.SUITE}/{self.TEST}",
            package=package,
            output="    validation_test.go:42: HEALTHPLATFORM_E2E " + json.dumps(evidence) + "\n",
        )

    def lifecycle(self, plan):
        active = {
            "collected_at": "2026-12-02T10:00:02Z",
            "first_seen": "2026-12-02T10:00:01Z",
            "map_key": "docker-socket-permissions:host-1",
            "id": "docker-socket-permissions:host-1",
            "name": "Docker Socket Permission",
            "type": self.ISSUE,
            "severity": "WARNING",
            "category": "permissions",
            "source": "agent",
            "location": "logs-agent",
            "resource_id": "host-1",
            "resource_type": "host",
            "extra": {"socket_path": "/var/run/docker.sock"},
            "remediation": {"summary": "Restore socket access", "steps": ["Restore permissions"]},
            "state": "ACTIVE",
        }
        resolved = {
            "collected_at": "2026-12-02T10:00:04Z",
            "first_seen": "2026-12-02T10:00:01Z",
            "map_key": "docker-socket-permissions:host-1",
            "id": "docker-socket-permissions:host-1",
            "name": "Docker Socket Permission",
            "type": self.ISSUE,
            "category": "permissions",
            "resource_id": "host-1",
            "resource_type": "host",
            "state": "RESOLVED",
        }
        return {
            "schema_version": 1,
            "run_id": plan["run_id"],
            "event": "lifecycle",
            "installed": {
                "revision": self.REVISION,
                "version": "7.99.0-devel+" + self.REVISION[:12],
                "resource_id": "host-1",
                "resource_type": "host",
                "artifact": {"kind": "pipeline", "value": "12345"},
            },
            "trigger_at": "2026-12-02T10:00:00Z",
            "remediation_at": "2026-12-02T10:00:03Z",
            "active": active,
            "resolved": resolved,
            "negative_control": {
                "passed": True,
                "started_at": "2026-12-02T09:59:00Z",
                "finished_at": "2026-12-02T09:59:30Z",
                "payload_count": 0,
                "intake_request_count": 2,
                "readiness": {
                    "passed": True,
                    "observed_at": "2026-12-02T09:59:01Z",
                    "details": "Agent status confirms health platform enabled and ready",
                },
                "detector": {
                    "passed": True,
                    "observed_at": "2026-12-02T09:59:10Z",
                    "details": "Docker detector execution count increased with an accessible socket",
                },
            },
            "intake_errors": [],
            "flushed_after_remediation": False,
        }

    def cleanup(self, plan, status="destroyed"):
        return {
            "schema_version": 1,
            "run_id": plan["run_id"],
            "event": "cleanup",
            "status": status,
            "details": "Fixture resources destroyed" if status == "destroyed" else "Fixture cleanup failed",
        }

    def run_fake(self, plan, events, *, returncode=0):
        def fake_runner(argv, **kwargs):
            self.assertIn("new-e2e-tests.run", argv)
            path = Path(plan["outputs"]["test_results"])
            path.parent.mkdir(parents=True, exist_ok=True)
            path.write_text("".join(json.dumps(event) + "\n" for event in events), encoding="utf-8")
            return subprocess.CompletedProcess(argv, returncode, stdout="", stderr="")

        with (
            patch("tasks.libs.healthplatform.validation._pipeline_revision", return_value=self.REVISION),
            patch("tasks.libs.healthplatform.validation.subprocess.run", side_effect=fake_runner) as runner,
        ):
            report = validation.execute_validation(plan)
        runner.assert_called_once()
        self.assertEqual(runner.call_args.kwargs["cwd"], str(self.root))
        environment = runner.call_args.kwargs["env"]
        self.assertEqual(environment["HEALTHPLATFORM_VALIDATION_RUN_ID"], plan["run_id"])
        self.assertEqual(environment["E2E_ENVIRONMENTS"], "aws/agent-sandbox")
        self.assertEqual(environment["E2E_COMMIT_SHA"], self.REVISION)
        self.assertEqual(json.loads(Path(plan["outputs"]["report"]).read_text(encoding="utf-8")), report)
        return report

    def successful_events(self, plan, *, lifecycle=None, cleanup=None):
        return [
            self.event("run", test=f"{self.SUITE}/{self.TEST}"),
            self.marker(lifecycle if lifecycle is not None else self.lifecycle(plan)),
            self.event("pass", test=f"{self.SUITE}/{self.TEST}"),
            self.marker(cleanup if cleanup is not None else self.cleanup(plan), test=self.SUITE),
            self.event("pass", test=self.SUITE),
            self.event("pass"),
        ]

    def test_matching_artifact_and_fresh_lifecycle_pass_with_persisted_evidence(self):
        plan = self.prepare()
        self.assertEqual(plan["unresolved"], [])
        self.assertEqual(plan["test"]["selector"], f"^{self.SUITE}$/^{self.TEST}$")
        self.assertIn("--pipeline-id=12345", plan["command"])
        self.assertIn("--max-retries=0", plan["command"])
        report = self.run_fake(plan, self.successful_events(plan))
        self.assertEqual(report["status"], "PASS", report)
        self.assertEqual(report["installed"]["revision"], self.REVISION)
        self.assertEqual(report["classification_revision"]["commit"], self.REVISION)
        self.assertTrue(Path(plan["outputs"]["plan"]).is_file())
        self.assertTrue(Path(plan["outputs"]["runner_log"]).is_file())

    def test_generated_command_parses_with_actual_new_e2e_task_arguments(self):
        plan = self.prepare()
        parsed = Parser(contexts=ns.to_contexts()).parse_argv(plan["command"][2:])
        self.assertEqual(len(parsed), 1)
        self.assertEqual(parsed[0].name, "new-e2e-tests.run")
        arguments = parsed[0].as_kwargs
        self.assertEqual(arguments["targets"], ["./tests/agent-health"])
        self.assertEqual(arguments["run"], [f"^{self.SUITE}$/^{self.TEST}$"])
        self.assertEqual(arguments["pipeline_id"], "12345")
        self.assertEqual(arguments["result_json"], plan["outputs"]["test_results"])
        self.assertEqual(arguments["max_retries"], 0)
        self.assertFalse(arguments["cache"])
        self.assertFalse(arguments["test_washer"])
        self.assertFalse(arguments["recursive"])

    def test_real_test2json_output_fragments_preserve_lifecycle_evidence(self):
        plan = self.prepare()
        plan["run_id"] = "0123456789abcdef0123456789abcdef"
        fixture = Path(__file__).parent / "testdata/healthplatform/test2json.jsonl"
        events = [json.loads(line) for line in fixture.read_text(encoding="utf-8").splitlines()]
        fragments = [event["Output"] for event in events if event.get("Action") == "output"]
        self.assertTrue(any(len(fragment) == 1024 and not fragment.endswith("\n") for fragment in fragments))
        report = self.run_fake(plan, events)
        self.assertEqual(report["status"], "PASS", report)

    def test_interleaved_output_streams_are_assembled_independently(self):
        plan = self.prepare()
        events = self.successful_events(plan)
        lifecycle_output = events[1]["Output"]
        events[1:2] = [
            self.event("output", output=lifecycle_output[:40], test=f"{self.SUITE}/{self.TEST}"),
            self.event("output", output="Waiting for ", test=self.SUITE),
            self.event("output", output=lifecycle_output[40:1024], test=f"{self.SUITE}/{self.TEST}"),
            self.event("output", output="lifecycle completion\n", test=self.SUITE),
            self.event(
                "output",
                output="HEALTHPLATFORM_E2E {unrelated and malformed}\n",
                test=f"{self.SUITE}/{self.TEST}",
                package=self.PACKAGE + "-other",
            ),
            self.event("output", output=lifecycle_output[1024:], test=f"{self.SUITE}/{self.TEST}"),
        ]
        report = self.run_fake(plan, events)
        self.assertEqual(report["status"], "PASS", report)

    def test_unclosed_fragmented_marker_cannot_be_ignored_after_valid_evidence(self):
        plan = self.prepare()
        events = self.successful_events(plan)
        events[4:4] = [
            self.event("output", output="HEALTHPLATFORM_", test=self.SUITE),
            self.event("output", output='E2E {"schema_version": 1', test=self.SUITE),
        ]
        report = self.run_fake(plan, events)
        self.assertEqual(report["status"], "INCONCLUSIVE", report)

    def test_wrong_installed_revision_or_artifact_fails(self):
        for field, value in (("revision", "b" * 40), ("artifact", {"kind": "pipeline", "value": "99999"})):
            with self.subTest(field=field):
                plan = self.prepare()
                lifecycle = self.lifecycle(plan)
                lifecycle["installed"][field] = value
                report = self.run_fake(plan, self.successful_events(plan, lifecycle=lifecycle))
                self.assertEqual(report["status"], "FAIL", report)

    def test_pipeline_revision_mismatch_blocks_runner(self):
        plan = self.prepare()
        with (
            patch("tasks.libs.healthplatform.validation._pipeline_revision", return_value="b" * 40),
            patch("tasks.libs.healthplatform.validation.subprocess.run") as runner,
        ):
            report = validation.execute_validation(plan)
        runner.assert_not_called()
        self.assertEqual(report["status"], "SETUP_FAILURE")
        self.assertIn("revision", " ".join(report["reasons"]))

    def test_local_package_changed_since_preparation_blocks_runner(self):
        packages = self.root / "packages"
        packages.mkdir()
        package = packages / "agent.deb"
        package.write_bytes(b"candidate package")
        plan = self.prepare(pipeline_id="", local_package=str(packages))
        self.assertEqual(plan["unresolved"], [])
        package.write_bytes(b"replacement package")
        with patch("tasks.libs.healthplatform.validation.subprocess.run") as runner:
            report = validation.execute_validation(plan)
        runner.assert_not_called()
        self.assertEqual(report["status"], "SETUP_FAILURE")
        self.assertIn("changed", " ".join(report["reasons"]))

    def test_local_package_passes_verified_file_path_to_runner(self):
        packages = self.root / "packages"
        packages.mkdir()
        package = packages / "agent.deb"
        package.write_bytes(b"candidate package")
        plan = self.prepare(pipeline_id="", local_package=str(packages))
        self.assertEqual(plan["unresolved"], [])
        parsed = Parser(contexts=ns.to_contexts()).parse_argv(plan["command"][2:])
        self.assertEqual(parsed[0].as_kwargs["local_package"], str(package))
        lifecycle = self.lifecycle(plan)
        lifecycle["installed"]["artifact"] = copy.deepcopy(plan["artifact"])
        report = self.run_fake(plan, self.successful_events(plan, lifecycle=lifecycle))
        self.assertEqual(report["status"], "PASS", report)
        self.assertEqual(report["installed"]["artifact"]["value"], str(packages))
        self.assertEqual(report["installed"]["artifact"]["file"], "agent.deb")
        self.assertTrue(report["installed"]["artifact"]["sha256"])

    def test_zero_or_skipped_tests_never_pass(self):
        for selected_action in (None, "skip"):
            with self.subTest(action=selected_action):
                plan = self.prepare()
                events = [self.event("pass")]
                if selected_action:
                    events.insert(0, self.event(selected_action, test=f"{self.SUITE}/{self.TEST}"))
                report = self.run_fake(plan, events)
                self.assertEqual(report["status"], "INCONCLUSIVE", report)

    def test_other_test_or_package_cannot_satisfy_selection(self):
        for field, value in (("Test", "TestOther/TestLifecycle"), ("Package", self.PACKAGE + "-other")):
            with self.subTest(field=field):
                plan = self.prepare()
                events = self.successful_events(plan)
                for event in events:
                    if field in event:
                        event[field] = value
                report = self.run_fake(plan, events)
                self.assertEqual(report["status"], "INCONCLUSIVE", report)

    def test_setup_failure_before_selected_test_is_not_a_product_failure(self):
        plan = self.prepare()
        events = [self.event("output", output="Pulumi provisioning failed\n"), self.event("fail")]
        report = self.run_fake(plan, events, returncode=1)
        self.assertEqual(report["status"], "SETUP_FAILURE", report)

    def test_explicit_setup_failure_in_running_test_is_setup_failure(self):
        plan = self.prepare()
        events = [
            self.event("run", test=f"{self.SUITE}/{self.TEST}"),
            self.marker({"schema_version": 1, "run_id": plan["run_id"], "event": "setup_failure"}),
            self.event("fail", test=f"{self.SUITE}/{self.TEST}"),
        ]
        report = self.run_fake(plan, events, returncode=1)
        self.assertEqual(report["status"], "SETUP_FAILURE", report)

    def test_failed_selected_test_is_a_failure(self):
        plan = self.prepare()
        events = [
            self.event("run", test=f"{self.SUITE}/{self.TEST}"),
            self.event("fail", test=f"{self.SUITE}/{self.TEST}"),
            self.event("fail"),
        ]
        report = self.run_fake(plan, events, returncode=1)
        self.assertEqual(report["status"], "FAIL", report)

    def test_missing_detection_or_resolution_is_inconclusive(self):
        for missing in ("active", "resolved"):
            with self.subTest(missing=missing):
                plan = self.prepare()
                lifecycle = self.lifecycle(plan)
                del lifecycle[missing]
                report = self.run_fake(plan, self.successful_events(plan, lifecycle=lifecycle))
                self.assertEqual(report["status"], "INCONCLUSIVE", report)

    def test_ordinary_go_pass_without_evidence_is_inconclusive(self):
        plan = self.prepare()
        events = [event for event in self.successful_events(plan) if event["Action"] != "output"]
        report = self.run_fake(plan, events)
        self.assertEqual(report["status"], "INCONCLUSIVE", report)

    def test_missing_cleanup_or_package_completion_prevents_pass(self):
        for missing in ("cleanup", "package_completion"):
            with self.subTest(missing=missing):
                plan = self.prepare()
                events = self.successful_events(plan)
                if missing == "cleanup":
                    del events[3]
                else:
                    del events[-1]
                report = self.run_fake(plan, events)
                self.assertEqual(report["status"], "INCONCLUSIVE", report)

    def test_malformed_evidence_marker_is_inconclusive(self):
        plan = self.prepare()
        events = self.successful_events(plan)
        events[1]["Output"] = "HEALTHPLATFORM_E2E {broken json\n"
        report = self.run_fake(plan, events)
        self.assertEqual(report["status"], "INCONCLUSIVE", report)

    def test_cleanup_failure_prevents_pass(self):
        plan = self.prepare()
        report = self.run_fake(plan, self.successful_events(plan, cleanup=self.cleanup(plan, "failed")))
        self.assertEqual(report["status"], "SETUP_FAILURE", report)

    def test_cleanup_must_confirm_requested_policy(self):
        plan = self.prepare()
        report = self.run_fake(plan, self.successful_events(plan, cleanup=self.cleanup(plan, "retained")))
        self.assertEqual(report["status"], "INCONCLUSIVE", report)

    def test_retain_policy_passes_only_with_retained_cleanup_evidence(self):
        plan = self.prepare(cleanup="retain")
        self.assertIn("--keep-stack", plan["command"])
        report = self.run_fake(plan, self.successful_events(plan, cleanup=self.cleanup(plan, "retained")))
        self.assertEqual(report["status"], "PASS", report)

    def test_stale_payloads_are_rejected(self):
        for state, timestamp in (("active", "2026-12-02T09:59:59Z"), ("resolved", "2026-12-02T10:00:02Z")):
            with self.subTest(state=state):
                plan = self.prepare()
                lifecycle = self.lifecycle(plan)
                lifecycle[state]["collected_at"] = timestamp
                report = self.run_fake(plan, self.successful_events(plan, lifecycle=lifecycle))
                self.assertEqual(report["status"], "FAIL", report)

    def test_issue_instance_predating_fault_is_rejected_despite_fresh_payloads(self):
        plan = self.prepare()
        lifecycle = self.lifecycle(plan)
        for state in ("active", "resolved"):
            lifecycle[state]["first_seen"] = "2026-12-02T09:59:59Z"
        report = self.run_fake(plan, self.successful_events(plan, lifecycle=lifecycle))
        self.assertEqual(report["status"], "FAIL", report)

    def test_second_precision_first_seen_can_match_fractional_trigger(self):
        plan = self.prepare()
        lifecycle = self.lifecycle(plan)
        lifecycle["trigger_at"] = "2026-12-02T10:00:00.750Z"
        for state in ("active", "resolved"):
            lifecycle[state]["first_seen"] = "2026-12-02T10:00:00Z"
        report = self.run_fake(plan, self.successful_events(plan, lifecycle=lifecycle))
        self.assertEqual(report["status"], "PASS", report)

    def test_resolution_must_match_detected_instance_and_resource(self):
        changes = (
            {"id": "docker-socket-permissions:host-2", "map_key": "docker-socket-permissions:host-2"},
            {"first_seen": "2026-12-02T10:00:02Z"},
            {"resource_id": "host-2"},
            {"resource_type": "cluster"},
            {"map_key": "unrelated-key"},
            {"name": "Other Issue"},
            {"type": "docker_socket_unavailable"},
            {"category": "other"},
            {"state": "ACTIVE"},
        )
        for change in changes:
            with self.subTest(change=change):
                plan = self.prepare()
                lifecycle = self.lifecycle(plan)
                lifecycle["resolved"].update(change)
                report = self.run_fake(plan, self.successful_events(plan, lifecycle=lifecycle))
                self.assertEqual(report["status"], "FAIL", report)

    def test_observable_issue_must_match_behavior_contract(self):
        changes = (
            {"name": "Other Issue"},
            {"type": "docker_socket_unavailable"},
            {"id": "docker-socket-permissions-other:host-1", "map_key": "docker-socket-permissions-other:host-1"},
            {"severity": "INFO"},
            {"category": "other"},
            {"source": "cluster-agent"},
            {"location": "other"},
            {"resource_type": "cluster"},
            {"extra": {}},
            {"remediation": {"summary": "", "steps": []}},
        )
        for change in changes:
            with self.subTest(change=change):
                plan = self.prepare()
                lifecycle = self.lifecycle(plan)
                lifecycle["active"].update(change)
                report = self.run_fake(plan, self.successful_events(plan, lifecycle=lifecycle))
                self.assertEqual(report["status"], "FAIL", report)

    def test_active_payload_requires_fields_omitted_from_resolution_tombstone(self):
        for field in ("severity", "source", "location", "extra", "remediation"):
            with self.subTest(field=field):
                plan = self.prepare()
                lifecycle = self.lifecycle(plan)
                self.assertNotIn(field, lifecycle["resolved"])
                del lifecycle["active"][field]
                report = self.run_fake(plan, self.successful_events(plan, lifecycle=lifecycle))
                self.assertEqual(report["status"], "FAIL", report)
                self.assertIn("ACTIVE", report["reasons"][0])

    def test_negative_control_allows_zero_payloads_with_independent_observation(self):
        for count in (0, 1):
            with self.subTest(payload_count=count):
                plan = self.prepare()
                lifecycle = self.lifecycle(plan)
                lifecycle["negative_control"]["payload_count"] = count
                report = self.run_fake(plan, self.successful_events(plan, lifecycle=lifecycle))
                self.assertEqual(report["status"], "PASS", report)

    def test_negative_control_requires_successful_intake_observation(self):
        changes = (
            {"passed": False},
            {"payload_count": -1},
            {"payload_count": True},
            {"payload_count": "0"},
            {"payload_count": None},
            {"intake_request_count": 0},
            {"intake_request_count": -1},
            {"intake_request_count": True},
            {"intake_request_count": "1"},
            {"intake_request_count": None},
            {"finished_at": "2026-12-02T09:59:00Z"},
        )
        for change in changes:
            with self.subTest(change=change):
                plan = self.prepare()
                lifecycle = self.lifecycle(plan)
                lifecycle["negative_control"].update(change)
                report = self.run_fake(plan, self.successful_events(plan, lifecycle=lifecycle))
                self.assertEqual(report["status"], "FAIL", report)
                self.assertIn("Negative control", report["reasons"][0])

    def test_negative_control_requires_fresh_readiness_and_detector_evidence(self):
        changes = (
            {"passed": False},
            {"passed": None},
            {"details": ""},
            {"observed_at": "2026-12-02T09:58:59Z"},
            {"observed_at": "2026-12-02T09:59:31Z"},
            {"observed_at": None},
        )
        for field in ("readiness", "detector"):
            for change in (*changes, None):
                for count in (0, 1):
                    with self.subTest(field=field, change=change, payload_count=count):
                        plan = self.prepare()
                        lifecycle = self.lifecycle(plan)
                        negative = lifecycle["negative_control"]
                        negative["payload_count"] = count
                        if change is None:
                            del negative[field]
                        else:
                            negative[field].update(change)
                        report = self.run_fake(plan, self.successful_events(plan, lifecycle=lifecycle))
                        self.assertEqual(report["status"], "FAIL", report)

    def test_aws_docker_digest_is_not_runnable_before_provisioning(self):
        plan = self.prepare(
            pipeline_id="",
            agent_image="123456789012.dkr.ecr.us-east-1.amazonaws.com/agent@sha256:" + "a" * 64,
            target="aws-docker",
            suite="TestCustomDockerSuite",
        )
        self.assertEqual(len(plan["unresolved"]), 1, plan["unresolved"])
        self.assertIn("aws-docker", plan["unresolved"][0])
        self.assertIn("digest", plan["unresolved"][0])
        with patch("tasks.libs.healthplatform.validation.subprocess.run") as runner:
            with self.assertRaisesRegex(validation.ValidationError, "not runnable"):
                validation.execute_validation(plan)
        runner.assert_not_called()
        self.assertFalse(Path(plan["outputs"]["directory"]).exists())

    def test_aws_docker_pipeline_and_aws_kind_digest_remain_runnable(self):
        for options in (
            {"target": "aws-docker", "suite": "TestCustomDockerSuite"},
            {
                "target": "aws-kind",
                "suite": "TestCustomKindSuite",
                "pipeline_id": "",
                "agent_image": "123456789012.dkr.ecr.us-east-1.amazonaws.com/agent@sha256:" + "a" * 64,
            },
        ):
            with self.subTest(options=options):
                self.assertEqual(self.prepare(**options)["unresolved"], [])

    def test_intake_errors_flush_or_unobserved_negative_control_fail(self):
        changes = (
            {"intake_errors": ["HTTP 503"]},
            {"flushed_after_remediation": True},
            {"negative_control": {"passed": True, "payload_count": 0}},
        )
        for change in changes:
            with self.subTest(change=change):
                plan = self.prepare()
                lifecycle = self.lifecycle(plan)
                lifecycle.update(change)
                report = self.run_fake(plan, self.successful_events(plan, lifecycle=lifecycle))
                self.assertEqual(report["status"], "FAIL", report)

    def test_evidence_from_previous_invocation_is_rejected(self):
        plan = self.prepare()
        lifecycle = self.lifecycle(plan)
        lifecycle["run_id"] = "previous-run"
        report = self.run_fake(plan, self.successful_events(plan, lifecycle=lifecycle))
        self.assertEqual(report["status"], "INCONCLUSIVE", report)

    def test_existing_output_directory_cannot_reuse_stale_results(self):
        plan = self.prepare()
        path = Path(plan["outputs"]["test_results"])
        path.parent.mkdir(parents=True)
        path.write_text("stale previous output", encoding="utf-8")
        with patch("tasks.libs.healthplatform.validation.subprocess.run") as runner:
            with self.assertRaisesRegex(validation.ValidationError, "previous run evidence"):
                validation.execute_validation(plan)
        runner.assert_not_called()

    def test_missing_prerequisites_block_runner_before_any_provisioning(self):
        for field in ("contract", "revision", "pipeline_id", "account", "cleanup"):
            with self.subTest(field=field):
                plan = self.prepare(**{field: ""})
                self.assertTrue(plan["unresolved"])
                with patch("tasks.libs.healthplatform.validation.subprocess.run") as runner:
                    with self.assertRaisesRegex(validation.ValidationError, "Unresolved prerequisites"):
                        validation.execute_validation(plan)
                runner.assert_not_called()
                self.assertFalse(Path(plan["outputs"]["directory"]).exists())

    def test_classification_contract_and_candidate_disagreements_block_execution(self):
        for mismatch in ("revision", "identity", "ambiguous"):
            with self.subTest(mismatch=mismatch):
                classification = copy.deepcopy(self.classification)
                contract = copy.deepcopy(self.contract)
                if mismatch == "revision":
                    classification["revision"]["commit"] = "b" * 40
                elif mismatch == "identity":
                    contract["issue"]["type"] = "docker_socket_unavailable"
                else:
                    classification["status"] = "ambiguous"
                    classification["candidates"].append(copy.deepcopy(classification["candidates"][0]))
                plan = self.prepare(classification=classification, contract=contract)
                self.assertTrue(plan["unresolved"])
                with patch("tasks.libs.healthplatform.validation.subprocess.run") as runner:
                    with self.assertRaises(validation.ValidationError):
                        validation.execute_validation(plan)
                runner.assert_not_called()

    def test_json_documents_are_accepted_and_invalid_inputs_rejected(self):
        paths = {}
        for key, document in (("classification", self.classification), ("contract", self.contract)):
            path = self.root / f"{key}.json"
            path.write_text(json.dumps(document), encoding="utf-8")
            paths[key] = str(path)
        self.assertEqual(self.prepare(**paths)["unresolved"], [])
        for content in ("{not-json", "[]"):
            Path(paths["contract"]).write_text(content, encoding="utf-8")
            with self.assertRaises(validation.ValidationError):
                self.prepare(**paths)

    def test_explicit_empty_classification_never_falls_back_to_repository_discovery(self):
        path = self.root / "empty-classification.json"
        path.write_text("{}", encoding="utf-8")
        for classification in ({}, str(path)):
            with self.subTest(classification=classification):
                with patch(
                    "tasks.libs.healthplatform.validation.classify_repository", return_value=self.classification
                ) as discover:
                    with self.assertRaises(validation.ValidationError):
                        self.prepare(classification=classification)
                discover.assert_not_called()

    def test_prepare_only_wrapper_prints_plan_without_provisioning_or_writing(self):
        output = io.StringIO()
        with (
            patch("tasks.healthplatform.Path.cwd", return_value=self.root),
            patch("tasks.libs.healthplatform.validation.classify_repository", return_value=self.classification),
            patch("tasks.healthplatform.execute_validation") as execute,
            patch("tasks.libs.healthplatform.validation.subprocess.run") as runner,
            contextlib.redirect_stdout(output),
        ):
            healthplatform.validate_e2e.body(Context(), issue=self.ISSUE, prepare_only=True)
        execute.assert_not_called()
        runner.assert_not_called()
        plan = json.loads(output.getvalue())
        self.assertEqual(plan["test"]["selector"], f"^{self.SUITE}$/^{self.TEST}$")
        self.assertTrue(plan["unresolved"])
        self.assertFalse(Path(plan["outputs"]["directory"]).exists())

    def test_wrapper_does_not_exit_successfully_for_nonpassing_reports(self):
        for status in ("FAIL", "SETUP_FAILURE", "INCONCLUSIVE"):
            with self.subTest(status=status):
                plan = self.prepare()
                output = io.StringIO()
                with (
                    patch("tasks.healthplatform.prepare_validation", return_value=plan),
                    patch("tasks.healthplatform.execute_validation", return_value={"status": status}),
                    contextlib.redirect_stdout(output),
                    self.assertRaises(Exit) as error,
                ):
                    healthplatform.validate_e2e.body(Context(), issue=self.ISSUE)
                self.assertEqual(error.exception.code, 1)
                self.assertEqual(json.loads(output.getvalue())["status"], status)

    def test_wrapper_rejects_missing_issue(self):
        with patch("tasks.healthplatform.prepare_validation") as prepare:
            with self.assertRaises(Exit) as error:
                healthplatform.validate_e2e.body(Context())
        self.assertEqual(error.exception.code, 2)
        prepare.assert_not_called()
