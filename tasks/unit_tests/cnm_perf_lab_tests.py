import json
import os
import tempfile
import unittest
from pathlib import Path
from unittest.mock import MagicMock, patch

import yaml
from invoke import Context, Exit, Result
from invoke.exceptions import CommandTimedOut

from tasks import cnm_perf_lab
from tasks.libs.cnm_perf_lab import metrics, submitter, variants
from tasks.libs.common.constants import ORIGIN_CATEGORY, ORIGIN_PRODUCT, ORIGIN_SERVICE

DIGEST = "sha256:" + "a" * 64
DIGEST_B = "sha256:" + "b" * 64
RELEASE_JSON = {"last_stable": {"6": "6.53.1", "7": "7.86.0"}}
REPO_ROOT = Path(__file__).resolve().parents[2]
CLEAN_ENV = {k: v for k, v in os.environ.items() if not k.startswith(("CNM_PERF_LAB_", "CI_"))}


def crane_ctx(*outputs):
    """A context whose ctx.run returns each output (or raises it) in turn."""
    ctx = MagicMock()
    ctx.run.side_effect = [o if isinstance(o, Exception) else Result(stdout=o) for o in outputs]
    return ctx


class InTempDir(unittest.TestCase):
    def setUp(self):
        self.tmp = tempfile.TemporaryDirectory()
        self.addCleanup(self.tmp.cleanup)
        cwd = os.getcwd()
        os.chdir(self.tmp.name)
        self.addCleanup(os.chdir, cwd)
        env = patch.dict(os.environ, CLEAN_ENV, clear=True)
        env.start()
        self.addCleanup(env.stop)


@patch("tasks.libs.cnm_perf_lab.variants.load_release_json", return_value=RELEASE_JSON)
@patch("tasks.libs.common.utils.time.sleep")
class TestResolve(InTempDir):
    def test_release_slots(self, _sleep, _release):
        ctx = crane_ctx(f"{DIGEST}\n", f"{DIGEST}\n", f"{DIGEST}\n")
        resolved, loadgen = variants.resolve(ctx)
        self.assertIsNone(loadgen)
        self.assertEqual(
            {slot: (v.role, v.given, v.pinned) for slot, v in resolved.items()},
            {
                "A": ("ga", "datadog/agent:7.86.0", f"datadog/agent@{DIGEST}"),
                "B": ("anchor", f"datadog/agent:{variants.ANCHOR_VERSION}", f"datadog/agent@{DIGEST}"),
                "C": ("main", "datadog/agent-dev:nightly-main-py3", f"datadog/agent-dev@{DIGEST}"),
            },
        )
        self.assertEqual(
            [c.args[0] for c in ctx.run.call_args_list],
            [
                "crane digest datadog/agent:7.86.0",
                f"crane digest datadog/agent:{variants.ANCHOR_VERSION}",
                "crane digest datadog/agent-dev:nightly-main-py3",
            ],
        )

    def test_crane_retries(self, sleep, _release):
        ctx = crane_ctx(RuntimeError("registry 503"), f"{DIGEST}\n")
        self.assertEqual(variants.pin(ctx, "datadog/agent:7.86.0"), f"datadog/agent@{DIGEST}")
        self.assertEqual(ctx.run.call_count, 2)
        sleep.assert_called_once()

    def test_crane_gives_up(self, _sleep, _release):
        ctx = crane_ctx(*[RuntimeError("registry 503")] * 4)
        with self.assertRaises(RuntimeError):
            variants.pin(ctx, "datadog/agent:7.86.0")
        self.assertEqual(ctx.run.call_count, 4)

    def test_crane_bad_output_is_retried(self, _sleep, _release):
        ctx = crane_ctx("not a digest", f"{DIGEST}\n")
        self.assertEqual(variants.pin(ctx, "datadog/agent:7.86.0"), f"datadog/agent@{DIGEST}")

    def test_pin_keeps_registry_port_and_pinned_refs(self, _sleep, _release):
        self.assertEqual(variants.pin(crane_ctx(DIGEST), "localhost:5000/agent:7"), f"localhost:5000/agent@{DIGEST}")
        self.assertEqual(variants.pin(crane_ctx(DIGEST), "localhost:5000/agent"), f"localhost:5000/agent@{DIGEST}")
        ctx = crane_ctx()
        self.assertEqual(variants.pin(ctx, f"datadog/agent@{DIGEST_B}"), f"datadog/agent@{DIGEST_B}")
        ctx.run.assert_not_called()

    def test_env_and_refs_overrides(self, _sleep, _release):
        Path("refs.txt").write_text(
            f"# custom\nB repo/agent@{DIGEST_B}  # pinned already\nloadgen repo/loadgen@{DIGEST}\n"
        )
        with patch.dict(os.environ, {"CNM_PERF_LAB_REF_C": "repo/agent:feature"}):
            resolved, loadgen = variants.resolve(crane_ctx(DIGEST, DIGEST), "refs.txt")
        self.assertEqual(loadgen, f"repo/loadgen@{DIGEST}")
        self.assertEqual(resolved["B"], variants.Variant("custom", f"repo/agent@{DIGEST_B}", f"repo/agent@{DIGEST_B}"))
        self.assertEqual(resolved["C"], variants.Variant("custom", "repo/agent:feature", f"repo/agent@{DIGEST}"))
        self.assertEqual(resolved["A"].role, "ga")

    def test_refuses_unpinned_loadgen(self, _sleep, _release):
        Path("refs.txt").write_text("loadgen repo/loadgen:latest\n")
        with self.assertRaises(Exit) as e:
            variants.resolve(crane_ctx(DIGEST, DIGEST, DIGEST), "refs.txt")
        self.assertIn("repo/loadgen:latest", e.exception.message)

    def test_bad_refs_line(self, _sleep, _release):
        Path("refs.txt").write_text("D repo/agent:7\n")
        with self.assertRaises(Exit):
            variants.resolve(crane_ctx(), "refs.txt")


