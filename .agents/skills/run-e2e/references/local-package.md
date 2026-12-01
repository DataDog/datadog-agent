# Testing a local build

`/doc/how-to/test/e2e/running.md` § "Test with Local Agent Packages" is the procedure. This file
adds only the decisions you have to make as an agent.

## Decide whether a local package is needed

Step 4a of the skill decides that, from what the change touches. In short: only when the run must
exercise Agent code that no CI pipeline has packaged yet. Without one, the task silently installs
something else, a pipeline found for your commit or the latest nightly, and a green result says
nothing about the change.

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

Use Bazel even though releases still ship from omnibus: it builds from the working tree without
root and without overwriting `/opt/datadog-agent`, and its contents are close enough for functional
tests. Only use the omnibus repackaging route when the user asks for it, or when the change is in
packaging that only omnibus applies.

The target is Linux-only, and the package has to end up inside the checkout: on the dev env path
(step 3A) the run happens in the container, which mounts the checkout at `/repos/datadog-agent` and
nothing else of yours, and `bin/` is git-ignored. `debian.deb` links to this build's versioned
file; copy that one into an emptied `bin/e2e-pkg/pkg/`, because earlier builds leave their own
versioned files next to it, and a folder with two packages for the same architecture fails with
`found multiple packages to install`. From the repository root:

```bash
STAGE='export PACKAGE_VERSION="$(dda inv -- agent.version --url-safe)" &&
  bazel build //packages/agent/linux:debian &&
  rm -rf bin/e2e-pkg && mkdir -p bin/e2e-pkg/pkg &&
  cp "$(readlink -f bazel-bin/packages/agent/linux/debian.deb)" bin/e2e-pkg/pkg/'
bash -c "$STAGE"                  # on a workspace or a Linux host
<run_prefix> bash -c "$STAGE"     # on a macOS or Windows host, inside the dev env
```

Wrap the whole sequence in one `bash -c`: a `run_prefix` only wraps the command right after it, so
the rest of a `&&` chain would run on the host, against a `bazel-bin` that points into the container.
Use `:rpm` instead of `:debian` for an RPM-based host, and copy the `.rpm` that `bazel build` reports.

Then run the test with `--local-package=bin/e2e-pkg` and a blank pipeline ID, so the run doesn't also
pick up a pipeline's artifacts. On the dev env path, put the variable after the `run_prefix`, which
ends with `env ...`: `<run_prefix> E2E_PIPELINE_ID= dda inv -- new-e2e-tests.run ...`.

## Match the host to the package

Bazel builds for the machine it runs on: `uname -m` = `aarch64` gives an `arm64` package. Suites
default to an Ubuntu x86_64 host, so an arm64 package fails during provisioning with `no package
found ... with architecture x86_64 or amd64`. `--configparams ddinfra:osDescriptor=...` does
**not** fix this: suite provisioners ignore it.

To run on a matching host, add `ec2.WithEC2InstanceOptions(ec2.WithOSArch(<descriptor>,
e2eos.ARM64Arch))` to every provisioner call in the suite, including each `UpdateEnv`, which
starts again from the defaults. That's an edit to test code: show the user the exact change and
ask before making it, list it under `Test edits` in the confirmation, and keep it out of commits.

Revert only your own change afterwards, even when the run failed or was interrupted, since the user
may have edits of their own in the same file:

1. Before editing, save the current diff of every file you are about to change, one baseline per
   file: `git diff -- <file> > "/tmp/before-$(basename <file>).diff"` (empty when the user has no
   changes there).
2. After the run, undo exactly the lines you changed, with the same edits in reverse.
3. Check that each file's `git diff -- <file>` matches its saved baseline. Don't `git checkout` or
   `git restore` the files: that would also discard the user's changes.

## Confirm it was installed

The run log prints `Found local package to install <absolute path>` for each host it provisions, and
the remote command name contains the package file name (`apt-install-./datadog-agent_<version>_<arch>.deb`).
Put the package file in the report's `Agent build` line.

## Example: request to report

> "test my unpushed change to `agent status` with the status suite", on an arm64 workspace

1. The change is in `comp/` and no pipeline has packaged it, so it needs a local package.
2. `test/new-e2e/tests/agent-subcommands/status/status_nix_test.go` provisions with
   `awshost.ProvisionerNoFakeIntake` and the default Agent version, so the suite can install one.
3. `uname -m` is `aarch64`, so the package will be `arm64`: propose pinning `Debian12`/`ARM64Arch`
   in the suite's `e2e.Run` call and in both of its `UpdateEnv` calls, and make the edit once the
   user agrees.
4. Build and stage it, then confirm the run with the user (step 4b of the skill):

   ```bash
   bash -c "$STAGE"    # STAGE as in "Build it with Bazel"; a workspace needs no dev env
   E2E_PIPELINE_ID="" dda inv -- new-e2e-tests.run --targets=./tests/agent-subcommands/status \
     --run='^TestLinuxStatusSuite$' --local-package=bin/e2e-pkg
   ```

5. Check the log before trusting the result: one `Found local package to install
   <checkout>/bin/e2e-pkg/pkg/datadog-agent_7.87.0~devel.git.1095.9ee0578-1_arm64.deb` per
   provisioning (the task makes the path absolute, `/repos/datadog-agent/...` in a dev env), and
   `apt-install-./datadog-agent_..._arm64.deb` commands. A run without them installed something else.
6. Revert the OS pin, check that the suite's diff is back to what it was before the edit (see
   "Match the host to the package"), then report it:

   ```
   ### E2E run — ./tests/agent-subcommands/status --run '^TestLinuxStatusSuite$'
   - Where:       workspace
   - Agent build: local package datadog-agent_7.87.0~devel.git.1095.9ee0578-1_arm64.deb (Bazel)
   - Test edits:  status_nix_test.go — Debian 12 arm64 host pin, reverted
   - Command:     E2E_PIPELINE_ID="" dda inv -- new-e2e-tests.run --targets=./tests/agent-subcommands/status --run='^TestLinuxStatusSuite$' --local-package=bin/e2e-pkg
   - Result:      PASS (5/5 subtests)
   - Duration:    09:11
   - Stack:       e2elocal-<you>-e2e-linuxstatussuite-<hash> — destroyed
   - Diagnostics: ~/e2e-output/latest
   - Next step:   the suite's CI job still has to pass
   ```
