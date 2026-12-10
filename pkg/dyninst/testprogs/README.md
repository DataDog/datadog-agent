# Dyninst target-application fixtures

`toolchains.json` is the single source of truth for Go versions used to build
applications that dyninst tests inspect or instrument. It does not select the Go
compiler used to build the Agent itself.

Each entry has:

- `version`: the Go toolchain name, including the `go` prefix.
- `default`: whether the fixture builders include this version by default.
- `module_metadata`: `"optional"` or `"required"` to include the version in
  `symdb.TestModuleMetadataCompatibility`, or `""` to exclude it. Optional
  fixtures are skipped when absent; required fixtures must be built by default.

The Bazel module extension in `deps/dyninst_go_sdks/extension.bzl` validates the
manifest and declares SDK downloads and the fixture matrix. Exact SDK archive
filenames and SHA-256 checksums are pinned in `MODULE.bazel.lock` as extension
facts. Existing facts are reused without fetching Go's release index; adding a
compiler fetches its metadata once and records the new pins. Commit the lockfile
changes alongside a matrix update.

Fixtures are native `go_binary` targets. The matrix selects registered SDKs by
`@rules_go//go/toolchain:sdk_name` and uses `go_cross_binary` for Linux amd64 and
arm64. This compiler selection applies only to fixtures and their dependencies;
the Agent keeps its usual compiler. Fixture builds stay optimized, unstripped,
and cgo-free, with the `test,bpf` build tags, regardless of the inspecting test's
debug/race settings.
A small staging rule preserves the existing binary paths; it does not run `go`.

The applications are a module in the Agent's `go.work`. The single Gazelle
`go_deps` extension in `deps/go.MODULE.bazel` resolves libraries for the entire
workspace, including the Agent's Gazelle defaults and dependency overrides.
There is no isolated module extension or experimental isolation flag.
The existing Go module boundary keeps fixture source out of ordinary Agent
package scans; it does not give Bazel a separate set of library versions.

Programs using only the standard library keep the full compiler matrix.
`rc_tester`, `rc_tester_v1`, and `sample` use the Agent's libraries, so they are
built only with selected compilers at least as new as the Go version in
`go.work`. This cutoff follows Agent Go upgrades automatically. The v1 tracer
stays pinned to its last non-v2-wrapper release to preserve that test case.

Tests can select configurations with `MustGetCommonConfigs(t, program)` to keep
older-compiler coverage for standard-library-only programs. Without program
names, the helper returns only configurations shared by all available programs.

Invoke and KMT both call the Bazel builder and copy its outputs into their usual
`pkg/dyninst/testprogs/binaries/arch=...,toolchain=.../` directories. There is no
separate Python matrix reader or Ninja fixture builder. The Go compatibility test
reads an embedded manifest; its Bazel library explicitly depends on the extension
so focused test builds also run the same schema validation.

## Building

Build the default matrix (Linux amd64 and arm64 applications, from a Linux or
macOS amd64/arm64 host; requires Bazel):

```sh
dda inv system-probe.build-dyninst-test-programs
```

To build an optional regression version, or try a published version before adding
it to the manifest:

```sh
dda inv system-probe.build-dyninst-test-programs \
  --programs=simple --toolchains=<comma-separated Go toolchain names>
```

A compiler filter still respects the Agent-library minimum: an old compiler can
build `simple`, but not `sample` or either tracing fixture. A request producing
no fixtures fails rather than silently substituting another compiler.

`--output-root` chooses the staging root, including when KMT calls the builder.
Filtered builds preserve other existing fixtures. Tests discover configurations
from the fixture directories, so a filtered build is not an isolated matrix run.
The legacy `--debug` and `--ci` flags remain accepted; Bazel manages build logging,
parallelism, and caching.

Direct Bazel users can build `//pkg/dyninst/testprogs/progs:testprogs_binaries_files`
or a per-program group such as `:testprogs_binaries_simple`. Select an explicit
compiler list with `--repo_env=DYNINST_GO_TOOLCHAINS=go1.27.3`; omit the flag (or
supply an empty value) for the defaults. This changes only fixture compilers, not
the Agent toolchain. Archive pins for explicitly requested versions are cached in
the lockfile too.

When changing the default matrix, review and add the corresponding golden
snapshots in `gotype`, `irgen`, `compiler`, `gosym`, and `symdb`. Version-specific
regression tests and probe skip/issue tags still describe particular compiler behaviors;
those are not additional default matrix definitions.