def _variants():
    return {
        "A": variants.Variant("ga", "datadog/agent:7.86.0", f"datadog/agent@{DIGEST}"),
        "B": variants.Variant("anchor", "datadog/agent:7.82.1", f"datadog/agent@{DIGEST_B}"),
    }


class TestSubmitter(InTempDir):
    def args(self, loadgen=None):
        return submitter.command("/spte", _variants(), "smoke", "42", "results", loadgen)

    def test_command(self):
        os.environ.update(
            {
                "CNM_PERF_LAB_QUEUE_URL": "https://sqs/q",
                "CNM_PERF_LAB_ENV_TABLE": "envs",
                "CNM_PERF_LAB_RESULTS_BUCKET": "bucket",
                "CNM_PERF_LAB_LOADGEN_REPO": "loadgen-repo",
                "CNM_PERF_LAB_MAX_ENVS": "12",
            }
        )
        cwd = Path.cwd().resolve()
        self.assertEqual(
            self.args(),
            [
                "/spte/.venv/bin/inv",
                "cnm-perf",
                "--variants",
                f"A=datadog/agent@{DIGEST},B=datadog/agent@{DIGEST_B}",
                "--labels",
                "A=ga:datadog/agent:7.86.0,B=anchor:datadog/agent:7.82.1",
                "--mode",
                "smoke",
                "--no-check-ndq",
                "--wait",
                "--results-dir",
                str(cwd / "results"),
                "--env-file",
                str(cwd / "cnm-perf-lab-env"),
                "--run-id",
                "42",
                "--queue-url",
                "https://sqs/q",
                "--env-table",
                "envs",
                "--results-bucket",
                "bucket",
                "--loadgen-repo",
                "loadgen-repo",
                "--max-envs",
                "12",
            ],
        )

    def test_command_loadgen_and_no_overrides(self):
        args = self.args(loadgen=f"repo/loadgen@{DIGEST}")
        self.assertEqual(args[args.index("--loadgen-image") + 1], f"repo/loadgen@{DIGEST}")
        self.assertNotIn("--queue-url", args)

    def test_run_passes_key_in_env_only(self):
        os.environ["CNM_PERF_LAB_STAGING_API_KEY"] = "secret-key"
        ctx = MagicMock()
        ctx.run.return_value = Result(exited=0)
        submitter.run(ctx, "/spte", self.args())
        ctx.cd.assert_called_once_with("/spte/loadtest/linux")
        cmd, kwargs = ctx.run.call_args.args[0], ctx.run.call_args.kwargs
        self.assertNotIn("secret-key", cmd)
        self.assertTrue(cmd.startswith("/spte/.venv/bin/inv cnm-perf --variants"))
        self.assertEqual(kwargs["env"], {"DD_API_KEY": "secret-key"})
        self.assertTrue(kwargs["warn"])

    def test_run_fails_on_nonzero_exit(self):
        os.environ["CNM_PERF_LAB_STAGING_API_KEY"] = "secret-key"
        ctx = MagicMock()
        ctx.run.return_value = Result(exited=3)
        with self.assertRaises(Exit) as e:
            submitter.run(ctx, "/spte", self.args())
        self.assertEqual(e.exception.code, 1)
        self.assertIn("exited 3", e.exception.message)

    def test_run_fails_on_timeout(self):
        os.environ["CNM_PERF_LAB_STAGING_API_KEY"] = "secret-key"
        ctx = MagicMock()
        ctx.run.side_effect = CommandTimedOut(Result(), submitter.TIMEOUT_S)
        with self.assertRaises(Exit):
            submitter.run(ctx, "/spte", self.args())

    def test_run_needs_staging_key(self):
        ctx = MagicMock()
        with self.assertRaises(Exit):
            submitter.run(ctx, "/spte", self.args())
        ctx.run.assert_not_called()

    def test_fresh_dir_refuses_cwd(self):
        with self.assertRaises(Exit):
            submitter.fresh_dir(".")
        Path("results").mkdir()
        Path("results/stale.json").write_text("{}")
        submitter.fresh_dir("results")
        self.assertEqual(list(Path("results").iterdir()), [])


