"""
Run the CNM agent performance lab on the shared load-test platform in agent-sandbox, from CI.

The scenario (ddoghq/system-probe-test-environments, k8s/cnm-perf) creates one env on a shared EKS cluster (SUT and
client node groups), runs fixed-rate network load against two or three agent variants, measures system-probe CPU and
eBPF cost, uploads the results to S3, and tears the env down. These tasks fill the staging key secret, send a cnm_perf
message to the platform's queue, follow the env's row in its tracker table, and collect the results.
"""

from __future__ import annotations

import json
import math
import os
import shutil
import time
from pathlib import Path

from invoke import Context, Exit, task

REGION = "us-east-1"
ACCOUNT = "376334461865"  # agent-sandbox
CI_ROLE = f"arn:aws:iam::{ACCOUNT}:role/ddbuild-cnm-perf-lab-ci"
CI_ROLE_EXTERNAL_ID = "ddbuild-cnm-perf-lab-ci"
QUEUE_URL = f"https://sqs.{REGION}.amazonaws.com/{ACCOUNT}/usm-loadtest-requests"
ENV_TABLE = "usm-loadtest-envs"
BUCKET = "datadog-cnm-perf-lab"
# The runner reads the agents' staging API key from this secret (JSON with api_key), so the key never travels in the
# message. With CNM_PERF_LAB_STAGING_API_KEY set (dd-sts's shared org 2 staging key, from the CI job), the run fills
# the secret and blanks it when the run ends; KEY_WRITTEN records that, so the cancel task can blank it too.
LAB_KEYS_SECRET = "cnm-perf-lab/staging-keys"
KEY_WRITTEN = Path("cnm-perf-lab-key-written")
MARKER = Path("cnm-perf-lab-env")  # the env name of the submitted run, for the cancel task
TERMINAL_STATUSES = ("inactive", "failed_inactive", "failed")
POLL_S = 30
# The runner Lambda drops a message it can't place (at its concurrency cap, or on any error) without creating a row
CLAIM_TIMEOUT_S = 3 * 60
MAX_RESUBMITS = 6
RESUBMIT_BACKOFF_S = 60
MAX_POLL_ERRORS = 10
# Stop following the run in time to download results and send metrics before RUNNER_SCRIPT_TIMEOUT (6h20m)
WAIT_DEADLINE_S = 6 * 3600 + 5 * 60
CANCEL_WAIT_S = 4 * 60
# Chained role sessions last at most 1 h, and a full run takes about 3 h: re-assume well before expiry
SESSION_REFRESH_S = 45 * 60
METRIC_PREFIX = "cnm_perf_lab"
# Default variant slots for --variants=release: the latest 7.x GA, a fixed anchor (catches regressions that already
# shipped), and main. Each resolves to a digest when the run starts. CNM_PERF_LAB_REF_<A|B|C> overrides a slot.
ANCHOR_VERSION = "7.82.1"
RELEASE_SLOTS = {
    "A": ("ga", None),
    "B": ("anchor", f"datadog/agent:{ANCHOR_VERSION}"),
    "C": ("main", "datadog/agent-dev:nightly-main-py3"),
}
# The lab's own builds (--variants=lab), in the lab ECR. The load generator is resolved at run time from
# LOADGEN_TAG in the lab ECR; CNM_PERF_LAB_LOADGEN_IMAGE, or a loadgen line in --refs, overrides it.
LAB_ECR = f"{ACCOUNT}.dkr.ecr.{REGION}.amazonaws.com/cnm-perf-lab"
LAB_REFS = {
    "A": f"{LAB_ECR}/agent@sha256:3928bea01c0581bbafe4e42d6c28df9579501df94335fb5af01ce8f08f15561d",
    "B": f"{LAB_ECR}/agent@sha256:d67753211104c0d433968e3a626ad5096bec22295c1ef760c5a09d82501f16d2",
    "C": f"{LAB_ECR}/agent@sha256:23448392a5c25828a09b2e0db9ff9c3e671b7eb1b155499441750bc56abfc00c",
}
LOADGEN_REPO = "cnm-perf-lab/loadgen"
LOADGEN_TAG = "latest"


