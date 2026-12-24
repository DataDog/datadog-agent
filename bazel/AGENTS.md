# Bazel in the Datadog Agent

Bazel is the primary build system for this repository. This file covers operational patterns, common pitfalls, and
conventions for working with Bazel in this codebase. The repo targets **Bazel 9** and uses **Bzlmod** exclusively.

## Tooling

Use `bazelisk` (or the `bazel` symlink it installs) to invoke Bazel. Bazelisk automatically selects the version
specified in `.bazelversion`. Never invoke a pinned `bazel` binary directly — the version must match.

```sh
# CI runs this when Bazel files change. Re-run it after formatting.
bazel run //bazel/buildifier:test

# Rewrite BUILD, .bzl, and MODULE.bazel when the test fails
bazel run //bazel/buildifier

# Resolve and fetch all external deps (updates MODULE.bazel.lock as a side-effect)
bazel mod deps

# The internal remote cache (Datadog network only) is auto-selected by
# tools/bazel on local builds. Override with DD_BAZEL_REMOTE_CACHE=auto|on|off,
# or force it explicitly via user.bazelrc at the workspace root (gitignored):
echo 'common --config=cache' >> user.bazelrc
```

Remote cache selection lives in `bazel/tools/remote-cache-select.sh` (sourced by
`tools/bazel`; `tools/bazel.bat` mirrors it inline). `auto` enables the cache
only when the frontend is reachable and a token source exists; a command-line
`--config=cache` / `--config=no-remote-cache`, or an rc-level
`common --config=no-remote-cache` in `user.bazelrc` / `~/.bazelrc`, always wins.
In containers `auto`
requires a Vault session that can read `identity/oidc/token/buildbarn` (in a
Datadog workspace: `ddtool auth login --datacenter us1.ddbuild.io`) or a token
injected via the `BUILDBARN_ID_TOKEN` environment variable (minted on the host
from Vault).

Per-method gRPC remote cache deadlines live in `bazel/configs/remote_grpc_service_config.json`
and are injected via `extra_args` by `tools/bazel` and `tools/bazel.bat` (Bazel 9.3.3 does not
expand `%workspace%` on `--remote_grpc_service_config`). CLI `--config=rbe` and
`--remote_grpc_service_config=` (which reverts to Bazel's generated defaults from
`--remote_timeout`) override it natively; to load a custom JSON file, pass
`--remote_grpc_service_config=<path>` on the CLI. Because CLI flags win over rc files, users
enabling `--config=rbe` or a custom service config from `user.bazelrc` must pass the matching
override on the CLI as well.

The `.bazelrc` is managed by `@DataDog/agent-devx`. Do not edit it without their review. Per-user options belong in
`user.bazelrc`, which is `.gitignore`d and auto-imported via `try-import %workspace%/user.bazelrc`.

## ADMS dependency mirror

The workspace `.bazelrc` enables ADMS unconditionally with `common --config=adms`,
and `.bazeliskrc` routes Bazelisk's Bazel binary downloads through ADMS via
`BAZELISK_BASE_URL`. This uses the existing mirror for dependencies such as
`rules_pkg` and Bazel releases, including in Bits Code sandboxes where direct
GitHub downloads are blocked.

ADMS requires access to the Datadog intranet. To disable it locally without
editing shared configuration, add this to the workspace's gitignored
`user.bazelrc` (preserving any existing settings) and override
`BAZELISK_BASE_URL` in your environment:

```text
common --downloader_config=
```

```sh
export BAZELISK_BASE_URL=https://github.com/bazelbuild/bazel/releases/download
```

Set `BAZELISK_BASE_URL` in the environment rather than `~/.bazeliskrc`: Bazelisk
gives the repository `.bazeliskrc` higher precedence than `~/.bazeliskrc`.
Alternatively, remove or comment out `common --config=adms` in `.bazelrc` and
`BAZELISK_BASE_URL` in `.bazeliskrc`.

GitHub-hosted jobs that run Bazel apply both overrides during setup because those
runners cannot access the Datadog intranet, including for Bazel calls made
through `dda inv` and inside the devcontainer.

Go module proxy configuration is separate; these settings only affect Bazel
binary and archive downloads.

## Exit codes — CRITICAL

Always check the exit code explicitly. A zero exit means success; anything non-zero is an error. The most commonly
missed codes:

| Code | Meaning |
|------|---------|
| 0 | success |
| 1 | build/test failed |
| 2 | bad flags or command syntax |
| 3 | **build succeeded but some tests failed or timed out** |
| 4 | build succeeded but no tests were found |

Exit code 3 is the main trap: build succeeded but tests failed — scripts that check `[ $? -eq 1 ]` would miss it.

## Build phases

A build has three phases. Understanding them prevents a whole class of mistakes:

- **Loading phase** — BUILD files and `.bzl` files are evaluated. Macros expand. Rules are instantiated but not
  executed. No actions run, no files are read except BUILD/.bzl. `bazel query` operates at this level.
- **Analysis phase** — Rule `implementation` functions run. Actions are *registered* (not yet executed). The action
  graph is built. `bazel cquery` and `bazel aquery` operate at this level.
- **Execution phase** — Actions whose outputs are needed are executed in dependency order. Tests run here.

Implications: you cannot read arbitrary files or run tools during loading or analysis. Any file I/O must be expressed as
an action (execution phase) or as a repository rule / module extension (fetch time).

## Bazelrc and per-user config

Load order: system rc → workspace rc (`.bazelrc`) → home rc (`~/.bazelrc`) → `BAZELRC` env var → `--bazelrc=` flags.

The workspace `.bazelrc` ends with:
```
try-import %workspace%/user.bazelrc
```

Add personal overrides (cache config, local tweaks) to `user.bazelrc` at the workspace root. This file is `.gitignore`d.
Personal `--config` names should start with `_` to avoid conflicts.

## Invocation diagnostics

The workspace `.bazelrc` sets these on `build`. `test`, `coverage`, `run`, `cquery`, `aquery` and `info` inherit
`build`, so a `bazel test` or `bazel coverage` writes the same three files at the repo root, next to `.bazelrc`
(gitignored), while `info` disables the profile and remote gRPC log (`--nogenerate_json_trace_profile`,
`--remote_grpc_log=`) so it does not overwrite them. Leave them on `build`: under `common`, `query` would also
overwrite the files and wipe the run you meant to keep.

| File | Content | Use it to |
|------|---------|-----------|
| `bazel-invocation.profile.gz` | JSON trace profile | find what is slow: critical path, remote queueing, transfers, retries |
| `bazel-invocation.grpc.log` | Delimited `LogEntry` protos for every remote cache/execution gRPC call | find gRPC status codes, latencies and retries |
| `bazel-invocation.exec.zst` | zstd-compressed log of spawns that ran, remote cache hits included | find why an action ran instead of hitting the remote cache |

**Each invocation overwrites all three.** Bazel commands run later for any reason, including `cquery`/`aquery`, replace
the evidence of the failing or slow run with that of the new one. `query`, `info`, `mod` and `shutdown` do not touch
them. Run Bazel from the repo root: from a subdirectory the gRPC and execution logs land in the working directory
instead (only the profile follows the workspace).

When a run looks fishy (see below), before running anything else with Bazel:

```sh
d=/tmp/bazel-triage/$(date +%Y%m%dT%H%M%S) && mkdir -p "$d"
cp bazel-invocation.* "$d"/
```

Also save the exact command line, Bazel's exit code, the invocation ID and the relevant console excerpt in the same
directory, and tell the user where it is. Do this only after the invocation has ended: the logs are incomplete while it
runs. For a cache-miss comparison keep the logs of both runs. Different worktrees have separate files. The files can be
large (the gRPC log of a cold build especially), so compress them before sharing. They contain internal paths, labels
and digests: share them with `@DataDog/agent-devx` only.

### When to reach out to Agent DevX

Preserve the files and report to `@DataDog/agent-devx` (Slack: `#agent-devx-ops`) when you see any of:

- Performance problems: a build or test is slow, a critical path grew, or a command that used to be fast now spends its
  time in analysis, remote queueing, downloads, uploads or retries. Attach the preserved profile. Do not tune jobs,
  timeouts or cache flags to paper over it.
- `DEADLINE_EXCEEDED` on a remote cache or execution call, or timeouts that persist across retries. Do not just raise
  `--remote_timeout` to make it pass.
- gRPC status `UNAVAILABLE`, `RESOURCE_EXHAUSTED`, `INTERNAL`, `ABORTED` or `CANCELLED`, connection resets or TLS errors
  against `buildbarn-frontend-datadog-agent-cdc.us1.ddbuild.io`, while the network and VPN are fine.
- `UNAUTHENTICATED` or `PERMISSION_DENIED` after a fresh login (`ddtool auth login --datacenter us1.ddbuild.io`) or
  with a valid `BUILDBARN_ID_TOKEN`; an expired or missing token is a local problem to fix first.
