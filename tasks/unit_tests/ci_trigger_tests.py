import json
import subprocess
import sys
import threading
import unittest
from http.server import BaseHTTPRequestHandler, HTTPServer
from pathlib import Path
from unittest import mock

# The library lives in the dda extension path, which is not importable from invoke tasks by default.
sys.path.insert(0, str(Path(__file__).resolve().parents[2] / ".dda" / "extend" / "pythonpath"))

from ci_trigger.ddci import DdciClient, DdciRequest, ManualJob, ManualJobList  # noqa: E402
from ci_trigger.gitlab import GitlabClient, JobStarter  # noqa: E402
from ci_trigger.gitlab_config import (  # noqa: E402
    GitlabConfig,
    GitlabConfigError,
    base_job_name,
    file_lister,
    file_reader,
)
from ci_trigger.http import CiApiError, CiAuthError, ddtool_token, urllib_transport  # noqa: E402
from ci_trigger.plan import ExitCode, Selector, build_plan, execute_plan  # noqa: E402
from ci_trigger.pr import PullRequestError, parse_pr_reference, resolve_pull_request  # noqa: E402


class FakeTransport:
    def __init__(self, responses):
        # responses: list of (status, payload) consumed in order
        self.responses = list(responses)
        self.calls = []

    def __call__(self, method, url, headers, timeout):
        self.calls.append((method, url, headers))
        status, payload = self.responses.pop(0)
        body = payload if isinstance(payload, bytes) else json.dumps(payload).encode()
        return status, body


def client_with(responses):
    transport = FakeTransport(responses)
    return DdciClient(token_provider=lambda: "tok", transport=transport), transport


def job(name, stage="e2e", native_id="1"):
    return ManualJob(engine="gitlab", native_id=native_id, name=name, stage=stage, status="manual")


REQUEST_RUNNING = DdciRequest(id="42", commit="a" * 40, status="IN_PROGRESS")
REQUEST_DONE = DdciRequest(id="42", commit="a" * 40, status="FAILED")


class TestParsePrReference(unittest.TestCase):
    def test_forms(self):
        self.assertEqual(parse_pr_reference("123"), (None, 123))
        self.assertEqual(parse_pr_reference("#123"), (None, 123))
        self.assertEqual(parse_pr_reference("DataDog/datadog-agent#5"), ("DataDog/datadog-agent", 5))
        self.assertEqual(
            parse_pr_reference("https://github.com/DataDog/datadog-agent/pull/59703/files"),
            ("DataDog/datadog-agent", 59703),
        )

    def test_invalid(self):
        with self.assertRaises(PullRequestError):
            parse_pr_reference("main")


class TestTransport(unittest.TestCase):
    def test_redirects_are_not_followed(self):
        """A redirect must not carry the bearer token to another origin.

        Stock urllib follows a 302 on GET (ddci-api listing calls), so this fails if redirects are followed.
        """
        received = []

        class Target(BaseHTTPRequestHandler):
            def do_GET(self):  # noqa: V105 - called by http.server
                received.append((self.command, self.headers.get("Authorization")))
                self.send_response(200)
                self.end_headers()

            def log_message(self, *args):  # noqa: V105 - called by http.server
                pass

        target = HTTPServer(("127.0.0.1", 0), Target)

        class Redirector(BaseHTTPRequestHandler):
            def do_GET(self):  # noqa: V105 - called by http.server
                self.send_response(302)
                self.send_header("Location", f"http://127.0.0.1:{target.server_port}/steal")
                self.end_headers()

            def log_message(self, *args):  # noqa: V105 - called by http.server
                pass

        redirector = HTTPServer(("127.0.0.1", 0), Redirector)
        for server in (target, redirector):
            threading.Thread(target=server.serve_forever, daemon=True).start()
        try:
            status, _ = urllib_transport(
                "GET", f"http://127.0.0.1:{redirector.server_port}/requests", {"Authorization": "Bearer secret"}, 10
            )
        finally:
            for server in (target, redirector):
                server.shutdown()
                server.server_close()
        self.assertEqual(status, 302)
        self.assertEqual(received, [])


