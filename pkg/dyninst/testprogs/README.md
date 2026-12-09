# Dyninst target-application fixtures

`toolchains.json` is the single source of truth for Go versions used to build
applications that dyninst tests inspect or instrument. It does not select the Go
compiler used to build the Agent itself.

Each entry has:

- `version`: the Go toolchain name, including the `go` prefix.
- `default`: whether Invoke/Ninja (including KMT preparation) and Bazel build
  fixtures for this version by default.
- `module_metadata`: `"optional"` or `"required"` to include the version in
  `symdb.TestModuleMetadataCompatibility`, or `""` to exclude it. Optional
  fixtures are skipped when absent; required fixtures must be built by default.

The Invoke builder reads the manifest directly. The Bazel module extension in
`deps/dyninst_go_sdks/extension.bzl` reads it to declare SDK downloads and generate
the default fixture matrix. The Go compatibility test reads an embedded copy.
There are no generated version lists to maintain manually.

Build the default matrix (both Linux amd64 and arm64):

```sh
dda inv system-probe.build-dyninst-test-programs
```

To build an optional regression version, or try a version before adding it to the
manifest:

```sh
dda inv system-probe.build-dyninst-test-programs \
  --programs=simple --toolchains=<comma-separated Go toolchain names>
```

Filtered builds preserve other existing fixtures. Tests discover configurations
from the fixture directories, so a filtered build is not an isolated matrix run.

When changing the default matrix, review and add the corresponding golden
snapshots in `gotype`, `irgen`, `compiler`, and `symdb`. Version-specific regression
tests and probe skip/issue tags still describe particular compiler behaviors;
those are not additional default matrix definitions.
