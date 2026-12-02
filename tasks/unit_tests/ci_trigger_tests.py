import json
import subprocess
import sys
import tempfile
import threading
import unittest
from http.server import BaseHTTPRequestHandler, HTTPServer
from pathlib import Path
from unittest import mock

# The library lives in the dda extension path, which is not importable from invoke tasks by default.
sys.path.insert(0, str(Path(__file__).resolve().parents[2] / ".dda" / "extend" / "pythonpath"))

from ci_trigger import comment as summary_comment  # noqa: E402
from ci_trigger import pr as pr_module  # noqa: E402
from ci_trigger.changes import changed_files  # noqa: E402
from ci_trigger.ddci import (  # noqa: E402
    DdciClient,
    DdciRequest,
    ExecutedTask,  # noqa: E402
    ManualJob,
    ManualJobList,
)
from ci_trigger.gitlab import GitlabClient, JobStarter  # noqa: E402
from ci_trigger.gitlab_config import (  # noqa: E402
    GitlabConfig,
    GitlabConfigError,
    base_job_name,
    file_lister,
    file_reader,
)
from ci_trigger.http import CiApiError, CiAuthError, ddtool_token, urllib_transport  # noqa: E402
from ci_trigger.owners import JobOwners, normalize_team  # noqa: E402
from ci_trigger.plan import ExitCode, Selector, Snapshot, Trigger, glob_match  # noqa: E402
from ci_trigger.pr import PullRequestError, parse_pr_reference, resolve_pull_request  # noqa: E402
from ci_trigger.rules import (  # noqa: E402
    Context,
    Pipeline,
    RulesError,
    evaluate_expression,
    evaluate_rules,
    path_matches,
)
from ci_trigger.selection import (  # noqa: E402  # noqa: E402
    GROUPS_PATH,
    Groups,
    SelectionError,
    changed_selector,
    group_selector,
    pr_pipeline_variables,
    select_test_jobs,
    team_selector,
)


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


PIPELINE = {
    ".gitlab-ci.yml": (
        "build:\n  script: [true]\n"
        "setup_env:\n  needs: [build]\n"
        "kmt_run:\n  needs: [setup_env, build]\n  parallel:\n    matrix:\n      - TAG: [a, b]\n"
        "new-e2e-x:\n  needs: [build]\n"
        "new-e2e-y:\n  needs: [build]\n"
    ),
}


class FakeClient:
    def __init__(self, snapshots, fail_play=()):
        self.snapshots = list(snapshots)
        self.played = []
        self.fail_play = set(fail_play)

    def play(self, request_id, job):
        if job.name in self.fail_play:
            raise CiApiError("conflict")
        self.played.append(job.name)
        self.play_requests = [*getattr(self, "play_requests", []), request_id]

    def next_snapshot(self):
        return self.snapshots.pop(0) if len(self.snapshots) > 1 else self.snapshots[0]


def snapshot(manual=(), executed=(), request=REQUEST_RUNNING, partial=False):
    return Snapshot(
        request=request,
        manual=ManualJobList(jobs=[job(n, native_id=n) for n in manual], is_partial=partial),
        executed={name: ExecutedTask(name, status) for name, status in executed},
    )


def run(trigger, client, *, wait=True, rounds=10):
    trigger.snapshot = lambda request: client.next_snapshot()
    ticks = iter(range(rounds + 1))
    trigger.run(
        lambda previous: REQUEST_RUNNING,
        wait=wait,
        timeout=rounds,
        interval=1,
        sleep=lambda _: None,
        clock=lambda: next(ticks, rounds),
    )


