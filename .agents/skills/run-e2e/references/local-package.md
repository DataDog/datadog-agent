# Testing a local build

`/doc/how-to/test/e2e/running.md` § "Test with Local Agent Packages" is the procedure. This file
adds only the decisions you have to make as an agent.

## Decide whether a local package is needed

A local package is needed when the run must exercise code that no CI pipeline has packaged yet:
an unpushed change, or a branch whose packaging jobs haven't run. Without it the task silently
tests something else, either a pipeline found for your commit or a published version, and a
green result says nothing about the change.

It isn't needed when the change is only in the test code (`test/new-e2e/`, `test/e2e-framework/`):
those are compiled into the test binary, not the Agent, so pin an existing build instead
(`--pipeline-id`, or `-c ddagent:version=<release>`). It isn't needed either when a pipeline of a
pushed commit already packaged the change: use that pipeline.

## Check that the suite can use one

Read the suite's provisioner call before building anything.

- **Can use a local package**: a host provisioner (`awshost.Provisioner`,
  `ProvisionerNoFakeIntake`, …) that leaves the Agent version at its default.
- **Can't**: `ec2.WithoutAgent()` / `ProvisionerNoAgent*` (the suite installs the Agent itself:
  install-script, upgrade, step-by-step, installer and fleet suites); an explicit
  `agentparams.WithPipeline`, `WithVersion` or `WithLatest`; container suites, which need
  `--agent-image`. For those, say so and offer a pipeline run (`--pipeline-id`) instead. Don't
  build a package the run won't install.

## Build it with Bazel

Build with `bazel build //packages/agent/linux:debian` (`:rpm` for RPM-based hosts), on Linux:
the target is Linux-only. On a workspace or a Linux host, run it there. On a macOS or Windows host,
run it, and the staging below, inside the dev env, prefixed with the `run_prefix` from step 3A;
the checkout is shared, so the package lands where the run looks for it. Use it even
though releases still ship from omnibus: it builds from the working tree without root and
without overwriting `/opt/datadog-agent`, and its contents are close enough for functional
tests. Only use the omnibus repackaging route when the user asks for it, or when the change
is in packaging that only omnibus applies. The package lands in
`bazel-bin/packages/agent/linux/`, where `debian.deb` links to this build's versioned file. Copy
that file (`readlink -f`) into an empty `bin/e2e-pkg/pkg/` and pass `--local-package=bin/e2e-pkg`,
from the repository root: earlier builds leave their own versioned files next to it, and a folder
with two packages for the same architecture fails with `found multiple packages to install`.
Stage it inside the checkout, not in `/tmp`: on the dev env path (step 3A) the run happens in the
container, which mounts the checkout at `/repos/datadog-agent` and nothing else of yours, and
`bin/` is git-ignored. Blank the pipeline ID too: `E2E_PIPELINE_ID=""`.

## Match the host to the package

Bazel builds for the machine it runs on: `uname -m` = `aarch64` gives an `arm64` package. Suites
default to an Ubuntu x86_64 host, so an arm64 package fails during provisioning with `no package
found ... with architecture x86_64 or amd64`. `--configparams ddinfra:osDescriptor=...` does
**not** fix this: suite provisioners ignore it.

To run on a matching host, add `ec2.WithEC2InstanceOptions(ec2.WithOSArch(<descriptor>,
e2eos.ARM64Arch))` to every provisioner call in the suite, including each `UpdateEnv`, which
starts again from the defaults. That's an edit to test code: tell the user, keep it out of
commits, and revert it after the run.

## Confirm it was installed

The run log prints `Found local package to install <path>` for each host it provisions, and
the remote command name contains the package file name (`apt-install-./datadog-agent_<version>_<arch>.deb`).
Put the package file in the report's `Agent build` line.

## Example: request to report

> "test my unpushed change to `agent status` with the status suite", on an arm64 workspace

1. The change is in `comp/` and no pipeline has packaged it, so it needs a local package.
2. `test/new-e2e/tests/agent-subcommands/status/status_nix_test.go` provisions with
   `awshost.ProvisionerNoFakeIntake` and the default Agent version, so the suite can install one.
3. `uname -m` is `aarch64`, so the package will be `arm64`: pin `Debian12`/`ARM64Arch` in the
   suite's `e2e.Run` call and in both of its `UpdateEnv` calls, and tell the user about the edit.
4. Build and stage it, then confirm the run with the user (step 4b of the skill):

   ```bash
   export PACKAGE_VERSION="$(dda inv -- agent.version --url-safe)"
   bazel build //packages/agent/linux:debian
   rm -rf bin/e2e-pkg && mkdir -p bin/e2e-pkg/pkg && cp "$(readlink -f bazel-bin/packages/agent/linux/debian.deb)" bin/e2e-pkg/pkg/
   E2E_PIPELINE_ID="" dda inv -- new-e2e-tests.run --targets=./tests/agent-subcommands/status \
     --run='^TestLinuxStatusSuite$' --local-package=bin/e2e-pkg
   ```

5. Check the log before trusting the result: one `Found local package to install
   bin/e2e-pkg/pkg/datadog-agent_7.87.0~devel.git.1095.9ee0578-1_arm64.deb` per provisioning, and
   `apt-install-./datadog-agent_..._arm64.deb` commands. A run without them installed something else.
6. Report it, then revert the OS pin and check that nothing is left in the test tree
   (`git diff --stat test/new-e2e` prints nothing):

   ```
   ### E2E run — ./tests/agent-subcommands/status --run '^TestLinuxStatusSuite$'
   - Where:       workspace
   - Agent build: local package datadog-agent_7.87.0~devel.git.1095.9ee0578-1_arm64.deb (Bazel)
   - Command:     E2E_PIPELINE_ID="" dda inv -- new-e2e-tests.run --targets=./tests/agent-subcommands/status --run='^TestLinuxStatusSuite$' --local-package=bin/e2e-pkg
   - Result:      PASS (5/5 subtests)
   - Duration:    09:11
   - Stack:       e2elocal-<you>-e2e-linuxstatussuite-<hash> — destroyed
   - Diagnostics: ~/e2e-output/latest
   - Next step:   revert the Debian 12 arm64 pin in status_nix_test.go; the suite's CI job still has to pass
   ```
