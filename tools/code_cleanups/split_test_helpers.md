# Split test helpers out of go_library targets

## Motivation

There are many (~200) instances of a pattern where test scaffolding is in the same go_library as the functional code. This essentially creates a merge-of-two-forks dependency graph, where some dependencies are only for the features of the library, and others are only for the test support code.
This has two drawbacks:
- it leads to less efficient builds because changes the dependencies of either side of the fork cause the library to be rebuilt. This will ripple up to top level level binaries, such that we might have to rebuild and test the entire Agent just because the dependencies of a test harness changed.
- This leads to poor SBOM qualtity, because we see the test dependencies as dependencies of the Agent binaries. It is feasible to account for this by looking at symbols actually linked into the final output, vs symbols in individual files, but this is an expensive and complex check.

For these reasons, we want to begin a process of automatically refactoring these librares to split them cleanly. The text below can be used standalone as a skill to start. It will eventually become the basis of an Bits Code automation.

### Rough skill

Refactor one Go package so that its non-"*_test.go" files gated on the `test` build tag (mocks, test helpers, fx-mock wiring) stop putting their imports into the shipped `go_library` deps, then verify and open one draft PR for that package. The discovery script `find_split_test_helpers_candidates.py` ranks the candidate packages.

Gazelle adds the imports of every non-`_test.go` file to the `go_library` deps, whatever the file's
`//go:build` line says. rules_go then drops a file gated on `test` at compile time, so the shipped
binary is fine, but the Bazel graph (license inventory, SBOM, `bazel query`, tag manifest) shows test
scaffolding such as `fx-mock`, `testify` or `k8s.io/client-go/.../fake` as deps of shipped libraries.

The fix is always a plain source change that gazelle then picks up by itself, one package per PR.
**Never** add `# keep`, `# gazelle:ignore` or `# gazelle:exclude` to hide a dep: the next gazelle run
or reviewer has no way to tell why it is there.

**Prerequisites:** run from a git worktree of this repository with Bazel and `dda` set up. Each
package gets its own worktree and branch (`git worktree add <path> -b <branch> main`).

## Step 0 — Pick the package

With an argument, use it. Otherwise list candidates and take the first one that has no open PR:

```bash
python3 -I tools/code_cleanups/find_split_test_helpers_candidates.py            # all fixes
python3 -I tools/code_cleanups/find_split_test_helpers_candidates.py --fix rename --limit 20
python3 -I tools/code_cleanups/find_split_test_helpers_candidates.py --json     # for automation
```

Columns: `ext` / `int` = external and in-repo imports that only the tagged files add (what leaves the
`go_library` deps), `users` = files in other packages that use symbols the tagged files define,
`fix` = suggested fix (below). Rows are ranked by `ext`, then `int`, then fewest `users`, so the top of
`--fix rename` is the cheapest high-value change. The script only counts files whose constraint
*requires* `test` (`test`, `linux && test`, …); `python || test` files ship in python builds and are
not scaffolding. Test-only packages (`mock`, `testutil`, where every file is tagged) are hidden: they
are what the scaffolding imports, not the problem. `--all` shows them.

## Step 1 — Inspect the package

```bash
python3 -I tools/code_cleanups/find_split_test_helpers_candidates.py --show <dir>
```

It lists the tagged files, their `!test` counterparts, symbols the library itself calls, the imports
that will leave the library, and every file in another package that uses a tagged file's exports.
The analysis is regex-based: confirm `users` with `grep -rn '<alias>\.<Symbol>'` before you move code,
and let the build be the final judge.

Record the library's direct deps before touching anything:

```bash
bazel query 'deps(//<dir>:<lib>, 1)' --output=label | sort > /tmp/deps.before
```

## Step 2 — Choose the fix

| `fix` | When | Change |
|---|---|---|
| `rename` | Only this package's tests (internal or `package x_test`) use the tagged code. | `git mv foo.go foo_test.go`. |
| `paired` | Library code calls a function that a `test` file and a `!test` file both define (a mock swapped in by build tag). | Delete the `test` variant and drop `!test` from the real one; if tests then fail, use the override pattern below. |
| `move` | Tests in other packages use the tagged exports. | Move the file to a test-only subpackage and update the importers. |
| `none` | The package is itself test-only. | Nothing to do here; fix the libraries that import it. |

**rename.** Name the new file after its content, ending in `_test.go` (`test_helpers.go` →
`helpers_test.go`, `collector_test_config.go` → `pipeline_config_test.go`). Keep GOOS/GOARCH filename
suffixes before `_test` (`foo_linux.go` → `foo_linux_test.go`). Keep the `//go:build` line: other
tags in it (`kubeapiserver && test`) still matter, and `test` is harmless. If several tagged files
reference each other, rename them together.

