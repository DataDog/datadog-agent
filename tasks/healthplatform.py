import json
from pathlib import Path

from invoke import task
from invoke.exceptions import Exit

from tasks.libs.healthplatform.discovery import DiscoveryError, classify_repository
from tasks.libs.healthplatform.validation import ValidationError, execute_validation, prepare_validation


@task(
    help={
        "issue": "Issue name, type, ID prefix, or substring",
        "path": "Repository-relative source path",
        "format": "text or json",
    }
)
def classify(_, issue="", path="", format="text"):
    """Trace Agent Health detection, reporting mechanism, and transport from source."""
    if format not in {"text", "json"}:
        raise Exit("--format must be text or json", code=2)
    if not issue and not path:
        raise Exit("Provide --issue or --path", code=2)
    try:
        result = classify_repository(Path.cwd(), issue=issue or None, path=path or None)
    except DiscoveryError as error:
        raise Exit(str(error), code=1) from error
    if format == "json":
        print(json.dumps(result, indent=2, sort_keys=True))
        return
    print(f"Status: {result['status']} (source variants; build constraints are not evaluated)")
    for candidate in result["candidates"]:
        identity = candidate["identity"]
        print(f"\n{identity['name'] or 'Unknown producer'} [{identity['type'] or 'dynamic identity'}]")
        print(f"  Mechanism: {candidate['mechanism']}")
        print(f"  Triggers: {', '.join(candidate['triggers'])}; transports: {', '.join(candidate['transports'])}")
        for evidence in candidate["evidence"]:
            print(f"  {evidence['reference']}")
        for unresolved in candidate["unresolved"]:
            print(f"  Unresolved: {unresolved}")
    for unresolved in result["unresolved"]:
        print(f"Unresolved: {unresolved}")


@task(
    help={
        "issue": "Exact issue name, type, or ID prefix",
        "classification": "DAT-31 classification JSON; computed from this checkout when omitted",
        "contract": "Independently specified behavior contract JSON",
        "revision": "Full candidate Agent Git commit SHA",
        "pipeline_id": "Pinned GitLab artifact pipeline (mutually exclusive with local-package and agent-image)",
        "local_package": "Directory containing exactly one locally built Agent package",
        "agent_image": "Agent image pinned by @sha256 digest",
        "target": "aws-host, aws-docker, or aws-kind; defaults to the existing suite's provisioner",
        "account": "Explicit E2E environment: aws/agent-sandbox or aws/agent-qa",
        "cleanup": "destroy or retain (retained resources remain your responsibility)",
        "package": "Concrete E2E package relative to test/new-e2e, e.g. ./tests/agent-health",
        "suite": "Exact Go suite entry point, e.g. TestDockerPermissionSuite",
        "test": "Exact lifecycle test method, e.g. TestDockerPermissionIssueLifecycle",
        "output_dir": "New or empty output directory for the plan, raw results, log, and report",
        "prepare_only": "Print plan and unresolved prerequisites without provisioning or writing outputs",
    }
)
def validate_e2e(
    _,
    issue="",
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
    prepare_only=False,
):
    """Validate detection and resolution against a pinned Agent using a focused E2E."""
    if not issue:
        raise Exit("Provide --issue", code=2)
    try:
        plan = prepare_validation(
            Path.cwd(),
            issue=issue,
            classification=classification,
            contract=contract,
            revision=revision,
            pipeline_id=pipeline_id,
            local_package=local_package,
            agent_image=agent_image,
            target=target,
            account=account,
            cleanup=cleanup,
            package=package,
            suite=suite,
            test=test,
            output_dir=output_dir,
        )
        if prepare_only:
            print(json.dumps(plan, indent=2, sort_keys=True))
            return
        report = execute_validation(plan)
    except (DiscoveryError, ValidationError, OSError) as error:
        raise Exit(str(error), code=2) from error
    print(json.dumps(report, indent=2, sort_keys=True))
    if report["status"] != "PASS":
        raise Exit(f"Health E2E validation: {report['status']}; report: {plan['outputs']['report']}", code=1)
