"""Plan focused health E2Es and validate evidence emitted by the selected test run."""

import hashlib
import json
import os
import re
import subprocess
import tempfile
import uuid
from datetime import datetime
from pathlib import Path

from tasks.libs.healthplatform.discovery import classify_repository

MARKER = "HEALTHPLATFORM_E2E "
PACKAGE = "./tests/agent-health"
KNOWN_TESTS = {
    "docker_socket_permission": ("TestDockerPermissionSuite", "TestDockerPermissionIssueLifecycle", "aws-host"),
    "docker_socket_unavailable": ("TestDockerPermissionSuite", "TestDockerSocketUnavailableLifecycle", "aws-host"),
    "dogstatsd_go_uds_client_payload_drops": (
        "TestDogStatsDClientDropsSuite",
        "TestDogStatsDClientDropsIssueLifecycle",
        "aws-host",
    ),
    "admission_controller_unreachable": ("TestAdmissionProbeSuite", "TestAdmissionProbeIssueLifecycle", "aws-kind"),
}
DRIVERS = {
    "startup": "Inject before Agent startup; repair configuration and restart to reconcile.",
    "scheduler": "Inject the fault and await the scheduled detector; allow its cadence after remediation.",
    "collector_exec": "Drive the relevant collector check with its IssueAwareCheck reporter installed.",
    "component_event_timer": "Drive the component event or timer, then its identity-linked resolution path.",
    "external": "Drive the actual Python or remote producer through its reporting and resolution adapters.",
    "unknown": "Inspect the producer and author a focused lifecycle test before executing.",
}


class ValidationError(Exception):
    """Validation inputs or evidence cannot be interpreted reliably."""


def _document(value, label):
    if isinstance(value, dict):
        return value
    if not value:
        return None
    try:
        data = json.loads(Path(value).read_text(encoding="utf-8"))
    except (OSError, ValueError) as error:
        raise ValidationError(f"Cannot read {label}: {error}") from error
    if not isinstance(data, dict):
        raise ValidationError(f"{label} must be a JSON object")
    return data


def _text(value):
    return isinstance(value, str) and bool(value.strip())


def _sha(value):
    return isinstance(value, str) and re.fullmatch(r"[0-9a-fA-F]{40}", value) is not None


def _same_revision(expected, actual):
    return (
        isinstance(actual, str)
        and re.fullmatch(r"[0-9a-fA-F]{8,40}", actual) is not None
        and expected.lower().startswith(actual.lower())
    )


def _check_contract(contract, identity, unresolved):
    if contract is None:
        unresolved.append("Provide --contract with the independently specified behavior contract JSON")
        return
    if contract.get("schema_version") != 1:
        unresolved.append("Contract schema_version must be 1")
    issue = contract.get("issue", {})
    expected = contract.get("expected", {})
    if not isinstance(issue, dict) or not isinstance(expected, dict):
        unresolved.append("Contract issue and expected must be objects")
        return
    for key in ("name", "type", "id_prefix"):
        if not _text(issue.get(key)) or issue.get(key) != identity.get(key):
            unresolved.append(f"Contract issue.{key} must match the classified identity")
    for key in ("severity", "category", "source", "location", "resource_type"):
        if not _text(expected.get(key)):
            unresolved.append(f"Contract expected.{key} is required")
    if not isinstance(expected.get("extra"), dict) or expected.get("remediation") is not True:
        unresolved.append("Contract expected requires extra (object) and remediation: true")
    for key in ("trigger", "remediation", "negative_control", "cadence"):
        if not _text(contract.get(key)):
            unresolved.append(f"Contract {key} is required")
    prerequisites = contract.get("config_prerequisites")
    if not isinstance(prerequisites, list) or not all(_text(item) for item in prerequisites):
        unresolved.append("Contract config_prerequisites must be a list of configuration requirements")