class TestSubprocessTimeouts(unittest.TestCase):
    def test_ddtool_timeout_is_an_auth_error(self):
        with mock.patch("subprocess.run", side_effect=subprocess.TimeoutExpired(["ddtool"], 120)):
            with self.assertRaisesRegex(CiAuthError, "within 120s"):
                ddtool_token("gitlab", "token")

    def test_gh_timeout_is_a_pull_request_error(self):
        with mock.patch("subprocess.run", side_effect=subprocess.TimeoutExpired(["gh"], 120)):
            with self.assertRaisesRegex(PullRequestError, "within 120s"):
                resolve_pull_request("123")


class TestDdciClient(unittest.TestCase):
    def test_manual_jobs(self):
        client, transport = client_with(
            [
                (
                    200,
                    {
                        "is_partial": False,
                        "jobs": [
                            {
                                "execution_engine": "gitlab",
                                "native_id": 2306547513,
                                "name": "new-e2e-ssi-gke-init",
                                "stage": "e2e_init",
                                "allow_failure": True,
                                "status": "manual",
                                "gitlab": {"project_path": "DataDog/datadog-agent", "job_kind": "BUILD"},
                            }
                        ],
                    },
                )
            ]
        )
        result = client.get_manual_jobs("42")
        self.assertEqual(result.jobs[0].native_id, "2306547513")
        self.assertEqual(result.jobs[0].project_path, "DataDog/datadog-agent")
        self.assertFalse(result.is_partial)
        method, url, headers = transport.calls[0]
        self.assertEqual(method, "GET")
        self.assertEqual(url, "https://ddci-api.us1.ddbuild.io/internal/api/v2/requests/42/executions/manual")
        self.assertEqual(headers["Authorization"], "Bearer tok")

    def test_waits_while_the_pipeline_is_being_created(self):
        pending = {"is_partial": True, "incomplete_reason": "submission_pending", "jobs": []}
        ready = {"is_partial": False, "jobs": []}
        client, transport = client_with([(200, pending), (200, pending), (200, ready)])
        ticks = iter(range(100))
        manual = client.wait_for_manual_jobs(
            "42", timeout=60, interval=10, sleep=lambda _: None, clock=lambda: next(ticks)
        )
        self.assertFalse(manual.submission_pending)
        self.assertEqual(len(transport.calls), 3)

    def test_gives_up_waiting_for_the_pipeline(self):
        pending = {"is_partial": True, "incomplete_reason": "submission_pending", "jobs": []}
        client, transport = client_with([(200, pending)] * 3)
        now = [0.0]

        def sleep(seconds):
            now[0] += seconds

        manual = client.wait_for_manual_jobs("42", timeout=20, interval=10, sleep=sleep, clock=lambda: now[0])
        self.assertTrue(manual.submission_pending)
        self.assertEqual(len(transport.calls), 3)

    def test_play_url(self):
        client, transport = client_with([(202, b"")])
        client.play("42", job("new-e2e-process", native_id="99"))
        self.assertEqual(
            transport.calls[0][:2],
            ("POST", "https://ddci-api.us1.ddbuild.io/internal/api/v2/requests/42/executions/gitlab/99/play"),
        )

    def test_auth_errors(self):
        client, _ = client_with([(401, b""), (403, b"")])
        with self.assertRaisesRegex(CiAuthError, "ddtool auth token"):
            client.get_manual_jobs("42")
        with self.assertRaisesRegex(CiAuthError, "does not allow"):
            client.play("42", job("new-e2e-process"))

    def test_server_error(self):
        client, _ = client_with([(500, b"boom")])
        with self.assertRaises(CiApiError):
            client.get_manual_jobs("42")

    def test_find_requests_filters_and_sorts(self):
        sha = "b" * 40
        client, transport = client_with(
            [
                (
                    200,
                    {
                        "data": [
                            {"id": "1", "commit": sha, "status": "SUCCESS", "started_at": "2026-11-01T00:00:00Z"},
                            {"id": "2", "commit": sha, "status": "IN_PROGRESS", "started_at": "2026-11-02T00:00:00Z"},
                            {"id": "3", "commit": "c" * 40, "status": "SUCCESS", "started_at": "2026-11-03T00:00:00Z"},
                        ]
                    },
                )
            ]
        )
        requests = client.find_requests(organization="DataDog", repository="datadog-agent", commit=sha)
        self.assertEqual([r.id for r in requests], ["2", "1"])
        self.assertIn(f"commit={sha}", transport.calls[0][1])

    def test_find_requests_scoped_to_the_pull_request(self):
        """Two PRs can share a head commit (same branch, two base branches): only the selected PR's requests count."""
        sha = "b" * 40
        client, transport = client_with(
            [
                (
                    200,
                    {
                        "data": [
                            {
                                "id": "1",
                                "commit": sha,
                                "pull_request_number": "10",
                                "started_at": "2026-11-01T00:00:00Z",
                            },
                            {
                                "id": "2",
                                "commit": sha,
                                "pull_request_number": "11",
                                "started_at": "2026-11-02T00:00:00Z",
                            },
                        ]
                    },
                )
            ]
        )
        requests = client.find_requests(organization="DataDog", repository="datadog-agent", commit=sha, pull_request=10)
        self.assertEqual([r.id for r in requests], ["1"])
        self.assertIn("pull_request=10", transport.calls[0][1])


