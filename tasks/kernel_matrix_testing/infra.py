from __future__ import annotations

import glob
import json
import os
from pathlib import Path
from typing import TYPE_CHECKING, TypedDict, cast

from invoke.context import Context

from tasks.kernel_matrix_testing.config import ConfigManager
from tasks.kernel_matrix_testing.kmt_os import get_kmt_os
from tasks.kernel_matrix_testing.tool import Exit, error, info
from tasks.kernel_matrix_testing.vars import AWS_ACCOUNT
from tasks.libs.common.utils import join_command

if TYPE_CHECKING:
    from tasks.kernel_matrix_testing.types import KMTArchNameOrLocal, PathOrStr, SSHKey, StackOutput

# Common SSH options for all SSH commands
SSH_OPTIONS = {
    # Disable host key checking, the IPs of the QEMU machines are reused and we don't want constant
    # warnings about changed host keys. We need the combination of both options, if we just set
    # StrictHostKeyChecking to no, it will still check the known hosts file and disable some options
    # and print out scary warnings if the key doesn't match.
    "StrictHostKeyChecking": "accept-new",
    "UserKnownHostsFile": "/dev/null",
}

# SSH options to use when we want to use the SSH multiplexer, to avoid reauthentication
SSH_MULTIPLEX_OPTIONS = {
    "ControlMaster": "auto",
    "ControlPersist": "10m",
    "ControlPath": "/tmp/ssh_mux_%h_%p_%r",
}


def ssh_options_command(extra_opts: dict[str, str] | None = None):
    opts = SSH_OPTIONS.copy()
    if extra_opts is not None:
        opts.update(extra_opts)

    return " ".join([f"-o {k}={v}" for k, v in opts.items()])


class LocalCommandRunner:
    @staticmethod
    def run_cmd(ctx: Context, _: HostInstance, cmd: str, allow_fail: bool, verbose: bool):
        res = ctx.run(cmd.format(proxy_cmd=""), hide=(not verbose), warn=allow_fail)
        if res is not None and res.ok:
            return True

        error(f"[-] Failed: {cmd}")
        if allow_fail:
            return False
        if res is not None:
            print_failed(res.stderr)
        raise Exit("command failed")


class RemoteCommandRunner:
    @staticmethod
    def run_cmd(ctx: Context, instance: HostInstance, cmd: str, allow_fail: bool, verbose: bool):
        ssh_key_arg = f"-o IdentitiesOnly=yes -i {instance.ssh_key_path}" if instance.ssh_key_path is not None else ""
        res = ctx.run(
            cmd.format(
                proxy_cmd=f"-o ProxyCommand='ssh {ssh_options_command()} {ssh_key_arg} -W %h:%p ubuntu@{instance.ip}'"
            ),
            hide=(not verbose),
            warn=allow_fail,
        )
        if res is not None and res.ok:
            return True

        error(f"[-] Failed: {cmd}")
        if allow_fail:
            return False
        if res is not None:
            print_failed(res.stderr)
        raise Exit("command failed")


def get_instance_runner(arch: KMTArchNameOrLocal):
    if arch == "local":
        return LocalCommandRunner
    else:
        return RemoteCommandRunner


def print_failed(output: str):
    out = []
    for line in output.split("\n"):
        out.append(f"\t{line}")
    error('\n'.join(out))