- Missing or evicted blobs: `BulkTransferException`, "Failed to fetch blobs because they do not exist remotely", digest
  or checksum mismatches, or Bazel exit code 39 (remote cache evicted) when a retry does not heal it.
- Remote execution failures: a spawn result of exit code 34 (`REMOTE_ERROR`), `FAILED_PRECONDITION`, "no worker" for
  the requested platform or exec properties, actions queued for a long time with a short execution time in the profile,
  or Linux x86_64 actions failing remotely but passing locally. The Bazel process often still exits 1.
- Unexplained cache misses: identical sources or a repeated CI/merge-queue job re-executes many actions or tests, and
  the execution logs of both runs show the same input digests (different digests point to non-hermetic actions in the
  repo; investigate those first). A hit in the local persistent action cache is absent from this log, so a repeated
  local run can look empty. Keep the log of the run that actually executed.
- Results that differ between `--config=no-remote-cache` and the default, or between remote and local execution.

Do not escalate ordinary compilation errors, test failures, Gazelle diffs, or ADMS failures outside the Datadog network.

## Bazel client/server

Bazel runs as a long-lived server per output base (one per workspace + user). Each server holds the **analysis cache** —
the loaded BUILD graph and analysis results. Losing the server loses the cache, forcing a full cold reload.

Analysis cache invalidation traps:
- Changing flags between invocations discards it (e.g., mixing `bazel build -c opt` with `bazel cquery` invalidates both
  ways).
- Pressing Ctrl-C **multiple times** kills the server. Press it once to request a graceful shutdown.
- Use `--noallow_analysis_cache_discard` (Bazel 6.4+) to turn cache discard into an error during development.
- Use separate `--output_base` directories when you need multiple flag sets simultaneously.

In scripts:
- Add `--max_idle_secs=5` to avoid accumulating idle servers across many automated invocations.
- Run `bazel shutdown` when the script is done.
- If a script needs concurrent Bazel runs, use separate `--output_base` directories.

## `bazel clean` — never use it

`bazel clean` discards the incremental build state and is almost never the right solution. Instead:

- For suspected stale outputs: run the build again; Bazel's action graph is correct if all deps are declared.
- For server issues: `bazel shutdown` then rebuild.
- For cache corruption (very rare): investigate the root cause rather than wiping state.

## MODULE.bazel and dependency management

This repo uses **Bzlmod** (MODULE.bazel). WORKSPACE is fully removed in Bazel 9 — never add WORKSPACE-based patterns.

- `MODULE.bazel.lock` regenerates as a side-effect of any `bazel` invocation. `bazel mod deps` is a convenient explicit
  trigger that resolves and fetches all external repos without running a build.
- `MODULE.bazel.lock` **must be committed** to version control. It is the source of truth for reproducible builds; never
  delete or ignore it.
- Never resolve lockfile conflicts manually (except `registryFileHashes` sections, which are safe). Instead: reset to
  one side, fix `MODULE.bazel`, then re-run `bazel mod deps`.
- Bazel uses **Minimal Version Selection** (MVS, like Go): no version ranges, no "latest" aliases. The root module
  controls final versions through `single_version_override` / `multiple_version_override`.
- `MODULE.bazel` does not support `load()`. Use `include()` (root module only) to split a large file, and module
  extensions for complex logic.
- Keep `use_repo(...)` lists accurate. Run `bazel mod tidy` after extension changes to update them automatically.
- `bazel mod explain <module>` shows why a version is selected. `bazel mod graph` visualises the full dependency graph.
- CI checks lock freshness with `bazel mod deps --lockfile_mode=refresh` followed by `git diff --exit-code`
  (see `tools/ci/bazel_lint.py`, invoked by `.gitlab/build/bazel/lint.yml`). Prefer that over `--lockfile_mode=error`, which can miss stale cached
  repository checks and does not report discrepancies exhaustively. Only `registryFileHashes` sections are safe
  to resolve manually in merge conflicts.

After resolving `go.sum` merge conflicts, run `bazel run //:go_work_tidy -- -diff` to check the
result against CI. The write mode can leave checksum entries out of order when only their
ordering changed. Apply the ordering shown by `-diff` and run the check again.

## Module extensions

Module extensions are the Bzlmod equivalent of WORKSPACE macros — they generate repos by reading tags from across the
dependency graph. The `go_deps` extension from `gazelle` and the `rules_python` pip extension are the main ones in this
repo.

Usage pattern in `MODULE.bazel`:

```python
go_deps = use_extension("@gazelle//:extensions.bzl", "go_deps")
go_deps.from_file(go_work = "//:go.work")
use_repo(go_deps, "com_github_some_dep", ...)
```

- Extensions are **lazy**: they only run when a repo they generate is actually needed. Force evaluation with `bazel mod
  deps`.
- Isolated `go_deps` extensions do not inherit the main extension's Gazelle defaults. Set `gazelle:proto disable`
  on fixture dependency graphs too, so they compile the dependencies' checked-in protobuf code rather than
  regenerating potentially incompatible APIs.
- Extension identity is the combination of the **`.bzl` file path and the exported name**. Re-exporting an extension
  from a different file creates a new identity; both versions may run separately. Keep one canonical import path.
- Only the root module should control repo names generated by an extension; non-root modules naming repos risk
  collisions.
- Generated repos have canonical names in the form `<module>+<extension>+<repo_name>`. This format is internal and
  subject to change — never hardcode it.
- If an extension always produces the same repos given the same inputs, mark it `reproducible = True` in
  `extension_metadata` — this keeps `MODULE.bazel.lock` small and reduces merge conflicts.
- Pin archive filenames/URLs and checksums in extension facts when resolving versioned download metadata, and pass
  those pins to the repository rule. A version string alone does not lock the downloaded bytes; reuse existing facts
  without querying the release index. See `bazel/rules/msgo/extension.bzl` and `deps/dyninst_go_sdks/extension.bzl`.
- Named SDKs used only by a fixture matrix must not match an empty `sdk_name`: otherwise registering them can
  silently change the compiler for unrelated targets or exec-configured build tools. Keep their `target_settings`
  conditional on the explicit SDK name (see `deps/dyninst_go_sdks/extension.bzl`).
- Set `os_dependent = True` / `arch_dependent = True` when the extension result differs by platform.
- Use `override_repo` / `inject_repo` (root module only) to patch or replace repos generated by an extension.
- `bazel mod show_extension <ext>` inspects what repos an extension generates and which modules use them.

## Repository rules

Repository rules (`repository_rule`) generate external repos by running arbitrary logic at fetch time. They are invoked
either from a module extension or directly from `MODULE.bazel` via `use_repo_rule()` (the lighter-weight option when no
tag-based configuration is needed).

```python
my_repo = repository_rule(
    implementation = _impl,
    attrs = {
        "url": attr.string(mandatory = True),
        "sha256": attr.string(mandatory = True),
    },
    environ = ["MY_ENV_VAR"],  # re-fetch when this env var changes
)
```

The implementation runs in the loading phase and may use `repository_ctx` to download files, execute commands, read the
filesystem, and create the repo's contents. Return `None` if the result is fully determined by the attrs (makes the repo
reproducible); return a dict of attrs to pin the result (e.g., replace a branch name with a commit hash).

Re-fetch triggers:
- Attrs change.
- The Starlark implementation code changes.
- A watched env var (via `environ` or `repository_ctx.getenv()`) changes.
- A watched path (via `repository_ctx.watch()`, `repository_ctx.read()`, etc.) changes.
- `bazel fetch --force`.

Two special flags on `repository_rule`:
- `local = True` — also re-fetches on Bazel server restart (for rules that probe the local machine).
- `configure = True` — only re-fetches on `bazel fetch --force --configure` (not plain `--force`).

`.bazelrc` sets `--experimental_strict_repo_env`, which restricts repository rules to only `PATH`/`PATHEXT` plus
variables explicitly forwarded via `--repo_env`. `MODULE.bazel` declares `@agent_volatile` via `env_vars()` to read
packaging variables (`DEPLOY_AGENT`, `FORCED_PACKAGE_COMPRESSION_LEVEL`, `PACKAGE_VERSION`, `SIGN_MAC`). Each must have
a matching `--repo_env=VAR` in `.bazelrc`; without it the variable arrives as `None` and packaging silently falls back
to non-CI defaults. When extending `env_vars()`, add a `--repo_env=VAR` to `.bazelrc` in the same change.

## BUILD file style