class TestTrigger(unittest.TestCase):
    config = load_config(PIPELINE)

    def test_plays_manual_dependency_then_target(self):
        client = FakeClient(
            [
                snapshot(manual=["setup_env"], executed=[("build", "SUCCESS")]),
                snapshot(executed=[("build", "SUCCESS")]),  # setup_env started, not reported yet
                snapshot(executed=[("build", "SUCCESS"), ("setup_env", "RUNNING")]),
                snapshot(
                    manual=["kmt_run: [a]", "kmt_run: [b]"], executed=[("build", "SUCCESS"), ("setup_env", "SUCCESS")]
                ),
            ]
        )
        trigger = Trigger(client, self.config, [Selector("job", "kmt_run")])
        run(trigger, client)
        self.assertEqual(client.played, ["setup_env", "kmt_run: [a]", "kmt_run: [b]"])
        self.assertEqual(trigger.targets[0].state, "started")
        self.assertEqual([j.role for j in trigger.started], ["dependency", "selected", "selected"])
        self.assertEqual(trigger.exit_code(), ExitCode.OK)

    def test_shared_dependency_is_started_once(self):
        client = FakeClient(
            [
                snapshot(manual=["setup_env"], executed=[("build", "SUCCESS")]),
            ]
        )
        config = load_config(
            {
                ".gitlab-ci.yml": (
                    "build:\n  script: [true]\n"
                    "setup_env:\n  needs: [build]\n"
                    "test_a:\n  needs: [setup_env]\n"
                    "test_b:\n  needs: [setup_env]\n"
                )
            }
        )
        trigger = Trigger(client, config, [Selector("job", "test_*")])
        run(trigger, client, wait=False)
        self.assertEqual(client.played, ["setup_env"])
        self.assertEqual([j.name for j in trigger.started], ["setup_env"])

    def test_matrix_instances_ready_at_different_polls(self):
        client = FakeClient(
            [
                snapshot(manual=["kmt_run: [a]"], executed=[("build", "SUCCESS"), ("setup_env", "SUCCESS")]),
                snapshot(executed=[("build", "SUCCESS"), ("setup_env", "SUCCESS"), ("kmt_run: [a]", "RUNNING")]),
                snapshot(
                    manual=["kmt_run: [b]"],
                    executed=[("build", "SUCCESS"), ("setup_env", "SUCCESS"), ("kmt_run: [a]", "RUNNING")],
                ),
            ]
        )
        trigger = Trigger(client, self.config, [Selector("job", "kmt_run")])
        run(trigger, client)
        self.assertEqual(client.played, ["kmt_run: [a]", "kmt_run: [b]"])
        self.assertEqual(trigger.targets[0].state, "started")

    def test_stays_on_the_request_picked_at_start(self):
        newer = DdciRequest(id="43", commit="a" * 40, status="IN_PROGRESS")
        client = FakeClient(
            [
                snapshot(manual=["setup_env"], executed=[("build", "SUCCESS")]),
                snapshot(
                    manual=["kmt_run: [a]", "kmt_run: [b]"], executed=[("build", "SUCCESS"), ("setup_env", "SUCCESS")]
                ),
            ]
        )
        trigger = Trigger(client, self.config, [Selector("job", "kmt_run")])
        seen = []

        def snapshot_of(request):
            seen.append(request.id)
            return client.next_snapshot()

        trigger.snapshot = snapshot_of
        ticks = iter(range(20))
        # A retry creates request 43 for the same commit while waiting: the run must stay on 42
        trigger.run(
            lambda previous: REQUEST_RUNNING if previous is None else previous,
            wait=True,
            timeout=10,
            interval=1,
            sleep=lambda _: None,
            clock=lambda: next(ticks),
        )
        self.assertNotEqual(newer.id, REQUEST_RUNNING.id)
        self.assertEqual(set(seen), {"42"})
        self.assertEqual(set(client.play_requests), {"42"})

    def test_matrix_instance_pattern(self):
        client = FakeClient([snapshot(manual=["kmt_run: [a]", "kmt_run: [b]"], executed=[("build", "SUCCESS")])])
        trigger = Trigger(client, self.config, [Selector("job", "kmt_run: [b]")])
        self.assertEqual([t.name for t in trigger.targets], ["kmt_run"])
        run(trigger, client)
        self.assertEqual(client.played, ["kmt_run: [b]"])

    def test_wildcard_union_and_unmatched(self):
        client = FakeClient([snapshot(manual=["new-e2e-x", "new-e2e-y"], executed=[("build", "SUCCESS")])])
        trigger = Trigger(client, self.config, [Selector("job", "new-e2e-*"), Selector("job", "typo*")])
        run(trigger, client)
        self.assertEqual(sorted(client.played), ["new-e2e-x", "new-e2e-y"])
        self.assertEqual(trigger.unmatched, ["--job typo*"])
        self.assertEqual(trigger.exit_code(), ExitCode.NO_MATCH)

    def test_no_wait_leaves_pending(self):
        client = FakeClient([snapshot(executed=[("build", "RUNNING")])])
        trigger = Trigger(client, self.config, [Selector("job", "new-e2e-x")])
        run(trigger, client, wait=False)
        self.assertEqual(trigger.targets[0].state, "waiting")
        self.assertEqual(trigger.exit_code(), ExitCode.PENDING)

    def test_timeout_leaves_pending(self):
        client = FakeClient([snapshot(executed=[("build", "RUNNING")])])
        trigger = Trigger(client, self.config, [Selector("job", "new-e2e-x")])
        run(trigger, client, rounds=3)
        self.assertEqual(trigger.exit_code(), ExitCode.PENDING)

    def test_blocked_by_failed_need(self):
        client = FakeClient([snapshot(executed=[("build", "FAILED")])])
        trigger = Trigger(client, self.config, [Selector("job", "new-e2e-x")])
        run(trigger, client)
        self.assertEqual(trigger.targets[0].state, "blocked")
        self.assertEqual(trigger.exit_code(), ExitCode.BLOCKED)

    def test_absent_when_nothing_left_to_wait_on(self):
        client = FakeClient([snapshot(executed=[("build", "SUCCESS")])])
        trigger = Trigger(client, self.config, [Selector("job", "new-e2e-x")])
        run(trigger, client)
        self.assertEqual(trigger.targets[0].state, "absent")
        self.assertEqual(trigger.exit_code(), ExitCode.NO_MATCH)

    def test_already_started(self):
        client = FakeClient([snapshot(executed=[("build", "SUCCESS"), ("new-e2e-x", "RUNNING")])])
        trigger = Trigger(client, self.config, [Selector("job", "new-e2e-x")])
        run(trigger, client)
        self.assertEqual(client.played, [])
        self.assertEqual(trigger.exit_code(), ExitCode.OK)

    def test_dry_run_plays_nothing(self):
        client = FakeClient([snapshot(manual=["setup_env"], executed=[("build", "SUCCESS")])])
        trigger = Trigger(client, self.config, [Selector("job", "kmt_run")], dry_run=True)
        run(trigger, client)
        self.assertEqual(client.played, [])
        self.assertEqual([(j.name, j.state) for j in trigger.started], [("setup_env", "would_play")])
        self.assertEqual(trigger.exit_code(), ExitCode.PENDING)

    def test_dry_run_reports_would_start(self):
        client = FakeClient([snapshot(manual=["new-e2e-x"], executed=[("build", "SUCCESS")])])
        trigger = Trigger(client, self.config, [Selector("job", "new-e2e-x")], dry_run=True)
        run(trigger, client)
        self.assertEqual((client.played, trigger.targets[0].state), ([], "would_start"))
        self.assertEqual(trigger.exit_code(), ExitCode.OK)

    def test_play_failure_is_not_retried(self):
        client = FakeClient([snapshot(manual=["new-e2e-x"], executed=[("build", "SUCCESS")])], fail_play={"new-e2e-x"})
        trigger = Trigger(client, self.config, [Selector("job", "new-e2e-x")])
        run(trigger, client)
        self.assertEqual(trigger.targets[0].state, "failed")
        self.assertEqual(len(trigger.started), 1)
        self.assertEqual(trigger.exit_code(), ExitCode.PLAY_FAILED)

    def test_partial_list_is_unavailable_even_when_all_started(self):
        client = FakeClient([snapshot(manual=["new-e2e-x"], executed=[("build", "SUCCESS")], partial=True)])
        trigger = Trigger(client, self.config, [Selector("job", "new-e2e-x")])
        run(trigger, client)
        self.assertEqual(trigger.targets[0].state, "started")
        self.assertEqual(trigger.exit_code(), ExitCode.UNAVAILABLE)

    def test_pipeline_still_being_created(self):
        pending = Snapshot(
            request=REQUEST_RUNNING,
            manual=ManualJobList(is_partial=True, incomplete_reason="submission_pending"),
            executed={},
        )
        client = FakeClient(
            [pending, pending, pending, snapshot(manual=["new-e2e-x"], executed=[("build", "SUCCESS")])]
        )
        trigger = Trigger(client, self.config, [Selector("job", "new-e2e-x")])
        run(trigger, client)
        self.assertEqual((client.played, trigger.targets[0].state), (["new-e2e-x"], "started"))
        self.assertEqual(trigger.exit_code(), ExitCode.OK)

    def test_pipeline_still_being_created_with_no_wait(self):
        pending = Snapshot(
            request=REQUEST_RUNNING,
            manual=ManualJobList(is_partial=True, incomplete_reason="submission_pending"),
            executed={},
        )
        client = FakeClient([pending])
        trigger = Trigger(client, self.config, [Selector("job", "new-e2e-x")])
        run(trigger, client, wait=False)
        self.assertEqual(trigger.exit_code(), ExitCode.PENDING)

    def test_partial_list_is_unavailable(self):
        client = FakeClient([snapshot(executed=[("build", "SUCCESS")], partial=True)])
        trigger = Trigger(client, self.config, [Selector("job", "new-e2e-x")])
        run(trigger, client)
        self.assertEqual(trigger.exit_code(), ExitCode.UNAVAILABLE)

    def test_auth_error_stops_and_keeps_results(self):
        client = FakeClient([snapshot(manual=["new-e2e-x", "new-e2e-y"], executed=[("build", "SUCCESS")])])

        def play(request_id, job):
            if job.name == "new-e2e-y":
                raise CiAuthError("GitLab does not allow you to start new-e2e-y")
            client.played.append(job.name)

        client.play = play
        trigger = Trigger(client, self.config, [Selector("job", "new-e2e-*")])
        run(trigger, client)
        self.assertEqual(client.played, ["new-e2e-x"])
        self.assertEqual([t.state for t in trigger.targets], ["started", "failed"])
        doc = trigger.to_dict()
        self.assertEqual(doc["exit_code"], ExitCode.UNAVAILABLE)
        self.assertIn("does not allow", doc["error"])

    def test_json_document(self):
        client = FakeClient([snapshot(manual=["new-e2e-x"], executed=[("build", "SUCCESS")])])
        trigger = Trigger(client, self.config, [Selector("job", "new-e2e-x")])
        run(trigger, client)
        doc = json.loads(json.dumps(trigger.to_dict()))
        self.assertEqual(doc["exit_code"], 0)
        self.assertEqual(doc["selected"][0]["state"], "started")
        self.assertEqual(doc["started"][0]["role"], "selected")


