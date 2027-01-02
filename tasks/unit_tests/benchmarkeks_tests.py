import json
import os
import subprocess
import tempfile
import time
import unittest
from datetime import UTC, datetime
from types import SimpleNamespace
from unittest.mock import ANY, MagicMock, patch

from invoke import MockContext, Result
from invoke.exceptions import Exit

from tasks.libs.ciproviders.pr_comment_layout import Status
from tasks.libs.common.utils import join_command
from tasks.libs.testing.benchmarkeks import (
    COMMENT_TITLE,
    Baseline,
    BaselineNotFoundError,
    Commit,
    done_comment,
    find_baseline,
    format_dotenv,
    index_pipeline_ids,
    is_missing_image_error,
    outcome,
    outcome_description,
    parse_rev_list,
    pending_comment,
    read_reports,
    running_comment,
)
from tasks.new_e2e_tests import benchmarkeks_baseline, benchmarkeks_comment

SHA_A = "a6c0b31b" + "1" * 32
SHA_B = "73f0a2f0" + "2" * 32
SHA_C = "d62efc99" + "3" * 32
DAY = 24 * 3600


class TestBaseline(unittest.TestCase):
    def test_images(self):
        baseline = Baseline(SHA_A, 144458951)
        self.assertEqual(
            baseline.dotenv_variables(),
            {
                "E2E_BENCHMARKEKS_BASELINE_SHA": SHA_A,
                "E2E_BENCHMARKEKS_BASELINE_AGENT_IMAGE": "669783387624.dkr.ecr.us-east-1.amazonaws.com/agent-qa:144458951-a6c0b31b-linux",
                "E2E_BENCHMARKEKS_BASELINE_CLUSTER_AGENT_IMAGE": "669783387624.dkr.ecr.us-east-1.amazonaws.com/cluster-agent-qa:144458951-a6c0b31b",
                "BENCHMARKEKS_BASELINE_AGENT_SOURCES": "registry.ddbuild.io/ci/datadog-agent/agent:v144458951-a6c0b31b-7-amd64,registry.ddbuild.io/ci/datadog-agent/agent:v144458951-a6c0b31b-7-arm64",
                "BENCHMARKEKS_BASELINE_CLUSTER_AGENT_SOURCES": "registry.ddbuild.io/ci/datadog-agent/cluster-agent:v144458951-a6c0b31b-amd64,registry.ddbuild.io/ci/datadog-agent/cluster-agent:v144458951-a6c0b31b-arm64",
                "BENCHMARKEKS_BASELINE_AGENT_DESTINATION": "agent-qa:144458951-a6c0b31b-linux",
                "BENCHMARKEKS_BASELINE_CLUSTER_AGENT_DESTINATION": "cluster-agent-qa:144458951-a6c0b31b",
            },
        )

    def test_format_dotenv(self):
        self.assertEqual(format_dotenv({"A": "1", "B": "x:y,z"}), "A=1\nB=x:y,z\n")


class TestParsing(unittest.TestCase):
    def test_parse_rev_list(self):
        self.assertEqual(
            parse_rev_list(f"1791917936 {SHA_A}\n1791916647 {SHA_B}\n\n"),
            [Commit(SHA_A, 1791917936), Commit(SHA_B, 1791916647)],
        )

    def test_index_pipeline_ids(self):
        tags = [
            "v100-a6c0b31b-amd64",
            "v100-a6c0b31b-arm64",
            "v100-a6c0b31b-fips-amd64",
            "v300-a6c0b31b-amd64",
            "v200-a6c0b31b-amd64",
            "v150-73f0a2f0-amd64",
            "v150-73f0a2f0-7-amd64",
            "v150-73f0a2f-amd64",
            "latest",
        ]
        self.assertEqual(index_pipeline_ids(tags), {"a6c0b31b": [100, 200, 300], "73f0a2f0": [150]})

    def test_is_missing_image_error(self):
        self.assertTrue(
            is_missing_image_error(
                "Error: GET https://registry.ddbuild.io/v2/ci/datadog-agent/agent/manifests/v1-deadbeef-7-amd64: "
                "MANIFEST_UNKNOWN: manifest unknown; unknown tag=v1-deadbeef-7-amd64"
            )
        )
        self.assertFalse(
            is_missing_image_error('Error: Get "https://registry-auth.ddbuild.io/token?scope=repository": Forbidden')
        )


