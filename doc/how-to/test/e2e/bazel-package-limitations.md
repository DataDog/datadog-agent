# Bazel package limitations

Release packages are still built by omnibus. The Bazel package (`//packages/agent/linux:debian` and
`:rpm`) installs and runs the same product, and the `bazel:package:linux-amd64` CI job builds and
checks it, so it is the recommended package for [running E2E tests on local changes](running.md#test-with-local-agent-packages).
It still differs from the shipped package in a few ways. This page lists them so that a result isn't
misread, and shrinks as they are fixed.

| Gap | Effect on an E2E run |
|---|---|
| Binaries aren't stripped unless you add `--//:install_stripped_binaries` to `bazel build`, as the `bazel:package:linux-amd64` job does; unstripped, the package is more than twice the size of the omnibus one | None on behavior. Without the flag, don't use it to judge package or install size |
| `agent version` reports `Commit: dev` | A test asserting the commit in the version string fails |
| Built for the machine it runs on, with no cross-compilation to another architecture | An arm64 machine produces an `arm64` package: [match the host to it](running.md#match-the-host-to-the-package) |

For a change that only omnibus packages, or one these gaps would hide, test the omnibus package
from a CI pipeline (`--pipeline-id`).