Follow the upstream [BUILD style guide](https://bazel.build/build/style-guide). Highlights:

### Gazelle — the primary BUILD file author

The repo uses a **custom `gazelle_binary`** (defined in the root `BUILD.bazel`) that bundles multiple language
extensions, starting with Go and `go_stringer`. More extensions will be added over time — for other Go-specific
generators and for other languages, sourced from third-party rulesets or written in-repo.

**The workflow for any new package is always:**

```sh
bazel run //:gazelle -- ./path/to/package   # generate or update BUILD.bazel
bazel run //bazel/buildifier                # format
bazel run //bazel/buildifier:test           # same check as CI
```

Do not hand-write `BUILD.bazel` content that Gazelle can infer. A Gazelle extension's job is precisely to keep that
content in sync with source files automatically. When a new language or generator is added to the binary, its rules
become part of the same automated workflow — you do not need to know which extensions are loaded.

Keep scratch Go modules and copied dependency trees outside the workspace. Gazelle indexes local Go packages even in
Git-ignored directories, so a temporary copy under `bin/` can redirect external imports to unintended local labels.

After deleting a package's last test file, check for an obsolete `dd_agent_go_test` rule: Gazelle can retain the macro
and its stale source references. Remove the obsolete rule and its unused load explicitly.

Only add rules manually when they express something that no Gazelle extension can derive from source (e.g., integration
test targets that wire together multiple packages, or targets with non-standard attributes).

#### Only add `# keep` when Gazelle would otherwise change the code

A `# keep` comment is only useful when Gazelle would rewrite or drop the value it annotates. Do not add one:

- on attributes Gazelle never manages (`target_compatible_with`, `tags`, `data`, `env`, `gotags`, `linkmode`, ...),
- on top-level assignments or other non-rule statements,
- on a value or rule that already matches what Gazelle generates.

To check whether a `# keep` is needed, remove it, run `bazel run //:gazelle -- ./path/to/package`, and keep it only if
the resulting diff is non-empty. If you do add one, explain why on the same line (`# keep: <reason>`).

#### E2E suites are `dd_agent_go_test` targets tagged `manual`

Each suite under `test/new-e2e/tests/` is a `dd_agent_go_test` with `tags = ["manual"]`. `manual` drops the target
from wildcard patterns such as `//...`. The macro in `//bazel/rules/go:dd_agent_go_test.bzl` also appends the
`dd_agent_go_test` tag, and builds the suite with the Go SDK patched for CI Visibility, so no command needs
`--@rules_go//go/toolchain:sdk_name`, whose changes discard the analysis cache.

Linux and macOS CI run `bazel test //...` (`.gitlab/build/bazel/test.yml`). Windows splits that pattern across
`--config=no-dd-agent-go-tests` and `--config=dd-agent-go-tests-only` (`bazel/configs/go_tests.bazelrc`). A suite
without `manual` is part of `//...`, so the Linux and macOS jobs and the Windows Go-test lane would run it. Those
jobs do not provision the cloud hosts a suite needs. The GitLab e2e jobs run the suites.
`--config=no-dd-agent-go-tests` filters `dd_agent_go_test` out; it is not what keeps a suite from running.

Gazelle does not manage `tags` (see above), so it keeps `tags = ["manual"]` and does not add it. The extension adds
`manual` on its own only when a test's sources match no supported build-tag set, which is not the e2e case: suite
files carry no `//go:build` constraint. After `bazel run //:gazelle -- <suite>`, add `tags = ["manual"]` on the new
`dd_agent_go_test`. The root `# gazelle:exclude` block does not list `test/new-e2e/tests/`. Excluding a suite
directory there would hide its `go_library` too.

A package that also has ordinary unit tests keeps those files out of the `manual` target with
`# gazelle:exclude <file>` and gives them a separate `dd_agent_go_test` without `manual`, which the Bazel test jobs
do run. `test/new-e2e/tests/installer/windows/` is the example: `windows_test` is `manual`, `installer_test` is not.
Suite layout and the `_win` / `_nix` filenames are in `test/new-e2e/AGENTS.md`.

Do not `select()` a platform-specific suite file out of the build. The test binary runs on the CI host and provisions
a Windows or Linux VM. `foo_win_test.go` has no Go build constraint (`_win` is not a `GOOS` suffix; `_windows` is).
A constraint on those files would stop a Windows suite from building on Linux CI.

#### A directory-scoped run deletes `write_pb_go` rules

The `write_pb_go` extension (`bazel/rules/write_pb_go/_gazelle_extension.go`) matches a
`go_library` holding checked-in `*.pb.go` files against the `go_proto_library` that generates them. It
accumulates `go_proto_library` info as Gazelle walks directories and relies on the proto directory being
visited *before* the Go directory (there is a `TODO` on that traversal-order dependency). A scoped run
never visits the proto directory, so the match fails and the extension deletes the rule as stale:

```sh
bazel run //:gazelle -- pkg/proto/pbgo/trace   # DELETES the write_pb_go rule (and its load)
bazel run //:gazelle                           # keeps it — the proto dir is visited too
```

So for any directory with checked-in generated `.pb.go` files (`pkg/proto/pbgo/...`), run Gazelle
repo-wide, or `git diff` the BUILD file afterwards and restore the `write_pb_go` rule plus its
`load("//bazel/rules/write_pb_go:defs.bzl", "write_pb_go")`.

#### An in-repo import resolves only to an indexed `go_library`

Gazelle emits a `//pkg` dep when its index has a `go_library` for that import. With library indexing on, which is the
default for `bazel run //:gazelle`, a miss is not rewritten into a guessed in-repo label. The `//pkg` guess
(`label.New("", pkg, name)` in Gazelle's Go resolver) runs only when indexing is off. A label whose repo component is
the sentinel `@` prints as `@//pkg` (`Label.String`). Hand-editing either form does not survive the next Gazelle run.

`# gazelle:ignore` makes Gazelle leave that BUILD file alone, so a missing library stays missing. Fix that package, or
exclude the importer. `test/new-e2e/tests/windows/common` is not in that state: it is an indexed `go_library`, and its
`//go:embed` PowerShell fixtures are `embedsrcs` on that rule.

### Always name files `BUILD.bazel`, never `BUILD`

This repo enforces `BUILD.bazel` exclusively:

- Gazelle is configured with `-build_file_name=BUILD.bazel` and will only read and write files with that name.
- `REPO.bazel` ignores all `**/build` directories via `ignore_directories()`.

Both constraints exist to prevent a collision between `BUILD` (the file) and `build/` (a common output directory name)
on **macOS's case-insensitive filesystem**. When that workspace is bind-mounted into a Linux container — which has a
case-sensitive filesystem — Docker Desktop can expose the two as the same inode, corrupting the build. Using
`BUILD.bazel` sidesteps the collision entirely.

`BUILD` files that somehow still exist in the tree must be renamed to `BUILD.bazel`.

### Formatting and structure

- `buildifier` is mandatory. When a change touches `BUILD`, `BUILD.bazel`, `*.bzl`, `MODULE.bazel`,
  or `*.bazelrc`, run `bazel run //bazel/buildifier:test` before committing. That is part of what
  `bazel:lint` runs. If it fails, `bazel run //bazel/buildifier` and re-run the test.
  Do not debate style in code review.
- File structure order: package description comment → `load()` statements → `package()` → rules (leaves first).
- Standalone comments (not attached to a specific rule) require an empty line after them; attached comments do not.
- Single blank line between top-level definitions.
- No strict line length limit — labels can be long and tools generate BUILD files.
- Use of `buildifier`, `gazelle` are enforced with unit tests, and the task is mechanical, so it is not noteworthy.  Don't note it in a PR's "how you validated your changes" section.

### Syntax restrictions

BUILD files are more restricted than `.bzl` files:
- No function definitions, no `for` or `if` statements at the top level (list comprehensions and `if` expressions are
  allowed).
- No `*args` or `**kwargs` — list all arguments explicitly.
- No arbitrary I/O — BUILD files must be hermetic.
- Encode files in UTF-8.

### References and labels

- Within the current package: source files use bare names (`"x.cc"`), generated files and rules use `:` prefix
  (`:gen_header`, `:lib`).
- Prefer the short form for eponymous targets: `//x` instead of `//x:x`, `:foo` instead of `//pkg/foo:foo`.
- **Labels must never be split across lines** and must be string literals — automated tools (buildozer, Code Search)
  cannot handle split or computed label values.
- Avoid reserved names: `all`, `__pkg__`, `__subpackages__` have special semantics.

### `load()` statements

- Use a leading `:` for relative loads: `load(":my_rules.bzl", "some_rule")`.
- Aliases are supported: `load(":file.bzl", nice_alias = "some_other_rule")`.
- `.bzl` symbols starting with `_` cannot be loaded from other files.
- Use load visibility to restrict who may load internal `.bzl` files.

### DAMP over DRY

BUILD files are configuration, not code — prioritize readability over deduplication:
- Do not create `COMMON_DEPS` variables or shared lists. List deps explicitly on every target.
- Do not use a `java_library` with `exports` as a dep aggregator.
- Let [Gazelle](https://github.com/bazel-contrib/bazel-gazelle) and buildozer maintain deps. Repetition is fine.
- No list comprehensions at the top level — use a macro or write each target explicitly.
- Prefer literal strings over `%` formatting or `+` concatenation, especially in `name` and `deps`.

### Target naming

- `name` must be a **literal string constant** (not computed) except inside macros — tools find targets by name without
  evaluating code.
- Use `snake_case` generally; `UpperCamelCase` for Java `*_binary` and `*_test` (enables `test_class` inference).
- Name a `cc_library` / `py_library` after its single source file when there is one.
- Suffix test targets with `_test`, `_unittest`, `Test`, or `Tests`.
- Avoid meaningless suffixes like `_lib` or `_library` unless needed to disambiguate from a `_binary`.
- Proto targets: `_proto` for `proto_library`, `_cc_proto` for `cc_proto_library`, `_java_proto` for
  `java_proto_library`.
- Do not create an eponymous target (same name as the directory) unless it genuinely describes the package's purpose.
- Use boolean values (`True`/`False`) for boolean attributes, not `0`/`1`.

### Dependencies and globs

- Declare only **direct** deps. Relying on transitive deps is a layering violation and breaks strict dep checking.
- **No recursive globs** (`glob(["**/*.java"])`): they skip subdirectories containing BUILD files, are harder to reason
  about, and defeat remote caching and parallelism. Put a BUILD file in each directory instead.
- Use `glob(["testdata/**"])` (not bare directory labels) in `data`. A directory label makes the target depend on the
  directory *node*, not its contents, breaking incremental builds.
- Use `[]` to express "no targets", not a glob that matches nothing.

## Go build tags and flavors

Tags and per-flavor tag sets are defined in `tasks/build_tags.bzl`, the single source of truth. It
is written in the Starlark∩Python subset so it is both `load()`ed by `//BUILD.bazel` (for
`GAZELLE_BUILD_TAGS`, the `//:gazelle` `build_tags`) and exec'd by `tasks/build_tags.py` — no codegen
step. Edit that file to add or change a tag, using `set([...])` (a `{...}` literal is a dict in
Starlark). The `AgentFlavor` mapping stays in `build_tags.py`, since Starlark has no enums.

Unit tests are flavorless. `dd_agent_go_test` always uses the minimal `test` tag and derives extra,
package-local tag combinations from `//go:build` constraints. Dependency-only optimization tags in
`DEP_ONLY_TAGS` are not propagated through ordinary test graphs. The inheritable
`# gazelle:go_canonical_test_tag_set tag tag ...` directive (one line per combination) defines canonical combinations for the
tags it names. Gazelle uses those combinations instead of unsafe partial modes and only considers
embedded library constraints when a configured combination satisfies them.

Some `//go:build` constraints name a tag that a canonical set covers *and* a tag that no canonical
set mentions. `//go:build trivy && containerd` is one: `containerd` belongs to the canonical set
`containerd cel`, but no canonical set mentions `trivy`, so that set on its own cannot compile the
file. Gazelle does not give up there — it derives the minimal combination the constraint needs
(`containerd trivy`) and adds every canonical set that shares a tag with it, producing
`cel containerd trivy`. The canonical grouping is still honoured, and the sources still get a test
target.

This only applies when the canonical set and the constraint can coexist. A constraint that
contradicts a canonical set produces no combination at all, and its sources stay out of the wildcard
test runs. For example `//go:build kubeapiserver && !kubelet` grows to include `kubelet`, because
`kubeapiserver` and `kubelet` share the canonical set
`cel clusterchecks kubeapiserver kubelet` — and the result then fails the constraint's
own `!kubelet`.

Combinations built this way can be long, and target names are budgeted against the Windows runfiles
path length (see the Windows section). When `dd_agent_go_test` fails with a path-length error, add a
short suffix for the combination to `_TAG_SET_SUFFIX_ALIASES` in
`//bazel/rules/go:dd_agent_go_test.bzl`.

A `go_library` does not always inherit the tags of the test or binary above it. A patched-in
incoming transition (`//bazel/go_tags:transition.bzl`) drops all non-stdlib root tags when its
transitive closure reads none of them in `//go:build` lines, keeping only any stdlib-affecting tags
(such as `netcgo`, `netgo`, `osusergo`). Tag-insensitive libraries therefore share a configuration across root `gotags` sets with the same
stdlib tag subset whenever the rest of the configuration (including any saved original tags needed
by non-Go dependency edges) also matches. A library that reads any non-stdlib root
tag keeps all of them: arbitrary subsets would multiply configurations and repeat toolchain
resolution. The per-import-path tag lists live in the generated
`bazel/go_tags/closure_tags.bzl`, which lists only the packages whose closure reads a root tag (or
contains a generated source it can't scan, `None`: keep all tags). A package missing from it is
treated as reading no root tag, so a stale manifest silently drops tags: a new package gated on
`//go:build docker` compiles without those files, and its tests may pass vacuously. Run
`dda inv go.write-tag-manifest` (or `dda inv tidy`) after adding a package or changing a build
constraint or a dependency; the `go-mod-tidy` pre-push hook does it too, and `bazel:lint`
fails on a stale manifest. Resolve merge conflicts in the file by rerunning the command.

## Starlark language

Starlark is Python-like but with deliberate restrictions for hermeticity and parallelism. Key divergences:

- No recursion, no `while`, no `yield`, no `class`, no `import` (use `load`), no `try`/`except`/`finally`.
- `set` and `float` types exist (Bazel 8+), but there is no set literal syntax — `{...}` is always a dict, so build sets with `set([...])`. No generator expressions. No implicit string concatenation.
- `for` and `if` statements are not allowed at the **top level** of a file — only inside functions. In BUILD files list
  comprehensions are allowed at top level.
- Global variables become **immutable** once the file finishes loading. Values loaded from another `.bzl` file are
  frozen immediately — calling a function that modifies a loaded list is a runtime error.
- `int` is 32-bit signed. Dict literals may not have duplicate keys.
- Strings are not iterable. Use `==` instead of `is`. Comparison operators (`<`, `>`) are not defined across types.
- Each rule, `.bzl` file, and `BUILD` file gets its own execution context; mutation inside a context is fine, but
  mutations from a context to another's values are rejected.

## .bzl (Starlark) style

- Four-space indentation (PEP 8).
- Module-level docstring in every `.bzl` file; docstring for every public function.
- Use the `doc` argument on `rule()`, `aspect()`, and all `attr.*()` calls.
- Private values (not exported) start with one underscore: `_my_helper`. Bazel enforces that private symbols cannot be
  used outside their file.
- Rule implementation functions are always private: `_myrule_impl` for `myrule`.
- `print()` is for debugging only. Never leave `print()` calls in committed code unless guarded by `if DEBUG:` with
  `DEBUG = False`, or denoting an actionable warning, whose message then starts with `WARNING: `.
- **Prefer rules over macros.** Macros expand before analysis, making `bazel query` output hard to interpret and aspects
  unaware of them. Use macros only for targets intended to be referenced directly at the CLI.
- Internal macro targets (not meant to be used directly) must have:
  - names prefixed with `<name>_` or `<name>.` or `<name>-`,
  - `visibility = ["//visibility:private"]`,
  - `tags = ["manual"]` (excluded from `:all` and `//...` wildcards).

### .bzl file organisation

- Limit exported symbols per `.bzl` file — broad "utility" files cause wide rebuilds when anything changes.
- Each file should export multiple symbols only when they are always used together. Otherwise split into separate files.

## Labels and references

- `@@canonical_name//pkg:target` — canonical label (stable, preferred in generated code).
- `@apparent_name//pkg:target` — apparent label (resolved relative to the consuming module's `MODULE.bazel`).
- From inside an external repo or macro, `@@//pkg:target` refers to the *main* repo. Use this when you need an absolute
  reference to the root.
- `//my/pkg` is shorthand for `//my/pkg:pkg` — it is **not** a wildcard for all targets in that package (use
  `//my/pkg:all` or `//my/pkg:*`).
- `BUILD.bazel` takes precedence over `BUILD` when both exist; prefer `BUILD.bazel`.

## Visibility

- `//visibility:private` is the default for targets that are implementation details.
- Prefer `__subpackages__` over `__pkg__` for cross-package access within the same team's subtree.
- Avoid `default_visibility = ["//visibility:public"]` at the package level — it makes every target in the package
  globally accessible.
- Call `exports_files([...])` for any source file that external targets need to reference. Source files are
  package-private by default.
- In symbolic macros, visibility is scoped to the **`.bzl` file's package**, not the `BUILD` file that calls the macro.

## Rule implementation patterns

Key patterns every rule implementation should follow:

**Implicit dependencies (private attrs):** Use a `_`-prefixed attr with a default `Label` to hard-wire a tool dependency
the user cannot override. The tool is always available via `ctx.attr._compiler` without caller involvement. If the tool
needs to be overridable, use a public attr with a default.

**Declaring outputs:** Use `ctx.actions.declare_file(ctx.label.name + ".ext")` for generated files. Each generated file
must be the output of exactly one action. Use `ctx.actions.declare_directory` for tree artifacts.

**Actions:** Register with `ctx.actions.run`, `ctx.actions.run_shell`, `ctx.actions.write`, or
`ctx.actions.expand_template`. Actions must list **all** inputs and must produce **all** declared outputs. The set of
inputs/outputs must be determined at analysis time — it cannot depend on action results. Give every action a `mnemonic`
(e.g. `"MyCompile"`) for filtering with `aquery` and UI display.

**Providers:** Return a list of provider objects (not a legacy `struct`). Always provide `DefaultInfo` with the `files`
depset for outputs that should be built by default. Rules that perform actions but don't set `DefaultInfo` make
debugging harder — those actions are pruned when the target is built in isolation.

**Runfiles:** Merge runfiles from all dep attributes that may carry runtime files (`srcs`, `deps`, `data`):

```python
runfiles = ctx.runfiles(files = ctx.files.data)
for attr in (ctx.attr.srcs, ctx.attr.deps, ctx.attr.data):
    for t in attr:
        runfiles = runfiles.merge(t[DefaultInfo].default_runfiles)
return [DefaultInfo(runfiles = runfiles)]
```

**C++ interop:** To depend on or integrate with C++ rules, use `@rules_cc//cc:find_cc_toolchain.bzl`:
`use_cc_toolchain()` in `toolchains` + `find_cpp_toolchain(ctx)` to get `CcToolchainInfo`. Rules consuming C++ deps
receive `CcInfo` (contains `CompilationContext` and `LinkingContext`). If your rule propagates `CcInfo` through non-C++
rules (e.g. a Java rule with native deps), wrap it in a custom provider — do not expose raw `CcInfo` through rules where
the C++ semantic doesn't hold.

## Symbolic macros

- Declared with `macro()`. The framework auto-injects `name` and `visibility`; include them in the signature.
- All targets created by the macro must be named `name`, `name_*`, `name.*`, or `name-*`.
- Attrs inspected in the implementation body (strings, lists, bools) need `configurable = False`; otherwise they arrive
  as `select`-compatible wrappers and calls like `.join()` fail.
- `attr.label()` attrs need not be `configurable = False` if only passed through to child rules.
- No `glob()` inside symbolic macros — move glob calls to BUILD files.
- Use `finalizer = True` when the macro needs to inspect `native.existing_rules()`.
- Call `native.exports_files([output])` for any checked-in file the macro exposes, so the `_diff_test` (or other
  generated targets) can access it. Package-private files are invisible to macro-generated targets.
- Use `inherit_attrs = native.cc_library` (or any rule/macro symbol) to forward the wrapped symbol's attrs via
  `**kwargs`. Inherited non-mandatory attrs default to `None` — always guard with `(tags or []) + [...]`.
- Macro visibility is checked based on the **declaring** macro's package, not the calling BUILD file. Internal targets
  are invisible to callers unless the macro forwards its own `visibility` parameter to them.
- Targets declared without forwarding `visibility` are private to the macro; do not declare them with
  `["//visibility:public"]` — that overrides whatever the caller specified.

## Legacy macros

Prefer symbolic macros. Use legacy macros only when a parameter type isn't representable as a Starlark `attr`.

- Label strings in legacy macros resolve relative to the **BUILD file**, not the `.bzl` file. Wrap with `Label()` to
  make cross-repo references resolve correctly:
  ```python
  Label("@dep_of_my_ruleset//tools:foo")  # resolves within the ruleset, regardless of caller's repo
  ```
- Debug by inspecting the expanded form: `bazel query --output=build //my/path:all`
- Filter by origin: `bazel query 'attr(generator_function, my_macro, //my/path:all)'`

## Aspects

Aspects augment the build graph by propagating additional information and actions along dependency edges without
modifying the targets themselves. Typical uses: IDE integrations, cross-cutting linting, protobuf code generation.

```python
MyAspectInfo = provider(fields = ["count"])

def _my_aspect_impl(target, ctx):
    # target — the Target the aspect is applied to; provides access to its providers
    # ctx.rule.attr — the rule attributes of that target (after aspect propagation)
    count = 0
    if hasattr(ctx.rule.attr, "srcs"):
        for src in ctx.rule.attr.srcs:
            count += len(src.files.to_list())
    for dep in ctx.rule.attr.deps:
        count += dep[MyAspectInfo].count
    return [MyAspectInfo(count = count)]

my_aspect = aspect(
    implementation = _my_aspect_impl,
    attr_aspects = ["deps"],          # propagate along "deps"; use ["*"] for all attrs
    required_providers = [SomeInfo],  # only apply to targets providing SomeInfo
    attrs = {
        "_tool": attr.label(          # private label attrs for tools
            default = "//tools:my_tool",
            executable = True,
            cfg = "exec",
        ),
    },
)
```

- Aspect implementations take **two** arguments: `target` and `ctx` (unlike rules which take only `ctx`).
- Aspects may **never** return `DefaultInfo`. Returning a provider already returned by the underlying rule is an error
  (except `OutputGroupInfo`, which is merged, and `InstrumentedFilesInfo`, taken from the aspect).
- Public aspect attrs (`bool`, `int`, `string`) serve as parameters. For rule-propagated aspects, values come from the
  attribute of the same name on the calling rule; `int`/`string` params require `values = [...]`.
- When propagating along `attr_aspects`, `ctx.rule.attr.deps` holds the *aspect applications* of those deps (i.e.,
  `[A(Y), A(Z)]`), not the raw targets — access the aspect's providers directly.
- Aspects can declare `toolchains = [...]` just like rules; same AEG rules apply.
- Invoke from the CLI: `bazel build //my:target --aspects=path/to/file.bzl%aspect_name`
- Attach to a rule's attribute: `attr.label_list(aspects = [my_aspect])` — aspect parameters are read from the rule's
  attribute of the same name.

## Build settings and transitions

### Custom build settings (flags)

User-defined build settings replace `--define`. Declare with `build_setting` on `rule()`:

```python
# bazel/flags/flags.bzl
string_flag = rule(
    implementation = lambda ctx: [FlagInfo(value = ctx.build_setting_value)],
    build_setting = config.string(flag = True),  # flag=True → user-settable from CLI
)
```

```python
# bazel/flags/BUILD.bazel
string_flag(name = "mode", build_setting_default = "opt")
```

Use on the command line with the full target path:

```sh
bazel build //... --//bazel/flags:mode=dbg
```

For `select()`, reference via `flag_values`:

```python
config_setting(name = "dbg", flag_values = {"//bazel/flags:mode": "dbg"})
```

Predefined flag rules (string, bool, int enums) are in `@bazel_skylib//rules:common_settings.bzl`.

### Transitions

A transition maps one build configuration to one or more output configurations. Use them to build deps in a different
configuration than their parent (e.g., compile a dep for a specific CPU).

```python
# 1:1 outgoing edge transition
def _arm_impl(settings, attr):
    return {"//command_line_option:cpu": "arm"}

to_arm = transition(implementation = _arm_impl, inputs = [], outputs = ["//command_line_option:cpu"])

my_rule = rule(
    implementation = _impl,
    attrs = {"dep": attr.label(cfg = to_arm)},  # outgoing edge
)
```

- **Incoming** edge transition: attached to `rule(cfg = ...)`. Must be 1:1.
- **Outgoing** edge transition: attached to `attr.label(cfg = ...)`. Can be 1:1 or 1:N.
- The `outputs` list must be returned in full even for no-ops; return `{}` / `[]` / `None` as shorthand for "keep all
  outputs unchanged".
- Transitions cannot be attached to native rules (only to Starlark rules).
- Do not transition on `--define` (unsupported) or `--config` (it is an expansion flag).
- **Performance:** every new configuration multiplies the build graph. A 1:2 transition at depth N creates 2ⁿ configured
  instances of its transitive deps. Prefer single-platform builds; add transitions only when cross-compilation is a core
  requirement.

## Toolchains

The toolchain framework decouples rule logic from platform-specific tool selection.

- Rules declare a dependency on a `toolchain_type` (not a concrete tool):
  ```python
  my_rule = rule(
      toolchains = ["//tools:toolchain_type"],
      ...
  )
  ```
- The impl accesses the resolved toolchain via `ctx.toolchains["//tools:toolchain_type"]`, which returns a
  `ToolchainInfo` provider.
- Register toolchains in `MODULE.bazel`: `register_toolchains("//tools:my_toolchain")`
- In toolchain rule attrs:
  - `cfg = "exec"` — artifacts that run *during* the build (compilers, code generators). Built for the execution
    platform.
  - `cfg = "target"` — artifacts that end up *in* the final output (runtime libraries). Built for the target platform.
- **`select()` on a `cfg = "exec"` attr resolves under the *target* configuration**, not the exec configuration.
  Workaround: wrap the `select()` in an `alias()` target; the alias evaluates under exec.
- The `_toolchain` rule (by convention) **must not create build actions**; it only collects artifacts and returns them
  via `platform_common.ToolchainInfo(field = ...)`. Actions are created by the consuming rule.
- Optional toolchains: use `config_common.toolchain_type("//tools:type", mandatory = False)` in `toolchains = [...]`. If
  resolution fails, `ctx.toolchains["//tools:type"]` returns `None` instead of erroring.
- Toolchain priority order (earlier = higher priority): `--extra_toolchains` → root module's `register_toolchains` →
  non-root modules. Within a `register_toolchains` call, first listed wins.
- Debug toolchain resolution: `bazel build //... --toolchain_resolution_debug=.*`
- `cquery 'deps(//my:target, 1)' --transitions=lite | grep toolchain` shows which deps came from toolchain resolution.

## Execution groups

Execution groups allow a single rule to run different actions on different execution platforms (e.g., compile on a
remote Linux worker, link/sign on a local macOS machine). Each group has its own toolchain resolution.

```python
my_rule = rule(
    _impl,
    exec_groups = {
        "link": exec_group(
            exec_compatible_with = ["@platforms//os:linux"],
            toolchains = ["//foo:toolchain_type"],
        ),
    },
    attrs = {
        "_linker": attr.label(cfg = config.exec("link")),  # built for the "link" exec group
    },
)
```

In the implementation, assign actions to a group and access its toolchain:

```python
def _impl(ctx):
    foo_info = ctx.exec_groups["link"].toolchains["//foo:toolchain_type"].fooinfo
    ctx.actions.run(
        inputs = [foo_info],
        exec_group = "link",   # action runs on the "link" execution platform
        ...
    )
```

Built-in exec groups: `test` (test runner actions) and `cpp_link` (C++ linking).

Use `exec_properties` with `<group>.<key>` syntax to allocate extra resources per action group without affecting the
rest of the target:

```python
my_rule(name = "foo", exec_properties = {"mem": "4g", "link.mem": "32g"})
```

### Automatic execution groups (AEGs)

From Bazel 7 onward, Bazel automatically creates an exec group per toolchain type registered on a rule — you no longer
need explicit `exec_groups` for the common case of one toolchain per action.

When calling `ctx.actions.run` or `ctx.actions.run_shell` with an executable from a toolchain, you **must** pass
`toolchain =` so Bazel knows which exec group to use:

```python
ctx.actions.run(
    executable = ctx.toolchains["//tools:toolchain_type"].tool,
    toolchain = "//tools:toolchain_type",  # required for AEGs
    ...
)
```

If the action does not use any toolchain tool, pass `toolchain = None`.

Only define manual `exec_groups` when a single action needs tools from **two or more** toolchains on the **same**
execution platform — that case cannot be expressed with AEGs alone.

## Platforms and `select()`

Three distinct platform roles: **host** (where Bazel runs), **execution** (where build actions run), **target** (what
the output runs on). Defaults to `@platforms//host` for all three unless `--platforms` is specified.

Platform-conditional attributes:

```python
config_setting(name = "on_linux",
    constraint_values = ["@platforms//os:linux"])
my_rule(deps = select({":on_linux": [":linux_dep"],
                        "//conditions:default": [":generic_dep"]}))
```

- `//conditions:default` is the mandatory fallback.
- Matches must be unambiguous: if two `config_setting`s both match, one must be a strict superset of the other, or both
  must resolve to the same value.
- `--enable_platform_specific_config` (set in `.bazelrc`) auto-activates `build:linux`, `build:macos`, `build:windows`
  configs based on host OS.

### Incompatible targets

Use `target_compatible_with` to declare that a target only makes sense on certain platforms. Incompatible targets are
silently skipped in wildcard builds (`//...`, `:all`) but cause an error if named explicitly.

```python
cc_library(
    name = "win_driver_lib",
    srcs = ["win_driver_lib.cc"],
    target_compatible_with = ["@platforms//os:windows", "@platforms//cpu:x86_64"],
)
```

For OR logic (compatible with macOS or Linux but nothing else):

```python
target_compatible_with = select({
    "@platforms//os:osx": [],
    "@platforms//os:linux": [],
    "//conditions:default": ["@platforms//:incompatible"],
})
```

A named target that is `target_compatible_with` an incompatible platform reports
`Target //foo:bar was skipped`, and `bazel run` then fails with
`ERROR: No targets found to run`. That is the expected outcome, not a bug — check
the target's constraints before assuming the rule is broken.

### Running Windows-only generators from Linux

Some code generators reflect over the Go types compiled *into* the generator
binary (e.g. `//pkg/security/generators/backend_doc`, which produces
`backend_<os>.schema.json` from the `serializers` types). Their per-platform
output therefore cannot be cross-compiled: it needs a binary built *for* that
platform and then actually executed.

For Windows, such a generator runs through `@rules_wine`. The module
downloads a pinned Wine and executes it from a throwaway prefix; on Linux and
macOS arm64 an x86_64 payload runs under FEX inside a native arm64 Wine. Follow
the `backend_windows_schema_gen` pattern: a `go_cross_binary` of the generator
for `windows_amd64`, a native `run_binary` on Windows, a rule that calls
`windows_actions` elsewhere, and an `alias` that selects on
`@platforms//os:windows`. Intel macOS has no default distribution. Wine is for
local regeneration only: tag the Wine target, the alias and its
`write_source_file` `manual`, and check the committed output with a `diff_test`
against the native target, which only runs on Windows.

`cgo_godefs` with `platform = "windows"` needs no Wine: it only runs the C
compiler on headers. On a Windows exec platform it uses winlibs gcc; elsewhere
hermetic clang targets `x86_64-w64-mingw32` with the winlibs headers as sysroot,
and the output is the same. `bazel run //pkg/network/driver:types_godefs`
regenerates `types_windows.go` from Linux or macOS; the `_test` diff stays
Windows-only. Include Windows headers in lowercase (`<windef.h>`, not
`<WinDef.h>`): Linux filesystems are case-sensitive and MinGW names them in
lowercase.

## Depsets and rule performance

Accumulating deps with plain lists is O(n²). Use depsets.

Depset ordering is determined at construction and affects `to_list()` traversal. Choose `order` deliberately:

- `postorder` — leaves before roots (typical for classpath-style flags where a library must precede its consumers).
- `preorder` — roots before leaves.
- `topological` — all parents before their children; useful for linkers that require this ordering.
- `default` — no ordering guarantee (cheapest; use when order truly doesn't matter).

Depsets compare by **identity**, not contents — two separately constructed depsets with the same elements are not equal.
Do not use depsets as dict keys or compare them with `==`.

```python
# Bad — O(n²) memory
all_files = []
for dep in ctx.attr.deps:
    all_files += dep[MyProvider].files.to_list()

# Good — O(n)
all_files = depset(transitive =
    [dep[MyProvider].files for dep in ctx.attr.deps])
```

- Never call `depset.to_list()` in non-terminal rules (not even at `*_binary` level, as building `//...` makes it O(n²)
  again).
- Never call `depset()` inside a loop — collect the transitive list first, then create one depset at the end.
- Use `ctx.actions.args()` for command-line building; it defers depset expansion to execution time, avoiding memory
  spikes.
- Pass a depset directly to `ctx.actions.run(inputs = …)` — do not flatten it to a list.

## Runfiles

**Never hardcode runfile paths.** Canonical repo name format is unstable across Bazel versions and workspace
configurations.

Use the language-specific runfiles library instead:

```go
// Go: github.com/bazelbuild/rules_go/go/runfiles
r, _ := runfiles.New()
path, _ := r.Rlocation(filepath.Join(runfiles.CallerRepository(), "path/to/file"))
```

In `genrule` or test `args`, use the `$(rlocationpath :target)` Make variable, not `$(location)`.

## Shell portability — use Bash as a last resort

`genrule`, `sh_binary`, `sh_test`, and `ctx.actions.run_shell()` all require Bash. Since Bazel 1.0, every other rule
type is Bash-free. Bash is the single biggest portability hazard in Bazel builds:

- **Windows**: Bash is not installed by default. Building those rules requires MSYS2, configured via `BAZEL_SH` /
  `--shell_executable` in `.bazelrc`. This dependency is increasingly absent on developer machines.
- **macOS**: the system shell (`/bin/bash`) is version 3.2 (2007, last GPLv2 release — Apple does not ship later
  versions for licensing reasons). It lacks `declare -A` (associative arrays), `mapfile`/`readarray`, and many features
  added in Bash 4/5. Users may have Homebrew Bash 5.x, but that is not guaranteed and must not be assumed.
- **Linux CI containers**: minimal images often omit Bash or ship Dash as `/bin/sh`.

Preferred order for anything that would otherwise use a shell:

1. **`run_binary()` / `native_binary()`** from `bazel-lib` (or `bazel-skylib` as a fallback) — Bash-free on all
   platforms, pre-built binaries for platform-specific helpers. Use them in BUILD files and macros before reaching for
   `genrule`.
   ```python
   load("@bazel_lib//lib:run_binary.bzl", "run_binary")
   run_binary(
       name = "gen_foo",
       tool = "//tools:my_tool",
       srcs = [":input"],
       outs = ["foo.out"],
       args = ["$(location :input)", "$(location foo.out)"],
   )
   ```

2. **`ctx.actions.run`** — explicit executable, no shell involvement at all. The right default for Starlark rules.

3. **`py_binary` + `rules_python`** — when scripting logic is complex enough to warrant a real language but a compiled
   binary is overkill. Python is available on all platforms via `rules_python` which manages the interpreter
   hermetically. More heavyweight than options 1–2 but far more portable than shell scripts.

4. **`genrule` / `ctx.actions.run_shell` / `sh_binary`** — last resort, only when no alternative exists. If you must use
   them: target only POSIX sh (`#!/bin/sh`), never Bash-specific syntax, and document the requirement. In Starlark
   rules, `ctx.actions.run_shell` is preferable to `genrule` because Bazel controls the shell invocation; in repository
   rules, there is no principled way to invoke Bash at all — avoid it there.

## bazel-lib and bazel-skylib

**`bazel-lib`** (`@bazel_lib`, formerly `@aspect_bazel_lib` before 3.0) is the preferred Bash-free toolkit. It is a
superset of `bazel-skylib` in most areas, evolves much faster through community contributions, and ships dedicated
Windows fixes (tools are pre-built `.exe` binaries rather than shell scripts). `bazel-skylib`'s declared scope is frozen
and no longer accepts feature requests. This repo uses `bazel_lib` 3.x — loads are `@bazel_lib//lib:...`.

| Task | `bazel-lib` | `bazel-skylib` fallback |
|------|-------------|------------------------|
| Run a binary as a build action | `run_binary()` — adds directory outputs, richer makevar expansion | `run_binary()` |
| Copy a file | `copy_file()` | `copy_file()` |
| Copy a directory | `copy_directory()` | — |
| Copy files/dirs to an output dir | `copy_to_directory()` | — |
| Copy source files to `bazel-bin` | `copy_to_bin()` | — |
| Expand a template (hermetic toolchain) | `expand_template()` | `expand_template()` (shell-based) |
| Write text with correct line endings | — | `write_file()` |
| Diff two files or directories | `diff_test()` | `diff_test()` (files only) |
| Write generated files back to source | `write_source_files()` | — |
| Wrap a pre-built native binary | — | `native_binary()` / `native_test()` |
| Platform detection utilities | `platform_utils()` | `selects.bzl` |
| Stamping (version embedding) | `stamping.bzl` | — |
| Params files for long command lines | `params_file()` | — |

Note: `tar`, `jq`, and `yq` were split into separate modules in 3.0 — they are no longer part of `bazel_lib`.

## Hermeticity

A build is hermetic when it depends only on declared inputs. Violations cause incorrect incremental builds and cache
poisoning.

Common sources of non-hermeticity to avoid:
- Embedding timestamps, build IDs, or host-specific strings in outputs.
- Invoking tools from `PATH` or system directories. Use toolchain rules or `ctx.executable` from a `tools` attribute.
- Writing to the source tree during build actions (only outputs declared in `ctx.declare_file()` are allowed).

To verify hermeticity: run `bazel build //...` twice in a row with no source changes. The second build must perform zero
actions.

For remote execution (RBE), the same constraints apply with no exceptions:
- Never reference tools via `PATH`, `JAVA_HOME`, or env vars — remote executors run each action in isolation.
- Test locally with `--strategy=linux-sandbox` to simulate RBE isolation before enabling remote execution.

## Sandboxing

The `.bazelrc` enables `--strategy=sandboxed` on Linux and macOS. Windows uses `--strategy=standalone` (no sandbox
available).

- `linux-sandbox` uses Linux namespaces (similar to Docker). It does not work inside an unprivileged container; Bazel
  automatically falls back to `processwrapper-sandbox`.
- `processwrapper-sandbox` works on any POSIX system.
- Use `--reuse_sandbox_directories` to reduce sandbox setup overhead (also helps on Windows and macOS).

Debugging failed sandboxed builds:

```sh
bazel build //target --verbose_failures --sandbox_debug
```

This keeps the sandbox directory on disk for inspection. Disable `--sandbox_debug` immediately after debugging — it
fills disk quickly.

## Persistent workers

Persistent workers are long-running processes that handle multiple compilation requests, avoiding per-action JVM/tool
startup cost. Enabled by default for Java and Kotlin; also available for Scala and others.

- Speed-up is 2–4× for Java, ~2.5× for Bazel itself.
- Workers run with sandboxing when dynamic execution is active.
- Tune concurrency with `--worker_max_instances=<N>` (default 4 per mnemonic).
- To explicitly use workers: `--strategy=Javac=worker,local` (with `local` as fallback).

## Dynamic execution

Dynamic execution races local and remote execution for the same action, using whichever finishes first. Requires both
local and remote execution to be configured.

- Enable with `--internal_spawn_scheduler` and then `--strategy=<mnemonic>=dynamic`.
- `--dynamic_local_execution_delay=<ms>` (default 1000 ms) delays local start after a remote cache hit to avoid
  redundant local work — tune to slightly above typical cache-hit round-trip time.
- Persistent workers automatically sandbox when used with dynamic execution.

## Windows

All Windows developers are expected to have **Developer Mode enabled**, which grants the necessary privileges for
symlink creation without administrator elevation. The `.bazelrc` sets `--enable_runfiles` accordingly.

**Runfiles file junctions.** `--enable_runfiles` builds the runfiles tree with directory junctions. Windows junctions
cannot point at files, so a file runfile shows up as a directory (`d----l`) and `open()` fails with `Permission
denied` / `The directory name is invalid`. For generated trees that must be reachable as a directory (not file-by-file),
`copy_to_directory` so the runfiles entry is one directory junction to a real directory of real files (see
`//rtloader/test:dir_with_python_home`). Prefer the runfiles library over constructing paths under `*.runfiles`.

**No sandbox.** Windows uses `--strategy=standalone`. Builds are less hermetic by default — undeclared dependencies that
happen to be present locally will succeed locally and fail in CI or RBE.

**Hermetic MSVC / MSBuild.** MinGW is the default Windows `cc_toolchain`. Hermetic `cl.exe`,
Windows SDK, and MSBuild come from `@msvc_toolchains` (staged by
`bazel/patches/toolchains_msvc/`). Drive MSVC-only sources (C++/WinRT, etc.) with
`run_binary` + hermetic MSBuild — see `tools/windows/DatadogInterop/BUILD.bazel` and
`deps/cpython.BUILD.bazel` (`python_win`) — so the rest of the Windows tree stays on MinGW.
Only do this for a library the Go side loads over a C ABI: MSVC and MinGW objects must not
be linked into the same binary.

**Path separators.** Bazel stores paths with `/` internally. When constructing command lines or environment variables
for actions, replace `/` with `\` for Windows tools that don't accept forward slashes:

```python
def as_path(p, is_windows):
    return p.replace("/", "\\") if is_windows else p
```

**Absolute paths.** On Windows they start with a drive letter (`C:\...`), not `/`. Rules that detect absolute paths by
looking for a leading `/` will fail silently on Windows.

**Environment variables.** Windows env var names are case-insensitive. Use UPPERCASE names throughout for portability.
Minimize action environments — env vars are part of the cache key.

**Executable extensions.** Every executable output must have an extension (`.exe` or `.bat`). Shell scripts (`.sh`) are
not executable on Windows and cannot be used as `ctx.actions.run`'s `executable`. Empty `.bat` files cannot be executed
— write at least one space if you need a no-op script.

**Bash.** The `.bazelrc` configures MSYS2 bash (`BAZEL_SH`, `--shell_executable`) for the rules that require it. Avoid
those rules — see the [Shell portability](#shell-portability--use-bash-as-a-last-resort) section above.

**Run from `cmd.exe` or PowerShell**, not MSYS2/Git Bash. MSYS2 auto-converts path arguments like `//foo:bar` to Windows
paths, breaking Bazel label syntax.

**File deletion.** Open files cannot be deleted on Windows ("Access Denied"). Close handles eagerly. A running process
also holds its working directory open, preventing deletion.

**Path length.** File APIs go up to 32,767 characters (Developer Mode removes the legacy 260-character limit), but a
process's *current directory* is still capped at `MAX_PATH` (260) unless the binary ships a `longPathAware` manifest —
and Bazel's Windows test wrapper (`tools/test/windows/tw.cc`) does not. It `chdir`s into
`<target>_/<target>.exe.runfiles` before launching the test, so an over-long target name fails at test time with
`Could not chdir` / `Failed to load runfiles` (error 206, `ERROR_FILENAME_EXCED_RANGE`) rather than at build time.
The target name is spent twice in that path, so keep target names, tag-set suffixes, and package depth short.
`dd_agent_go_test` enforces the budget at analysis time via `_test_tag_set_check_name()` in
`//bazel/rules/go:dd_agent_go_test.bzl`.

**CI lane split.** Windows is the only platform whose Bazel tests run in two jobs, partitioned by the complementary
`--config=no-dd-agent-go-tests` / `--config=dd-agent-go-tests-only` filters in `bazel/configs/go_tests.bazelrc`. The
runner has 16 CPUs, and building the repo alongside ~1k race-instrumented Go tests starves them enough that tests
asserting on wall-clock time fail. Prefer waiting on a signal over a fixed duration in any test that runs there.

**Go test link memory.** Windows race/cgo Go test binaries can exhaust the container or host commit limit during
external linking (`VirtualAlloc ... errno=1455`).
Linking binaries or tests depending on the Pulumi k8s SDK peaks at 25x to 35x their binary's on-disk footprint, beyond
the 2048 MB `GoLink` books: tag those that fail `go_link:enormous` to book 6144 MB (`rules_go-link-resource-set.patch`).
Neither a `resources:memory` tag, which only books test actions, nor an `exec_properties` entry, also sent as a remote
execution platform property that no RBE worker advertises, reaches `GoLink`.

## Testing

BPF and NPM tag variants are excluded by the default `--test_tag_filters`, even
when named explicitly. To run a focused variant, override the filter, for example:

```sh
bazel test --test_tag_filters= //pkg/util/kernel/headers:headers_test_bpf
```

Check the reported executed test count; building a filtered target does not run it.

### Debugging Go tests

`dd_agent_go_test` links test binaries with `-s -w`, so they carry no symbol table or DWARF. To debug one (e.g. with
delve), keep the symbols with `--//bazel/rules/go:keep_test_symbols` (or add it to `user.bazelrc`). It only changes the
test link actions, so library compiles still hit the remote cache. `-c dbg` and `--@rules_go//go/config:debug` also
keep the symbols, but rebuild everything without remote cache hits.

### Testing rules (Starlark unit tests)

Use `bazel-skylib`'s `unittest.bzl` to test rule analysis behavior (providers, actions) without running a full build:

```python
load("@bazel_skylib//lib:unittest.bzl", "asserts", "analysistest")

def _my_rule_test_impl(ctx):
    env = analysistest.begin(ctx)
    target_under_test = analysistest.target_under_test(env)
    asserts.equals(env, "expected", target_under_test[MyInfo].val)
    return analysistest.end(env)
```

- Assertions are stored in a generated script and fail at test execution time (not analysis time).
- Analysis tests are limited to targets with at most ~500 transitive dependencies.
- Test failures from `fail()` show as build errors, not test failures — use `asserts.*` instead.

### Test runner contract

- A test passes if and only if its process exits with code 0. Writing `PASS` or `FAIL` to stdout has no effect.
- Tests must be hermetic: they may only access declared runfiles and resources guaranteed by the runner.
- The `$TEST_TMPDIR` environment variable points to a writable scratch directory (unique per test run).
- The `$TEST_SRCDIR` variable points to the runfiles tree root; access test data via the runfiles library, not hardcoded
  paths.
- `size` (`small`/`medium`/`large`/`enormous`) controls timeouts; `--test_timeout` overrides per invocation.

## Querying the build graph

Three query tools, each at a different build phase:

| Tool | Phase | Understands `select()` | Sees actions |
|------|-------|------------------------|--------------|
| `bazel query` | loading | no | no |
| `bazel cquery` | analysis | yes | no |
| `bazel aquery` | analysis | yes | yes |

Common patterns:

```sh
# All targets in a package
bazel query //my/pkg/...

# Dependencies of a target (without toolchain noise)
bazel query --noimplicit_deps 'deps(//my:target)'

# Reverse dependencies: what depends on //lib:foo?
bazel query "rdeps(//..., //lib:foo)"

# Why does A depend on B?
bazel query "somepath(//A, //B)"   # one path
bazel query "allpaths(//A, //B)"   # all paths

# Targets with a specific tag
bazel query 'attr(tags, "my_tag", //...)'

# Visualise as a graph
bazel query --noimplicit_deps 'deps(//my:target)' --output graph | dot -Tpng > graph.png

# Note: tags = ["manual"] excludes targets from //... in build/test,
# but bazel query does NOT filter them.

# cquery: resolve select() under a specific configuration
bazel cquery "deps(//my:target)" --define species=excelsior --noimplicit_deps

# cquery: inspect which deps came from toolchain resolution
bazel cquery 'deps(//my:target, 1)' --transitions=lite | grep toolchain

# cquery: filter out incompatible targets
bazel cquery //... --output=starlark --starlark:expr='target.label if "IncompatiblePlatformProvider" not in providers(target) else ""'

# aquery: inspect actions for a target
bazel aquery '//src:target_a'

# aquery: filter actions by input filename pattern
bazel aquery 'inputs(".*\\.go", deps(//my:target))'

# aquery: filter by mnemonic (e.g., all GoCompile actions)
bazel aquery 'mnemonic("GoCompile", deps(//my:target))'
```

`cquery` understands configuration; use it when `select()` matters. `aquery` shows the action graph (inputs, outputs,
command lines); use it to debug what commands Bazel will run.

## Performance profiling

```sh
# JSON trace — open in chrome://tracing or perfetto.dev
# (always written to bazel-invocation.profile.gz, see "Invocation diagnostics"; copy it before the next run)
bazel build //... --profile=/tmp/bazel.profile

# Starlark CPU profile (pprof format)
bazel build //... --starlark_cpu_profile=/tmp/starlark.prof
pprof -text -lines /tmp/starlark.prof

# Memory: dump heap to pprof
bazel dump --skylark_memory=$HOME/prof.gz
pprof -flame $HOME/prof.gz
```

Use `query` / `cquery` to investigate build size regressions before profiling execution:
- Many new packages loaded → dependency graph growth (check `deps()` for new transitive deps).
- Many new targets configured → diamond dependencies or platform proliferation.
- Many new actions created → check `aquery --output=summary`.

## eBPF programs and code generation

eBPF programs, runtime compilation bundles, and cgo godefs type definitions
are built with Bazel. Two convenience targets in `pkg/ebpf/BUILD.bazel`
cover the most common workflows:

```bash
# Build every eBPF .o program and runtime flattened .c file at once
bazel build //pkg/ebpf:all_ebpf_programs

# Build the DEBUG=1 <name>-debug variants (not part of all_ebpf_programs)
bazel build //pkg/ebpf:debug_ebpf_programs

# Verify all committed cgo godefs files are up to date.
# Covers both Linux and Windows targets; incompatible tests are
# skipped automatically via target_compatible_with.
bazel test //pkg/ebpf:verify_generated_files
```

`dda inv system-probe.object-files` stages only the shipped objects and runtime
sources into `pkg/ebpf/bytecode/build/` (`//pkg/ebpf:install_object_files`). Pass
`--tests` to also stage the test-only ones (`install_test_object_files`), and
`--debug` for the `-debug` variants (`install_debug_object_files`). A run without
a flag removes the matching stale files. `system-probe.test` and KMT pass `--tests`.

When a `verify_generated_files` test fails, run the corresponding
`write_source_file` target to update the committed file:

```bash
# Update a single cgo godefs output
bazel run //pkg/ebpf/lockcontention:types_godefs
```

Runtime compilation integrity hash files (`pkg/ebpf/bytecode/runtime/*.go`) are
`.gitignored` and generated during the build by `bazel_build_ebpf()`.  To update
one locally: `bazel run //pkg/ebpf/bytecode:<name>_verify`.

The eBPF target arch (x86_64 or aarch64) always comes from the target platform, never from a flag
or the host. To stage objects for another arch, pass `--platforms` to the plain install, or run
`//pkg/ebpf:install_object_files_{arm64,x86_64}` (also `_baloum` and `install_debug_object_files`),
which `ebpf_pkg_install` generates. `pkg_install` always builds its installer for the host platform. On an arm64 host, `install_object_files_x86_64` and
`install_object_files_baloum_x86_64` fail at analysis: they include the native
`detect-seccomp-bug` helper, which needs an x86_64 C toolchain.

Key Bazel macros:
- `ebpf_prog` / `ebpf_program_suite` (`bazel/rules/ebpf/ebpf.bzl`) — compile `.c` → `.o`
- `cgo_godefs` (`bazel/rules/ebpf/cgo_godefs.bzl`) — `go tool cgo -godefs` + `write_source_file` verification
- `runtime_compilation_bundle` (`bazel/rules/ebpf/runtime_compilation.bzl`) — flatten headers + generate integrity hash `.go` file

## See also

- [Rust in the Datadog Agent](../doc/contrib/code/rust.md)
- [eBPF Core Checks](../pkg/collector/corechecks/ebpf/AGENTS.md)