def gitlab_with(responses):
    transport = FakeTransport(responses)
    return GitlabClient(token_provider=lambda: "gl", transport=transport), transport


class TestGitlab(unittest.TestCase):
    def test_play_url(self):
        client, transport = gitlab_with([(200, {"id": 99, "status": "pending"})])
        client.play("DataDog/datadog-agent", "99")
        method, url, headers = transport.calls[0]
        self.assertEqual(method, "POST")
        self.assertEqual(url, "https://gitlab.ddbuild.io/api/v4/projects/DataDog%2Fdatadog-agent/jobs/99/play")
        self.assertEqual(headers["Authorization"], "Bearer gl")

    def test_errors(self):
        client, _ = gitlab_with(
            [(401, {"message": "401 Unauthorized"}), (403, b""), (400, {"message": "Unplayable Job"})]
        )
        with self.assertRaisesRegex(CiAuthError, "ddtool auth gitlab token"):
            client.play("DataDog/datadog-agent", "1")
        with self.assertRaisesRegex(CiAuthError, "does not allow"):
            client.play("DataDog/datadog-agent", "1")
        with self.assertRaisesRegex(CiApiError, "Unplayable Job"):
            client.play("DataDog/datadog-agent", "1")

    def test_starter_routes_by_engine(self):
        ddci, ddci_transport = client_with([(202, b"")])
        gitlab, gitlab_transport = gitlab_with([(200, b"{}")])
        starter = JobStarter(ddci, gitlab)
        starter.play("42", ManualJob("gitlab", "7", "j", "e2e", "manual", project_path="DataDog/datadog-agent"))
        starter.play("42", ManualJob("ddci_run", "8", "k", "e2e", "manual"))
        self.assertIn("/jobs/7/play", gitlab_transport.calls[0][1])
        self.assertIn("/executions/ddci_run/8/play", ddci_transport.calls[0][1])


