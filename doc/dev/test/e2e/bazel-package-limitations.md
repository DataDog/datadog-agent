# Bazel package limitations

Omnibus builds release packages. For [running E2E tests on local changes](run.md#test-with-local-agent-packages), use the Bazel package from `//packages/agent/linux:debian` or `//packages/agent/linux:rpm`. The <<<repo(".gitlab/build/bazel/package.yml", "`bazel:package:linux-amd64` CI job", match="^bazel:package:linux-amd64:$")>>> builds and checks both packages. The differences below can affect how you interpret E2E results.

| Gap | Effect on an E2E run |
|---|---|
| Binaries aren't stripped unless you add `--//:install_stripped_binaries` to `bazel build`, as the `bazel:package:linux-amd64` job does; unstripped, the package is more than twice the size of the omnibus one | None on behavior. Without the flag, don't use it to judge package or install size |
| `agent version` reports `Commit: dev` | A test asserting the commit in the version string fails |
| Built for the machine it runs on, with no cross-compilation to another architecture | An arm64 machine produces an `arm64` package: [match the host to it](run.md#match-the-host-to-the-package) |

If a change affects only the omnibus package or these differences would hide its effects, pass `--pipeline-id` to test an omnibus package from a CI pipeline.
