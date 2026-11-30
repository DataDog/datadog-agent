"""
Recovery of an staging-lite stack whose VM is gone.

test-infra-cleaner deletes idle instances of the agent-sandbox account, and an environment left alone for a weekend is
one. Its Pulumi state still holds the remote commands that ran on the VM, with the VM's private IP, which AWS
gives to someone else's instance soon after. Replacing or destroying those commands runs their delete scripts
(e.g. `kind delete cluster`) over SSH against that address. So when the VM is gone, its remote commands are
dropped from the state first, as their effects died with the VM, and a refresh then drops the VM itself.
"""

from __future__ import annotations

import json
import os
import tempfile

from tasks.libs.common.utils import join_command

AWS_PROFILE = "sso-agent-sandbox-account-admin-8h"


def _instance_alive(ctx, instance_id: str) -> bool:
    """Whether the instance still runs. Raises when it can't tell, e.g. on expired SSO: only a VM confirmed gone is repaired."""
    from invoke.exceptions import Exit

    result = ctx.run(
        join_command(
            [
                "aws-vault",
                "exec",
                AWS_PROFILE,
                "--",
                "aws",
                "ec2",
                "describe-instances",
                "--region",
                "us-east-1",
                "--instance-ids",
                instance_id,
                "--query",
                "Reservations[].Instances[].State.Name",
                "--output",
                "text",
            ]
        ),
        hide=True,
        warn=True,
    )
    if result is not None and result.exited == 0:
        return result.stdout.strip() not in ("", "terminated", "shutting-down")
    if result is not None and "InvalidInstanceID.NotFound" in result.stderr:
        return False
    raise Exit(
        f"Could not check whether the VM {instance_id} still exists, so the state is left as is: "
        f"{(result.stderr if result else '').strip()[-300:]}"
    )


def _dependents(resources: list[dict], roots: set[str]) -> set[str]:
    """URNs of `roots` and of every resource that depends on them: a dependency, a property dependency, its parent
    or its provider. Removing a resource without them would leave a state Pulumi rejects."""
    dropped = set(roots)
    changed = True
    while changed:
        changed = False
        for r in resources:
            if r["urn"] in dropped:
                continue
            refs = set(r.get("dependencies") or [])
            for deps in (r.get("propertyDependencies") or {}).values():
                refs.update(deps)
            if r.get("parent"):
                refs.add(r["parent"])
            if r.get("provider"):
                # A provider reference is "<provider URN>::<provider ID>".
                refs.add(r["provider"].rsplit("::", 1)[0])
            if refs & dropped:
                dropped.add(r["urn"])
                changed = True
    return dropped


def forget_dead_vm(ctx, stack: str) -> bool:
    """
    If the VM of the environment's stack is gone, removes from the state the remote commands that ran on it, and
    what depends on them (e.g. the Kubernetes resources of the kind cluster); returns whether it did.

    `stack` is the full stack name, from `staging-lite stack-name`: only that stack is ever repaired.
    """
    from tasks.e2e_framework import tool

    if stack not in tool.pulumi_stack_names():
        return False
    exported = tool.pulumi_json("stack", "export", stack=stack, warn=True)
    if not exported:
        print(f"recover: could not export {stack}")
        return False
    deployment = exported["deployment"]
    resources = deployment.get("resources") or []
    pending = deployment.get("pending_operations") or []
    instances = [r for r in resources if r["type"] == "aws:ec2/instance:Instance" and r.get("id")]
    remote = {r["urn"] for r in resources if r["type"].startswith("command:remote:")}
    remote |= {op["resource"]["urn"] for op in pending if op["resource"]["type"].startswith("command:remote:")}
    # Remote commands without a live instance are orphans too, e.g. after a destroy that failed halfway.
    alive = [r["id"] for r in instances if _instance_alive(ctx, r["id"])]
    print(
        f"recover: {stack}: {len(resources)} resources, instances {[r['id'] for r in instances]} (alive: {alive}), {len(remote)} remote commands"
    )
    if not remote or (instances and len(alive) == len(instances)):
        return False

    print(
        f"The VM of {stack} is gone (test-infra-cleaner deletes idle instances): dropping its remote commands from "
        "the state, so that nothing runs against its old IP, now someone else's."
    )
    dropped = _dependents(resources, remote)
    deployment["resources"] = [r for r in resources if r["urn"] not in dropped]
    deployment["pending_operations"] = [op for op in pending if op["resource"]["urn"] not in dropped]
    fd, path = tempfile.mkstemp(prefix="staging-lite-state-", suffix=".json")
    try:
        with os.fdopen(fd, "w") as f:
            json.dump(exported, f)
        tool.run_pulumi("stack", "import", "--file", path, stack=stack)
    finally:
        os.remove(path)
    # Drops the instance and whatever else the cleaner took; the other resources stay to be updated or destroyed.
    tool.run_pulumi("refresh", "--yes", "--skip-preview", "--clear-pending-creates", stack=stack, capture_output=True)
    print(
        f"Dropped {len(remote)} remote commands and {len(dropped) - len(remote)} resources depending on them; the next `up` recreates the VM and the kind cluster."
    )
    return True
