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


def forget_dead_vm(ctx, name: str) -> bool:
    """If the environment's VM is gone, removes what depended on it from the state; returns whether it did."""
    from tasks.e2e_framework import tool

    names = tool.pulumi_stack_names(ctx)
    # The Go side prefixes the stack name with its own owner id, which isn't always the one the tasks compute.
    matches = [n for n in names if n == name or n.endswith("-" + name)]
    if len(matches) != 1:
        print(f"recover: {len(matches)} stacks for environment {name} among: {', '.join(names) or 'none'}")
        return False
    stack = matches[0]
    exported = tool.pulumi_json(ctx, "stack export", stack=stack, warn=True)
    if not exported:
        print(f"recover: could not export {stack}")
        return False
    deployment = exported["deployment"]
    resources = deployment.get("resources") or []
    instances = [r for r in resources if r["type"] == "aws:ec2/instance:Instance" and r.get("id")]
    remote = [r for r in resources if r["type"].startswith("command:remote:")]
    remote += [
        op["resource"]
        for op in deployment.get("pending_operations") or []
        if op["resource"]["type"].startswith("command:remote:")
    ]
    # Remote commands without a live instance are orphans too, e.g. after a destroy that failed halfway.
    alive = [r["id"] for r in instances if _instance_alive(ctx, r["id"])]
    print(
        f"recover: {len(resources)} resources, instances {[r['id'] for r in instances]} (alive: {alive}), {len(remote)} remote commands"
    )
    if not remote or (instances and len(alive) == len(instances)):
        return False

    print(
        f"The VM of environment {name} is gone (test-infra-cleaner deletes idle instances): dropping its remote "
        "commands from the state, so that nothing runs against its old IP, now someone else's."
    )
    dropped = remote
    deployment["resources"] = [r for r in resources if not r["type"].startswith("command:remote:")]
    deployment["pending_operations"] = [
        op
        for op in (deployment.get("pending_operations") or [])
        if not op["resource"]["type"].startswith("command:remote:")
    ]
    fd, path = tempfile.mkstemp(prefix="staging-lite-state-", suffix=".json")
    try:
        with os.fdopen(fd, "w") as f:
            json.dump(exported, f)
        tool.run_pulumi(ctx, f"stack import --file {path}", stack=stack)
    finally:
        os.remove(path)
    # Drops the instance and whatever else the cleaner took; the other resources stay to be updated or destroyed.
    tool.run_pulumi(ctx, "refresh --yes --skip-preview --clear-pending-creates", stack=stack, hide="stdout")
    print(f"Dropped {len(dropped)} remote commands; the next `up` recreates the VM and the kind cluster.")
    return True
