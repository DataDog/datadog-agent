"""
Tests for tasks/cnm_perf_lab.py. AWS calls go to real boto3 clients wrapped in botocore's Stubber, which rejects any
call whose operation or parameters don't match the service's API model.
"""

import contextlib
import io
import json
import os
import tempfile
import unittest
from pathlib import Path
from unittest.mock import patch

import boto3
from boto3.dynamodb.types import TypeSerializer
from botocore.exceptions import ClientError
from botocore.stub import ANY, Stubber
from invoke import Exit, MockContext

from tasks import cnm_perf_lab as lab

ENV = "cnm-42"
DIGEST = "sha256:" + "a" * 64
# LinuxCnmPerfMessage's fields: the runner Lambda rejects a message with any other field
MESSAGE_FIELDS = {
    "env_name",
    "run_id",
    "variants",
    "variant_labels",
    "api_key_secret",
    "results_bucket",
    "mode",
    "tracer_modes",
    "rounds",
    "pprof_round_s",
    "instance_type",
    "ami_release_version",
    "loadgen_image",
    "check_ndq",
    "cluster_name",
    "keep_alive_minutes",
    "site",
    "env_type",
    "os",
    "action",
}


class _FakeAws:
    """Stands in for lab._Aws: one stubbed client per service, kept across calls like the real one."""

    def __init__(self):
        self.clients, self.stubs = {}, {}
        self.uploads, self.downloads = [], {}
        self.calls = []  # "<service>.<Operation>" in call order, across services
        self.params = []  # (operation, params) in call order

    def client(self, name):
        if name not in self.clients:
            c = boto3.client(name, region_name=lab.REGION, aws_access_key_id="testing", aws_secret_access_key="testing")
            c.meta.events.register("provide-client-params.*.*", self._record(name))
            self.stubs[name] = Stubber(c)
            self.stubs[name].activate()
            if name == "s3":
                # Transfers are s3transfer's business; record them instead
                c.upload_file = lambda path, bucket, key: self.uploads.append((Path(path).read_text(), bucket, key))
                c.download_file = lambda bucket, key, path: Path(path).write_text(self.downloads[key])
            self.clients[name] = c
        return self.clients[name]

    def _record(self, name):
        def record(params, model, **_):
            self.calls.append(f"{name}.{model.name}")
            self.params.append((f"{name}.{model.name}", dict(params)))

        return record

    def stub(self, name):
        self.client(name)
        return self.stubs[name]

    def sent(self):
        return [json.loads(p["MessageBody"]) for op, p in self.params if op == "sqs.SendMessage"]

    def assert_done(self):
        for stub in self.stubs.values():
            stub.assert_no_pending_responses()


def _expect_secret(aws, key):
    aws.stub("secretsmanager").add_response(
        "put_secret_value", {}, {"SecretId": lab.LAB_KEYS_SECRET, "SecretString": json.dumps({"api_key": key})}
    )


LOADGEN_DIGEST = "sha256:" + "c" * 64
LOADGEN = f"{lab.LAB_ECR}/loadgen@{LOADGEN_DIGEST}"


def _expect_loadgen(aws, details=None):
    aws.stub("ecr").add_response(
        "describe_images",
        {"imageDetails": [{"imageDigest": LOADGEN_DIGEST}] if details is None else details},
        {"repositoryName": lab.LOADGEN_REPO, "imageIds": [{"imageTag": lab.LOADGEN_TAG}]},
    )


def _expect_send(aws):
    aws.stub("sqs").add_response("send_message", {"MessageId": "m-1"}, {"QueueUrl": lab.QUEUE_URL, "MessageBody": ANY})


def _expect_row(aws, env=ENV, **fields):
    item = {"env_name": env, **fields} if fields else None
    resp = {"Item": {k: TypeSerializer().serialize(v) for k, v in item.items()}} if item else {}
    aws.stub("dynamodb").add_response(
        "get_item", resp, {"TableName": lab.ENV_TABLE, "Key": {"env_name": {"S": env}}, "ConsistentRead": True}
    )


def _expect_results(aws, prefix, files):
    aws.stub("s3").add_response(
        "list_objects_v2",
        {"Contents": [{"Key": prefix + name} for name in files]},
        {"Bucket": lab.BUCKET, "Prefix": prefix},
    )
    aws.downloads.update({prefix + name: text for name, text in files.items()})