class TestPlan(unittest.TestCase):
    manual = ManualJobList(
        jobs=[
            job("new-e2e-process", native_id="1"),
            job("new-e2e-process-ecs", native_id="2"),
            job("new-e2e-language-detection", native_id="3"),
            job("kmt_setup_env_sysprobe_x64", stage="kernel_matrix_testing_prepare", native_id="4"),
        ]
    )

    def test_wildcards_and_union(self):
        plan = build_plan(
            REQUEST_RUNNING,
            self.manual,
            [Selector("job", "new-e2e-process*"), Selector("job", "new-e2e-process")],
        )
        self.assertEqual([j.name for j in plan.jobs], ["new-e2e-process", "new-e2e-process-ecs"])
        self.assertEqual(plan.jobs[0].selected_by, ["--job new-e2e-process*", "--job new-e2e-process"])
        self.assertEqual(plan.unmatched, [])
        self.assertEqual(plan.exit_code(), ExitCode.OK)

    def test_match_is_case_sensitive_and_exact(self):
        plan = build_plan(REQUEST_DONE, self.manual, [Selector("job", "new-e2e-PROCESS"), Selector("job", "new-e2e")])
        self.assertEqual(plan.jobs, [])
        self.assertEqual(plan.exit_code(), ExitCode.NO_MATCH)

    def test_brackets_are_literal(self):
        manual = ManualJobList(
            jobs=[job("kmt_run: [ubuntu_22.04, only_usm]", native_id="5"), job("kmt_run: [u]", native_id="6")]
        )
        plan = build_plan(REQUEST_RUNNING, manual, [Selector("job", "kmt_run: [ubuntu_22.04, *]")])
        self.assertEqual([j.native_id for j in plan.jobs], ["5"])

    def test_unmatched_on_running_pipeline_is_pending(self):
        plan = build_plan(
            REQUEST_RUNNING, self.manual, [Selector("job", "new-e2e-process"), Selector("job", "kmt_run_*")]
        )
        self.assertEqual(plan.unmatched, ["--job kmt_run_*"])
        self.assertEqual(plan.exit_code(), ExitCode.PENDING)

    def test_partial_list_is_unavailable_even_when_all_matched(self):
        partial = ManualJobList(jobs=self.manual.jobs, is_partial=True)
        plan = build_plan(REQUEST_RUNNING, partial, [Selector("job", "new-e2e-process*")])
        self.assertEqual(plan.unmatched, [])
        self.assertEqual(plan.exit_code(), ExitCode.UNAVAILABLE)

    def test_unmatched_on_partial_list_is_unavailable(self):
        partial = ManualJobList(jobs=self.manual.jobs, is_partial=True)
        plan = build_plan(REQUEST_DONE, partial, [Selector("job", "kmt_run_*")])
        self.assertEqual(plan.exit_code(), ExitCode.UNAVAILABLE)

    def test_execute_records_failures_without_retry(self):
        client, transport = client_with([(202, b""), (409, {"title": "Conflict"})])
        plan = build_plan(REQUEST_RUNNING, self.manual, [Selector("job", "new-e2e-process*")])
        execute_plan(client, plan)
        self.assertEqual([j.state for j in plan.jobs], ["played", "failed"])
        self.assertEqual(len(transport.calls), 2)
        self.assertEqual(plan.exit_code(), ExitCode.PLAY_FAILED)

    def test_execute_stops_on_auth_error(self):
        client, transport = client_with([(401, b"")])
        plan = build_plan(REQUEST_RUNNING, self.manual, [Selector("job", "new-e2e-process*")])
        execute_plan(client, plan)
        self.assertEqual(len(transport.calls), 1)
        self.assertEqual([j.state for j in plan.jobs], ["failed", "not_attempted"])

    def test_auth_error_keeps_results_and_stops(self):
        class Starter:
            calls = 0

            def play(self, request_id, job):
                Starter.calls += 1
                if Starter.calls == 2:
                    raise CiAuthError("GitLab does not allow you to start job 2")

        plan = build_plan(REQUEST_RUNNING, self.manual, [Selector("job", "new-e2e-*")])
        execute_plan(Starter(), plan)
        self.assertEqual([j.state for j in plan.jobs], ["played", "failed", "not_attempted"])
        self.assertEqual(Starter.calls, 2)
        doc = plan.to_dict()
        self.assertEqual(doc["exit_code"], ExitCode.UNAVAILABLE)
        self.assertIn("does not allow", doc["error"])

    def test_json_document(self):
        plan = build_plan(REQUEST_RUNNING, self.manual, [Selector("job", "new-e2e-language-detection")])
        doc = plan.to_dict()
        json.dumps(doc)
        self.assertEqual(doc["exit_code"], 0)
        self.assertEqual(doc["jobs"][0]["native_id"], "3")


