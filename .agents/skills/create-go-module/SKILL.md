---
name: create-go-module
description: Use this skill when asked to create a Go submodule in the Datadog Agent repository, split an existing package into its own `go.mod`, or register and wire up a new module in `modules.yml` and `go.work`. Component scaffolding is handled by `create-component`, which delegates module creation to this skill.
allowed-tools: Bash, Read, Write, Edit, Glob, Grep, AskUserQuestion
argument-hint: "[module-path]"
model: sonnet
---

Create a new Go module in the datadog-agent multi-module repository. This repo has 100+ Go modules managed via `modules.yml` and inter-module `replace` directives.

## Instructions

### Step 1: Gather information from the user

Use `AskUserQuestion` to collect the following. If `$ARGUMENTS` provides the path, skip that question.

1. **Module path**: The path relative to the repo root (e.g. `comp/core/mything/def`, `pkg/util/mypkg`). This becomes `github.com/DataDog/datadog-agent/<path>`.

2. **Does the directory already contain Go code?**: If yes, the tool will also update dependent modules. If no, it just creates the `go.mod` and registers the module.

### Step 2: Ensure clean git state

The `create-module` task requires all changes to be committed. Check with `git status` and warn the user if there are uncommitted changes.

### Step 3: Run the create-module task

```bash
dda inv create-module --path=<module-path>
```

For an empty directory, pass `--no-verify` while scaffolding, then run the validation
after adding source files and registering the module in `go.work`. The default
verification tidies consumers before that workspace registration exists.

This task automatically:
- Creates `go.mod` with the correct module path and Go version
- Adds `replace` directives for inter-module dependencies
- Registers the module in `modules.yml` as `independent: true`
- Runs `tidy` across all modules
- Runs linters (`internal-deps-checker`, `check-mod-tidy`, `check-go-mod-replaces`)

### Step 4: Add the module to go.work

For a new directory in a Bazel checkout, first create a `BUILD.bazel` exporting
`go.mod` (`exports_files(["go.mod"])`). Once `go.work` includes the module,
Gazelle's module extension resolves that label before Gazelle itself can run;
without the seed BUILD file, both `tidy` and Gazelle fail during module loading.
Run Gazelle on the new directory after adding its source files to replace the
seed with the generated library and test targets.

`create-module` does not update `go.work`. Run:

```bash
dda inv modules.go-work
```

Expected result: `go.work` gains a `./<module-path>` line in its `use (...)` block, and every module that imported
the package when `create-module` ran has a `replace github.com/DataDog/datadog-agent/<module-path> => <relative path>`
directive, so it resolves the new module from the local tree after tidy.

If another module starts importing the new module later, run `dda inv modules.add-all-replace` then `dda inv tidy`.
Without that `replace`, the module resolves the package from the root module and `go mod tidy` fails with
"ambiguous import".

`modules.add-all-replace` skips `internal/` and `tools/` modules. If one of those
imports an updated consumer transitively, add the new module's local replacement
there too before tidy; otherwise it tries to fetch the unpublished module.

### Step 5: Adjust modules.yml if needed

Read `modules.yml` and review the new entry. The task sets `independent: true` by default. Adjust if needed:

| Field | Values | Notes |
|---|---|---|
| `independent` | `true`/`false` | `true` = tagged and tested independently |
| `used_by_otel` | `true` | Set if the module is used by the OTel agent build |
| `should_tag` | `false` | Set for internal tooling modules that shouldn't be tagged |
| `should_test_condition` | `never`/`always` | Override test behavior |
| `lint_targets` / `test_targets` | list of paths | Override default targets |

Most modules use `default` (no special config) or just set `used_by_otel: true`.

### Step 6: Review generated Bazel changes

`create-module` runs `tidy`, which deliberately updates `deps/go.MODULE.bazel` (`use_repo` declarations for the
module's external dependencies) and regenerates `BUILD.bazel` files. When its `bazel query` fails (for example on
nested worktrees) it also rewrites many unrelated files. Review `git diff` instead of reverting everything:

- `deps/go.MODULE.bazel`: keep added `use_repo` entries for dependencies the new module needs; revert removals and
  reorderings unrelated to the change. Gazelle cannot restore these declarations.
- `BUILD.bazel`: revert changes in packages you did not touch, then run `bazel run //:gazelle -- <dirs>` on the
  packages you changed.

### Step 7: Report results

Report whether the task succeeded or failed. If it failed, read the error output and help fix the issue.

## Important Notes

- All changes must be committed before running `create-module` — the task may restore files on failure.
- To see the current module list: `modules.yml` or `dda inv modules.show`.

## Usage

- `/create-go-module` — Interactive: prompts for the module path
- `/create-go-module comp/core/mything/def` — Pre-fills the path
