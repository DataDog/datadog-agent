import json
from pathlib import Path

from invoke import task
from invoke.exceptions import Exit

from tasks.libs.healthplatform.discovery import DiscoveryError, classify_repository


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
