# SBOM development checks

Tools for building the Agent's SBOMs on top of
[bazel-contrib/supply-chain](https://github.com/bazel-contrib/supply-chain).

**THIS IS TEMPORARY CODE**

This does not produce an SBOM for the agent. It is a work place to test
and develop strateges for makine the SBOM higher fidelity. I expect it
to be deleted or significantly replaced by the end of 2027Q1.

## Completeness tests

Each product SBOM (an `spdx()` target under `//packages/...`) has a smoke test here. It
checks that the SBOM names every third-party C, Go and Rust component that is linked into the
product.

- `expected_components.bzl` walks the build graph of the product's top-level target. For each
  language, it records the external repositories that have a library in the target
  configuration. Exec-configuration nodes (codegen tools, build scripts, proc macros) are
  skipped, because they don't ship.
- `sbom_check.py` compares those repositories with the purls in the SPDX document and reports
  what is present, missing and extra. Missing components fail the test. Extra ones are reported
  without failing.
- `c_aliases.json` maps purl package names that differ from their repository names
  (`python3` → `cpython`).

The tests are `manual`, for two reasons.
1. They are expensive. Each one analyzes a whole product and builds a shadow graph in memory.
2. They are intended only to be informative as a debugging tool, and should not gate PR merge.

In a few weeks, we might turn them into distinct CI jobs that provide reporting but do not block merge.

To run them all:

```bash
bazel test //compliance/sbom/development:all
```

Tests for other OSes are skipped. The report is in
`bazel-testlogs/compliance/sbom/development/<test>/test.outputs/coverage.md`.

## Validating an SPDX document by hand

The repository doesn't depend on the SPDX tools. To validate a document, install
[spdx-tools](https://github.com/spdx/tools-python) outside the repository and run it on the
built file:

```bash
uv tool install spdx-tools
```

```bash
pyspdxtools -i bazel-bin/packages/agent/macos/macos_spdx.yml
```
