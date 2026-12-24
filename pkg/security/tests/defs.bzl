"""Bazel macro for CWS functional tests (Windows E2E and Linux KMT variants)."""

load("@rules_go//go:def.bzl", "go_test")
load("//bazel/rules/go:dd_agent_go_test.bzl", "dd_agent_go_test")
load("//bazel/rules/variables:variables.bzl", "compute_version_variables")

def cws_functional_tests(name, srcs, embed = None, deps = [], **kwargs):
    """Wraps Gazelle-managed tests_test to emit both dd_agent_go_test and tests_kmt_test.

    Args:
        name: Test target name (must be "tests_test").
        srcs: Test source files managed by Gazelle.
        embed: Optional library targets embedded by the test.
        deps: Dependencies managed by Gazelle (shared with tests_kmt_test).
        **kwargs: Remaining attributes forwarded to dd_agent_go_test.
    """
    if name != "tests_test":
        fail("cws_functional_tests only wraps tests_test, got %s" % name)

    dd_agent_go_test(
        name = name,
        srcs = srcs,
        embed = embed,
        deps = deps,
        **kwargs
    )

    # tests_kmt_test intentionally shares srcs, embed, and deps from Gazelle-managed tests_test; forward any new Gazelle attr explicitly.
    go_test(
        name = "tests_kmt_test",
        srcs = srcs,
        embed = embed,
        embedsrcs = [":syscall_tester_bin"],
        gotags = [
            "bpf",
            "containerd",
            "functionaltests",
            "pcap",
            "seclmax",
            "test",
            "trivy",
        ],
        race = "on",
        tags = ["manual"],
        target_compatible_with = ["@platforms//os:linux"],
        visibility = ["//bazel/kmt:__subpackages__"],
        x_defs = {
            "github.com/DataDog/datadog-agent/pkg/version.AgentVersion": compute_version_variables()["agent_version"],
        },
        deps = deps,
    )