class TestFindBaseline(unittest.TestCase):
    now = 2_000_000_000
    oldest = now - 4 * DAY

    def find(self, candidates, pipeline_ids, complete):
        checked = []

        def images_exist(baseline):
            checked.append((baseline.short_sha, baseline.pipeline_id))
            return (baseline.short_sha, baseline.pipeline_id) in complete

        return find_baseline(candidates, pipeline_ids, images_exist, self.oldest), checked

    def test_first_complete_pipeline_of_first_candidate(self):
        baseline, checked = self.find(
            [Commit(SHA_A, self.now), Commit(SHA_B, self.now - DAY)],
            {"a6c0b31b": [200, 300], "73f0a2f0": [100]},
            {("a6c0b31b", 300), ("73f0a2f0", 100)},
        )
        self.assertEqual(baseline, Baseline(SHA_A, 300))
        self.assertEqual(checked, [("a6c0b31b", 200), ("a6c0b31b", 300)])

    def test_old_first_candidate(self):
        baseline, _ = self.find([Commit(SHA_A, self.now - 30 * DAY)], {"a6c0b31b": [300]}, {("a6c0b31b", 300)})
        self.assertEqual(baseline, Baseline(SHA_A, 300))

    def test_walks_first_parents(self):
        baseline, checked = self.find(
            [Commit(SHA_A, self.now), Commit(SHA_B, self.now - DAY), Commit(SHA_C, self.now - 2 * DAY)],
            {"a6c0b31b": [300], "d62efc99": [100]},
            {("d62efc99", 100)},
        )
        self.assertEqual(baseline, Baseline(SHA_C, 100))
        self.assertEqual(checked, [("a6c0b31b", 300), ("d62efc99", 100)])

    def test_too_old(self):
        with self.assertRaises(BaselineNotFoundError) as cm:
            self.find(
                [Commit(SHA_A, self.now), Commit(SHA_B, self.oldest), Commit(SHA_C, self.oldest - DAY)],
                {"73f0a2f0": [100], "d62efc99": [50]},
                {("73f0a2f0", 100), ("d62efc99", 50)},
            )
        self.assertEqual(cm.exception.commit, Commit(SHA_B, self.oldest))

    def test_no_candidate_left(self):
        with self.assertRaises(BaselineNotFoundError) as cm:
            self.find([Commit(SHA_A, self.now), Commit(SHA_B, self.now - DAY)], {}, set())
        self.assertIsNone(cm.exception.commit)