AGG = {
    "kprobe": {
        "variants": {
            "A": {
                "n": 4,
                "sp_cores": {"mean": 0.5, "sd": 0.1},
                "sp_cores_adj": {"mean": 0.45},
                "sendmsg_ns_per_call": {"mean": 120.0},
                "perfpct_bpf_trace_run*": {"mean": 2.5},
                "perf_run_filter/bpf_prog_run_clear_cb": {"mean": 0.1},
                "gen_http_p99_ms": {"mean": 3.0},
                "nic_pps": {"mean": 1000.0},
                "bad": {"mean": float("nan")},
                "flag": {"mean": True},
            }
        }
    }
}
ENV_JSON = {
    "cluster": "usm-loadtest-1",
    "ami_release": "1.31.0-20261101",
    "nodes": [{"kernel": "6.1.0"}, {"kernel": "6.1.0"}, {"kernel": "5.10.0"}, {"name": "no-kernel"}],
}


class TestMetrics(InTempDir):
    def by_name(self, series):
        return {s.metric: s for s in series}

    def test_series(self):
        out = self.by_name(metrics.series(AGG, _variants(), ["git_ref:main"]))
        prefix = "datadog.agent.benchmark.cnm_perf_lab."
        self.assertEqual(
            set(out),
            {
                prefix + "sp_cores",
                prefix + "sp_cores_adj",
                prefix + "sendmsg_ns_per_call",
                prefix + "perfpct_bpf_trace_run_",
                prefix + "perf_run_filter_bpf_prog_run_clear_cb",
                prefix + "gen_http_p99_ms",
                prefix + "nic_pps",
            },
        )
        units = {name.removeprefix(prefix): str(s.unit) if "unit" in s else None for name, s in out.items()}
        self.assertEqual(
            units,
            {
                "sp_cores": "core",
                "sp_cores_adj": "core",
                "sendmsg_ns_per_call": "nanosecond",
                "perfpct_bpf_trace_run_": "percent",
                "perf_run_filter_bpf_prog_run_clear_cb": "core",
                "gen_http_p99_ms": "millisecond",
                "nic_pps": None,
            },
        )
        sp = out[prefix + "sp_cores"]
        self.assertEqual(sp.points[0].value, 0.5)
        self.assertEqual(
            sp.tags,
            [
                "git_ref:main",
                "mode:kprobe",
                "variant:A",
                "variant_role:ga",
                "variant_image:datadog/agent",
                "variant_digest:aaaaaaaaaaaa",
            ],
        )
        origin = sp.metadata.origin
        self.assertEqual(
            (origin.origin_product, origin.origin_sub_product, origin.origin_product_detail),
            (ORIGIN_PRODUCT, ORIGIN_CATEGORY, ORIGIN_SERVICE),
        )

    def test_run_tags(self):
        os.environ.update({"CI_COMMIT_REF_NAME": "main", "CI_PIPELINE_ID": "7"})
        tags = metrics.run_tags(MagicMock(), "42", "rounds")
        self.assertEqual(tags, ["git_ref:main", "run_id:42", "run_mode:rounds", "pipeline_id:7"])
        self.assertFalse(any(t.startswith("git_sha:") for t in tags))

    def test_env_tags(self):
        Path("env.json").write_text(json.dumps(ENV_JSON))
        self.assertEqual(
            metrics.env_tags(Path("env.json")),
            [
                "cnm_perf_cluster:usm-loadtest-1",
                "cnm_perf_ami:1.31.0-20261101",
                "cnm_perf_kernel:5.10.0",
                "cnm_perf_kernel:6.1.0",
            ],
        )
        self.assertEqual(metrics.env_tags(Path("missing.json")), [])

    @patch("tasks.libs.cnm_perf_lab.metrics.send_metrics")
    def test_send_batches_and_env_tags(self, send):
        Path("agg.json").write_text(json.dumps(AGG))
        Path("env.json").write_text(json.dumps(ENV_JSON))
        with patch.object(metrics, "BATCH", 3):
            self.assertEqual(metrics.send(Path("."), _variants(), ["git_ref:main"]), 7)
        self.assertEqual([len(c.args[0]) for c in send.call_args_list], [3, 3, 1])
        self.assertIn("cnm_perf_kernel:6.1.0", send.call_args_list[0].args[0][0].tags)