def _artifact(pipeline_id, local_package, agent_image, unresolved):
    if sum(bool(item) for item in (pipeline_id, local_package, agent_image)) != 1:
        unresolved.append("Provide exactly one pinned artifact: --pipeline-id, --local-package, or --agent-image")
        return None
    if pipeline_id:
        if not str(pipeline_id).isdecimal():
            unresolved.append("Pipeline ID must be numeric")
        return {"kind": "pipeline", "value": str(pipeline_id)}
    if agent_image:
        if not re.fullmatch(r"[A-Za-z0-9./:_-]+@sha256:[0-9a-f]{64}", agent_image):
            unresolved.append("Agent image must be pinned by an immutable @sha256 digest")
        return {"kind": "image", "value": agent_image}
    directory = Path(local_package).resolve()
    packages = [path for path in directory.iterdir() if path.is_file()] if directory.is_dir() else []
    artifact = {"kind": "local-package", "value": str(directory)}
    if len(packages) != 1 or packages[0].suffix not in {".deb", ".rpm", ".msi", ".pkg"}:
        unresolved.append("Local package must be a directory containing exactly one .deb, .rpm, .msi, or .pkg")
    else:
        artifact.update(file=packages[0].name, sha256=hashlib.sha256(packages[0].read_bytes()).hexdigest())
    return artifact