KMT_PIPELINE = {
    ".gitlab-ci.yml": (
        "build:\n  script: [true]\n"
        "kmt_setup_env_sysprobe_x64:\n  needs: [build]\n"
        "upload_sysprobe_tests_x64:\n  needs: [build]\n"
        "kmt_run_sysprobe_tests_x64:\n  needs: [kmt_setup_env_sysprobe_x64, upload_sysprobe_tests_x64]\n"
        "kmt_sysprobe_cleanup_x64:\n  when: always\n"
        "  needs: [kmt_setup_env_sysprobe_x64, kmt_run_sysprobe_tests_x64, upload_sysprobe_tests_x64]\n"
        "kmt_sysprobe_cleanup_x64_manual:\n  when: manual\n  needs: []\n"
        "new-e2e-ssi-gke-init:\n  needs: [build]\n  variables: {E2E_INIT_ONLY: 'true'}\n"
        "new-e2e-ssi-gke:\n  needs: [new-e2e-ssi-gke-init]\n"
    ),
}


class TestProvisioning(unittest.TestCase):
    config = load_config(KMT_PIPELINE)

    def test_provisioning_jobs(self):
        trigger = Trigger(FakeClient([snapshot()]), self.config, [])
        self.assertTrue(trigger.provisions("kmt_setup_env_sysprobe_x64"))
        self.assertTrue(trigger.provisions("new-e2e-ssi-gke-init"))
        self.assertFalse(trigger.provisions("upload_sysprobe_tests_x64"))

    def test_no_wait_does_not_provision(self):
        client = FakeClient(
            [
                snapshot(
                    manual=["kmt_setup_env_sysprobe_x64", "upload_sysprobe_tests_x64", "new-e2e-ssi-gke-init"],
                    executed=[("build", "SUCCESS")],
                )
            ]
        )
        trigger = Trigger(
            client,
            self.config,
            [Selector("job", "kmt_run_*"), Selector("job", "new-e2e-ssi-gke")],
            start_provisioning=False,
        )
        run(trigger, client, wait=False)
        self.assertEqual(client.played, ["upload_sysprobe_tests_x64"])
        self.assertIn("provisions infrastructure", trigger.targets[0].reason)
        self.assertEqual(trigger.exit_code(), ExitCode.PENDING)

    def test_timeout_cleans_up_abandoned_environment(self):
        client = FakeClient(
            [
                snapshot(
                    manual=["kmt_setup_env_sysprobe_x64", "kmt_sysprobe_cleanup_x64_manual"],
                    executed=[("build", "SUCCESS"), ("upload_sysprobe_tests_x64", "RUNNING")],
                ),
                snapshot(
                    manual=["kmt_sysprobe_cleanup_x64_manual"],
                    executed=[("build", "SUCCESS"), ("upload_sysprobe_tests_x64", "RUNNING")],
                ),
            ]
        )
        trigger = Trigger(client, self.config, [Selector("job", "kmt_run_*")])
        run(trigger, client, rounds=3)
        self.assertEqual(client.played, ["kmt_setup_env_sysprobe_x64", "kmt_sysprobe_cleanup_x64_manual"])
        self.assertEqual([j.role for j in trigger.started], ["dependency", "cleanup"])
        self.assertEqual(trigger.exit_code(), ExitCode.PENDING)

    def test_blocked_target_cleans_up_its_environment(self):
        client = FakeClient(
            [
                snapshot(
                    manual=["kmt_setup_env_sysprobe_x64", "kmt_sysprobe_cleanup_x64_manual"],
                    executed=[("build", "SUCCESS"), ("upload_sysprobe_tests_x64", "RUNNING")],
                ),
                snapshot(
                    manual=["kmt_sysprobe_cleanup_x64_manual"],
                    executed=[
                        ("build", "SUCCESS"),
                        ("kmt_setup_env_sysprobe_x64", "RUNNING"),
                        ("upload_sysprobe_tests_x64", "FAILED"),
                    ],
                ),
            ]
        )
        trigger = Trigger(client, self.config, [Selector("job", "kmt_run_*")])
        run(trigger, client)
        self.assertEqual(trigger.targets[0].state, "blocked")
        self.assertEqual(client.played, ["kmt_setup_env_sysprobe_x64", "kmt_sysprobe_cleanup_x64_manual"])
        self.assertEqual(trigger.exit_code(), ExitCode.BLOCKED)

    def test_no_cleanup_when_a_started_job_uses_it(self):
        client = FakeClient(
            [
                snapshot(
                    manual=["kmt_setup_env_sysprobe_x64", "kmt_sysprobe_cleanup_x64_manual"],
                    executed=[("build", "SUCCESS"), ("upload_sysprobe_tests_x64", "SUCCESS")],
                ),
                snapshot(
                    manual=["kmt_run_sysprobe_tests_x64: [a]", "kmt_sysprobe_cleanup_x64_manual"],
                    executed=[
                        ("build", "SUCCESS"),
                        ("upload_sysprobe_tests_x64", "SUCCESS"),
                        ("kmt_setup_env_sysprobe_x64", "SUCCESS"),
                    ],
                ),
            ]
        )
        trigger = Trigger(client, self.config, [Selector("job", "kmt_run_*")])
        run(trigger, client)
        self.assertEqual(client.played, ["kmt_setup_env_sysprobe_x64", "kmt_run_sysprobe_tests_x64: [a]"])
        self.assertEqual(trigger.exit_code(), ExitCode.OK)