class _InTempDir(unittest.TestCase):
    """Runs in a scratch directory on a fake clock that sleeping advances."""

    def setUp(self):
        self._cwd = os.getcwd()
        self._tmp = tempfile.TemporaryDirectory()
        os.chdir(self._tmp.name)
        self.now = 1_000_000.0

        def sleep(s):
            self.now += s

        for target, fake in (("time.sleep", sleep), ("time.time", lambda: self.now)):
            p = patch(target, side_effect=fake)
            p.start()
            self.addCleanup(p.stop)

    def tearDown(self):
        os.chdir(self._cwd)
        self._tmp.cleanup()


class TestAwsSession(unittest.TestCase):
    def test_assumes_the_ci_role_with_its_external_id_and_refreshes(self):
        sts = boto3.client("sts", region_name=lab.REGION, aws_access_key_id="x", aws_secret_access_key="x")
        creds = {
            "Credentials": {
                "AccessKeyId": "AKIAEXAMPLEEXAMPLE12",
                "SecretAccessKey": "secret",
                "SessionToken": "token",
                "Expiration": "2030-01-01T00:00:00Z",
            }
        }
        expected = {"RoleArn": lab.CI_ROLE, "ExternalId": lab.CI_ROLE_EXTERNAL_ID, "RoleSessionName": "cnm-perf-lab-42"}
        with Stubber(sts) as stub, patch("boto3.client", return_value=sts), patch.dict(os.environ, {"CI_JOB_ID": "42"}):
            stub.add_response("assume_role", creds, expected)
            stub.add_response("assume_role", creds, expected)
            aws = lab._Aws()
            with patch("time.time", return_value=1000.0):
                aws.client("sqs")
                aws.client("dynamodb")  # same session
            with patch("time.time", return_value=1000.0 + lab.SESSION_REFRESH_S + 1):
                aws.client("sqs")  # re-assumed
            stub.assert_no_pending_responses()


class TestMessage(_InTempDir):
    REFS = {"A": ("ga", "datadog/agent:7.86.0", f"datadog/agent@{DIGEST}")}

    def test_fields_match_the_contract(self):
        msg = lab._message(ENV, "42", self.REFS, LOADGEN, "smoke", check_ndq=False)
        self.assertLessEqual(set(msg), MESSAGE_FIELDS)
        self.assertEqual((msg["env_type"], msg["os"], msg["action"]), ("cnm_perf", "linux", "compare-up"))
        self.assertEqual(msg["variants"], {"A": f"datadog/agent@{DIGEST}"})
        self.assertEqual(msg["variant_labels"], {"A": "ga:datadog/agent:7.86.0"})
        self.assertEqual(msg["api_key_secret"], lab.LAB_KEYS_SECRET)
        self.assertEqual(msg["results_bucket"], lab.BUCKET)

    def test_release_variants_skip_the_ndq_check_and_lab_variants_keep_it(self):
        for variants, check_ndq in (("release", False), ("lab", True)):
            aws = _FakeAws()
            _expect_loadgen(aws)
            _expect_send(aws)
            with (
                patch.object(lab, "_Aws", return_value=aws),
                patch.object(lab, "_release_refs", return_value=self.REFS),
                patch.object(lab, "_wait", side_effect=Exit("stop", code=1)),
                patch.dict(os.environ, {"CI_JOB_ID": "42"}),
                self.assertRaises(Exit),
            ):
                os.environ.pop("CNM_PERF_LAB_STAGING_API_KEY", None)
                lab.run(MockContext(), variants=variants)
            (msg,) = aws.sent()
            self.assertEqual(msg["check_ndq"], check_ndq, variants)
            self.assertEqual(msg["loadgen_image"], LOADGEN)
            self.assertEqual(msg["env_name"], ENV)
            self.assertEqual(msg["run_id"], "42")

    def test_refs_override_lab_builds_and_the_load_generator(self):
        loadgen = f"{lab.LAB_ECR}/loadgen@sha256:" + "b" * 64
        Path("refs.txt").write_text(f"# comment\nB datadog/agent@{DIGEST}\n\nloadgen {loadgen}\n")
        refs, got_loadgen = lab._variant_refs("lab", "refs.txt")
        self.assertEqual(got_loadgen, loadgen)
        self.assertEqual(refs["A"], ("lab", lab.LAB_REFS["A"], lab.LAB_REFS["A"]))
        self.assertEqual(refs["B"], ("custom", f"datadog/agent@{DIGEST}", f"datadog/agent@{DIGEST}"))

    def test_refuses_unpinned_images(self):
        Path("refs.txt").write_text("A registry.ddbuild.io/datadog-agent:dev\n")
        with self.assertRaises(Exit):
            lab._variant_refs("lab", "refs.txt")
        with patch.dict(os.environ, {"CNM_PERF_LAB_LOADGEN_IMAGE": "loadgen:latest"}), self.assertRaises(Exit):
            lab._variant_refs("lab", None)