def prepare_validation(
    root,
    *,
    issue,
    classification="",
    contract="",
    revision="",
    pipeline_id="",
    local_package="",
    agent_image="",
    target="",
    account="",
    cleanup="",
    package="",
    suite="",
    test="",
    output_dir="",
):
    """Build a reviewable plan without provisioning, writing files, or fetching artifacts."""
    root = Path(root).resolve()
    unresolved = []
    classification = _document(classification, "classification")
    if classification is None:
        classification = classify_repository(root, issue=issue)
    contract = _document(contract, "contract")
    candidates = classification.get("candidates", [])
    if (
        classification.get("schema_version") != 1
        or not isinstance(candidates, list)
        or not isinstance(classification.get("revision"), dict)
    ):
        raise ValidationError("Classification must use schema 1 with candidates (list) and revision (object)")
    if classification.get("status") != "matched" or len(candidates) != 1 or not isinstance(candidates[0], dict):
        unresolved.append("Classification must identify exactly one issue; resolve ambiguous or unknown producers")
        candidate = {}
    else:
        candidate = candidates[0]
    identity = candidate.get("identity", {})
    if not isinstance(identity, dict) or not isinstance(candidate.get("triggers", []), list):
        raise ValidationError("Classification identity must be an object and triggers must be a list")
    if any(
        identity.get(key) is not None and not isinstance(identity[key], str) for key in ("name", "type", "id_prefix")
    ):
        raise ValidationError("Classified identity name, type, and ID prefix must be strings or null")
    if not all(isinstance(trigger, str) for trigger in candidate.get("triggers", [])):
        raise ValidationError("Classification triggers must contain strings")
    if issue.casefold() not in {str(identity.get(key, "")).casefold() for key in ("name", "type", "id_prefix")}:
        unresolved.append("--issue must exactly identify the classified name, type, or ID prefix")
    _check_contract(contract, identity, unresolved)
    if not _sha(revision):
        unresolved.append("Provide --revision as the candidate's full 40-character Git commit")
    classified_revision = classification.get("revision", {}).get("commit")
    if not _sha(classified_revision) or classified_revision.lower() != revision.lower():
        unresolved.append("Classification revision must equal the candidate revision; classify that checkout first")
    artifact = _artifact(pipeline_id, local_package, agent_image, unresolved)
    known = KNOWN_TESTS.get(identity.get("type"))
    selection = contract.get("test", {}) if contract else {}
    if not isinstance(selection, dict):
        raise ValidationError("Contract test must be an object")
    selection = {
        "package": package or selection.get("package", PACKAGE),
        "suite": suite or selection.get("suite", known[0] if known else ""),
        "test": test or selection.get("test", known[1] if known else ""),
        "target": target or selection.get("target", known[2] if known else ""),
    }
    if not all(isinstance(value, str) for value in selection.values()):
        raise ValidationError("Test package, suite, test, and target must be strings")
    if not re.fullmatch(r"\./tests/[A-Za-z0-9_/-]+", selection["package"]):
        unresolved.append("Test package must be one concrete ./tests/... package (no wildcards)")
    test_path = (root / "test/new-e2e" / selection["package"]).resolve()
    if not test_path.is_relative_to(root / "test/new-e2e/tests") or not test_path.is_dir():
        unresolved.append("Selected test package does not exist inside test/new-e2e/tests")
    for field in ("suite", "test"):
        if not re.fullmatch(r"Test[A-Za-z0-9_]+", selection[field]):
            unresolved.append(f"Provide a concrete {field} Go test name; author a focused E2E if no suite exists")
    if selection["target"] not in {"aws-host", "aws-docker", "aws-kind"}:
        unresolved.append("Provide a supported target: aws-host, aws-docker, or aws-kind")
    if known and selection["suite"] == known[0] and selection["target"] != known[2]:
        unresolved.append("Target does not match the selected existing suite's provisioner")
    if artifact and artifact["kind"] == "image" and selection["target"] == "aws-host":
        unresolved.append("An Agent image cannot pin a host-package suite; provide a pipeline or local package")
    if artifact and artifact["kind"] == "image" and selection["target"] == "aws-docker":
        unresolved.append(
            "aws-docker with an image digest is not runnable: the Docker provisioner's ECR lookup only supports tags; "
            "provide --pipeline-id or select an aws-kind suite that supports the image"
        )
    if artifact and artifact["kind"] == "local-package" and selection["target"] != "aws-host":
        unresolved.append("A local Agent package requires an aws-host suite")
    if account not in {"aws/agent-sandbox", "aws/agent-qa"}:
        unresolved.append("Provide --account=aws/agent-sandbox or aws/agent-qa explicitly")
    if cleanup not in {"destroy", "retain"}:
        unresolved.append("Provide --cleanup=destroy or retain explicitly")
    run_id = uuid.uuid4().hex
    output = Path(output_dir or Path(tempfile.gettempdir()) / f"healthplatform-{run_id}").resolve()
    if not re.fullmatch(r"[A-Za-z0-9_./:\\-]+", str(output)):
        unresolved.append("Output directory must have no spaces or shell metacharacters (E2E runner limitation)")
    outputs = {
        "directory": str(output),
        "plan": str(output / "plan.json"),
        "report": str(output / "report.json"),
        "test_results": str(output / "test-results.jsonl"),
        "runner_log": str(output / "runner.log"),
        "artifacts": str(output / "artifacts"),
    }
    selection["selector"] = f"^{selection['suite']}$ / ^{selection['test']}$".replace(" ", "")
    selection["full_name"] = f"{selection['suite']}/{selection['test']}"
    command = [
        "dda",
        "inv",
        "new-e2e-tests.run",
        "--profile=local",
        f"--targets={selection['package']}",
        f"--run={selection['selector']}",
        f"--result-json={outputs['test_results']}",
        "--max-retries=0",
        "--no-recursive",
        "--configparams=ddagent:fakeintake=true",
        f"--configparams=ddagent:commit_sha={revision[:8]}",
    ]
    if artifact:
        flag = {"pipeline": "pipeline-id", "local-package": "local-package", "image": "agent-image"}[artifact["kind"]]
        if (
            artifact["kind"] == "image"
            and contract
            and isinstance(contract.get("expected"), dict)
            and contract["expected"].get("source") == "cluster-agent"
        ):
            flag = "cluster-agent-image"
        artifact_path = artifact["value"]
        if artifact["kind"] == "local-package" and "file" in artifact:
            artifact_path = str(Path(artifact_path) / artifact["file"])
        command.append(f"--{flag}={artifact_path}")
        if artifact["kind"] == "pipeline":
            command.append(f"--configparams=ddagent:pipeline_id={artifact['value']}")
    if cleanup == "retain":
        command.append("--keep-stack")
    return {
        "schema_version": 1,
        "run_id": run_id,
        "root": str(root),
        "issue": issue,
        "revision": revision,
        "classification": classification,
        "contract": contract,
        "artifact": artifact,
        "test": selection,
        "environment": {"target": selection["target"], "account": account, "cleanup": cleanup},
        "driver": [DRIVERS.get(trigger, DRIVERS["unknown"]) for trigger in candidate.get("triggers", ["unknown"])],
        "outputs": outputs,
        "command": command,
        "unresolved": unresolved,
        "notes": [
            "Existing suites need the opt-in evidence markers to establish PASS; ordinary Go passes are INCONCLUSIVE.",
            "Source classification does not evaluate build constraints or deployment reachability.",
        ],
    }


