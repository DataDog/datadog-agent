# tasks/ — Invoke Tasks Overview

This directory contains Python [Invoke](https://www.pyinvoke.org/) tasks, exposed
via the `dda inv` CLI wrapper. Much developer-facing automation lives here: building,
testing, releasing, CI management, and tooling.

## Directory Layout

```
tasks/
├── *.py                — top-level task modules; each @task is a dda inv subcommand
├── libs/               — shared library code (no @task decorators)
│   ├── common/         — utilities used across many tasks (git, go, color, s3, …)
│   ├── ciproviders/    — GitHub and GitLab API clients
│   ├── pipeline/       — CI pipeline data structures and generation helpers
│   ├── releasing/      — version arithmetic and release JSON helpers
│   ├── testing/        — test result parsing, flake detection
│   └── types/          — shared dataclasses and enums
├── unit_tests/         — unittest tests for task logic (run via dda inv invoke-unit-tests.run)
├── custom_task/        — InvokeLogger: wraps every @task call and logs it to Datadog
└── BUILD.bazel         — Bazel targets for task code that has been migrated
```

Unit-test files must end in `_tests.py`; nested test directories need an
`__init__.py` for unittest discovery. Verify the reported test count: a successful
command reporting `Ran 0 tests` has not validated the code.

## Task Categories

### Build and Test

Tasks that compile agent binaries or run test suites. Each agent binary has its own
module (`agent.py`, `cluster_agent.py`, `dogstatsd.py`, `trace_agent.py`,
`system_probe.py`, `process_agent.py`, `security_agent.py`, …). Cross-cutting build
concerns live in `gotest.py`, `linter.py`, `build_tags.py`, `modules.py`, and
`rtloader.py`.

Key patterns:
- Build tasks call `dda inv <component>.build`. Never shell out to raw `go build`.
- Build tags are computed from `build_tags.py` / `build_tags.bzl`, which is the
  single source of truth. Do not hardcode tag lists in task code.
- `libs/common/go.py` contains pure Go-related helpers (module downloading, etc.)
  that do not depend on `@task`.

### CI / Pipeline

Tasks that interact with GitLab CI, GitHub Actions, or internal CI systems.
Primary files: `pipeline.py`, `gitlab_helpers.py`, `github_tasks.py`, `notify.py`,
`agent_ci_api.py`, `junit_tasks.py`.

Supporting library code:
- `libs/ciproviders/gitlab_api.py` — GitLab REST client helpers
- `libs/ciproviders/github_api.py` — GitHub REST client helpers
- `libs/pipeline/` — pipeline data structures, failure classification, job generation

These tasks are typically CI-only and depend on GitLab/GitHub tokens available in CI
environment variables.

Reuse `libs/ciproviders/gitlab_api.py` for GitLab authentication and clients.
For a pipeline's jobs, use `pipeline.jobs.list(iterator=True)` (or `get_all=True`),
not `project.jobs.list(pipeline_id=...)`: the project endpoint does not filter by
pipeline, and list calls do not fetch every page unless explicitly requested.

### Everything Else

Release, packaging, tooling, and developer-experience tasks. Examples:
`release.py`, `omnibus.py`, `package.py`, `licenses.py`, `notes.py`,
`components.py`, `go_deps.py`, `go.py`, `modules.py`, `renovate.py`,
`new_e2e_tests.py`, `ebpf.py`.

## Tasks That Regenerate a `go.mod`

A task that rewrites a `go.mod` wholesale rather than editing it in place — a code generator such as OCB in
`collector.generate`, for instance — drops the intra-repo `replace` block that `modules.add-all-replace` maintains.
Tidying from there resolves those modules to their published versions and CI's `modules.check-all-replace` fails, so
the task has to restore the block itself.

Restoring takes two `add_all_replace` passes with a `tidy` between them. `add_all_replace` ends by calling
`check_go_mod_replaces(fix=True)`, which repairs replaces that are missing according to `go.sum` and spells them
`../../../core/config` where `add_all_replace` itself writes the canonical `../../../../comp/core/config`. Until
`tidy` drops the published versions from `go.sum`, that repair keeps firing and leaves the non-canonical spelling
behind — which `check-all-replace` then reports as a diff even though both paths resolve to the same directory.

## Writing Commands That Work on Windows

`ctx.run` goes through `/bin/bash` on Unix but `cmd.exe` on Windows, so a command string that works locally can be silently broken for Windows developers. The invoke unit tests only run on Linux in CI, so nothing catches this for you.

- **Quoting** — build the command as a list of arguments and join it with `join_command` from `libs/common/utils.py`; never use `shlex.quote` or `subprocess.list2cmdline` directly.
- **Working directory** — use `git -C <dir>` for git, or wrap the `ctx.run` in `contextlib.chdir`; never prefix with `cd <dir> &&`.
- **POSIX-only tools** — do the text manipulation in Python instead of piping through `sed`, `grep` or `cp`.
- **Encoding** — pass `encoding="utf-8"` to `ctx.run` for any command carrying non-ASCII text.

To test either branch on any platform, patch `tasks.libs.common.utils.is_windows`. `MockContext` matches command strings exactly, so its keys must carry the quoting `join_command` adds (`shlex` quotes `HEAD~1` as `'HEAD~1'`).

## Shelling Out to Pulumi

Every pulumi invocation outside `kernel_matrix_testing/` (which owns its own backend
convention) goes through `run_pulumi` / `pulumi_json` / `pulumi_stack_names` in
`tasks/e2e_framework/tool.py`. Do not add a bare `ctx.run("pulumi …")` or
`subprocess.run(["pulumi", …])`.

The helper is what makes the tasks work on machines that do not look like a dev laptop —
a Datadog workspace, for instance, where the OS user is `bits` for everyone and
`PULUMI_CONFIG_PASSPHRASE` is never exported. It resolves the project directory, the
passphrase (from `~/.test_infra_config.yaml` when the environment has none) and the
`--ci` backend in one place:

- **Secrets travel in `env=`, never in the command string** — argv is visible in `/proc`
  and in the command line the `bazel` helper prints. It merges `env=` into the parent
  environment, so this composes with ambient variables instead of replacing them.
- **Cloud resource names come from `get_resource_owner_id()`**, not `getpass.getuser()`.
  It prefers `$REAL_USER` and appends `$WORKSPACE_NAME`, so two remote dev VMs owned by
  the same developer do not collide on stack or EC2 keypair names in the shared account.
  The Go equivalent is `localProfile.NamePrefix()`.
- **A capability that a headless box lacks must degrade, not crash** — see
  `notify_linux` and `copy_to_clipboard_if_supported`, which probe for `notify-send` and
  a clipboard before use. Probe *before* any blocking prompt.

## Incremental Refactoring: Making Task Logic Bazel-Callable

We are incrementally splitting invoke-coupled code from pure logic so that the
logic can be used as Bazel `py_binary` / `py_library` targets — without requiring
the invoke runtime.

**RFC:** https://docs.google.com/document/d/1TFQHjDzz0a89bddjC5rsNmB8PwKLmbN13ZTihEg0Wl0/edit?tab=t.0#heading=h.ka2x7m2anufz

### The Goal

A Bazel action (e.g. `run_binary`, `py_binary`) cannot depend on invoke. Logic
that needs to run as both a `dda inv` task *and* a Bazel action must be separated
into a standalone Python file with no invoke imports. The `@task` wrapper stays in
the top-level task file and calls into the pure library.

### Anatomy of a Migrated Task

Before (everything in one place):

```python
# tasks/foo.py
from invoke import task
from invoke.context import Context

@task
def compute_thing(ctx: Context, arg: str) -> None:
    result = _do_work(arg)      # private helper — not reachable from Bazel
    ctx.run(f"echo {result}")
```

After (logic extracted):

```python
# tasks/libs/common/foo.py  (no invoke import)
def compute_thing(arg: str) -> str:
    ...                          # pure logic, importable by Bazel

# tasks/foo.py
from invoke import task
from invoke.context import Context
from tasks.libs.common.foo import compute_thing

@task
def compute_thing_task(ctx: Context, arg: str) -> None:
    result = compute_thing(arg)
    ctx.run(f"echo {result}")
```

Then add a Bazel target in `tasks/BUILD.bazel` (or `tasks/libs/common/BUILD.bazel`):

```python
py_binary(
    name = "compute_thing",
    srcs = ["libs/common/foo.py"],
    main = "libs/common/foo.py",
)
```

### Existing Examples

- `tasks/libs/common/get_payload_version.py` — reads `go.mod`, emits a Bazel
  Starlark constant; zero invoke imports; exposed as `//tasks:get_payload_version_tool`.

### Rules of Thumb

1. **`libs/` is invoke-free by convention** — avoid adding `from invoke` imports to
   files under `tasks/libs/`. If a helper truly needs `ctx`, keep it in a top-level
   task file or accept `ctx` as an optional parameter with a default of `None`.
2. **Entry-point files may be dual-use** — a file can be both a `@task` module and
   a standalone script if it uses `if __name__ == "__main__"` guards and avoids
   importing invoke at module level.
3. **`BUILD.bazel` targets live close to the code** — prefer adding targets in the
   sub-directory's `BUILD.bazel` rather than the root `tasks/BUILD.bazel`, unless
   the target is repo-wide infrastructure.

### Discovered Migration Idioms

> **Instructions for AI agents:** when working on a migration in this directory,
> if you discover a non-obvious pattern, workaround, or pitfall not covered above,
> add it to this section before finishing the session. Keep entries concise
> (2-4 lines each) and include *why* the idiom is needed.

<!-- Add new idioms below this line -->

- **A `py_binary` that runs `bazel` itself under `bazel run`** (e.g. `//tasks:write_go_tag_manifest`): run it in
  `$BUILD_WORKSPACE_DIRECTORY` and drop `BAZEL_REAL` / `BAZELISK_SKIP_WRAPPER` from its environment. `bazel run`
  passes them on, so the nested bazelisk would skip `tools/bazel` and lose the flags it adds (`--config=ci`, caches).

- **KMT helper binaries** — compile with Bazel (`build_binaries_with_bazel`) and copy into
  `kmt-deps/<stack>/<arch>/…`. Do not add ninja `gobin`/`cbin` edges for those helpers.
  `cmd/test2json` is stdlib and still uses `go_build` with `get_build_flags` so cross-arch
  KMT keeps the right GOARCH. Stage helpers *after* `copy_kmt_testdata` so a locally
  built `cudasample` in the source `testdata/` cannot overwrite the Bazel one.

- **CWS syscall testers** — `build_embed_syscall_tester` copies Bazel outputs into
  `pkg/security/tests/syscall_tester/bin` for `//go:embed`. `syscall_x86_tester` is a
  static i686 musl binary (`musl_i686_cc_binary`, Bootlin gcc), tagged `manual` so
  `//...` never fetches the toolchain (macOS cannot extract it); it only builds when
  exec is Linux x86_64 (KMT compiler image) and `arch` is amd64. The other C testers
  compile against the hermetic sysroot's glibc 2.17 headers, not the build image's:
  call newer kernel APIs via `syscall()` with `#ifndef` UAPI fallbacks.

- **KMT testsuites** — `kmt_sysprobe_prepare` Bazel-builds the `{dir}_test` variant
  whose `gotags` best cover the KMT build tags (e.g. `gpu_test_bpf_nvml`, not
  `gpu_test_bpf`: a name-based pick silently drops `nvml`-gated tests) and copies it
  as `<pkg>/testsuite`. Packages without such a variant, and dyninst test
  *programs*, stay ninja. `go_test` needs a Linux execution platform
  (`--platforms=linux_*` in the compiler image). Do not `bazel test` on KMT VMs.
