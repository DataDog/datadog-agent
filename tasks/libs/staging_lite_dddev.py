"""
dddev integration of `dda inv staging-lite.*`: an API key for fakeintake to forward with, and a dashboard.

Every call goes through `dd-auth --domain dddev.datadoghq.com`, which provides a short-lived personal access
token. The API key is created with that token rather than asked of dd-auth, which only hands out API keys it
can project from a laptop when it runs in a workspace. The key never reaches stdout: it lives in a 0600 file
next to the environment state, and is deleted from dddev with the environment.
"""

from __future__ import annotations

import json
import os
from pathlib import Path

from invoke.exceptions import Exit

from tasks.libs.common.utils import join_command

DDDEV_DOMAIN = "dddev.datadoghq.com"
DDDEV_URL = "https://dddev.datadoghq.com"

# Runs under dd-auth, which sets DD_APP_KEY (a personal access token) and DD_SITE.
_REQUEST_SCRIPT = r"""
import json, os, sys, urllib.error, urllib.request
req = json.loads(os.environ["STAGING_LITE_REQUEST"])
data = json.dumps(req["body"]).encode() if req.get("body") is not None else None
r = urllib.request.Request("https://api." + os.environ["DD_SITE"] + req["path"], data=data, method=req["method"])
r.add_header("Authorization", "Bearer " + os.environ["DD_APP_KEY"])
r.add_header("Content-Type", "application/json")
try:
    with urllib.request.urlopen(r, timeout=30) as resp:
        status, raw = resp.status, resp.read()
except urllib.error.HTTPError as e:
    status, raw = e.code, e.read()
print(json.dumps({"status": status, "body": raw.decode() or "{}"}))
"""


def _api(ctx, method: str, path: str, body: dict | None = None) -> dict:
    # hide=True: the response to a key creation holds the key itself.
    result = ctx.run(
        join_command(["dd-auth", "--domain", DDDEV_DOMAIN, "--", "python3", "-I", "-c", _REQUEST_SCRIPT]),
        env={"STAGING_LITE_REQUEST": json.dumps({"method": method, "path": path, "body": body})},
        hide=True,
        warn=True,
    )
    if not result or result.return_code != 0:
        raise Exit(f"dd-auth call to {DDDEV_DOMAIN} failed: {result.stderr[-500:] if result else ''}")
    out = json.loads(result.stdout.strip().splitlines()[-1])
    if out["status"] >= 300:
        # Error bodies don't carry secrets; the success body of a key creation does, and is never shown.
        raise Exit(f"{method} {path} on {DDDEV_DOMAIN} returned {out['status']}: {out['body'][:300]}")
    return json.loads(out["body"])


def key_file(state_dir: str, name: str) -> Path:
    return Path(state_dir).expanduser() / f"{name}.dddev-key.json"


def ensure_api_key(ctx, state_dir: str, name: str, owner: str) -> str:
    """Returns the environment's dddev API key, creating it on first use."""
    from tasks.e2e_framework import tool

    path = key_file(state_dir, name)
    if path.exists():
        return json.loads(path.read_text())["key"]
    key_name = f"staging-lite-{owner}-{name}"
    created = _api(ctx, "POST", "/api/v2/api_keys", {"data": {"type": "api_keys", "attributes": {"name": key_name}}})
    data = created["data"]
    path.parent.mkdir(parents=True, exist_ok=True)
    tool.write_secret_file(path, json.dumps({"id": data["id"], "name": key_name, "key": data["attributes"]["key"]}))
    print(f"Created the dddev API key {key_name} (id {data['id']}), stored in {path}")
    return data["attributes"]["key"]


def delete_api_key(ctx, state_dir: str, name: str) -> None:
    path = key_file(state_dir, name)
    if not path.exists():
        return
    info = json.loads(path.read_text())
    try:
        _api(ctx, "DELETE", f"/api/v2/api_keys/{info['id']}")
        print(f"Deleted the dddev API key {info['name']}")
    except Exit as e:
        if "returned 403" in str(e):
            # dddev lets most roles create API keys, but only some delete them: leave it to someone who can,
            # rather than failing every later command on it.
            print(
                f"Your dddev role can't delete API keys: delete {info['name']} in "
                f"{DDDEV_URL}/organization-settings/api-keys?id={info['id']}, or ask a dddev admin to."
            )
        # A 404 means it was already deleted, e.g. from the dddev UI: nothing left to do but forget it.
        elif "returned 404" not in str(e):
            raise
    path.unlink()