class _Aws:
    """Clients for the CI role, re-assumed every SESSION_REFRESH_S seconds."""

    def __init__(self):
        self._session = None
        self._assumed_at = 0.0

    def client(self, name: str):
        import boto3

        if self._session is None or time.time() - self._assumed_at > SESSION_REFRESH_S:
            creds = boto3.client("sts", region_name=REGION).assume_role(
                RoleArn=CI_ROLE,
                ExternalId=CI_ROLE_EXTERNAL_ID,
                RoleSessionName=f"cnm-perf-lab-{os.environ.get('CI_JOB_ID', 'local')}",
            )["Credentials"]
            self._session = boto3.Session(
                aws_access_key_id=creds["AccessKeyId"],
                aws_secret_access_key=creds["SecretAccessKey"],
                aws_session_token=creds["SessionToken"],
                region_name=REGION,
            )
            self._assumed_at = time.time()
        return self._session.client(name)


def _clear_staging_key(aws: _Aws) -> None:
    if KEY_WRITTEN.exists():
        aws.client("secretsmanager").put_secret_value(
            SecretId=LAB_KEYS_SECRET, SecretString=json.dumps({"api_key": ""})
        )
        KEY_WRITTEN.unlink()
        print(f"blanked {LAB_KEYS_SECRET}")


def _hub_get(url: str, token: str | None = None, method: str = "GET", accept: str | None = None):
    import urllib.request

    # Docker Hub refuses urllib's default user agent
    req = urllib.request.Request(url, method=method, headers={"User-Agent": "datadog-agent-ci/cnm-perf-lab"})
    if token:
        req.add_header("Authorization", f"Bearer {token}")
    if accept:
        req.add_header("Accept", accept)
    return urllib.request.urlopen(req, timeout=30)


def _latest_ga() -> str:
    """The highest 7.x.y tag of datadog/agent on Docker Hub, among the most recently pushed tags."""
    import re

    # Newest first; anonymous requests can't page past 1000 tags, and a new GA is always among the recent ones
    url = "https://hub.docker.com/v2/repositories/datadog/agent/tags?page_size=100&name=7.&ordering=last_updated"
    versions = []
    for _ in range(5):
        page = json.load(_hub_get(url))
        versions += [t["name"] for t in page["results"] if re.fullmatch(r"7\.\d+\.\d+", t["name"])]
        url = page.get("next")
        if not url:
            break
    if not versions:
        raise Exit("no 7.x.y tag found for datadog/agent on Docker Hub", code=1)
    return max(versions, key=lambda v: tuple(int(x) for x in v.split(".")))


def _pin(ref: str) -> str:
    """Resolve a Docker Hub image tag to repo@digest, so a run measures exactly one image. Other registries pass through."""
    if "@sha256:" in ref:
        return ref
    first, _, rest = ref.partition("/")
    if rest and ("." in first or ":" in first or first == "localhost"):
        if first not in ("docker.io", "registry-1.docker.io", "index.docker.io"):
            print(f"warning: {ref} is not on Docker Hub; using it unpinned")
            return ref
        ref = rest
    repo, sep, tag = ref.rpartition(":")
    if not sep or "/" in tag:
        repo, tag = ref, "latest"
    if "/" not in repo:
        repo = f"library/{repo}"
    scope = f"repository:{repo}:pull"
    token = json.load(_hub_get(f"https://auth.docker.io/token?service=registry.docker.io&scope={scope}"))["token"]
    accept = ", ".join(
        [
            "application/vnd.oci.image.index.v1+json",
            "application/vnd.docker.distribution.manifest.list.v2+json",
            "application/vnd.docker.distribution.manifest.v2+json",
        ]
    )
    resp = _hub_get(f"https://registry-1.docker.io/v2/{repo}/manifests/{tag}", token, "HEAD", accept)
    return f"{repo}@{resp.headers['Docker-Content-Digest']}"