def _timestamp(value):
    if not isinstance(value, str):
        raise ValidationError("Evidence timestamps must be RFC3339 strings with a timezone")
    try:
        result = datetime.fromisoformat(value.replace("Z", "+00:00"))
    except ValueError as error:
        raise ValidationError(f"Invalid evidence timestamp: {value}") from error
    if result.tzinfo is None:
        raise ValidationError("Evidence timestamp is missing its timezone")
    return result


def _check_issue(issue, state, contract, installed):
    if not isinstance(issue, dict):
        raise ValidationError(f"Missing {state} payload evidence")
    expected = contract["expected"]
    identity = contract["issue"]
    for key in ("name", "type"):
        if issue.get(key) != identity[key]:
            raise ValidationError(f"{state} issue.{key} differs from the behavior contract")
    fields = ("severity", "category", "source", "location", "resource_type") if state == "ACTIVE" else ("category",)
    for key in fields:
        if issue.get(key) != expected[key]:
            raise ValidationError(f"{state} issue.{key} differs from the behavior contract")
    issue_id = issue.get("id", "")
    prefix = identity["id_prefix"]
    if not _text(issue_id) or not (issue_id == prefix or issue_id.startswith(prefix + ":")):
        raise ValidationError(f"{state} issue ID does not match the exact prefix boundary")
    if issue.get("map_key") != issue_id or issue.get("state") != state:
        raise ValidationError(f"{state} map key or lifecycle state is incorrect")
    for key in ("resource_id", "resource_type"):
        if not _text(installed.get(key)) or issue.get(key) != installed[key]:
            raise ValidationError(f"{state} payload does not belong to the installed Agent's resource")
    if state == "RESOLVED":
        return
    extra = issue.get("extra")
    if not isinstance(extra, dict) or any(extra.get(key) != value for key, value in expected["extra"].items()):
        raise ValidationError(f"{state} issue is missing required Extra context")
    remediation = issue.get("remediation", {})
    if (
        not isinstance(remediation, dict)
        or not _text(remediation.get("summary"))
        or not isinstance(remediation.get("steps"), list)
        or not remediation["steps"]
    ):
        raise ValidationError(f"{state} issue is missing remediation content")


def _check_lifecycle(plan, evidence):
    installed = evidence.get("installed", {})
    if not isinstance(installed, dict) or not _same_revision(plan["revision"], installed.get("revision")):
        raise ValidationError("Installed Agent revision does not match the candidate and classification revision")
    if not _text(installed.get("version")) or installed.get("artifact") != plan["artifact"]:
        raise ValidationError("Installed version or artifact provenance is missing or mismatched")
    active, resolved = evidence.get("active"), evidence.get("resolved")
    if active is None or resolved is None:
        return "INCONCLUSIVE", "Missing ACTIVE or RESOLVED payload evidence"
    for payload, state in ((active, "ACTIVE"), (resolved, "RESOLVED")):
        _check_issue(payload, state, plan["contract"], installed)
    if active["id"] != resolved["id"] or active.get("first_seen") != resolved.get("first_seen"):
        raise ValidationError("RESOLVED must refer to the detected ID and the same first_seen instance")
    trigger = _timestamp(evidence.get("trigger_at"))
    remediation = _timestamp(evidence.get("remediation_at"))
    detected = _timestamp(active.get("collected_at"))
    recovered = _timestamp(resolved.get("collected_at"))
    first_seen = _timestamp(active.get("first_seen"))
    if first_seen < trigger.replace(microsecond=0):
        raise ValidationError("Detected issue first_seen predates injection (allowing the store's second precision)")
    if not trigger < detected < remediation < recovered or first_seen > detected:
        raise ValidationError("Payloads must be fresh: trigger < ACTIVE collection < remediation < RESOLVED collection")
    if evidence.get("flushed_after_remediation") is not False or evidence.get("intake_errors") != []:
        raise ValidationError("Intake errors or a post-remediation flush invalidate lifecycle evidence")
    negative = evidence.get("negative_control", {})
    if (
        not isinstance(negative, dict)
        or negative.get("passed") is not True
        or not isinstance(negative.get("payload_count"), int)
        or isinstance(negative.get("payload_count"), bool)
        or negative["payload_count"] < 0
        or not isinstance(negative.get("intake_request_count"), int)
        or isinstance(negative.get("intake_request_count"), bool)
        or negative["intake_request_count"] <= 0
    ):
        raise ValidationError("Negative control requires a passing observation with successful intake requests")
    started = _timestamp(negative.get("started_at"))
    finished = _timestamp(negative.get("finished_at"))
    if not started < finished:
        raise ValidationError("Negative control requires a nonempty observation window")
    for field in ("readiness", "detector"):
        observation = negative.get(field)
        if (
            not isinstance(observation, dict)
            or observation.get("passed") is not True
            or not _text(observation.get("details"))
        ):
            raise ValidationError(f"Negative control requires independent {field} evidence")
        if not started <= _timestamp(observation.get("observed_at")) <= finished:
            raise ValidationError(f"Negative control {field} evidence must be fresh within its observation window")
    return "PASS", "Fresh ACTIVE and RESOLVED payloads identify the same issue instance and installed artifact"


