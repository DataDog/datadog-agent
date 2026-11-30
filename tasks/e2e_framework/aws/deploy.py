import os
import subprocess
from typing import Any

from invoke.context import Context
from invoke.exceptions import Exit

from tasks.e2e_framework import tool
from tasks.e2e_framework.deploy import deploy as common_deploy
from tasks.e2e_framework.image_pull import agent_qa_ecr_credential, agent_sandbox_ecr_credential


def deploy(
    ctx: Context,
    scenario_name: str,
    config_path: str | None = None,
    key_pair_required: bool = False,
    app_key_required: bool = False,
    stack_name: str | None = None,
    pipeline_id: str | None = None,
    install_agent: bool | None = None,
    install_installer: bool | None = None,
    install_workload: bool | None = None,
    agent_version: str | None = None,
    debug: bool | None = False,
    extra_flags: dict[str, Any] | None = None,
    use_fakeintake: bool | None = False,
    deploy_job: str | None = None,
    full_image_path: str | None = None,
    cluster_agent_full_image_path: str | None = None,
    agent_flavor: str | None = None,
    agent_config_path: str | None = None,
    agent_env: str | None = None,
    helm_config: str | None = None,
    local_package: str | None = None,
    pulumi_extra_args: tuple[str, ...] = (),
    pulumi_env: dict[str, str] | None = None,
    needs_agent_containers: bool = True,
    extra_image_paths: list[str | None] | None = None,
    no_app_key: bool = False,
) -> str:
    """
    extra_image_paths are the images of the scenarios deploying several Agents, like benchmarkeks, whose registries
    need pull credentials just like those of full_image_path and cluster_agent_full_image_path.
    """
    from pydantic_core._pydantic_core import ValidationError

    from tasks.e2e_framework import config

    flags = extra_flags if extra_flags else {}

    try:
        cfg = config.get_local_config(config_path)
    except ValidationError as e:
        raise Exit(f"Error in config {config.get_full_profile_path(config_path)}:{e}") from e

    # Keep ~/.aws/config in sync: add the SSO profile if it's missing (e.g. after a role
    # rename like account-admin -> account-admin-8h). No-op if already present.
    from tasks.e2e_framework.setup.aws import setup_aws_sso_config

    setup_aws_sso_config(cfg, interactive=False)

    awsKeyPairName = cfg.get_aws().keyPairName

    flags["ddinfra:aws/defaultKeyPairName"] = awsKeyPairName
    aws_account = cfg.get_aws().get_account()
    flags.setdefault("ddinfra:env", "aws/" + aws_account)

    # Verify image deployed and not outdated in s3
    if deploy_job is not None and pipeline_id is not None:
        cmd = f"inv -e e2e.check-s3-image-exists --pipeline-id={pipeline_id} --deploy-job={deploy_job}"
        cmd = tool.get_aws_wrapper(aws_account) + cmd
        output = ctx.run(cmd, warn=True)

        # The command already has a traceback
        if not output or output.return_code != 0:
            raise Exit(code=1)

    if cfg.get_aws().teamTag is None or cfg.get_aws().teamTag == "":
        raise Exit(
            "Error in config, missing configParams.aws.teamTag. Run `inv setup` again and provide a valid team name"
        )

    if key_pair_required and cfg.get_options().checkKeyPair:
        _check_key_pair(awsKeyPairName)

    if needs_agent_containers:
        flags.update(_image_pull_flags(ctx, full_image_path, cluster_agent_full_image_path, *(extra_image_paths or [])))
    return common_deploy(
        scenario_name,
        config_path,
        app_key_required,
        stack_name,
        pipeline_id,
        install_agent,
        install_installer,
        install_workload,
        agent_version,
        debug,
        flags,
        use_fakeintake,
        full_image_path,
        cluster_agent_full_image_path,
        agent_flavor,
        agent_config_path,
        agent_env,
        helm_config,
        local_package,
        pulumi_extra_args=pulumi_extra_args,
        pulumi_env=pulumi_env,
        no_app_key=no_app_key,
    )


def _image_pull_flags(ctx: Context, *images: str | None) -> dict[str, Any]:
    """Pull secret flags for the cluster: agent-qa always, plus agent-sandbox when an image lives there."""
    from pydantic import SecretStr

    creds = [c for c in (agent_qa_ecr_credential(ctx), agent_sandbox_ecr_credential(ctx, *images)) if c is not None]
    if not creds:
        return {}
    registries, usernames, passwords = zip(*creds, strict=True)
    return {
        "ddagent:imagePullRegistry": ",".join(registries),
        "ddagent:imagePullUsername": ",".join(usernames),
        "ddagent:imagePullPassword": SecretStr(",".join(passwords)),
    }


def _check_key_pair(key_pair_to_search: str | None):
    if key_pair_to_search is None or key_pair_to_search == "":
        raise Exit("This scenario requires to define 'defaultKeyPairName' in the configuration file")
    output = subprocess.check_output(["ssh-add", "-L"])
    key_pairs: list[str] = []
    output = output.decode("utf-8")
    for line in output.splitlines():
        parts = line.split(" ")
        if parts:
            key_pair_path = os.path.basename(parts[-1])
            key_pair = os.path.splitext(key_pair_path)[0]
            key_pairs.append(key_pair)

    if key_pair_to_search not in key_pairs:
        raise Exit(
            f"Your key pair value '{key_pair_to_search}' is not find in ssh-agent. "
            + f"You may have issue to connect to the remote instance. Possible values are \n{key_pairs}. "
            + "You can skip this check by setting `checkKeyPair: false` in the config"
        )