@patch("tasks.libs.cnm_perf_lab.metrics.send_metrics")
@patch("tasks.libs.cnm_perf_lab.submitter.run")
@patch("tasks.libs.cnm_perf_lab.variants.resolve", return_value=(_variants(), None))
class TestRunTask(InTempDir):
    def test_sends_metrics_after_a_run(self, _resolve, run, send):
        os.environ.update({"CI_JOB_ID": "42", "CI_COMMIT_REF_NAME": "main"})

        def fake_run(ctx, spte_dir, args):
            results = Path(args[args.index("--results-dir") + 1])
            (results / "agg.json").write_text(json.dumps(AGG))

        run.side_effect = fake_run
        cnm_perf_lab.run(Context(), spte_dir="/spte")
        args = run.call_args.args[2]
        self.assertEqual(args[args.index("--run-id") + 1], "42")
        self.assertEqual(send.call_count, 1)
        self.assertIn("A datadog/agent@", Path("cnm-perf-lab-refs.txt").read_text())

    def test_no_agg_fails(self, _resolve, _run, send):
        with self.assertRaises(Exit):
            cnm_perf_lab.run(Context(), spte_dir="/spte")
        send.assert_not_called()

    def test_submitter_failure_sends_nothing(self, _resolve, run, send):
        run.side_effect = Exit("the lab run failed", code=1)
        with self.assertRaises(Exit):
            cnm_perf_lab.run(Context(), spte_dir="/spte")
        send.assert_not_called()


class TestJob(unittest.TestCase):
    def setUp(self):
        with open(REPO_ROOT / ".gitlab/test/cnm_perf_lab/cnm_perf_lab.yml") as f:
            self.job = yaml.safe_load(f)["cnm-perf-lab"]

    def test_after_script_cancels_from_the_clone(self):
        script = "\n".join(self.job["after_script"])
        self.assertIn('cd "$CNM_PERF_LAB_SPTE_DIR/loadtest/linux"', script)
        self.assertIn('/.venv/bin/inv" cancel --env "$(cat "$CI_PROJECT_DIR/cnm-perf-lab-env")"', script)
        self.assertIn('--env-table "$CNM_PERF_LAB_ENV_TABLE"', script)  # cancel can't read the stack's outputs
        self.assertIn("|| true", script)
        self.assertIn("export AWS_PROFILE=cnm-perf-lab", script)

    def test_loadgen_repo_is_an_ecr_url(self):
        # The submitter derives the registry and region from it to resolve the latest tag
        repo = self.job["variables"]["CNM_PERF_LAB_LOADGEN_REPO"]
        self.assertRegex(repo, r"^\d{12}\.dkr\.ecr\.[a-z0-9-]+\.amazonaws\.com/usm-loadtest-cnm-perf-loadgen$")

    def test_job_layout(self):
        self.assertEqual(self.job["stage"], "benchmarks")
        self.assertNotIn("resource_group", self.job)
        self.assertIn(".dd_sts_cnm_perf_lab", self.job["extends"])
        self.assertIn("CI_IDENTITIES_GITLAB_ID_TOKEN", self.job["id_tokens"])