def load_config(files):
    return GitlabConfig.load(lambda path: files.get(path), lambda: sorted(files))


class TestGitlabConfig(unittest.TestCase):
    def test_includes_extends_and_references(self):
        config = load_config(
            {
                ".gitlab-ci.yml": "include:\n  - local: .gitlab/**.yml\n  - .gitlab/top.yml\nvariables:\n  A: '1'\n",
                ".gitlab/top.yml": ".needs_base:\n  - go_deps\n  - job: optional_job\n    optional: true\n",
                ".gitlab/test/e2e.yml": (
                    ".tmpl:\n  stage: e2e\n  variables: {X: a, Y: b}\n  needs: [nope]\n"
                    "e2e-job:\n  extends: .tmpl\n  variables: {Y: c}\n"
                    "  needs:\n    - !reference [.needs_base]\n    - build\n"
                ),
            }
        )
        self.assertEqual(config.job_names, ["e2e-job"])
        job = config.job("e2e-job")
        self.assertEqual(job["stage"], "e2e")
        self.assertEqual(job["variables"], {"X": "a", "Y": "c"})
        self.assertEqual(
            [(n.job, n.optional) for n in config.needs("e2e-job")],
            [("go_deps", False), ("optional_job", True), ("build", False)],
        )

    def test_repeated_include_last_one_wins(self):
        """GitLab: "The last time the configuration is included overrides any previous times"."""
        config = load_config(
            {
                ".gitlab-ci.yml": "include: [a.yml, b.yml, a.yml]\n",
                "a.yml": "job:\n  needs: [from_a]\n",
                "b.yml": "job:\n  needs: [from_b]\n",
            }
        )
        self.assertEqual([n.job for n in config.needs("job")], ["from_a"])

    def test_include_cycle(self):
        with self.assertRaisesRegex(GitlabConfigError, "include cycle"):
            load_config({".gitlab-ci.yml": "include: a.yml\n", "a.yml": "include: .gitlab-ci.yml\n"})

    def test_include_globs_follow_gitlab(self):
        """`dir/**/*.yml` only matches subfolders; `dir/**.yml` matches both levels (GitLab's include docs)."""
        files = {"conf/top.yml": "top:\n  script: [true]\n", "conf/sub/nested.yml": "nested:\n  script: [true]\n"}
        only_sub = load_config({".gitlab-ci.yml": "include: conf/**/*.yml\n", **files})
        self.assertEqual(only_sub.job_names, ["nested"])
        both = load_config({".gitlab-ci.yml": "include: conf/**.yml\n", **files})
        self.assertEqual(both.job_names, ["nested", "top"])

    def test_missing_include(self):
        with self.assertRaises(GitlabConfigError):
            load_config({".gitlab-ci.yml": "include: missing.yml\n"})

    def test_no_needs(self):
        config = load_config({".gitlab-ci.yml": "job:\n  script: [true]\n"})
        self.assertIsNone(config.needs("job"))

    def test_repository_configuration_resolves(self):
        """Every job of this repository's configuration resolves, so `needs` can be read for any selected job."""
        root = Path(__file__).resolve().parents[2]
        config = GitlabConfig.load(file_reader(root), file_lister(root))
        self.assertGreater(len(config.job_names), 100)
        for name in config.job_names:
            config.needs(name)
            config.job(name).get("rules")

    def test_base_job_name(self):
        self.assertEqual(
            base_job_name("kmt_run_sysprobe_tests_x64: [ubuntu_22.04, only_usm]"), "kmt_run_sysprobe_tests_x64"
        )
        self.assertEqual(base_job_name("tests_deb 2/3"), "tests_deb")
        self.assertEqual(base_job_name("new-e2e-process"), "new-e2e-process")


if __name__ == "__main__":
    unittest.main()