@patch("tasks.libs.releasing.json._get_release_json_value", new=lambda key: {"base_branch": "main"}[key])
# The commands are quoted the POSIX way, e.g. 'HEAD~1'
@patch("tasks.libs.common.utils.is_windows", new=lambda: False)
class TestBenchmarkeksBaselineTask(unittest.TestCase):
    def setUp(self):
        self.tmpdir = tempfile.TemporaryDirectory()
        self.addCleanup(self.tmpdir.cleanup)
        self.output_file = os.path.join(self.tmpdir.name, "baseline.env")
        now = int(time.time())
        self.rev_list = f"{now - DAY} {SHA_A}\n{now - 2 * DAY} {SHA_B}\n{now - 10 * DAY} {SHA_C}\n"
        self.missing = Result(
            exited=1, stderr="Error: GET https://registry.ddbuild.io/v2/...: MANIFEST_UNKNOWN: manifest unknown"
        )

    def digest_results(self, pipeline_id, short_sha, result):
        # Only the Agent images are checked with `crane digest`, the Cluster Agent ones being found in `crane ls`
        return {
            f"crane digest registry.ddbuild.io/ci/datadog-agent/agent:v{pipeline_id}-{short_sha}-7-{arch}": result
            for arch in ("amd64", "arm64")
        }

    def context(self, start, results):
        ctx = MockContext(
            run={
                f"git rev-list --first-parent --timestamp --max-count=1000 {start}": Result(self.rev_list),
                "crane ls registry.ddbuild.io/ci/datadog-agent/cluster-agent": Result(
                    "v300-a6c0b31b-amd64\nv300-a6c0b31b-arm64\nv250-73f0a2f0-amd64\nv250-73f0a2f0-arm64\n"
                    "v200-73f0a2f0-amd64\nv200-73f0a2f0-arm64\nv100-d62efc99-amd64\n"
                ),
                **results,
            }
        )

        def bazel(run, target, *args, ignore_errors=False, **_):
            self.assertEqual((run, target, ignore_errors), ("run", "//:crane", True))
            result = ctx.run(join_command(["crane", *args]), warn=True)
            return subprocess.CompletedProcess(args, result.exited, result.stdout, result.stderr)

        self.enterContext(patch("tasks.libs.testing.benchmarkeks.bazel", side_effect=bazel))
        return ctx

    def read_output(self):
        with open(self.output_file) as f:
            return dict(line.split("=", 1) for line in f.read().splitlines())

    @patch.dict(os.environ, {"CI_COMMIT_BRANCH": "lenaic/feature"})
    def test_dev_branch(self):
        ctx = self.context(
            SHA_A,
            {
                "git fetch origin +refs/heads/main:refs/remotes/origin/main": Result(),
                "git merge-base HEAD origin/main": Result(SHA_A),
                **self.digest_results(300, "a6c0b31b", self.missing),
                **self.digest_results(200, "73f0a2f0", Result("sha256:1234")),
                **self.digest_results(250, "73f0a2f0", Result("sha256:5678")),
            },
        )
        benchmarkeks_baseline(ctx, output_file=self.output_file)
        variables = self.read_output()
        self.assertEqual(variables["E2E_BENCHMARKEKS_BASELINE_SHA"], SHA_B)
        # The oldest pipeline of the commit, rather than a later coverage one
        self.assertEqual(
            variables["E2E_BENCHMARKEKS_BASELINE_AGENT_IMAGE"],
            "669783387624.dkr.ecr.us-east-1.amazonaws.com/agent-qa:200-73f0a2f0-linux",
        )

    @patch.dict(os.environ, {"CI_COMMIT_BRANCH": "main"})
    def test_base_branch(self):
        ctx = self.context("'HEAD~1'", self.digest_results(300, "a6c0b31b", Result("sha256:1234")))
        benchmarkeks_baseline(ctx, output_file=self.output_file)
        self.assertEqual(self.read_output()["E2E_BENCHMARKEKS_BASELINE_SHA"], SHA_A)

    @patch.dict(os.environ, {"CI_COMMIT_BRANCH": "main"})
    def test_too_old(self):
        ctx = self.context(
            "'HEAD~1'",
            {
                **self.digest_results(300, "a6c0b31b", self.missing),
                **self.digest_results(250, "73f0a2f0", self.missing),
                **self.digest_results(200, "73f0a2f0", self.missing),
            },
        )
        with self.assertRaisesRegex(Exit, f"{SHA_C}.*too old.*rebasing it onto an up-to-date main branch"):
            benchmarkeks_baseline(ctx, output_file=self.output_file)
        self.assertFalse(os.path.exists(self.output_file))

    @patch.dict(os.environ, {"CI_COMMIT_BRANCH": "main"})
    def test_no_commit(self):
        self.rev_list = ""
        with self.assertRaisesRegex(Exit, "No commit found from the parent commit"):
            benchmarkeks_baseline(self.context("'HEAD~1'", {}), output_file=self.output_file)
        self.assertFalse(os.path.exists(self.output_file))

    @patch.dict(os.environ, {"CI_COMMIT_BRANCH": "main"})
    def test_registry_error(self):
        ctx = self.context(
            "'HEAD~1'",
            self.digest_results(
                300, "a6c0b31b", Result(exited=1, stderr='Error: Get "https://registry.ddbuild.io/v2/": Forbidden')
            ),
        )
        with self.assertRaisesRegex(Exit, "Could not check whether .* exists"):
            benchmarkeks_baseline(ctx, output_file=self.output_file)

    @patch.dict(os.environ, {"CI_COMMIT_BRANCH": "main"})
    def test_tag_listing_error(self):
        ctx = self.context(
            "'HEAD~1'",
            {
                "crane ls registry.ddbuild.io/ci/datadog-agent/cluster-agent": Result(
                    exited=1, stderr='Error: Get "https://registry.ddbuild.io/v2/": Forbidden'
                )
            },
        )
        with self.assertRaisesRegex(
            Exit, "Could not list the tags of registry.ddbuild.io/ci/datadog-agent/cluster-agent"
        ):
            benchmarkeks_baseline(ctx, output_file=self.output_file)
        self.assertFalse(os.path.exists(self.output_file))