class LibvirtDomain:
    def __init__(
        self,
        ip: str,
        domain_id: str,
        tag: str,
        vmset_tags: list[str],
        ssh_key_path: str | None,
        arch: KMTArchNameOrLocal,
        instance: HostInstance,
        user: str = "root",
        gdb_port: int = 0,
    ):
        self.ip = ip
        self.name = domain_id
        self.tag = tag
        self.vmset_tags = vmset_tags
        self.ssh_key = ssh_key_path
        self.instance = instance
        self.arch: KMTArchNameOrLocal = arch
        self.user = user
        self.gdb_port = gdb_port

    def run_cmd(self, ctx: Context, cmd: str, allow_fail=False, verbose=False, timeout_sec=None):
        if timeout_sec is not None:
            extra_opts = {"ConnectTimeout": str(timeout_sec)} | SSH_MULTIPLEX_OPTIONS
        else:
            extra_opts = SSH_MULTIPLEX_OPTIONS

        remote_cmd = join_command(["sudo", "bash", "-c", cmd]) if self.user != "root" else cmd
        ssh_opts = ["ssh"]
        for k, v in (SSH_OPTIONS | extra_opts).items():
            ssh_opts.extend(["-o", f"{k}={v}"])
        ssh_opts.extend(["-o", "IdentitiesOnly=yes", "-i", str(self.ssh_key)])
        # Runners substitute {proxy_cmd} via str.format, so escape literal braces in remote_cmd.
        escaped_remote = join_command([remote_cmd]).replace("{", "{{").replace("}", "}}")
        run = f"{join_command(ssh_opts)} {{proxy_cmd}} {join_command([f'{self.user}@{self.ip}'])} {escaped_remote}"
        return self.instance.runner.run_cmd(ctx, self.instance, run, allow_fail, verbose)

    def _get_rsync_base(self, exclude: PathOrStr | None, verbose=False) -> str:
        exclude_arg = ""
        if exclude is not None:
            exclude_arg = f"--exclude '{exclude}'"

        verbose_arg = "-vP" if verbose else ""
        sudo = "--rsync-path=\"sudo rsync\"" if self.user != "root" else ""

        return f"rsync {sudo} {verbose_arg} -e \"ssh {ssh_options_command({'IdentitiesOnly': 'yes'} | SSH_MULTIPLEX_OPTIONS)} {{proxy_cmd}} -i {self.ssh_key}\" -p -rt --exclude='.git*' {exclude_arg} --filter=':- .gitignore'"

    def copy(
        self,
        ctx: Context,
        source: PathOrStr,
        target: PathOrStr,
        exclude: PathOrStr | None = None,
        verbose: bool = False,
    ):
        # Always ensure that the parent directory exists, rsync creates the rest
        self.run_cmd(ctx, f"mkdir -p {os.path.dirname(target)}", verbose=verbose)

        info(f"[+] Copying (HOST: {source}) => (VM: {target})...")

        run = (
            self._get_rsync_base(exclude, verbose=ctx.config.run["echo"]) + f" {source} {self.user}@{self.ip}:{target}"
        )
        res = self.instance.runner.run_cmd(ctx, self.instance, run, False, verbose)
        if res:
            info(f"[+] Copied (HOST: {source}) => (VM: {target})")

        return res

    def download(
        self,
        ctx: Context,
        source: PathOrStr,
        target: PathOrStr,
        exclude: PathOrStr | None = None,
        verbose: bool = False,
    ):
        run = (
            self._get_rsync_base(exclude, verbose=ctx.config.run["echo"]) + f" {self.user}@{self.ip}:{source} {target}"
        )
        res = self.instance.runner.run_cmd(ctx, self.instance, run, False, verbose)
        if res:
            info(f"[+] (VM: {source}) => (HOST: {target})")
        return res

    def __repr__(self):
        return f"<LibvirtDomain> {self.name} {self.ip}"

    def check_reachable(self, ctx: Context) -> bool:
        return self.run_cmd(ctx, "true", allow_fail=True, timeout_sec=2)


class HostInstance:
    def __init__(self, ip: str, arch: KMTArchNameOrLocal, ssh_key_path: str | None):
        self.ip: str = ip
        self.arch: KMTArchNameOrLocal = arch
        self.ssh_key_path: str | None = ssh_key_path
        self.microvms: list[LibvirtDomain] = []
        self.runner = get_instance_runner(arch)

    def add_microvm(self, domain: LibvirtDomain):
        self.microvms.append(domain)

    def __repr__(self):
        return f"<HostInstance> {self.ip} {self.arch}"


def build_infrastructure(stack: str, ssh_key_obj: SSHKey | None = None):
    stack_output = os.path.join(get_kmt_os().stacks_dir, stack, "stack.output")
    if not os.path.exists(stack_output):
        raise Exit(f"no stack.output file present at {stack_output}")

    with open(stack_output) as f:
        try:
            infra_map: StackOutput = json.load(f)
        except json.decoder.JSONDecodeError as e:
            raise RuntimeError(f"{stack_output} file is not a valid json file") from e

    infra: dict[KMTArchNameOrLocal, HostInstance] = {}
    for arch in infra_map:
        key = ssh_key_obj['path'] if ssh_key_obj is not None else None
        instance = HostInstance(infra_map[arch]["ip"], arch, key)
        for vm in infra_map[arch]["microvms"]:
            # We use the local ddvm_rsa key as the path to the key stored in the pulumi output JSON
            # file refers to the location in the remote instance, which might not be the same as the
            # location in the local machine.
            instance.add_microvm(
                LibvirtDomain(
                    vm["ip"],
                    vm["id"],
                    vm["tag"],
                    vm["vmset-tags"],
                    os.fspath(get_kmt_os().ddvm_rsa),
                    arch,
                    instance,
                    gdb_port=vm.get("gdb-port", 0),
                )
            )

        infra[arch] = instance

    return infra


class AlienVMInfo(TypedDict):
    ip: str
    ssh_key_path: str
    name: str
    arch: str


AlienInfrastructure = list[AlienVMInfo]


def build_alien_infrastructure(alien_vms: Path) -> dict[KMTArchNameOrLocal, HostInstance]:
    with open(alien_vms) as f:
        profile: AlienInfrastructure = json.load(f)

    # lets pretend all VMs are present locally even if they are not, because we just
    # want to bypass the ssh proxying stuff when running commands and copying things
    instance = HostInstance("local", "local", None)
    for vm in profile:
        ssh_user = "root"
        if "ssh_user" in vm:
            ssh_user = vm["ssh_user"]

        instance.add_microvm(
            LibvirtDomain(
                vm["ip"],
                "",
                "",
                [],
                vm["ssh_key_path"],
                cast(KMTArchNameOrLocal, vm["arch"]),
                instance,
                ssh_user,
            )
        )

    return {"local": instance}