TEAM_PIPELINE = {
    ".gitlab-ci.yml": (
        "build:\n  stage: build\n  script: [true]\n"
        "new-e2e-process:\n  stage: e2e\n  needs: [build]\n"
        "new-e2e-process-ecs:\n  stage: e2e\n  needs: [build]\n"
        "new-e2e-ssi-gke-init:\n  stage: e2e_init\n  needs: [build]\n"
        "kmt_setup_env_sysprobe_x64:\n  stage: kernel_matrix_testing_prepare\n  needs: [build]\n"
        "kmt_run_sysprobe_tests_x64:\n  stage: kernel_matrix_testing_system_probe\n"
        "  needs: [kmt_setup_env_sysprobe_x64]\n"
    ),
}
JOBOWNERS = """*                       @DataDog/agent-devx
new-e2e*                @DataDog/agent-devx
new-e2e-process*        @DataDog/container-experiences
new-e2e-process-ecs     @DataDog/ecs-experiences
kmt_*                   @DataDog/ebpf-platform
"""


class TestTeams(unittest.TestCase):
    config = load_config(TEAM_PIPELINE)
    owners = JobOwners(JOBOWNERS)

    def test_normalize_team(self):
        for team in ("agent-devx", "DataDog/agent-devx", "@DataDog/agent-devx", " @datadog/Agent-DevX "):
            self.assertEqual(normalize_team(team), "@datadog/agent-devx")

    def test_last_matching_line_wins(self):
        self.assertEqual(self.owners.owners_of("new-e2e-process"), ["@DataDog/container-experiences"])
        self.assertEqual(self.owners.owners_of("new-e2e-process-ecs"), ["@DataDog/ecs-experiences"])

    def test_team_selects_its_test_jobs_only(self):
        self.assertEqual(team_selector("ebpf-platform", self.owners, self.config).jobs, {"kmt_run_sysprobe_tests_x64"})
        self.assertEqual(
            team_selector("@DataDog/container-experiences", self.owners, self.config).jobs, {"new-e2e-process"}
        )
        # agent-devx owns build and the init job, which are not tests
        self.assertEqual(team_selector("agent-devx", self.owners, self.config).jobs, frozenset())

    def test_unknown_team(self):
        with self.assertRaisesRegex(SelectionError, "no job of .gitlab/JOBOWNERS"):
            team_selector("not-a-team", self.owners, self.config)

    def test_team_selection_starts_matrix_instances_and_dependencies(self):
        selector = team_selector("ebpf-platform", self.owners, self.config)
        client = FakeClient(
            [
                snapshot(manual=["kmt_setup_env_sysprobe_x64"], executed=[("build", "SUCCESS")]),
                snapshot(
                    manual=["kmt_run_sysprobe_tests_x64: [a]", "kmt_run_sysprobe_tests_x64: [b]"],
                    executed=[("build", "SUCCESS"), ("kmt_setup_env_sysprobe_x64", "SUCCESS")],
                ),
            ]
        )
        trigger = Trigger(client, self.config, [selector])
        run(trigger, client)
        self.assertEqual(
            client.played,
            ["kmt_setup_env_sysprobe_x64", "kmt_run_sysprobe_tests_x64: [a]", "kmt_run_sysprobe_tests_x64: [b]"],
        )
        self.assertEqual(trigger.to_dict()["selected"][0]["selected_by"], ["--team ebpf-platform"])

    def test_repository_jobowners(self):
        root = Path(__file__).resolve().parents[2]
        owners = JobOwners((root / ".gitlab" / "JOBOWNERS").read_text())
        self.assertIn("@DataDog/ebpf-platform", owners.owners_of("kmt_run_sysprobe_tests_x64"))