JOB_URL = "https://gitlab.ddbuild.io/DataDog/datadog-agent/-/jobs/2222762855"
PIPELINE_URL = "https://gitlab.ddbuild.io/DataDog/datadog-agent/-/pipelines/150947315"


def job(name, web_url=None):
    return SimpleNamespace(name=name, web_url=web_url)


class TestPendingComment(unittest.TestCase):
    def test_run_link(self):
        comment = pending_comment(JOB_URL, PIPELINE_URL)
        self.assertTrue(comment.startswith("\N{HOURGLASS WITH FLOWING SAND} **Not run yet**: "))
        self.assertIn("then click **Run job**", comment)
        self.assertTrue(
            comment.endswith(f"\n[Run the benchmark]({JOB_URL}) \N{MIDDLE DOT} [Pipeline]({PIPELINE_URL})\n")
        )
        self.assertNotIn("img.shields.io", comment)

    def test_pipeline_link(self):
        comment = pending_comment(None, PIPELINE_URL)
        self.assertIn("Play the manual job `new-e2e-containers-benchmarkeks-baseline` of the pipeline", comment)
        self.assertNotIn("Run the benchmark](", comment)
        self.assertTrue(comment.endswith(f"\n[Pipeline]({PIPELINE_URL})\n"))


class TestRunningComment(unittest.TestCase):
    def test_running(self):
        comment = running_comment(JOB_URL, PIPELINE_URL, "a6c0b31b", datetime(2026, 11, 13, 14, 3, tzinfo=UTC))
        self.assertEqual(
            comment,
            "\N{HOURGLASS WITH FLOWING SAND} **Running**: the benchmark of commit `a6c0b31b` started at 2026-11-13 14:03 "
            "UTC. It lasts about 2 hours, after which this comment shows its results.\n"
            f"[Job]({JOB_URL}) \N{MIDDLE DOT} [Pipeline]({PIPELINE_URL})\n",
        )


def report(*verdicts):
    return {"results": [{"verdict": verdict} for verdict in verdicts]}


def write_file(directory, name, content):
    with open(os.path.join(directory, name), "w", encoding="utf-8") as f:
        f.write(content)


class TestOutcome(unittest.TestCase):
    def test_outcomes(self):
        for name, report_, expected in [
            ("null results", {"results": None}, (Status.PASSED, "No regression")),
            ("unchanged", report("unchanged", "unchanged"), (Status.PASSED, "No regression")),
            ("improvement", report("unchanged", "improvement"), (Status.PASSED, "No regression")),
            ("error", report("improvement", "error"), (Status.WARNING, "Incomplete comparison")),
            ("regression", report("improvement", "error", "regression"), (Status.FAILED, "Regression")),
        ]:
            with self.subTest(name):
                self.assertEqual(outcome(report_), expected)

    def test_descriptions(self):
        for name, report_, description in [
            ("null results", {"results": None}, "no significant change, commit `a6c0b31b`."),
            ("unchanged", report("unchanged", "unchanged"), "no significant change in 2 metrics, commit `a6c0b31b`."),
            (
                "improvements",
                report("improvement", "unchanged", "improvement"),
                "2 improvements out of 3 metrics, commit `a6c0b31b`.",
            ),
            (
                "error",
                report("error"),
                "1 metric not compared out of 1 metric, commit `a6c0b31b`. It fails the pipeline.",
            ),
            (
                "all",
                report("improvement", "error", "regression", "error", "unchanged"),
                "1 regression, 1 improvement, 2 metrics not compared out of 5 metrics, commit `a6c0b31b`. "
                "It fails the pipeline.",
            ),
        ]:
            with self.subTest(name):
                self.assertEqual(outcome_description(report_, "a6c0b31b"), description)


