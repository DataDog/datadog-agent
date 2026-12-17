"""Tests for go_library_tags_transition and non_go_transition tag restoration."""

load("@bazel_skylib//rules:common_settings.bzl", "BuildSettingInfo")
load("@rules_go//go/private/rules:transition.bzl", "non_go_transition")  # buildifier: disable=bzl-visibility
load("@rules_testing//lib:analysis_test.bzl", "analysis_test", "test_suite")
load("@rules_testing//lib:util.bzl", "util")
load(":transition.bzl", "go_library_tags_transition")

_TAGS = str(Label("@rules_go//go/config:tags"))
_ORIGINAL_TAGS = str(Label("@rules_go//go/private/rules:original_tags"))
_SDK_NAME = str(Label("@rules_go//go/toolchain:sdk_name"))

_TagsProbeInfo = provider("Observed Go build tags on a probe target and its non-Go dependency.", fields = ["tags", "non_go_tags"])

def _non_go_probe_impl(ctx):
    return [_TagsProbeInfo(
        tags = ctx.attr._tags[BuildSettingInfo].value,
        non_go_tags = None,
    )]

_non_go_probe = rule(
    implementation = _non_go_probe_impl,
    attrs = {
        "_tags": attr.label(default = "@rules_go//go/config:tags"),
    },
)

def _go_lib_probe_impl(ctx):
    return [_TagsProbeInfo(
        tags = ctx.attr._tags[BuildSettingInfo].value,
        non_go_tags = ctx.attr.non_go_dep[0][_TagsProbeInfo].tags,
    )]

_go_lib_probe = rule(
    implementation = _go_lib_probe_impl,
    cfg = go_library_tags_transition,
    attrs = {
        "importpath": attr.string(mandatory = True),
        "non_go_dep": attr.label(mandatory = True, cfg = non_go_transition),
        "_tags": attr.label(default = "@rules_go//go/config:tags"),
    },
)

def _make_transition_test(name, in_tags, in_original, expected_tags, expected_non_go_tags, sdk_name = ""):
    non_go_name = name + "_non_go"
    subject_name = name + "_subject"
    util.helper_target(_non_go_probe, name = non_go_name)
    util.helper_target(
        _go_lib_probe,
        name = subject_name,
        # Import path absent from CLOSURE_TAGS (tag-insensitive package).
        importpath = "example.com/tag_insensitive",
        non_go_dep = ":" + non_go_name,
    )

    def _impl(env, target):
        info = target[_TagsProbeInfo]
        env.expect.that_collection(info.tags).contains_exactly(expected_tags).in_order()
        env.expect.that_collection(info.non_go_tags).contains_exactly(expected_non_go_tags).in_order()

    analysis_test(
        name = name,
        impl = _impl,
        target = ":" + subject_name,
        config_settings = {
            _TAGS: in_tags,
            _ORIGINAL_TAGS: in_original,
            _SDK_NAME: sdk_name,
        },
    )

def _test_docker_netcgo_restores_empty_original(name):
    _make_transition_test(
        name = name,
        in_tags = ["docker", "netcgo"],
        in_original = "[]",
        expected_tags = ["netcgo"],
        expected_non_go_tags = [],
    )

def _test_netcgo_only_restores_empty_original(name):
    _make_transition_test(
        name = name,
        in_tags = ["netcgo"],
        in_original = "[]",
        expected_tags = ["netcgo"],
        expected_non_go_tags = [],
    )

def _test_cli_docker_netcgo_saves_original_for_non_go_edge(name):
    _make_transition_test(
        name = name,
        in_tags = ["docker", "netcgo"],
        in_original = "",
        expected_tags = ["netcgo"],
        expected_non_go_tags = ["docker", "netcgo"],
    )

def _test_docker_netcgo_restores_nonempty_original(name):
    _make_transition_test(
        name = name,
        in_tags = ["docker", "netcgo"],
        in_original = '["custom"]',
        expected_tags = ["netcgo"],
        expected_non_go_tags = ["custom"],
    )

def _test_cli_netcgo_preserved_on_non_go_edge(name):
    _make_transition_test(
        name = name,
        in_tags = ["netcgo"],
        in_original = "",
        expected_tags = ["netcgo"],
        expected_non_go_tags = ["netcgo"],
    )

def _test_dyninst_sdk_preserves_fixture_tags(name):
    _make_transition_test(
        name = name,
        in_tags = ["test", "bpf"],
        in_original = "",
        expected_tags = ["test", "bpf"],
        expected_non_go_tags = ["test", "bpf"],
        sdk_name = "dyninst_go1_23_11",
    )

def _test_dyninst_sdk_preserves_original_non_go_tags(name):
    _make_transition_test(
        name = name,
        in_tags = ["test", "bpf"],
        in_original = '["custom"]',
        expected_tags = ["test", "bpf"],
        expected_non_go_tags = ["custom"],
        sdk_name = "dyninst_go1_27_3",
    )

def _test_agent_sdk_still_drops_fixture_tags(name):
    _make_transition_test(
        name = name,
        in_tags = ["test", "bpf"],
        in_original = "",
        expected_tags = [],
        expected_non_go_tags = ["test", "bpf"],
        sdk_name = "go_work_sdk",
    )

def go_library_tags_transition_test_suite(name):
    test_suite(
        name = name,
        tests = [
            _test_docker_netcgo_restores_empty_original,
            _test_netcgo_only_restores_empty_original,
            _test_cli_docker_netcgo_saves_original_for_non_go_edge,
            _test_docker_netcgo_restores_nonempty_original,
            _test_cli_netcgo_preserved_on_non_go_edge,
            _test_dyninst_sdk_preserves_fixture_tags,
            _test_dyninst_sdk_preserves_original_non_go_tags,
            _test_agent_sdk_still_drops_fixture_tags,
        ],
    )