GROUP_PIPELINE = {
    ".gitlab-ci.yml": "".join(
        f"{name}:\n  stage: {stage}\n  script: [true]\n"
        for name, stage in [
            ("build_windows", "build"),
            ("new-e2e-windows-service", "e2e"),
            ("new-e2e-agent-runtimes-windows", "e2e"),
            ("new-e2e-containers", "e2e"),
            ("new-e2e-containers-benchmarkeks", "e2e"),
            ("kmt_run_sysprobe_tests_x64", "kernel_matrix_testing_system_probe"),
            ("kmt_run_secagent_tests_x64", "kernel_matrix_testing_security_agent"),
        ]
    ),
}
GROUPS = """
groups:
  windows:
    jobs: ["*windows*"]
  containers:
    jobs: [new-e2e-containers*]
    exclude: [new-e2e-containers-benchmarkeks*]
  kmt-sysprobe:
    jobs: [kmt_run_sysprobe_tests_*]
  kmt:
    jobs: [kmt_run_secagent_tests_*]
    groups: [kmt-sysprobe, containers]
"""


class TestGroups(unittest.TestCase):
    config = load_config(GROUP_PIPELINE)
    groups = Groups.parse(GROUPS)

    def jobs(self, name):
        return group_selector(name, self.groups, self.config).jobs

    def test_patterns_match_test_jobs_only(self):
        self.assertEqual(self.jobs("windows"), {"new-e2e-windows-service", "new-e2e-agent-runtimes-windows"})

    def test_exclude(self):
        self.assertEqual(self.jobs("containers"), {"new-e2e-containers"})

    def test_included_groups_keep_their_own_exclusions(self):
        self.assertEqual(
            self.jobs("kmt"), {"kmt_run_secagent_tests_x64", "kmt_run_sysprobe_tests_x64", "new-e2e-containers"}
        )

    def test_errors(self):
        with self.assertRaisesRegex(SelectionError, "unknown group 'nope'.*containers"):
            group_selector("nope", self.groups, self.config)
        with self.assertRaisesRegex(SelectionError, "group cycle a -> b -> a"):
            Groups.parse("groups:\n  a: {groups: [b]}\n  b: {groups: [a]}\n").resolve("a", [])
        with self.assertRaisesRegex(SelectionError, "included by a"):
            Groups.parse("groups:\n  a: {groups: [missing]}\n").resolve("a", [])
        with self.assertRaisesRegex(SelectionError, "unknown keys: job"):
            Groups.parse("groups:\n  a: {job: [x]}\n")
        with self.assertRaisesRegex(SelectionError, "top-level `groups`"):
            Groups.parse("- a\n")
        with self.assertRaisesRegex(SelectionError, "must be a list of strings"):
            Groups.parse("groups:\n  a: {jobs: 'new-e2e-windows*'}\n")
        with self.assertRaisesRegex(SelectionError, "must be a list of strings"):
            Groups.parse("groups:\n  a: {jobs: [new-e2e-x, 3]}\n")
        with self.assertRaisesRegex(SelectionError, "not valid YAML"):
            Groups.parse("groups:\n  a: [unclosed\n")

    def test_repository_groups(self):
        """Every group of test-groups.yaml resolves to test jobs, and every pattern still matches one."""
        root = Path(__file__).resolve().parents[2]
        config = GitlabConfig.load(file_reader(root), file_lister(root))
        groups = Groups.parse((root / GROUPS_PATH).read_text())
        tests = select_test_jobs(config)
        self.assertTrue(groups.groups)
        for name, group in groups.groups.items():
            self.assertTrue(groups.resolve(name, tests), f"group {name} selects no test job")
            for pattern in group.jobs + group.exclude:
                self.assertTrue(
                    any(glob_match(job, pattern) for job in tests), f"{GROUPS_PATH}: {name}: {pattern} matches nothing"
                )


def summary_run(by="alice", selections=("--team ebpf-platform",), started=1, actor="human"):
    return summary_comment.Run(
        at="2026-12-02 10:00 UTC", by=by, actor=actor, selections=list(selections), started=started
    )


def started_test(name, job_id="1", selected_by=("--team ebpf-platform",), by="alice"):
    return summary_comment.StartedTest(
        name=name,
        url=summary_comment.job_url("DataDog/datadog-agent", job_id),
        selected_by=list(selected_by),
        by=by,
    )