def _release_refs() -> dict[str, tuple[str, str, str]]:
    """Variant -> (role, ref as given, pinned ref) for --variants=release."""
    refs = {}
    for variant, (role, default) in RELEASE_SLOTS.items():
        ref = os.environ.get(f"CNM_PERF_LAB_REF_{variant}") or default or f"datadog/agent:{_latest_ga()}"
        refs[variant] = (role, ref, _pin(ref))
        print(f"variant {variant} ({role}): {ref} -> {refs[variant][2]}")
    return refs


def _download_prefix(aws: _Aws, prefix: str, dest: Path) -> None:
    s3 = aws.client("s3")
    root = dest.resolve()
    for page in s3.get_paginator("list_objects_v2").paginate(Bucket=BUCKET, Prefix=prefix):
        for obj in page.get("Contents", []):
            target = (dest / obj["Key"][len(prefix) :]).resolve()
            if not target.is_relative_to(root) or target == root:
                raise Exit(f"refusing to download {obj['Key']} outside {dest}", code=1)
            target.parent.mkdir(parents=True, exist_ok=True)
            s3.download_file(BUCKET, obj["Key"], str(target))


def _fresh_dir(path: Path) -> None:
    """Empty a results directory, so files from an earlier run can't pass for this one's."""
    resolved = path.resolve()
    if resolved == Path.cwd().resolve() or resolved in Path.cwd().resolve().parents:
        raise Exit(f"results_dir {path} would empty the working directory", code=2)
    shutil.rmtree(resolved, ignore_errors=True)
    resolved.mkdir(parents=True)


def _send_lab_metrics(
    agg_path: Path, run_id: str, variant_tags: dict[str, list[str]] | None = None, extra_tags: list[str] | None = None
) -> int:
    """Send the mean of every aggregated metric, per tracer mode and variant, to the Datadog org of the CI."""
    from tasks.libs.common.datadog_api import create_gauge, send_metrics

    agg = json.loads(agg_path.read_text())
    timestamp = int(time.time())
    base_tags = [
        f"run_id:{run_id}",
        f"pipeline_id:{os.environ.get('CI_PIPELINE_ID', 'local')}",
        f"git_sha:{os.environ.get('CI_COMMIT_SHA', 'unknown')[:12]}",
    ] + (extra_tags or [])
    series = []
    for mode, by_mode in agg.items():
        for variant, values in by_mode.get("variants", {}).items():
            tags = base_tags + [f"mode:{mode}", f"variant:{variant}"] + (variant_tags or {}).get(variant, [])
            for name, value in values.items():
                mean = value.get("mean") if isinstance(value, dict) else None
                if isinstance(mean, int | float) and not isinstance(mean, bool) and math.isfinite(mean):
                    series.append(create_gauge(f"{METRIC_PREFIX}.{name}", timestamp, mean, tags))
    for offset in range(0, len(series), 500):
        send_metrics(series[offset : offset + 500])
    return len(series)


def _variant_tags(role: str, ref: str) -> list[str]:
    """Tags for a pinned image; the full repo@sha256:... doesn't survive as a tag value."""
    repo, _, digest = ref.partition("@")
    tags = [f"variant_role:{role}", f"variant_image:{repo}"]
    if digest:
        tags.append(f"variant_digest:{digest.removeprefix('sha256:')[:12]}")
    return tags


def _is_pinned(ref: str) -> bool:
    import re

    return re.search(r"@sha256:[0-9a-f]{64}$", ref) is not None


def _variant_refs(variants: str, refs: str | None) -> tuple[dict[str, tuple[str, str, str]], str | None]:
    """Variant -> (role, ref as given, pinned ref), and the load generator image if one is given.

    --refs lists "<variant> <image ref>" lines (variant A, B, C or loadgen) over the lab's own builds.
    """
    loadgen = os.environ.get("CNM_PERF_LAB_LOADGEN_IMAGE") or None
    if variants == "release" and not refs:
        resolved = _release_refs()
    else:
        resolved = {v: ("lab", ref, ref) for v, ref in LAB_REFS.items()}
    if refs:
        for line in Path(refs).read_text().splitlines():
            key, _, ref = line.split("#", 1)[0].strip().partition(" ")
            ref = ref.strip()
            if not key:
                continue
            if key == "loadgen" and ref:
                loadgen = ref
            elif key in ("A", "B", "C") and ref:
                resolved[key] = ("custom", ref, _pin(ref))
            else:
                raise Exit(f"bad line in {refs}: {line!r}", code=2)
    unpinned = [ref for _, _, ref in resolved.values() if not _is_pinned(ref)]
    if loadgen is not None and not _is_pinned(loadgen):
        unpinned.append(loadgen)
    if unpinned:
        raise Exit(f"images must be pinned by digest (repo@sha256:...): {', '.join(unpinned)}", code=2)
    return resolved, loadgen