class TestDoneComment(unittest.TestCase):
    def test_report(self):
        report_ = {**report("regression"), "dashboard_url": "https://dddev.datadoghq.com/dashboard/abc"}
        comment = done_comment(JOB_URL, PIPELINE_URL, "a6c0b31b", report_, "<details>\n\n<summary>Report</summary>\n")
        self.assertEqual(
            comment,
            "\N{CROSS MARK} **Regression**: 1 regression out of 1 metric, commit `a6c0b31b`. It fails the pipeline.\n"
            f"[Job]({JOB_URL}) \N{MIDDLE DOT} [Pipeline]({PIPELINE_URL}) \N{MIDDLE DOT} "
            "[Dashboard](https://dddev.datadoghq.com/dashboard/abc)\n"
            "\n<details>\n\n<summary>Report</summary>\n",
        )

    def test_no_dashboard(self):
        comment = done_comment(JOB_URL, PIPELINE_URL, "a6c0b31b", report("unchanged"), "Report\n")
        self.assertIn(f"\n[Job]({JOB_URL}) \N{MIDDLE DOT} [Pipeline]({PIPELINE_URL})\n\nReport\n", comment)
        self.assertNotIn("Dashboard", comment)

    def test_no_regression(self):
        comment = done_comment(JOB_URL, PIPELINE_URL, "a6c0b31b", report("improvement", "unchanged"), "Report\n")
        self.assertTrue(
            comment.startswith(
                "\N{WHITE HEAVY CHECK MARK} **No regression**: 1 improvement out of 2 metrics, commit `a6c0b31b`.\n"
            ),
            comment,
        )

    def test_incomplete_comparison(self):
        comment = done_comment(JOB_URL, PIPELINE_URL, "a6c0b31b", report("improvement", "error"), "Report\n")
        self.assertTrue(
            comment.startswith(
                "\N{WARNING SIGN}\N{VARIATION SELECTOR-16} **Incomplete comparison**: 1 improvement, 1 metric not "
                "compared out of 2 metrics, commit `a6c0b31b`. It fails the pipeline.\n"
            ),
            comment,
        )

    def test_failed(self):
        comment = done_comment(JOB_URL, PIPELINE_URL, "a6c0b31b", None, None)
        self.assertTrue(comment.startswith("\N{WARNING SIGN}\N{VARIATION SELECTOR-16} **Benchmark failed**: "))
        self.assertIn("failed before comparing the versions: see the log of its job.", comment)
        self.assertIn(f"[Job]({JOB_URL})", comment)

    def test_failed_job_not_found(self):
        comment = done_comment(None, PIPELINE_URL, "a6c0b31b", None, None)
        self.assertIn(
            "failed before comparing the versions: see the log of the job `new-e2e-containers-benchmarkeks` of the "
            "pipeline.",
            comment,
        )
        self.assertNotIn("[Job]", comment)
        self.assertTrue(comment.endswith(f"\n[Pipeline]({PIPELINE_URL})\n"))

    def test_markdown_missing(self):
        # The JSON report alone doesn't make the benchmark pass
        comment = done_comment(JOB_URL, PIPELINE_URL, "a6c0b31b", report("unchanged"), None)
        self.assertTrue(comment.startswith("\N{WARNING SIGN}\N{VARIATION SELECTOR-16} **Benchmark failed**: "))


class TestReadReports(unittest.TestCase):
    def setUp(self):
        self.tmpdir = tempfile.TemporaryDirectory()
        self.addCleanup(self.tmpdir.cleanup)

    def test_reports(self):
        write_file(self.tmpdir.name, "report.json", json.dumps(report("unchanged")))
        write_file(self.tmpdir.name, "report.md", "\N{MEDIUM WHITE CIRCLE} unchanged\n")
        self.assertEqual(read_reports(self.tmpdir.name), (report("unchanged"), "\N{MEDIUM WHITE CIRCLE} unchanged\n"))

    def test_missing(self):
        self.assertEqual(read_reports(self.tmpdir.name), (None, None))

    def test_truncated(self):
        # The benchmark was killed while writing them
        write_file(self.tmpdir.name, "report.json", '{"results": [')
        with open(os.path.join(self.tmpdir.name, "report.md"), "wb") as f:
            f.write("\N{MEDIUM WHITE CIRCLE}".encode()[:2])
        self.assertEqual(read_reports(self.tmpdir.name), (None, None))