class TestSummaryComment(unittest.TestCase):
    def test_render_and_parse_round_trip(self):
        summary = summary_comment.merge(
            None,
            commit="a" * 40,
            pipeline_url="https://mosaic/pipeline",
            run=summary_run(),
            jobs=[started_test("kmt_run_sysprobe_tests_x64: [ubuntu_22.04, only_usm]", "7")],
        )
        body = summary_comment.render(summary, 61650)
        self.assertTrue(body.startswith(summary_comment.MARKER))
        self.assertIn("https://gitlab.ddbuild.io/DataDog/datadog-agent/-/jobs/7", body)
        self.assertIn("dda test trigger --pr 61650", body)
        self.assertNotIn("@alice", body)  # never notify anyone
        parsed = summary_comment.parse(body)
        self.assertEqual(parsed.commit, "a" * 40)
        self.assertEqual(list(parsed.jobs), ["kmt_run_sysprobe_tests_x64: [ubuntu_22.04, only_usm]"])

    def test_state_survives_html_comment_terminators(self):
        summary = summary_comment.merge(
            None, commit="a" * 40, pipeline_url="", run=summary_run(selections=["--job x-->y--"]), jobs=[]
        )
        body = summary_comment.render(summary, 1)
        state = body[body.index("dda-test-trigger-state") :]
        self.assertEqual(state.count("-->"), 1)
        self.assertEqual(summary_comment.parse(body).runs[0].selections, ["--job x-->y--"])

    def test_runs_on_the_same_commit_merge(self):
        first = summary_comment.merge(
            None, commit="a" * 40, pipeline_url="", run=summary_run(), jobs=[started_test("t1")]
        )
        second = summary_comment.merge(
            summary_comment.parse(summary_comment.render(first, 1)),
            commit="a" * 40,
            pipeline_url="",
            run=summary_run(by="bob", selections=["--job t*"], actor="claude-cli"),
            jobs=[started_test("t1", selected_by=["--job t*"], by="bob"), started_test("t2", "2", ["--job t*"], "bob")],
        )
        self.assertEqual(sorted(second.jobs), ["t1", "t2"])
        self.assertEqual(second.jobs["t1"].selected_by, ["--team ebpf-platform", "--job t*"])
        self.assertEqual(second.jobs["t1"].by, "alice")
        self.assertEqual([r.by for r in second.runs], ["alice", "bob"])
        self.assertIn("`bob` (claude-cli)", summary_comment.render(second, 1))

    def test_new_commit_starts_a_new_summary(self):
        first = summary_comment.merge(
            None, commit="a" * 40, pipeline_url="", run=summary_run(), jobs=[started_test("t1")]
        )
        second = summary_comment.merge(
            first, commit="b" * 40, pipeline_url="", run=summary_run(), jobs=[started_test("t2")]
        )
        self.assertEqual(list(second.jobs), ["t2"])
        self.assertEqual(second.previous, [{"commit": "a" * 40, "jobs": 1}])
        self.assertIn("Earlier commits: `aaaaaaaaaa` (1 job(s))", summary_comment.render(second, 1))

    def test_unreadable_state_is_ignored(self):
        self.assertIsNone(summary_comment.parse("<!-- dda-test-trigger-state {not json} -->"))
        self.assertIsNone(summary_comment.parse("no state"))


class TestCommentUpsert(unittest.TestCase):
    pr = pr_module.PullRequest(
        owner="DataDog", repo="datadog-agent", number=5, head_sha="a" * 40, head_ref="b", url="u"
    )

    def test_find_newest_marked_comment(self):
        lines = "\n".join(
            json.dumps({"id": i, "body": body, "user": "x", "html_url": f"https://c/{i}"})
            for i, body in [(1, "hello"), (2, summary_comment.MARKER + " old"), (3, summary_comment.MARKER + " new")]
        )
        with mock.patch.object(pr_module, "_gh", return_value=lines):
            found = pr_module.find_comment(self.pr, summary_comment.MARKER)
        self.assertEqual(found.id, 3)

    def test_edit_refused_creates_a_new_comment(self):
        calls = []

        def gh(args, stdin=None):
            calls.append(args[:3])
            if "PATCH" in args:
                raise pr_module.PullRequestError("403")
            return json.dumps({"html_url": "https://c/new"})

        existing = pr_module.Comment(1, summary_comment.MARKER, "someone-else", "https://c/1")
        with mock.patch.object(pr_module, "_gh", side_effect=gh):
            url = pr_module.upsert_comment(self.pr, existing, "body")
        self.assertEqual(url, "https://c/new")
        self.assertEqual([c[2] for c in calls], ["PATCH", "POST"])


def rules_context(variables=None, changed=None):
    changed = changed if changed is not None else {}
    return Context(variables=dict(variables or {}), changed_files=lambda compare_to: changed.get(compare_to, []))


class TestExpressions(unittest.TestCase):
    variables = {"BRANCH": "feature/x", "EMPTY": "", "MAIN": "main", "PATTERN": "/^feat/", "RUN": "on"}

    def check(self, expression, expected):
        self.assertEqual(evaluate_expression(expression, self.variables), expected, expression)

    def test_comparisons(self):
        self.check('$MAIN == "main"', True)
        self.check("$MAIN != 'main'", False)
        self.check("$BRANCH == $MAIN", False)
        self.check("$UNDEFINED == null", True)
        self.check("$EMPTY == null", False)
        self.check('$EMPTY == ""', True)
        self.check("$UNDEFINED != null", False)

    def test_regexes(self):
        self.check("$BRANCH =~ /^feature\\//", True)
        self.check("$BRANCH !~ /^[67]\\.[0-9]+\\.x$/", True)
        self.check("$UNDEFINED =~ /.*/", False)
        self.check("$BRANCH =~ /^FEAT/i", True)
        self.check("$BRANCH =~ $PATTERN", True)

    def test_truthiness(self):
        self.check("$BRANCH", True)
        self.check("$EMPTY", False)
        self.check("$UNDEFINED", False)

    def test_precedence_and_parentheses(self):
        self.check('$RUN == "on" || $MAIN == "x" && $MAIN == "y"', True)  # && binds tighter
        self.check('($RUN == "on" || $MAIN == "x") && $MAIN == "y"', False)
        self.check('$BRANCH && ($UNDEFINED != null || $RUN == "on")', True)

    def test_errors(self):
        for expression in ("$A ==", "($A", "$A == 'x' )", "$A <= 3"):
            with self.assertRaises(RulesError, msg=expression):
                evaluate_expression(expression, {})


class TestChangesGlobs(unittest.TestCase):
    def test_globs(self):
        cases = [
            ("pkg/**/*", "pkg/a.go", True),
            ("pkg/**/*", "pkg/a/b/c.go", True),
            ("pkg/**/*", "pkgx/a.go", False),
            ("pkg/*", "pkg/a/b.go", False),
            ("test/**", "test/a", True),
            ("test/**", "test/a/b", False),  # `**` not followed by `/` is a plain `*`
            ("**/*.go", "main.go", True),
            ("**/*.go", "a/b/main.go", True),
            ("cmd/{agent,dogstatsd}/**/*", "cmd/dogstatsd/main.go", True),
            ("cmd/{agent,dogstatsd}/**/*", "cmd/trace-agent/main.go", False),
            ("*", ".gitlab-ci.yml", True),  # FNM_DOTMATCH
            ("release.json", "release.json", True),
            ("file[0-9].txt", "file7.txt", True),
            ("file[!0-9].txt", "file7.txt", False),
        ]
        for pattern, path, expected in cases:
            self.assertEqual(path_matches(pattern, path), expected, f"{pattern} vs {path}")