def _latest_loadgen(aws: _Aws) -> str:
    """The load generator image LOADGEN_TAG points at, pinned by digest."""
    try:
        details = aws.client("ecr").describe_images(repositoryName=LOADGEN_REPO, imageIds=[{"imageTag": LOADGEN_TAG}])[
            "imageDetails"
        ]
    except Exception as e:
        raise Exit(f"can't resolve {LOADGEN_REPO}:{LOADGEN_TAG}: {e}", code=2) from e
    if not details:
        raise Exit(f"{LOADGEN_REPO}:{LOADGEN_TAG} not found", code=2)
    return f"{LAB_ECR}/loadgen@{details[0]['imageDigest']}"


def _message(
    env_name: str, run_id: str, refs: dict[str, tuple[str, str, str]], loadgen: str, mode: str, check_ndq: bool
) -> dict:
    """The cnm_perf message (LinuxCnmPerfMessage). It names the key's secret; it never carries the key."""
    return {
        "env_name": env_name,
        "run_id": run_id,
        "variants": {v: pinned for v, (_, _, pinned) in refs.items()},
        "variant_labels": {v: f"{role}:{given}" for v, (role, given, _) in refs.items()},
        "api_key_secret": LAB_KEYS_SECRET,
        "results_bucket": BUCKET,
        "mode": mode,
        "loadgen_image": loadgen,
        "check_ndq": check_ndq,
        "site": "datad0g.com",
        "env_type": "cnm_perf",
        "os": "linux",
        "action": "compare-up",
    }


def _submit(aws: _Aws, msg: dict) -> None:
    resp = aws.client("sqs").send_message(QueueUrl=QUEUE_URL, MessageBody=json.dumps(msg, separators=(",", ":")))
    print(f"sent {msg['env_name']} to the load-test queue (message {resp['MessageId']})")


def _get_row(aws: _Aws, env_name: str) -> dict | None:
    from boto3.dynamodb.types import TypeDeserializer

    item = (
        aws.client("dynamodb")
        .get_item(TableName=ENV_TABLE, Key={"env_name": {"S": env_name}}, ConsistentRead=True)
        .get("Item")
    )
    if item is None:
        return None
    deserializer = TypeDeserializer()
    return {k: deserializer.deserialize(v) for k, v in item.items()}


class _Progress:
    """Prints a row's status, error and plan steps as they change."""

    def __init__(self, env_name: str):
        self.env_name = env_name
        self.status = None
        self.error = None
        self.steps: dict[str, str] = {}

    def update(self, row: dict) -> None:
        if row.get("status") != self.status:
            self.status = row.get("status")
            cluster = f" on {row['cluster_name']}" if row.get("cluster_name") else ""
            print(f"{self.env_name}: {self.status}{cluster}")
        if row.get("error_msg") and row["error_msg"] != self.error:
            self.error = row["error_msg"]
            print(f"{self.env_name}: error: {self.error}")
        for step in row.get("steps") or []:
            name, status = step.get("name"), step.get("status")
            if name and self.steps.get(name) != status:
                self.steps[name] = status
                print(f"  step {name}: {status}")