def get_ssh_key_name(pubkey: Path) -> str | None:
    parts = pubkey.read_text().split()
    if len(parts) != 3:
        return None
    return parts[2]


def find_ssh_key_files(ssh_dir: PathOrStr = "~/.ssh") -> list[SSHKey]:
    """Return a SSHKey for each public key in ssh_dir, paired with its private key.

    Key names can contain dots (for example `id_rsa_user.name.pub`), so the private key path is
    built by stripping the `.pub` suffix rather than with Path.with_suffix. AWS-created key pairs
    are often saved as `<name>.pem`, which is used when there is no file without an extension.
    """
    keys: list[SSHKey] = []
    for pubkey in sorted(glob.glob(os.path.join(os.path.expanduser(os.fspath(ssh_dir)), "*.pub"))):
        pubkey_path = Path(pubkey)
        base_name = pubkey_path.name[: -len(".pub")]
        privkey = pubkey_path.with_name(base_name)
        pem = privkey.with_name(f"{base_name}.pem")
        if not privkey.is_file() and pem.is_file():
            privkey = pem
        # The .pem fallback only changes the private key path; the key pair name stays the basename.
        key_name = get_ssh_key_name(pubkey_path) or base_name
        keys.append({'path': os.fspath(privkey), 'name': key_name, 'aws_key_name': ''})
    return keys


def get_ssh_agent_key_names(ctx: Context) -> list[str]:
    """Return the key names found in the SSH agent"""
    agent_output = ctx.run("ssh-add -l")
    if agent_output is None or not agent_output.ok:
        raise Exit("Cannot find any keys in the SSH agent")
    output_parts = [line.split() for line in agent_output.stdout.split("\n")]
    return [parts[2] for parts in output_parts if len(parts) >= 3]


def try_get_ssh_key(ctx: Context, key_hint: str | None) -> SSHKey | None:
    """Return a SSHKey object, either using the hint provided
    or using the configuration.

    The hint can either be a file path, a key name or a name of a file in ~/.ssh
    """
    if key_hint is not None:
        checked_paths: list[str] = []
        home = Path.home()
        possible_paths = map(Path, [key_hint, f"{home}/.ssh/{key_hint}", f"{home}/.ssh/{key_hint}.pem"])
        for path in possible_paths:
            checked_paths.append(os.fspath(path))
            if not path.is_file():
                continue

            # Try to get the public key
            if path.suffix == '.pub':
                pubkey = path
                privkey = path.with_suffix("")
            else:
                # Try replacing and adding the .pub suffix
                possible_pubkeys = [path.with_suffix(".pub"), Path(f"{os.fspath(path)}.pub")]
                pubkey = next((p for p in possible_pubkeys if p.is_file()), None)
                privkey = path

            keyname = get_ssh_key_name(pubkey) if pubkey is not None else None
            if keyname is None:
                raise Exit(f"Cannot find a key name in {path}")
            return {'path': os.fspath(privkey), 'name': keyname, 'aws_key_name': keyname}

        # Key hint is not a file, see if it's a key name
        for pubkey in glob.glob(os.path.expanduser("~/.ssh/*.pub")):
            privkey = pubkey[:-4]
            checked_paths.append(privkey)
            key_name = get_ssh_key_name(Path(pubkey))
            if key_name == key_hint:
                return {'path': privkey, 'name': key_hint, 'aws_key_name': key_hint}

        # Check if it's a key name that's there in the agent
        agent_keys = get_ssh_agent_key_names(ctx)
        if key_hint in agent_keys:
            return {'path': None, 'name': key_hint, 'aws_key_name': key_hint}

        raise Exit(
            f"Could not find file for ssh key {key_hint}. Looked in {list(possible_paths)}, it's not a path, not a file name nor a key name"
        )

    cm = ConfigManager()
    return cm.config.get("ssh")


def ensure_key_in_agent(ctx: Context, key: SSHKey):
    info(f"[+] Checking that key {key} is in the SSH agent...")
    res = ctx.run(f"ssh-add -l | grep {key['name']}", warn=True)
    if res is None or not res.ok:
        if key['path'] is None:
            raise Exit(f"Key {key} not found in the agent and no path provided to add it")

        info(f"[+] Key {key} not present in the agent, adding it")
        res = ctx.run(f"ssh-add {key['path']}")
        if res is None or not res.ok:
            raise Exit(f"Could not add key {key} to the SSH agent")


def ensure_key_in_ec2(ctx: Context, key: SSHKey):
    info(f"[+] Checking that key {key} is in AWS...")
    res = ctx.run(f"aws-vault exec {AWS_ACCOUNT} -- aws ec2 describe-key-pairs --key-names {key['aws_key_name']}")
    if res is None or not res.ok:
        raise Exit(f"Couldn't retrieve {key} from AWS EC2")