class TestRules(unittest.TestCase):
    def test_first_matching_rule_decides(self):
        rules = [
            {"if": "$CI_COMMIT_BRANCH == 'main'", "when": "on_success"},
            {"changes": {"paths": ["pkg/**/*"], "compare_to": "$COMPARE_TO_BRANCH"}},
            {"when": "manual"},
        ]
        context = rules_context(changed={"main": ["pkg/a.go"]})
        variables = {"CI_COMMIT_BRANCH": "feature", "COMPARE_TO_BRANCH": "main"}
        self.assertEqual(evaluate_rules(rules, variables, context).when, "on_success")
        self.assertEqual(evaluate_rules(rules, variables, rules_context()).when, "manual")

    def test_no_rule_matches(self):
        decision = evaluate_rules([{"if": "$X", "when": "on_success"}], {}, rules_context())
        self.assertFalse(decision.created)

    def test_changes_without_compare_to(self):
        rule = [{"changes": ["docs/**/*"]}]
        self.assertTrue(evaluate_rules(rule, {}, Context({}, lambda compare_to: None)).created)  # first push
        self.assertFalse(evaluate_rules(rule, {}, Context({}, lambda compare_to: ["pkg/a.go"])).created)

    def test_undefined_variables_stay_literal_in_changes_paths(self):
        rule = [{"changes": {"paths": ["$assets/*.txt"], "compare_to": "main"}}]
        context = rules_context(changed={"main": ["$assets/example.txt"]})
        self.assertTrue(evaluate_rules(rule, {}, context).created)

    def test_unsupported_keys(self):
        with self.assertRaisesRegex(RulesError, "exists"):
            evaluate_rules([{"exists": ["Dockerfile"]}], {}, rules_context())


RULES_PIPELINE = {
    ".gitlab-ci.yml": """
variables:
  COMPARE_TO_BRANCH: main
  SKIP_WINDOWS: "false"
  E2E: "auto"
include:
  - local: windows.yml
    rules:
      - if: $SKIP_WINDOWS == "true"
        when: never
      - when: always
workflow:
  rules:
    - changes:
        paths: [windows/**/*]
        compare_to: main
      variables:
        SKIP_WINDOWS: "false"
    - if: $CI_COMMIT_TAG == null
      variables:
        SKIP_WINDOWS: "true"
.on_pkg:
  - if: $E2E == "off"
    when: never
  - changes:
      paths: [pkg/**/*]
      compare_to: $COMPARE_TO_BRANCH
  - when: manual
new-e2e-pkg:
  rules: !reference [.on_pkg]
always-job:
  script: [true]
""",
    "windows.yml": "new-e2e-windows:\n  script: [true]\n",
}


class TestPipeline(unittest.TestCase):
    config = load_config(RULES_PIPELINE)

    def pipeline(self, changed, **variables):
        return Pipeline(self.config, rules_context({"CI_COMMIT_BRANCH": "feature", **variables}, {"main": changed}))

    def test_changes_drive_automatic_jobs(self):
        self.assertTrue(self.pipeline(["pkg/a.go"]).job("new-e2e-pkg").automatic)
        decision = self.pipeline(["docs/a.md"]).job("new-e2e-pkg")
        self.assertEqual((decision.created, decision.when), (True, "manual"))
        self.assertTrue(self.pipeline([]).job("always-job").automatic)

    def test_include_rules_use_workflow_variables(self):
        self.assertFalse(self.pipeline(["pkg/a.go"]).job("new-e2e-windows").created)
        self.assertTrue(self.pipeline(["windows/a.go"]).job("new-e2e-windows").created)

    def test_yaml_variables_can_refer_to_each_other(self):
        config = load_config(
            {
                ".gitlab-ci.yml": (
                    "variables:\n  ROOT: pkg\n  WATCH: $ROOT/**/*\n"
                    "job:\n  rules:\n    - changes:\n        paths: [$WATCH]\n        compare_to: main\n"
                )
            }
        )
        pipeline = Pipeline(config, rules_context({}, {"main": ["pkg/a.go"]}))
        self.assertEqual(pipeline.variables["WATCH"], "pkg/**/*")
        self.assertTrue(pipeline.job("job").created)

    def test_file_included_twice_exists_when_either_inclusion_is_active(self):
        """`.gitlab/windows/build/lint/windows.yml` is included by name and through `.gitlab/windows/**.yml`."""
        config = load_config(
            {
                ".gitlab-ci.yml": (
                    "include:\n"
                    "  - local: conf/lint.yml\n    rules:\n      - if: $SKIP == 'true'\n        when: never\n      - when: always\n"
                    "  - local: 'conf/*.yml'\n    rules:\n      - if: $MAIN\n"
                ),
                "conf/lint.yml": "lint:\n  script: [true]\n",
            }
        )
        self.assertTrue(Pipeline(config, rules_context()).job("lint").created)
        self.assertTrue(Pipeline(config, rules_context({"SKIP": "true", "MAIN": "1"})).job("lint").created)
        self.assertFalse(Pipeline(config, rules_context({"SKIP": "true"})).job("lint").created)

    def test_job_overridden_under_other_include_rules_is_unsupported(self):
        config = load_config(
            {
                ".gitlab-ci.yml": (
                    "include:\n  - local: base.yml\n  - local: windows.yml\n    rules:\n      - if: $X\n"
                    "job:\n  script: [true]\n"
                ),
                "base.yml": "other:\n  script: [true]\n",
                "windows.yml": "job:\n  needs: [other]\n",
            }
        )
        with self.assertRaisesRegex(RulesError, "different `include:rules`"):
            Pipeline(config, rules_context()).job("job")
        self.assertTrue(Pipeline(config, rules_context()).job("other").created)

    def test_pipeline_variables_win(self):
        # A pipeline variable is not overridden by workflow:rules variables nor by the configuration
        self.assertTrue(self.pipeline(["pkg/a.go"], SKIP_WINDOWS="false").job("new-e2e-windows").created)
        self.assertFalse(self.pipeline(["pkg/a.go"], E2E="off").job("new-e2e-pkg").created)

    def test_repository_configuration_is_supported(self):
        """Every job of this repository's configuration can be evaluated for a PR pipeline."""
        root = Path(__file__).resolve().parents[2]
        config = GitlabConfig.load(file_reader(root), file_lister(root))
        pipeline = Pipeline(
            config,
            rules_context(
                {
                    "CI_PIPELINE_SOURCE": "push",
                    "CI_COMMIT_BRANCH": "someone/feature",
                    "CI_COMMIT_REF_NAME": "someone/feature",
                    "CI_DEFAULT_BRANCH": "main",
                    "GIT_BASE_BRANCH": "main",
                },
                {"main": ["pkg/process/util/util.go"], None: ["pkg/process/util/util.go"]},
            ),
        )
        created = [name for name in config.job_names if pipeline.job(name).created]
        self.assertGreater(len(created), 100)