def _output_lines(events):
    buffers = {}
    for event in events:
        if event.get("Action") != "output":
            continue
        output = event.get("Output", "")
        if not isinstance(output, str):
            raise ValidationError("Test output must be a string")
        key = (event.get("Package"), event.get("Test"))
        pending = buffers.get(key, "") + output
        while "\n" in pending:
            line, _, pending = pending.partition("\n")
            yield event, line
        buffers[key] = pending
    if any(MARKER in pending for pending in buffers.values()):
        raise ValidationError("Incomplete evidence marker at the end of test output")


def evaluate_run(plan, events, returncode):
    """Evaluate only the selected test's events from this invocation's test2json stream."""
    full_name = plan["test"]["full_name"]
    suite = plan["test"]["suite"]
    package = "github.com/DataDog/datadog-agent/test/new-e2e/" + plan["test"]["package"].removeprefix("./")
    selected = [event for event in events if event.get("Package") == package]
    relevant = [event for event in selected if event.get("Test") in {suite, full_name}]
    actions = [event.get("Action") for event in relevant if event.get("Test") == full_name]
    report = {
        "schema_version": 1,
        "run_id": plan["run_id"],
        "status": "INCONCLUSIVE",
        "reasons": [],
        "candidate_revision": plan["revision"],
        "classification_revision": plan["classification"].get("revision"),
        "installed": None,
        "artifact": plan["artifact"],
        "test": plan["test"],
        "environment": plan["environment"],
        "outputs": plan["outputs"],
        "returncode": returncode,
        "test_counts": {
            action: sum(event.get("Action") == action for event in selected if event.get("Test"))
            for action in ("run", "pass", "fail", "skip")
        },
        "evidence": [],
    }

    def finish(status, reason):
        report.update(status=status, reasons=[reason])
        return report

    markers = []
    try:
        for event, output in _output_lines(relevant):
            if MARKER not in output:
                continue
            marker = json.loads(output.split(MARKER, 1)[1])
            if not isinstance(marker, dict) or marker.get("schema_version") != 1:
                raise ValidationError("Unsupported evidence schema")
            if marker.get("run_id") != plan["run_id"]:
                raise ValidationError("Evidence belongs to a different invocation")
            if marker.get("event") == "lifecycle" and event.get("Test") != full_name:
                raise ValidationError("Lifecycle evidence must come from the selected test")
            markers.append(marker)
    except (ValueError, ValidationError) as error:
        return finish("INCONCLUSIVE", f"Invalid evidence marker: {error}")
    report["evidence"] = markers
    cleanup = [marker for marker in markers if marker.get("event") == "cleanup"]
    if any(marker.get("event") == "setup_failure" for marker in markers):
        return finish("SETUP_FAILURE", "The suite reported a setup failure; inspect runner.log")
    if any(marker.get("status") == "failed" for marker in cleanup):
        return finish("SETUP_FAILURE", "Cleanup failed; inspect cleanup evidence and restore the environment")
    if returncode:
        return finish("FAIL" if "run" in actions else "SETUP_FAILURE", "The E2E runner exited unsuccessfully")
    if "run" not in actions or "pass" not in actions:
        return finish("INCONCLUSIVE", "The selected test did not execute and pass (zero tests or skipped test)")
    if any(event.get("Action") in {"fail", "skip"} for event in selected):
        return finish("INCONCLUSIVE", "Failed or skipped tests cannot establish validation")
    if not any(event.get("Action") == "pass" and not event.get("Test") for event in selected):
        return finish("INCONCLUSIVE", "Missing successful package completion including teardown")
    lifecycle = [marker for marker in markers if marker.get("event") == "lifecycle"]
    if len(lifecycle) != 1 or len(cleanup) != 1:
        return finish("INCONCLUSIVE", "Exactly one lifecycle marker and one cleanup marker are required")
    report["installed"] = lifecycle[0].get("installed")
    expected_cleanup = "destroyed" if plan["environment"]["cleanup"] == "destroy" else "retained"
    if cleanup[0].get("status") != expected_cleanup or not _text(cleanup[0].get("details")):
        return finish("INCONCLUSIVE", "Cleanup evidence does not confirm the requested policy")
    if markers.index(cleanup[0]) < markers.index(lifecycle[0]):
        return finish("INCONCLUSIVE", "Cleanup was reported before lifecycle validation")
    try:
        status, reason = _check_lifecycle(plan, lifecycle[0])
    except ValidationError as error:
        return finish("FAIL", str(error))
    return finish(status, reason)


