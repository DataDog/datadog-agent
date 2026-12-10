"""Analysis checks for fixture configuration and isolation from the Agent SDK."""

load("@bazel_skylib//lib:unittest.bzl", "analysistest", "asserts")
load("@dyninst_go_sdks//:toolchains.bzl", _TOOLCHAINS = "TOOLCHAINS")
load("@rules_go//go:def.bzl", "GoArchive")

_GO_TOOLCHAIN = Label("@rules_go//go:toolchain")

def _default_sdk_impl(ctx):
    sdk = ctx.toolchains[_GO_TOOLCHAIN].sdk
    return [platform_common.TemplateVariableInfo({"sdk_root": sdk.root_file.path})]

_default_sdk = rule(
    implementation = _default_sdk_impl,
    toolchains = [_GO_TOOLCHAIN],
)

def _default_sdk_test_impl(ctx):
    env = analysistest.begin(ctx)
    target = analysistest.target_under_test(env)
    root = target[platform_common.TemplateVariableInfo].variables["sdk_root"]
    asserts.false(env, "dyninst_go_sdk_" in root, "fixture SDK selected for an unrelated target: " + root)
    return analysistest.end(env)

_default_sdk_test = analysistest.make(_default_sdk_test_impl)

def _fixture_test_impl(ctx):
    env = analysistest.begin(ctx)
    target = analysistest.target_under_test(env)
    mode = target[GoArchive].source.mode
    asserts.equals(env, "linux", mode.goos)
    asserts.equals(env, ctx.attr.arch, mode.goarch)
    asserts.true(env, mode.pure)
    asserts.false(env, mode.race)
    asserts.false(env, mode.msan)
    asserts.false(env, mode.debug)
    asserts.false(env, mode.strip)
    files = target[DefaultInfo].files.to_list()
    asserts.equals(env, 1, len(files))
    asserts.true(env, files[0].short_path.endswith("/binaries/arch={},toolchain={}/simple".format(ctx.attr.arch, ctx.attr.version)))
    return analysistest.end(env)

_fixture_test = analysistest.make(
    _fixture_test_impl,
    attrs = {"arch": attr.string(), "version": attr.string()},
    config_settings = {
        str(Label("@rules_go//go/config:debug")): True,
        str(Label("@rules_go//go/config:race")): True,
        "//command_line_option:compilation_mode": "dbg",
        "//command_line_option:strip": "always",
    },
)

def _matrix_test_impl(ctx):
    env = analysistest.begin(ctx)
    target = analysistest.target_under_test(env)
    expected = sorted([
        "binaries/arch={},toolchain={}/{}".format(arch, tc.version, ctx.attr.program)
        for tc in _TOOLCHAINS
        if not ctx.attr.agent_deps or tc.agent_compatible
        for arch in ["amd64", "arm64"]
    ])
    actual = sorted([file.short_path.split("/progs/", 1)[1] for file in target[DefaultInfo].files.to_list()])
    asserts.equals(env, expected, actual)
    return analysistest.end(env)

_matrix_test = analysistest.make(
    _matrix_test_impl,
    attrs = {"program": attr.string(), "agent_deps": attr.bool()},
)

def dyninst_fixture_test_suite(name, fixtures):
    """Check both Linux targets and the unaffected default compiler, without building binaries.

    Args:
      name: Test suite name.
      fixtures: Prefix used by dyninst_testprogs_binaries in this package.
    """
    tests = []
    subject = name + "_default_sdk_subject"
    _default_sdk(name = subject, tags = ["manual"])
    _default_sdk_test(name = name + "_default_sdk", target_under_test = ":" + subject)
    tests.append(":" + name + "_default_sdk")
    tc = _TOOLCHAINS[0]
    for arch in ["amd64", "arm64"]:
        test = name + "_" + arch
        _fixture_test(
            name = test,
            target_under_test = ":{}_simple_{}_{}".format(fixtures, arch, tc.key),
            arch = arch,
            version = tc.version,
            target_compatible_with = select({
                "@platforms//os:linux": [],
                "@platforms//os:macos": [],
                "//conditions:default": ["@platforms//:incompatible"],
            }),
        )
        tests.append(":" + test)
    for program in ["simple", "sample", "rc_tester", "rc_tester_v1"]:
        test = name + "_matrix_" + program
        _matrix_test(
            name = test,
            target_under_test = ":{}_{}".format(fixtures, program),
            program = program,
            agent_deps = program != "simple",
            target_compatible_with = select({
                "@platforms//os:linux": [],
                "@platforms//os:macos": [],
                "//conditions:default": ["@platforms//:incompatible"],
            }),
        )
        tests.append(":" + test)
    native.test_suite(name = name, tests = tests)