CHANGED_PIPELINE = {
    ".gitlab-ci.yml": """
variables:
  COMPARE_TO_BRANCH: main
  DISABLE_PRE_MERGE_TESTS_AGENT: "true"
.on_process:
  - if: $DISABLE_PRE_MERGE_TESTS_AGENT == "true"
    when: manual
  - changes:
      paths: [pkg/process/**/*]
      compare_to: $COMPARE_TO_BRANCH
  - when: manual
new-e2e-process:
  stage: e2e
  rules: !reference [.on_process]
new-e2e-other:
  stage: e2e
  rules:
    - changes:
        paths: [pkg/other/**/*]
        compare_to: main
    - when: manual
new-e2e-odd:
  stage: e2e
  rules:
    - exists: [Dockerfile]
build:
  stage: build
  script: [true]
""",
}


class TestChanged(unittest.TestCase):
    config = load_config(CHANGED_PIPELINE)

    def select(self, changed):
        variables = pr_pipeline_variables(branch="someone/feature", base_branch="main", commit_message="m")
        context = Context(variables=variables, changed_files=lambda compare_to: changed)
        return changed_selector(self.config, context)

    def test_selects_test_jobs_the_changes_run_with_pre_merge_tests_enabled(self):
        selector, unsupported = self.select(["pkg/process/util/util.go"])
        # `new-e2e-odd` uses `exists`, which is not supported: selected, and reported
        self.assertEqual(selector.jobs, {"new-e2e-process", "new-e2e-odd"})
        self.assertEqual(str(selector), "--changed")
        self.assertEqual(len(unsupported), 1)
        self.assertIn("new-e2e-odd", unsupported[0])

    def test_no_change_selects_nothing_but_unsupported_jobs(self):
        selector, _ = self.select(["README.md"])
        self.assertEqual(selector.jobs, {"new-e2e-odd"})

    def test_pr_variables(self):
        variables = pr_pipeline_variables(branch="b", base_branch="other", commit_message="m")
        self.assertEqual(variables["DISABLE_PRE_MERGE_TESTS_AGENT"], "false")
        self.assertEqual(variables["GIT_BASE_BRANCH"], "other")
        self.assertEqual(variables["CI_PIPELINE_SOURCE"], "push")


class TestChangedFiles(unittest.TestCase):
    def repo(self, directory):
        root = Path(directory)

        def git(*args):
            return subprocess.run(
                ["git", "-c", "user.name=t", "-c", "user.email=t@t", *args],
                cwd=root,
                capture_output=True,
                text=True,
                check=True,
            ).stdout.strip()

        git("init", "-q", "-b", "main")
        (root / "old").mkdir()
        (root / "old" / "moved.txt").write_text("a file long enough for git to detect the rename\n" * 5)
        git("add", ".")
        git("commit", "-q", "-m", "base")
        git("checkout", "-q", "-b", "feature")
        return root, git

    def test_non_ascii_paths_are_not_quoted(self):
        with tempfile.TemporaryDirectory() as directory:
            root, git = self.repo(directory)
            (root / "été.txt").write_text("x")
            git("add", ".")
            git("commit", "-q", "-m", "non-ASCII")
            self.assertEqual(changed_files(root, git("rev-parse", "HEAD"), "main"), ["été.txt"])

    def test_a_move_reports_both_paths(self):
        """A rule on the old directory must match a file moved out of it."""
        with tempfile.TemporaryDirectory() as directory:
            root, git = self.repo(directory)
            git("mv", "old/moved.txt", "new.txt")
            git("commit", "-q", "-m", "move")
            self.assertEqual(
                sorted(changed_files(root, git("rev-parse", "HEAD"), "main")), ["new.txt", "old/moved.txt"]
            )

    def test_diff_from_the_merge_base(self):
        """Commits on the base branch after the PR branched off are not the PR's changes."""
        with tempfile.TemporaryDirectory() as directory:
            root = Path(directory)

            def git(*args):
                return subprocess.run(
                    ["git", "-c", "user.name=t", "-c", "user.email=t@t", *args],
                    cwd=root,
                    capture_output=True,
                    text=True,
                    check=True,
                ).stdout.strip()

            def commit(name, message):
                (root / name).write_text(name)
                git("add", ".")
                git("commit", "-q", "-m", message)

            git("init", "-q", "-b", "main")
            commit("a.txt", "base")
            git("checkout", "-q", "-b", "feature")
            commit("pr.txt", "pr")
            git("checkout", "-q", "main")
            commit("main-only.txt", "main moves on")
            self.assertEqual(changed_files(root, git("rev-parse", "feature"), "main"), ["pr.txt"])


if __name__ == "__main__":
    unittest.main()