def _pipeline_revision(pipeline_id):
    from tasks.libs.ciproviders.gitlab_api import get_gitlab_repo

    try:
        return get_gitlab_repo().pipelines.get(int(pipeline_id)).sha
    except Exception as error:
        raise ValidationError(f"Cannot resolve pinned pipeline {pipeline_id}: {error}") from error


def execute_validation(plan):
    """Run the existing E2E task and retain its log, raw results, plan, and verdict."""
    if plan["unresolved"]:
        raise ValidationError("Unresolved prerequisites: " + "; ".join(plan["unresolved"]))
    output = Path(plan["outputs"]["directory"])
    if output.exists() and any(output.iterdir()):
        raise ValidationError("Output directory must be new or empty; refusing to reuse previous run evidence")
    output.mkdir(parents=True, exist_ok=True)
    Path(plan["outputs"]["plan"]).write_text(json.dumps(plan, indent=2) + "\n", encoding="utf-8")
    events = []
    try:
        artifact = plan["artifact"]
        if artifact["kind"] == "pipeline":
            pipeline_revision = _pipeline_revision(artifact["value"])
            if not _sha(pipeline_revision) or pipeline_revision.lower() != plan["revision"].lower():
                raise ValidationError("Pinned pipeline revision is unknown or differs from the candidate revision")
        if artifact["kind"] == "local-package":
            package = Path(artifact["value"]) / artifact["file"]
            if hashlib.sha256(package.read_bytes()).hexdigest() != artifact["sha256"]:
                raise ValidationError("Local package changed after preparation")
        env = dict(os.environ)
        env.update(
            HEALTHPLATFORM_VALIDATION_RUN_ID=plan["run_id"],
            HEALTHPLATFORM_VALIDATION_PLAN=plan["outputs"]["plan"],
            E2E_ENVIRONMENTS=plan["environment"]["account"],
            E2E_PIPELINE_ID=artifact["value"] if artifact["kind"] == "pipeline" else "",
            E2E_COMMIT_SHA=plan["revision"],
            E2E_OUTPUT_DIR=plan["outputs"]["artifacts"],
            E2E_DEV_MODE=str(plan["environment"]["cleanup"] == "retain").lower(),
            E2E_SKIP_DELETE_ON_FAILURE="false",
            E2E_INIT_ONLY="false",
            E2E_TEARDOWN_ONLY="false",
            E2E_PRE_INITIALIZED="false",
            E2E_DEV_LOCAL="false",
        )
        with Path(plan["outputs"]["runner_log"]).open("w", encoding="utf-8") as log:
            result = subprocess.run(
                plan["command"], cwd=plan["root"], env=env, stdout=log, stderr=subprocess.STDOUT, check=False
            )
        results = Path(plan["outputs"]["test_results"])
        if results.is_file():
            for line in results.read_text(encoding="utf-8").splitlines():
                event = json.loads(line)
                if not isinstance(event, dict):
                    raise ValidationError("Test results contain a non-object event")
                events.append(event)
        report = evaluate_run(plan, events, result.returncode)
    except (OSError, ValueError, ValidationError) as error:
        report = evaluate_run(plan, [], 1)
        report["reasons"] = [str(error)]
    Path(plan["outputs"]["report"]).write_text(json.dumps(report, indent=2) + "\n", encoding="utf-8")
    return report