def _wait(aws: _Aws, msg: dict, deadline: float) -> dict:
    """Follow the env's row until it's terminal, resending the message while the runner Lambda drops it."""
    env_name = msg["env_name"]
    progress = _Progress(env_name)
    submitted_at, resubmits, errors = time.time(), 0, 0
    while True:
        if time.time() > deadline:
            raise Exit(f"stopped following {env_name} at the job's deadline (last status {progress.status})", code=1)
        try:
            row = _get_row(aws, env_name)
            errors = 0
        except Exception as e:
            errors += 1
            if errors >= MAX_POLL_ERRORS:
                raise Exit(f"could not read {env_name} from {ENV_TABLE}: {e}", code=1) from e
            print(f"could not read {env_name} from {ENV_TABLE}: {e}")
            time.sleep(POLL_S)
            continue
        if row is not None:
            progress.update(row)
            if row.get("status") in TERMINAL_STATUSES:
                return row
        elif time.time() - submitted_at >= CLAIM_TIMEOUT_S:
            if resubmits >= MAX_RESUBMITS:
                raise Exit(
                    f"the load-test platform never took {env_name}: no row in {ENV_TABLE} within {CLAIM_TIMEOUT_S}s "
                    f"of any of {MAX_RESUBMITS + 1} messages. Its runner Lambda drops messages at its concurrent env "
                    "cap and on errors; see the Lambda's logs",
                    code=1,
                )
            backoff = RESUBMIT_BACKOFF_S * 2**resubmits
            print(
                f"no row for {env_name} after {CLAIM_TIMEOUT_S}s: the runner Lambda dropped it; resending in {backoff}s"
            )
            time.sleep(backoff)
            resubmits += 1
            _submit(aws, msg)
            submitted_at = time.time()
            continue
        time.sleep(POLL_S)


def _outcome(row: dict) -> tuple[bool, str]:
    """Success needs both a clean teardown (inactive) and a clean scenario (cnm_exit ok)."""
    status, cnm_exit = row.get("status"), row.get("cnm_exit")
    return status == "inactive" and cnm_exit == "ok", f"status {status}, cnm_exit {cnm_exit}"


def _env_tags(env_path: Path) -> list[str]:
    """cnm_perf_cluster, cnm_perf_ami and cnm_perf_kernel tags from the run's env.json; missing fields are skipped."""
    try:
        env = json.loads(env_path.read_text())
    except (OSError, ValueError):
        return []
    if not isinstance(env, dict):
        return []

    def value(v) -> str | None:
        if not isinstance(v, str | int | float):
            return None
        return str(v).strip().replace(" ", "_") or None

    kernels = {value(env.get("kernel"))}
    nodes = env.get("kernels") or env.get("nodes") or []
    for node in nodes.values() if isinstance(nodes, dict) else nodes:
        kernels.add(value(node.get("kernel") or node.get("kernel_version")) if isinstance(node, dict) else value(node))
    tags = []
    for name, v in (
        ("cnm_perf_cluster", env.get("cluster") or env.get("cluster_name")),
        ("cnm_perf_ami", env.get("ami_release") or env.get("ami_release_version")),
    ):
        if value(v):
            tags.append(f"{name}:{value(v)}")
    tags += [f"cnm_perf_kernel:{k}" for k in sorted(k for k in kernels if k)]
    return tags


def _collect(aws: _Aws, row: dict, run_id: str, results_dir: str, send_metrics: bool, variant_tags) -> None:
    dest = Path(results_dir)
    _fresh_dir(dest)
    _download_prefix(aws, f"runs/{run_id}/", dest)
    ok, outcome = _outcome(row)
    if not ok:
        error = f": {row['error_msg']}" if row.get("error_msg") else ""
        raise Exit(f"the lab run failed ({outcome}){error}; see {dest}/", code=1)
    if not (dest / "agg.json").exists():
        raise Exit(f"the lab run reported ok but uploaded no agg.json; see {dest}/", code=1)
    if send_metrics:
        sent = _send_lab_metrics(dest / "agg.json", run_id, variant_tags, _env_tags(dest / "env.json"))
        print(f"sent {sent} metrics")