class TestLoadgen(_InTempDir):
    def test_resolves_the_tag_to_a_digest(self):
        aws = _FakeAws()
        _expect_loadgen(aws)
        self.assertEqual(lab._latest_loadgen(aws), LOADGEN)
        aws.assert_done()

    def test_missing_tag_stops_the_run(self):
        aws = _FakeAws()
        _expect_loadgen(aws, details=[])
        with self.assertRaises(Exit):
            lab._latest_loadgen(aws)

    def test_ecr_error_stops_the_run(self):
        aws = _FakeAws()
        aws.stub("ecr").add_client_error("describe_images", "ImageNotFoundException")
        with self.assertRaises(Exit):
            lab._latest_loadgen(aws)

    def test_override_skips_ecr(self):
        pinned = f"{lab.LAB_ECR}/loadgen@sha256:" + "d" * 64
        with patch.dict(os.environ, {"CNM_PERF_LAB_LOADGEN_IMAGE": pinned}):
            _, loadgen = lab._variant_refs("lab", None)
        self.assertEqual(loadgen, pinned)


class TestWait(_InTempDir):
    MSG = {"env_name": ENV}

    def test_follows_the_row_until_it_is_terminal(self):
        aws = _FakeAws()
        _expect_row(aws, status="startup_requested")
        _expect_row(aws, status="testing", cluster_name="usm1", steps=[{"name": "kprobe-r00", "status": "running"}])
        _expect_row(aws, status="testing", cluster_name="usm1", steps=[{"name": "kprobe-r00", "status": "running"}])
        steps = [{"name": "kprobe-r00", "status": "done"}, {"name": "kprobe-r01", "status": "running"}]
        _expect_row(aws, status="testing", cluster_name="usm1", steps=steps)
        _expect_row(aws, status="inactive", cluster_name="usm1", cnm_exit="ok", steps=steps)
        out = io.StringIO()
        with contextlib.redirect_stdout(out):
            row = lab._wait(aws, self.MSG, self.now + 3600)
        aws.assert_done()
        self.assertEqual(row["cnm_exit"], "ok")
        self.assertEqual(
            out.getvalue().splitlines(),
            [
                f"{ENV}: startup_requested",
                f"{ENV}: testing on usm1",
                "  step kprobe-r00: running",
                "  step kprobe-r00: done",
                "  step kprobe-r01: running",
                f"{ENV}: inactive on usm1",
            ],
        )

    def test_resends_a_message_the_lambda_dropped(self):
        aws = _FakeAws()
        for _ in range(lab.CLAIM_TIMEOUT_S // lab.POLL_S + 1):
            _expect_row(aws)  # no row
        _expect_send(aws)
        _expect_row(aws, status="inactive", cnm_exit="ok")
        with contextlib.redirect_stdout(io.StringIO()):
            lab._wait(aws, self.MSG, self.now + 3600)
        aws.assert_done()
        self.assertEqual(aws.calls.count("sqs.SendMessage"), 1)

    def test_gives_up_after_the_last_resend(self):
        sent = []
        with (
            patch.object(lab, "_get_row", return_value=None),
            patch.object(lab, "_submit", side_effect=lambda aws, msg: sent.append(msg)),
            contextlib.redirect_stdout(io.StringIO()),
            self.assertRaises(Exit) as e,
        ):
            lab._wait(_FakeAws(), self.MSG, self.now + lab.WAIT_DEADLINE_S)
        self.assertEqual(len(sent), lab.MAX_RESUBMITS)
        self.assertIn("never took", e.exception.message)

    def test_stops_at_the_deadline(self):
        with (
            patch.object(lab, "_get_row", return_value={"status": "testing"}),
            contextlib.redirect_stdout(io.StringIO()),
            self.assertRaises(Exit) as e,
        ):
            lab._wait(_FakeAws(), self.MSG, self.now + 600)
        self.assertIn("deadline", e.exception.message)

    def test_rides_out_transient_read_errors(self):
        aws = _FakeAws()
        aws.stub("dynamodb").add_client_error("get_item", "ProvisionedThroughputExceededException")
        _expect_row(aws, status="inactive", cnm_exit="ok")
        with contextlib.redirect_stdout(io.StringIO()):
            lab._wait(aws, self.MSG, self.now + 3600)
        aws.assert_done()


class TestOutcome(unittest.TestCase):
    def test_only_a_clean_run_and_teardown_succeed(self):
        for status, cnm_exit, ok in [
            ("inactive", "ok", True),
            ("inactive", "failed:start_workloads", False),
            ("inactive", "cancelled", False),
            ("inactive", "timeout", False),
            ("inactive", None, False),
            ("failed_inactive", "ok", False),
            ("failed", "ok", False),
        ]:
            self.assertEqual(lab._outcome({"status": status, "cnm_exit": cnm_exit})[0], ok, (status, cnm_exit))


class TestEnvTags(_InTempDir):
    def test_tags_from_env_json(self):
        env = {
            "cluster": "usm1",
            "k8s_version": "1.34",
            "ami_release": "1.34.1-20261120",
            "instance_type": "c6i.2xlarge",
            "nodes": {
                "ip-10-0-0-1": {"kernel": "6.1.115-126.197.amzn2023.x86_64"},
                "ip-10-0-0-2": {"kernel": "6.1.115-126.197.amzn2023.x86_64"},
                "ip-10-0-0-3": {"kernel": "6.1.119-129.201.amzn2023.x86_64"},
            },
        }
        Path("env.json").write_text(json.dumps(env))
        self.assertEqual(
            lab._env_tags(Path("env.json")),
            [
                "cnm_perf_cluster:usm1",
                "cnm_perf_ami:1.34.1-20261120",
                "cnm_perf_kernel:6.1.115-126.197.amzn2023.x86_64",
                "cnm_perf_kernel:6.1.119-129.201.amzn2023.x86_64",
            ],
        )

    def test_tolerates_missing_fields_and_files(self):
        self.assertEqual(lab._env_tags(Path("env.json")), [])
        Path("env.json").write_text("not json")
        self.assertEqual(lab._env_tags(Path("env.json")), [])
        Path("env.json").write_text(json.dumps({"cluster_name": "usm2", "kernels": ["6.1.1", None], "nodes": 3}))
        self.assertEqual(lab._env_tags(Path("env.json")), ["cnm_perf_cluster:usm2", "cnm_perf_kernel:6.1.1"])


class TestRun(_InTempDir):
    REFS = {"A": ("ga", "datadog/agent:7.86.0", f"datadog/agent@{DIGEST}")}
    PREFIX = "runs/42/"
    AGG = {"kprobe": {"variants": {"A": {"sp_cores": {"mean": 0.19}, "bad": {"mean": float("nan")}}}}}

    def _run(self, aws, env=None, **kw):
        with (
            patch.object(lab, "_Aws", return_value=aws),
            patch.object(lab, "_release_refs", return_value=self.REFS),
            patch.object(lab, "_latest_loadgen", return_value=LOADGEN),
            patch.dict(os.environ, {"CI_JOB_ID": "42", **(env or {})}),
            contextlib.redirect_stdout(io.StringIO()),
        ):
            if not env:
                os.environ.pop("CNM_PERF_LAB_STAGING_API_KEY", None)
            lab.run(MockContext(), mode="smoke", variants="release", **kw)

    def test_successful_run_collects_results_and_sends_tagged_metrics(self):
        aws = _FakeAws()
        _expect_secret(aws, "k" * 32)
        _expect_send(aws)
        _expect_row(aws, status="testing")
        _expect_row(aws, status="inactive", cnm_exit="ok")
        env = {"cluster": "usm3", "ami_release": "1.34.1-20261120", "nodes": [{"kernel": "6.1.115"}]}
        _expect_results(aws, self.PREFIX, {"agg.json": json.dumps(self.AGG), "env.json": json.dumps(env)})
        _expect_secret(aws, "")
        with patch("tasks.libs.common.datadog_api.send_metrics") as send:
            self._run(aws, env={"CNM_PERF_LAB_STAGING_API_KEY": "k" * 32})
        aws.assert_done()
        (msg,) = aws.sent()
        self.assertNotIn("k" * 32, json.dumps(msg))
        self.assertEqual(lab.MARKER.read_text().strip(), ENV)
        self.assertFalse(lab.KEY_WRITTEN.exists())
        # Filled before the message goes out, blanked once the run is over
        puts = [i for i, c in enumerate(aws.calls) if c == "secretsmanager.PutSecretValue"]
        self.assertLess(puts[0], aws.calls.index("sqs.SendMessage"))
        self.assertGreater(puts[1], aws.calls.index("s3.ListObjectsV2"))
        (series,) = send.call_args.args
        self.assertEqual(len(series), 1)  # the NaN mean is dropped
        tags = series[0]["tags"]
        for tag in ("variant_digest:" + "a" * 12, "cnm_perf_cluster:usm3", "cnm_perf_ami:1.34.1-20261120"):
            self.assertIn(tag, tags)
        self.assertIn("cnm_perf_kernel:6.1.115", tags)
        self.assertTrue(Path("cnm-perf-lab-results/env.json").exists())

    def test_failed_run_downloads_its_results_fails_and_blanks_the_key(self):
        aws = _FakeAws()
        _expect_secret(aws, "k" * 32)
        _expect_send(aws)
        _expect_row(aws, status="inactive", cnm_exit="failed:start_workloads", error_msg="rate below target")
        _expect_results(aws, self.PREFIX, {"status.json": '{"exit": "failed:start_workloads"}'})
        _expect_secret(aws, "")
        with patch("tasks.libs.common.datadog_api.send_metrics") as send, self.assertRaises(Exit) as e:
            self._run(aws, env={"CNM_PERF_LAB_STAGING_API_KEY": "k" * 32})
        aws.assert_done()
        send.assert_not_called()
        self.assertIn("failed:start_workloads", e.exception.message)
        self.assertTrue(Path("cnm-perf-lab-results/status.json").exists())
        self.assertFalse(lab.KEY_WRITTEN.exists())

    def test_blanks_the_key_when_the_message_cannot_be_sent(self):
        aws = _FakeAws()
        _expect_secret(aws, "k" * 32)
        aws.stub("sqs").add_client_error("send_message", "AccessDenied")
        _expect_secret(aws, "")
        with self.assertRaises(ClientError):
            self._run(aws, env={"CNM_PERF_LAB_STAGING_API_KEY": "k" * 32})
        aws.assert_done()
        self.assertFalse(lab.KEY_WRITTEN.exists())

    def test_stale_results_from_an_earlier_run_dont_pass_for_this_one(self):
        # An earlier run left metrics behind; this run reported ok but uploaded none
        stale = Path("cnm-perf-lab-results")
        stale.mkdir()
        (stale / "agg.json").write_text(json.dumps(self.AGG))
        aws = _FakeAws()
        _expect_send(aws)
        _expect_row(aws, status="inactive", cnm_exit="ok")
        _expect_results(aws, self.PREFIX, {"status.json": '{"exit": "ok"}'})
        with patch("tasks.libs.common.datadog_api.send_metrics") as send, self.assertRaises(Exit):
            self._run(aws)
        aws.assert_done()
        send.assert_not_called()
        self.assertFalse((stale / "agg.json").exists())

    def test_download_refuses_keys_outside_the_results_dir(self):
        aws = _FakeAws()
        aws.stub("s3").add_response(
            "list_objects_v2",
            {"Contents": [{"Key": "runs/r/../../escaped"}]},
            {"Bucket": lab.BUCKET, "Prefix": "runs/r/"},
        )
        with self.assertRaises(Exit):
            lab._download_prefix(aws, "runs/r/", Path("out"))
        self.assertFalse(Path("escaped").exists())


class TestCancel(_InTempDir):
    UPDATE = {
        "TableName": lab.ENV_TABLE,
        "Key": {"env_name": {"S": ENV}},
        "UpdateExpression": "SET cancel_requested = :c",
        "ConditionExpression": "attribute_exists(env_name)",
        "ExpressionAttributeValues": {":c": {"S": "1"}},
    }

    def _cancel(self, aws):
        with patch.object(lab, "_Aws", return_value=aws), contextlib.redirect_stdout(io.StringIO()):
            lab.cancel(MockContext())

    def test_no_run_submitted(self):
        aws = _FakeAws()
        self._cancel(aws)
        self.assertEqual(aws.calls, [])

    def test_requests_cancel_and_waits_for_shutdown(self):
        lab.MARKER.write_text(f"{ENV}\n")
        aws = _FakeAws()
        _expect_row(aws)  # not claimed yet
        _expect_row(aws, status="testing")
        aws.stub("dynamodb").add_response("update_item", {}, self.UPDATE)
        _expect_row(aws, status="testing", cancel_requested="1")
        _expect_row(aws, status="shutting_down", cancel_requested="1")
        self._cancel(aws)
        aws.assert_done()

    def test_is_idempotent(self):
        lab.MARKER.write_text(f"{ENV}\n")
        aws = _FakeAws()
        _expect_row(aws, status="testing", cancel_requested="1")  # an earlier cancel set it
        _expect_row(aws, status="shutting_down", cancel_requested="1")
        self._cancel(aws)
        _expect_row(aws, status="inactive", cnm_exit="cancelled", cancel_requested="1")
        self._cancel(aws)
        aws.assert_done()
        self.assertNotIn("dynamodb.UpdateItem", aws.calls)

    def test_leaves_an_ended_run_alone(self):
        lab.MARKER.write_text(f"{ENV}\n")
        aws = _FakeAws()
        _expect_row(aws, status="inactive", cnm_exit="ok")
        self._cancel(aws)
        aws.assert_done()
        self.assertNotIn("dynamodb.UpdateItem", aws.calls)

    def test_never_raises(self):
        lab.MARKER.write_text(f"{ENV}\n")
        lab.KEY_WRITTEN.touch()
        aws = _FakeAws()
        ddb = aws.stub("dynamodb")
        _expect_row(aws, status="testing")
        ddb.add_client_error("update_item", "ConditionalCheckFailedException")
        for _ in range(lab.CANCEL_WAIT_S // 15):
            ddb.add_client_error("get_item", "AccessDeniedException")
        aws.stub("secretsmanager").add_client_error("put_secret_value", "AccessDeniedException")
        self._cancel(aws)
        aws.assert_done()

    def test_blanks_the_staging_key_the_run_wrote(self):
        lab.MARKER.write_text(f"{ENV}\n")
        lab.KEY_WRITTEN.touch()
        aws = _FakeAws()
        _expect_row(aws, status="inactive", cnm_exit="ok")
        _expect_secret(aws, "")
        self._cancel(aws)
        aws.assert_done()
        self.assertFalse(lab.KEY_WRITTEN.exists())


class TestRefs(unittest.TestCase):
    def test_pin(self):
        calls = []

        class Resp:
            headers = {"Docker-Content-Digest": "sha256:" + "d" * 64}

            def read(self):
                return b'{"token": "t"}'

        def hub(url, *args, **kwargs):
            calls.append(url)
            return Resp()

        with patch.object(lab, "_hub_get", side_effect=hub):
            for ref, repo, tag in [
                ("datadog/agent:7.82.1", "datadog/agent", "7.82.1"),
                ("datadog/agent", "datadog/agent", "latest"),
                ("docker.io/datadog/agent:7", "datadog/agent", "7"),
                ("busybox", "library/busybox", "latest"),
            ]:
                self.assertEqual(lab._pin(ref), f"{repo}@sha256:" + "d" * 64)
                self.assertTrue(calls[-1].endswith(f"/v2/{repo}/manifests/{tag}"), calls[-1])
            calls.clear()
            for ref in ("registry.ddbuild.io/datadog-agent:dev", "datadog/agent@sha256:" + "e" * 64):
                self.assertEqual(lab._pin(ref), ref)
            self.assertEqual(calls, [])

    def test_variant_tags(self):
        self.assertEqual(
            lab._variant_tags("ga", "datadog/agent@sha256:" + "c" * 64),
            ["variant_role:ga", "variant_image:datadog/agent", "variant_digest:" + "c" * 12],
        )


if __name__ == "__main__":
    unittest.main()
