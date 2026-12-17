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
compiler to the manifest fetches its metadata once and records the new pins.
Commit the lockfile changes alongside a matrix update.

Fixtures are native `go_binary` targets. The matrix selects registered SDKs by
`@rules_go//go/toolchain:sdk_name` and uses `go_cross_binary` for Linux amd64 and
arm64. Only the fixture dependency graph is transitioned: the Agent keeps its
usual compiler. Fixture builds stay optimized, unstripped, and cgo-free, with the
`test,bpf` build tags, regardless of the inspecting test's debug/race settings.
A small staging rule preserves the existing binary paths; it does not run `go`.

The applications' own `go.mod` and `go.sum` feed an isolated Gazelle `go_deps`
usage. The fixture targets and their dependencies therefore retain their pinned
versions instead of inheriting the Agent's newer dependencies. No pre-downloaded
module-cache archive or custom Go compiler wrapper is used.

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

`--output-root` chooses the staging root, including when KMT calls the builder.
Filtered builds preserve other existing fixtures. Tests discover configurations
from the fixture directories, so a filtered build is not an isolated matrix run.
The legacy `--debug` and `--ci` flags remain accepted; Bazel manages build logging,
parallelism, and caching.

Direct Bazel users can build `//pkg/dyninst/testprogs/progs:testprogs_binaries_files`
or a per-program group such as `:testprogs_binaries_simple`. Select an explicit
compiler list with `--repo_env=DYNINST_GO_TOOLCHAINS=go1.27.3`; omit the flag (or
supply an empty value) for the defaults. This changes only fixture compilers, not
the Agent toolchain. Only versions listed in `toolchains.json` are pinned in the
lockfile. Unlisted overrides can resolve and download SDKs without adding their
pins to the lockfile.

When changing the default matrix, review and add the corresponding golden
snapshots in `gotype`, `irgen`, `compiler`, `gosym`, and `symdb`. Changes to the
fixture builder's source-path format also affect `gosym` snapshots and the stack
frame normalization in `pkg/dyninst/json_redaction_test.go`. Version-specific
regression tests and probe skip/issue tags still describe particular compiler
behaviors; those are not additional default matrix definitions.