@patch.dict(
    os.environ,
    {
        "CI_PIPELINE_ID": "150947315",
        "CI_PIPELINE_URL": PIPELINE_URL,
        "CI_COMMIT_SHA": SHA_A,
        "CI_COMMIT_BRANCH": "lenaic/benchmark",
    },
)
class TestBenchmarkeksCommentTask(unittest.TestCase):
    def comment(self, repo, state, prs, report_dir=""):
        """Runs the task in state, with the pipeline jobs of repo and the pull requests prs of the branch, and returns
        the mock of pr_commenter."""
        with (
            patch("tasks.new_e2e_tests.get_gitlab_repo", return_value=repo),
            patch("tasks.libs.ciproviders.github_api.GithubAPI") as github,
            patch("tasks.github_tasks.pr_commenter") as pr_commenter,
            patch("builtins.print"),
        ):
            github.return_value.get_pr_for_branch.return_value = iter(prs)
            benchmarkeks_comment(MockContext(), state=state, report_dir=report_dir)
        github.return_value.get_pr_for_branch.assert_called_once_with("lenaic/benchmark")
        return pr_commenter

    def run_task(self, repo, state, report_dir=""):
        """Returns the body the task posts in state on the pull request of the commit, with the pipeline jobs of repo."""
        pr = SimpleNamespace(head=SimpleNamespace(sha=SHA_A))
        pr_commenter = self.comment(repo, state, [pr], report_dir)
        pr_commenter.assert_called_once_with(ANY, title=COMMENT_TITLE, body=ANY, pr=pr)
        return pr_commenter.call_args.kwargs["body"]

    def repo(self, *jobs):
        repo = MagicMock()
        repo.pipelines.get.return_value.jobs.list.return_value = list(jobs)
        return repo

    def test_pending(self):
        repo = self.repo(job("new-e2e-containers-benchmarkeks-baseline", JOB_URL))
        self.assertEqual(self.run_task(repo, "pending"), pending_comment(JOB_URL, PIPELINE_URL))
        self.assertEqual(repo.pipelines.get.call_args.args, ("150947315",))
        # Whatever their status: the baseline job is still created when the comment is posted
        self.assertNotIn("scope", repo.pipelines.get.return_value.jobs.list.call_args.kwargs)

    def test_pending_job_not_found(self):
        repo = self.repo(job("deploy_staging"))
        self.assertEqual(self.run_task(repo, "pending"), pending_comment(None, PIPELINE_URL))

    def test_pending_api_error(self):
        repo = self.repo()
        repo.pipelines.get.return_value.jobs.list.side_effect = RuntimeError("401 Unauthorized")
        self.assertEqual(self.run_task(repo, "pending"), pending_comment(None, PIPELINE_URL))

    def test_running(self):
        repo = self.repo(job("new-e2e-containers-benchmarkeks-init"), job("new-e2e-containers-benchmarkeks", JOB_URL))
        body = self.run_task(repo, "running")
        self.assertTrue(body.startswith("\N{HOURGLASS WITH FLOWING SAND} **Running**: "))
        self.assertIn("commit `a6c0b31b`", body)
        self.assertIn(f"[Job]({JOB_URL})", body)

    def test_running_job_not_found(self):
        body = self.run_task(self.repo(job("deploy_staging")), "running")
        # Only the pipeline is linked, not twice under two names
        self.assertNotIn("[Job]", body)
        self.assertTrue(body.endswith(f"\n[Pipeline]({PIPELINE_URL})\n"))

    def test_done(self):
        repo = self.repo(job("new-e2e-containers-benchmarkeks", JOB_URL))
        with tempfile.TemporaryDirectory() as report_dir:
            write_file(report_dir, "report.json", json.dumps(report("unchanged")))
            write_file(report_dir, "report.md", "Report\n")
            self.assertEqual(
                self.run_task(repo, "done", report_dir=report_dir),
                done_comment(JOB_URL, PIPELINE_URL, "a6c0b31b", report("unchanged"), "Report\n"),
            )

    def test_not_commenting(self):
        # Without the jobs looked up
        for name, prs in [
            # A new commit was pushed: its pipeline owns the comment
            ("superseded pipeline", [SimpleNamespace(head=SimpleNamespace(sha=SHA_B))]),
            ("no pull request", []),
        ]:
            with self.subTest(name):
                repo = self.repo()
                self.comment(repo, "running", prs).assert_not_called()
                repo.pipelines.get.assert_not_called()

    def test_invalid_arguments(self):
        with self.assertRaisesRegex(Exit, "Invalid state started"):
            benchmarkeks_comment(MockContext(), state="started")
        with self.assertRaisesRegex(Exit, "--report-dir is required"):
            benchmarkeks_comment(MockContext(), state="done")