def _dashboard_definition() -> dict:
    agent = "$cluster,$version,kube_namespace:datadog"

    def timeseries(title, query, display="line"):
        return {
            "definition": {
                "type": "timeseries",
                "title": title,
                "requests": [{"q": query, "display_type": display}],
            }
        }

    def log_timeseries(title, query):
        return {
            "definition": {
                "type": "timeseries",
                "title": title,
                "requests": [
                    {
                        "response_format": "timeseries",
                        "display_type": "bars",
                        "queries": [
                            {
                                "data_source": "logs",
                                "name": "q",
                                "search": {"query": query},
                                "indexes": ["*"],
                                "compute": {"aggregation": "count"},
                                "group_by": [
                                    {"facet": "status", "limit": 10, "sort": {"aggregation": "count", "order": "desc"}}
                                ],
                            }
                        ],
                        "formulas": [{"formula": "q"}],
                    }
                ],
            }
        }

    return {
        "title": "Staging lite",
        "description": "Agent under test in `dda inv staging-lite` staging-lite environments, forwarded by their fakeintake. "
        "Pick an environment with `cluster` and an Agent image tag with `version`; the command reports link here pre-filtered.",
        "layout_type": "ordered",
        "template_variables": [
            {"name": "cluster", "prefix": "kube_cluster_name", "default": "*"},
            {"name": "version", "prefix": "image_tag", "default": "*"},
        ],
        "widgets": [
            timeseries(
                "Agent containers: CPU (cores)", f"sum:container.cpu.usage{{{agent}}} by {{kube_container_name}}/1e9"
            ),
            timeseries("Agent containers: memory", f"sum:container.memory.usage{{{agent}}} by {{kube_container_name}}"),
            timeseries(
                "Agent container restarts",
                f"sum:kubernetes.containers.restarts{{{agent}}} by {{kube_container_name}}",
                "bars",
            ),
            log_timeseries("Agent logs by status", "$cluster $version kube_namespace:datadog"),
            {
                "definition": {
                    "type": "log_stream",
                    "title": "Agent errors and warnings",
                    "query": "$cluster $version kube_namespace:datadog status:(error OR warn)",
                    "columns": ["kube_container_name", "message"],
                    "indexes": [],
                    "message_display": "expanded-md",
                }
            },
            log_timeseries("Workload logs (environment-* namespaces)", "$cluster kube_namespace:environment-*"),
        ],
    }


def ensure_dashboard(ctx, state_dir: str) -> str:
    """Returns the id of the dashboard, shared by all staging-lite environments of this machine, creating it if needed."""
    from tasks.e2e_framework import tool

    path = Path(state_dir).expanduser() / "dddev-dashboard.json"
    if path.exists():
        dashboard_id = json.loads(path.read_text())["id"]
        # Update it in place, so that its links keep working; recreate it when someone deleted it.
        try:
            _api(ctx, "PUT", f"/api/v1/dashboard/{dashboard_id}", _dashboard_definition())
            return dashboard_id
        except Exit:
            pass
    created = _api(ctx, "POST", "/api/v1/dashboard", _dashboard_definition())
    path.parent.mkdir(parents=True, exist_ok=True)
    tool.write_secret_file(path, json.dumps({"id": created["id"], "url": DDDEV_URL + created["url"]}))
    print(f"Created the dddev dashboard {DDDEV_URL}{created['url']}")
    return created["id"]


LOG_INDEX = "staging-lite"
# Every environment's Agent reports this cluster name prefix (see cmd/staging-lite), which the index filters on.
CLUSTER_PREFIX = "staging-lite-"


def ensure_log_index(ctx) -> None:
    """
    Creates the dddev log index for staging-lite environments, and keeps it before `main`.

    dddev's catch-all `main` index reaches its daily quota most days, after which it drops what it receives until
    its reset at 14:00 UTC. dddev stores each log in the first index whose filter matches, so the staging-lite environments' index
    must come before `main`.
    """
    indexes = _api(ctx, "GET", "/api/v1/logs/config/indexes")
    if not any(i["name"] == LOG_INDEX for i in indexes.get("indexes", [])):
        _api(
            ctx,
            "POST",
            "/api/v1/logs/config/indexes",
            {
                "name": LOG_INDEX,
                "filter": {"query": f"kube_cluster_name:{CLUSTER_PREFIX}*"},
                "daily_limit": 20_000_000,
                "daily_limit_reset": {"reset_time": "14:00", "reset_utc_offset": "+00:00"},
                "num_retention_days": 15,
                "exclusion_filters": [],
            },
        )
        print(f"Created the dddev log index {LOG_INDEX} (kube_cluster_name:{CLUSTER_PREFIX}*, 20M logs/day)")
    order = _api(ctx, "GET", "/api/v1/logs/config/index-order")["index_names"]
    # A just-created index can take a moment to appear in the order: place it ourselves.
    if "main" in order and (LOG_INDEX not in order or order.index(LOG_INDEX) > order.index("main")):
        if LOG_INDEX in order:
            order.remove(LOG_INDEX)
        order.insert(order.index("main"), LOG_INDEX)
        _api(ctx, "PUT", "/api/v1/logs/config/index-order", {"index_names": order})
        print(f"Moved the dddev log index {LOG_INDEX} before main")


# An `up` writes its key well before its state, at the end of provisioning: leave recent keys alone.
_ORPHAN_GRACE_SECONDS = 3 * 3600


def delete_orphan_api_keys(ctx, state_dir: str) -> None:
    """
    Deletes the dddev keys of environments that no longer exist, e.g. destroyed at the end of a `repro`. Best
    effort: a failure here is reported, never fatal to the command that triggered the cleanup.
    """
    import time

    directory = Path(state_dir).expanduser()
    if not directory.is_dir():
        return
    for path in directory.glob("*.dddev-key.json"):
        name = path.name.removesuffix(".dddev-key.json")
        if (directory / f"{name}.json").exists() or time.time() - path.stat().st_mtime < _ORPHAN_GRACE_SECONDS:
            continue
        try:
            delete_api_key(ctx, state_dir, name)
        except Exit as e:
            print(f"Could not delete the dddev API key of {name}, left in {path}: {e}")


def default_state_dir() -> str:
    # Shared with the Go side (cmd/staging-lite), which reads the same variable.
    return os.environ.get("STAGING_LITE_STATE_DIR") or os.path.join(os.path.expanduser("~"), ".cache", "staging-lite")