@task(
    help={
        "mode": "smoke (one short window per tracer mode) or rounds (the full Latin-square run)",
        "variants": "release (latest GA, the anchor release and main's nightly) or lab (the lab's own builds)",
        "refs": "Optional REFS.txt (\"<variant> <image ref>\" lines, variant A, B, C or loadgen); overrides --variants",
        "results_dir": "Where to download the run's results (job artifacts)",
        "send_metrics": "Send the aggregated means to Datadog (needs DD_API_KEY)",
    }
)
def run(
    ctx: Context, mode="smoke", variants="release", refs=None, results_dir="cnm-perf-lab-results", send_metrics=True
):
    """Run the CNM agent perf lab on the shared load-test platform and collect the results."""
    if mode not in ("smoke", "rounds"):
        raise Exit("mode must be smoke or rounds", code=2)
    if variants not in ("release", "lab"):
        raise Exit("variants must be release or lab", code=2)
    deadline = time.time() + WAIT_DEADLINE_S
    run_id = os.environ.get("CI_JOB_ID") or f"local-{int(time.time())}"
    env_name = f"cnm-{run_id}"

    resolved, loadgen = _variant_refs(variants, refs)
    aws = _Aws()
    if loadgen is None:
        loadgen = _latest_loadgen(aws)
    Path("cnm-perf-lab-refs.txt").write_text(
        "".join(f"{v} {pinned}\n" for v, (_, _, pinned) in resolved.items()) + f"loadgen {loadgen}\n"
    )
    variant_tags = {v: _variant_tags(role, pinned) for v, (role, _, pinned) in resolved.items()}
    # The net_dev_queue program check only holds for the lab's own builds
    msg = _message(env_name, run_id, resolved, loadgen, mode, check_ndq=variants == "lab" and not refs)

    staging_key = os.environ.get("CNM_PERF_LAB_STAGING_API_KEY")
    if staging_key:
        aws.client("secretsmanager").put_secret_value(
            SecretId=LAB_KEYS_SECRET, SecretString=json.dumps({"api_key": staging_key})
        )
        KEY_WRITTEN.touch()
    else:
        print(f"CNM_PERF_LAB_STAGING_API_KEY not set; the runner uses the key already in {LAB_KEYS_SECRET}")
    try:
        MARKER.write_text(f"{env_name}\n")
        _submit(aws, msg)
        row = _wait(aws, msg, deadline)
        _collect(aws, row, run_id, results_dir, send_metrics, variant_tags)
    finally:
        _clear_staging_key(aws)


def _request_cancel(aws: _Aws, env_name: str) -> None:
    """Set cancel_requested on the env's row, then wait a while for the runner to start tearing it down."""
    deadline = time.time() + CANCEL_WAIT_S
    requested, row, status = False, None, None
    while True:
        try:
            row = _get_row(aws, env_name)
            status = row.get("status") if row else None
            if status in TERMINAL_STATUSES or status == "shutting_down":
                print(f"{env_name} is {status}")
                return
            if row and not requested:
                if row.get("cancel_requested") != "1":
                    # The condition keeps a cancel from creating a row, which would block the Lambda's claim
                    aws.client("dynamodb").update_item(
                        TableName=ENV_TABLE,
                        Key={"env_name": {"S": env_name}},
                        UpdateExpression="SET cancel_requested = :c",
                        ConditionExpression="attribute_exists(env_name)",
                        ExpressionAttributeValues={":c": {"S": "1"}},
                    )
                    print(f"asked {env_name} to stop; the runner tears it down")
                requested = True
        except Exception as e:
            print(f"could not cancel {env_name}: {e}")
        if time.time() >= deadline:
            state = f"still {status}" if row else "has no row yet"
            print(f"{env_name} {state} after {CANCEL_WAIT_S}s; the runner and the platform's cleanup finish teardown")
            return
        time.sleep(15)


@task
def cancel(ctx: Context):
    """Stop a lab run started by `run` (for after_script): the runner then tears its env down. Never fails."""
    aws = _Aws()
    try:
        if MARKER.exists():
            _request_cancel(aws, MARKER.read_text().strip())
        else:
            print("no lab run was submitted")
    except Exception as e:
        print(f"could not cancel the lab run: {e}")
    finally:
        try:
            _clear_staging_key(aws)
        except Exception as e:
            print(f"could not blank {LAB_KEYS_SECRET}: {e}")
