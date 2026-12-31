# Embedded supervisor for the Agent image

The Linux Agent image runs its processes under `dd-procmgrd`, the Datadog process manager,
instead of s6.

## Entrypoint selection

When `ENTRYPOINT` is not set, `/opt/entrypoints/_default` runs
`/opt/entrypoints/procmgr-all-in-one` if `dd-procmgrd` is executable and the marker
`/opt/datadog-agent/processes.d/aio/.procmgr-default` exists. Otherwise it runs
`s6-all-in-one`. When `agent-ddot` copies these entrypoints onto an older base that has the
catalog but not the marker, that base stays on s6. A command that runs `/bin/entrypoint.sh`,
including through a wrapper, selects the same entrypoint when `ENTRYPOINT` is not set.

`procmgr-all-in-one` runs the cont-init scripts, then execs `dd-procmgrd`. When there are
custom services or shipped `down` files, it first stages a copy of the catalog and the
custom services. Otherwise the daemon reads the catalog in the image. The daemon is PID 1,
or the main process when the container uses `pid: host`.

## Processes

Each process starts only when its binary is in the image and its configuration gate, if it has one, is open.
A closed gate shows as `Skipped` with the reason.

| Process | Binary | Starts when |
|---------|--------|-------------|
| `datadog-agent` | `agent` | Always. It is critical: when it exits, the container exits |
| `datadog-agent-trace` | `trace-loader`, then `trace-agent` | `apm_config.enabled` or `apm_config.error_tracking_standalone.enabled` |
| `datadog-agent-process` | `process-agent` | Any `process_config` collection or discovery setting, or `network_config.enabled` or `system_probe_config.enabled` in `system-probe.yaml` |
| `datadog-agent-sysprobe` | `system-probe` | `network_config.enabled`, `system_probe_config.enabled` or `runtime_security_config.enabled` in `system-probe.yaml`, or `software_inventory.enabled`, unless `system_probe_config.external` is set |
| `datadog-agent-security` | `security-agent` | `compliance_config.enabled` or `runtime_security_config.enabled` |
| `datadog-agent-otel` | `otel-agent` | Always. `otel-agent` exits 0 on its own when `otelcollector.enabled` is false. A missing or invalid `otel-config.yaml` fails before that check, so the process restarts every 2 seconds even when disabled. Add `/etc/services.d/otel/down` to keep it stopped |
| `datadog-agent-data-plane` | `agent-data-plane` | `data_plane.enabled`, on by default (see [Agent Data Plane and DogStatsD](#agent-data-plane-and-dogstatsd)) |
| `datadog-agent-par` | `privateactionrunner` | `private_action_runner.enabled` |
| `datadog-agent-par-control` | `par-control` | The environment variable `DD_PRIVATE_ACTION_RUNNER_SPLIT_ENABLED` is `true` (the YAML key is not read in the container), unless `fips.enabled` is set |
| `datadog-agent-action-executor` | `privateactionrunner` | Never at boot. `par-control` starts it on demand |

Auxiliary processes restart after a non-zero exit or a signal. The first wait is 2 seconds.
The delay doubles up to 60 seconds while the process exits within 1 second of starting, and
returns to 2 seconds after a run of at least 1 second. A process that exits 0 stays stopped.
`datadog-agent-par-control` backs off up to 300 seconds and returns to 2 seconds only after a
run of at least 60 seconds, so repeated bootstrap failures keep backing off instead of restarting
it every few seconds.
The burst limit is 5 restarts in 10 seconds. With these delays, a crash loop does not reach it,
so automatic restarts continue, up to 60 seconds apart (300 seconds for `datadog-agent-par-control`).
`datadog-agent-otel` and `datadog-agent-data-plane` always restart 2 seconds after a failure with
no backoff and no burst limit, and still stay stopped on exit 0.
`datadog-agent` and `datadog-agent-action-executor` never restart.

`datadog-agent-data-plane` starts through `/opt/entrypoints/agent-data-plane`, which removes the
Agent's jemalloc from `LD_PRELOAD` and keeps every other entry.

Every process inherits the container `PATH`, except `datadog-agent-par-control` and `datadog-agent-action-executor`, which pin a narrower `PATH`. `DD_PM_*` variables are not passed to the processes, except `DD_PM_SOCKET_PATH`.

By default, `procmgr-all-in-one` binds `/var/run/datadog-procmgrd/dd-procmgrd.sock`, which is
a container-private `VOLUME` in the image (writable under `docker run --read-only`, writable on
Kubernetes `readOnlyRootFilesystem: true` pods when the container runtime honors image `VOLUME`
declarations such as containerd by default, and isolated from host bind mounts on
`/opt/datadog-agent/run`). If `/var/run/datadog-procmgrd` is missing or not writable (for
example on Kubernetes runtimes that ignore image `VOLUME` declarations, such as CRI-O with
`image_volumes=mkdir` or `ignore`, or when mounted read-only), the entrypoint logs a warning and
falls back to `/opt/datadog-agent/run/dd-procmgrd.sock`. Mount a private `emptyDir` at
`/var/run/datadog-procmgrd` on such pods to keep the socket on the default path, or set
`DD_PM_SOCKET_PATH` to choose a specific path. The Cluster Agent sidecar injector does not mount
this path, so injected read-only sidecars on such runtimes use the fallback socket.

## Agent Data Plane and DogStatsD

`data_plane.enabled` defaults to true, and when it is true the core Agent hands DogStatsD to Agent
Data Plane (ADP) instead of listening itself. In a container, the default only holds when the
entrypoint starts ADP next to the core Agent. `procmgr-all-in-one` (the default) and
`s6-all-in-one` then export `DOCKER_DD_DATA_PLANE_SUPERVISED=true` to every process.

- `procmgr-all-in-one` sets it when the `agent-data-plane` binary is in the image and its catalog
  entry has a top-level `auto_start: true` line, unless `/etc/services.d/data-plane/down` holds ADP
  stopped. A replaced catalog entry must keep that line as written (a `#` comment can follow) and
  not name `auto_start` anywhere else, except in comment lines. Otherwise the core Agent keeps
  DogStatsD. The rest of the entry is not validated: if `dd-procmgrd` rejects it, nothing serves
  DogStatsD. The entrypoint ignores a value set on the container.
- `s6-all-in-one` sets it when the image has a runnable `data-plane` service without a `down` file.

Every other launch keeps `data_plane.enabled` defaulting to false, so the core Agent keeps
DogStatsD: `ENTRYPOINT=agent`, `ENTRYPOINT=clusterchecks-agent`, a custom `agent run` command (as
Helm and the Datadog Operator use), and the experimental `simple-all-in-one` entrypoint. The
Windows container image doesn't set the variable either. An explicit `data_plane.enabled` always
wins, for example `DD_DATA_PLANE_ENABLED=true` when ADP runs in its own container, or
`DD_DATA_PLANE_ENABLED=false` to keep DogStatsD in the core Agent.

With `remote_agent.registry.enabled: false` and `data_plane.enabled` left at its default, the core
Agent keeps DogStatsD, but ADP can restart every 2 seconds without a limit. Set
`DD_DATA_PLANE_ENABLED=false` in that case.

Commands started with `docker exec` or `kubectl exec` don't inherit the entrypoint's environment,
so they don't see `DOCKER_DD_DATA_PLANE_SUPERVISED`. The DogStatsD diagnostic commands
(`agent dogstatsd`, `dogstatsd-capture`, `dogstatsd-replay`, `dogstatsd-stats`) then run against
the core Agent's idle DogStatsD instead of reporting that ADP serves it, so they return empty
results. Run them through `agent-data-plane` instead.

## Shipped down files

A `down` file in a shipped directory under `/etc/services.d/` holds its catalog process
stopped at start. The entrypoint stages a copy of the catalog in a directory for each launch,
sets `auto_start` to `false` in the copy, and gives that copy to `dd-procmgrd`. Only
`dd-procmgr start <process>` runs the process. For `data-plane`, the `down` file, or
a catalog entry without the `auto_start: true` line described above, also makes
`data_plane.enabled` default to false, so starting it by hand also needs
`DD_DATA_PLANE_ENABLED=true` on the container. The directories are `data-plane`, `otel`,
`privateactionrunner`, `process`, `security`, `sysprobe`, and `trace`. `privateactionrunner`
covers `datadog-agent-par` and `datadog-agent-par-control`. The `agent` down file is ignored
with a warning, because the core Agent always starts. A catalog file replaced in a derived
image must keep a top-level `auto_start: true` or `auto_start: false` line (a YAML boolean,
optionally followed by a `#` comment), or startup stops with an error when its `down` file is
present.

An explicit `data_plane.enabled: true` (or `DD_DATA_PLANE_ENABLED=true`) still hands DogStatsD to
ADP, so with ADP held down by its `down` file nothing serves UDP 8125. To keep DogStatsD in the core
Agent, set `DD_DATA_PLANE_ENABLED=false`. The legacy `DD_ADP_ENABLED=true` also stops the core Agent
from serving DogStatsD, even with `DD_DATA_PLANE_ENABLED=false`, so unset it too.

## Staged catalog

Whenever a shipped `down` file or a custom service is present, `dd-procmgrd` runs from a
per-launch staged copy of the catalog. While staged, `dd-procmgr reload` re-reads the staged
copy, so later edits to `processes.d/aio` or `/etc/services.d/` take effect only after a
container restart.

The staging directory is created in the first suitable parent of `${TMPDIR:-/tmp}` or
`/var/run/datadog-procmgr-staging`: writable for shipped `down` files alone, and writable and
executable when custom services are present (so `noexec` mounts fall through). A parent is
suitable only when every directory on its resolved path is owned by `root` or the entrypoint's
user, and no other user can write to any of them unless it is sticky. The copies go under the
resolved path, so a symlink cannot redirect them after the check. Other parents are skipped, so
the `dd-agent`-owned `/var/run/s6` and `/opt/datadog-agent/run` are never used for staging.
`dd-procmgrd` removes the directory on a graceful stop when its parent is owned by the daemon user
or `root` and is private or sticky (for example, a sticky `/tmp`). After a `SIGKILL`, it stays
until the filesystem or volume is removed. When the directory is eligible for removal on a graceful
stop, shutdown waits up to 5 seconds, shared with the removal, for the process group of each child
to empty. It keeps the directory if a process in one of those groups is still running when that
time runs out, or if too little of that time is left for the removal to start. If the removal
itself runs past that time, the daemon stops waiting and exits, so part of the directory may already
be removed. A process that leaves its group (for example with `setsid`) is not waited for.

With `--read-only` and no writable executable `/tmp`, staging uses the `root`-owned sticky volume
at `/var/run/datadog-procmgr-staging` (mode `1777`), which non-root users can also use. A
non-sticky `/tmp` (such as a disk-backed Kubernetes `emptyDir`) is skipped, and so is a `TMPDIR`
inside a directory that other users can write to without the sticky bit. On Kubernetes with a
read-only root filesystem, mount an `emptyDir` at `/var/run/datadog-procmgr-staging` (the Cluster
Agent sidecar injector mounts a memory-backed one automatically when the sidecar profile sets
`readOnlyRootFilesystem: true`). As `root`, the entrypoint sets the sticky bit on that mount at
startup, because a disk-backed `emptyDir` is `0777` without it. For a bind mount, this also sets
the sticky bit on the host directory. Non-root pods have no such step, so they need a sticky mount
provided another way: either `emptyDir: { medium: Memory }` (tmpfs is mounted with mode `1777` and
works for both root and non-root, including under Pod Security Admission `restricted`), or a root
init container (`runAsUser: 0`, `runAsNonRoot: false`) that runs `chmod 1777` on the mount where
cluster policy allows root init containers. Otherwise staging fails and the container exits at
startup. Files in a memory-backed `emptyDir` count towards the container's memory limit.

## Cont-init scripts

Before `dd-procmgrd` starts, the entrypoint copies each regular file in `/etc/cont-init.d/`
(C-locale order) to a staging directory, makes the copies executable, and runs them. The
staging directory is created for each launch, in the first suitable parent of `${TMPDIR:-/tmp}` or
`/var/run/datadog-procmgr-staging` where a probe script can execute, so containers that share the
`/var/run/datadog-procmgr-staging` volume do not remove each other's copies. It is removed after
cont-init, when a script fails, and when the entrypoint receives `SIGTERM` or `SIGINT` during
cont-init. After a `SIGKILL`, it stays until the filesystem it is on is removed: the volume for
`/var/run/datadog-procmgr-staging`, and the container for `/tmp`, unless `/tmp` or `TMPDIR` is a
mount.

- Start each script with a shebang to select the intended interpreter (without one, `/bin/sh`
  runs it on `ENOEXEC`). A failing script stops the container before `dd-procmgrd` starts, with
  the script's exit code.
- Use `90-` to `99-` prefixes for custom scripts that should run after the shipped ones.
- Environment variables exported in cont-init scripts do not propagate to the Agent. Pass
  environment variables through the container configuration instead.
- Scripts run with `S6_KEEP_ENV=1`, so a `#!/usr/bin/with-contenv` shebang sees the container
  environment even with `S6_KEEP_ENV=0`.
- Scripts run in their own session and process group with the default SIGINT and SIGQUIT
  handling. They have no controlling terminal, so `/dev/tty` fails under `docker run -it`.
  Stopping the container during cont-init sends SIGTERM to that process group, including
  children it forked, and the entrypoint waits for them to exit. A child that moves to its own
  process group is not signaled. A script that ignores SIGTERM gets SIGKILL 5 seconds
  later, so the container exits with code 143 before Docker's default 10-second timeout.
  A `docker stop -t` under 5 seconds ends the container first, with code 137.

## Custom services

A directory under `/etc/services.d/` that is not a shipped name and contains a `run` file
starts as a custom service. Its name must start with an ASCII letter or digit, contain only
ASCII letters, digits, `_`, `.`, or `-` (up to 250 characters), and not match a catalog
process. The entrypoint copies the whole directory into the staged catalog (see
[Staged catalog](#staged-catalog)) and runs the copy, so the working directory is the staged
copy, owned by the supervisor user with setuid and setgid bits cleared. The copy does not keep
the source's owner or group, so a custom service is not staged if any entry in its directory is
not readable by other users (a directory must also be searchable by them), for example a 0700
directory or a 0600 file. Symlinks inside the directory are not checked, but `run` is checked
through its link. The staged copy then grants group and other read access, and removes group and other write access. It grants search access on
directories, and group and other execute access to non-directory entries that already had any
execute bit set. The staged `run` file is always made executable with mode 0755.
Setuid and setgid bits are stripped. The entrypoint logs the skipped entry, so keep state and
secrets outside the service directory. Links inside it are copied as links, so a relative link must point inside the
service directory or be replaced by an absolute one. `run` itself is copied as a file. Custom services use `restart: always`
(1 second after every exit, no limit) and run with `S6_KEEP_ENV=1`. A `down` file leaves one
stopped until `dd-procmgr start <name>`.

Not supported: `finish` scripts (not run), `notification-fd`, and nested `log/` directories.
Edits to a shipped service's `run` file have no effect.

## Useful commands

`dd-procmgr` finds the supervisor socket on its own, so plain `docker exec` works:

```
docker exec <container> dd-procmgr list
docker exec <container> dd-procmgr stop datadog-agent-process
docker exec <container> dd-procmgr start datadog-agent-process
```

To restart a process, run `stop` then `start`. Stopping `datadog-agent` exits the container
with code 0, so restart the container instead.

## Exit codes and stopping

- When the core Agent exits, the other processes stop and the container exits with the Agent's
  exit code, or 128 plus the signal number when a signal killed it (137 after `SIGKILL`).
- On `docker stop`, each process gets its `stop_timeout` (90 seconds by default, 70 seconds
  for `datadog-agent-par-control` and `datadog-agent-action-executor`) before it is force-killed. A clean shutdown exits 0. If
  processes are still running when Docker's default 10-second grace period ends, the container
  exits 137.
- `docker stop` during cont-init exits 143. An interrupt (INT) before `dd-procmgrd` starts
  also exits 143.

## Differences from s6

- `finish` scripts, and scripts in `/etc/cont-finish.d/` and `/etc/fix-attrs.d/`, do not run.
- Deleting a shipped `/etc/services.d/<name>` directory does not disable its process. The
  catalog still starts it when its gate is open. To keep a shipped process stopped, add a `down`
  file to its directory instead.
- `S6_*` variables do not control supervision. `s6-svc` and `s6-svstat` do not control
  `dd-procmgrd`. `dd-procmgr` replaces them.
- Start, exit, and restart messages stay in the container output and are no longer appended
  to `/var/log/datadog/init.log`.
- Auxiliary processes other than `datadog-agent-otel`, `datadog-agent-data-plane`, and
  `datadog-agent-par-control` back off up to 60 seconds when they keep exiting within 1 second of
  starting. `datadog-agent-par-control` backs off up to 300 seconds, as it already did under s6 in
  split mode, where the s6 service runs a nested `dd-procmgrd`. s6 restarted the other processes
  every 2 seconds with no limit.

## Rolling back to s6

For this release, set `ENTRYPOINT=s6-all-in-one`. It is an environment variable read by the
image, not Docker's `--entrypoint`. Do not override the container entrypoint or command.

- Docker: `docker run -e ENTRYPOINT=s6-all-in-one ...`
- Compose: `environment: [ENTRYPOINT=s6-all-in-one]`
- ECS: `{"name": "ENTRYPOINT", "value": "s6-all-in-one"}` in the Agent container definition
- Kubernetes: `env: [{name: ENTRYPOINT, value: s6-all-in-one}]`, or the profile `env` override
  for the Agent sidecar

With `readOnlyRootFilesystem: true` on a runtime that does not make image `VOLUME` paths writable
(such as CRI-O with `image_volumes=mkdir` or `ignore`), s6 also needs a writable `emptyDir` at
`/var/run/s6`. The Cluster Agent sidecar injector mounts the `s6` subdirectory of its `agent-tmp`
volume there, separate from the `tmp` subdirectory it mounts at `/tmp`. Other pods on such runtimes
must mount an `emptyDir` themselves.

Images older than the release that added `s6-all-in-one` exit 1 with
`"s6-all-in-one" is not a valid ENTRYPOINT.` when the variable is set. Remove it before
downgrading. s6 will be removed in a future release.