**paired.** Production builds already use the `!test` file, so deleting the `test` variant changes
nothing shipped; the risk is only that a test needed the mock. Run the package's tests and the tests
of every package that depends on it (Step 4). If one fails, keep the mock with an override instead:
make the real symbol a package variable in the untagged file
(`var getTaggerModule = func() fx.Option { … }`), move the mock into a `_test.go` file that assigns it
in `init()`, and drop both build tags. Do not use the override when tests of *other* packages relied
on the mock, since they would now get the real implementation; that case needs a `move` of the mock
plus an injection point, which is a design change for the owning team.

**move.** Put the code in a test-only subpackage next to the library: reuse an existing `mock/` or
`testutil/` subpackage when there is one, else create `<dir>/testutil` (helpers) or `<dir>/mock`
(component mocks). Keep `//go:build test` on the moved file so production code still cannot import
it. Then:

1. Change the `package` clause and qualify references to the parent package
   (`Foo` → `parent.Foo`, adding the import).
2. Rewrite each importer: import path, and the qualifier (`parent.NewMock` → `testutil.NewMock`).
3. Internal tests of the parent package (`package parent` in `_test.go`) cannot import a subpackage
   that imports the parent: Go reports an import cycle. Rename the helpers they need instead, or
   leave a small `_test.go` copy for them.

Stop and report instead of opening a PR when the moved code needs unexported identifiers of the
parent (exporting them is an API change for the owning team), when the package is in its own Go
module and the subpackage would need a new module, or when neither rename nor move compiles. A
per-package gazelle directive in `bazel/rules/go/_gazelle_extension.go` (modeled on
`# gazelle:go_split_generated`) would be the escape hatch for such a case; none has been needed so
far, so propose it in the report rather than building it.

## Step 3 — Regenerate

```bash
bazel run //:gazelle -- <dir> [<importer dirs>…]   # every dir whose files or imports changed
dda inv go.write-tag-manifest                      # imports changed; commit closure_tags.bzl if it moves
dda inv tidy                                       # only when a Go module's requirements could change
dda inv generate-licenses                          # external deps left the library; commit LICENSE-3rdparty.csv
```

A rename usually also shrinks entries in `bazel/go_tags/closure_tags.bzl` (fewer tags reach the
library): that diff belongs in the PR. When an external package (for example `client-go/metadata/fake`)
no longer reaches any shipped code, its row leaves `LICENSE-3rdparty.csv`; CI's `lint_licenses` job
fails if the file still lists it. That removal is the point of the change, so call it out in the PR.

CI may offer opt-in jobs such as the `benchmarkeks` performance benchmark. Skip them: the shipped
binary does not change.

## Step 4 — Verify

```bash
bazel query 'deps(//<dir>:<lib>, 1)' --output=label | sort > /tmp/deps.after
diff /tmp/deps.before /tmp/deps.after      # only removals; the tagged file and its imports
bazel test //<dir>/...                     # plus every importer dir for a move
python3 -I tools/code_cleanups/find_split_test_helpers_candidates.py --rdeps <dir>
                                           # paired: dirs whose tests reach <dir>; test them too
dda inv linter.go --targets=./<dir>
```

The diff must show only removals. Report the exact counts (for example "−8 deps, 4 external") in the
PR. A `bazel test` target that is skipped on this host (Linux-only, `bpf`, `nvml`) is not a pass: say
in the PR which targets ran and on which platform.

## Step 5 — Commit and open the PR

One commit, one package. Message and PR title:
`refactor(<area>): Move test-only <what> into _test.go files` (rename), `… into <subpkg>` (move), or
`refactor(<area>): Drop test-only <what> mock` (paired).

Open a draft PR (the `create-pr` skill, or `gh pr create --draft`) with labels
`changelog/no-changelog` and `qa/no-code-change`, and a terse body:

```markdown
### What does this PR do?

Renames `<old>.go` in `<dir>` to `<new>_test.go`. It was a non-test file gated on the `test` build
tag, so gazelle listed its imports in the shipped `go_library` deps although normal builds never
compile it. After the rename gazelle moves it, and its deps, into the `go_test`.

### Motivation

An audit of open source licenses found chokepoints in the dependency graph where libraries mixed
functional and test code. That is both inefficient at build time and leads to false attribution of
the dependencies that go into the product (impacting SBOMs). This PR is part of the automated cleanup
process, one package per PR.

### Describe how you validated your changes

`bazel test //<dir>/...` (<n> tests, <os>/<arch>). `deps(//<dir>:<lib>, 1)`: −<n> (<list of external deps>).
```

Reference: https://github.com/DataDog/datadog-agent/pull/62815 (otlp, rename).
