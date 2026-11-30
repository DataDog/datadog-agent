"""Analysis tests for dd_embed_mbuckets."""

load("@rules_cc//cc:find_cc_toolchain.bzl", "CC_TOOLCHAIN_ATTRS", "find_cc_toolchain", "use_cc_toolchain")
load("@rules_testing//lib:analysis_test.bzl", "analysis_test", "test_suite")
load("@rules_testing//lib:util.bzl", "util")
load("@with_cfg.bzl", "with_cfg")
load(":dd_mbuckets.bzl", "dd_embed_mbuckets")

always_strip_filegroup, _always_strip_filegroup_internal = with_cfg(native.filegroup).set("strip", "always").build()

def _seed_stale_mbuckets_impl(ctx):
    src = ctx.file.src
    out = ctx.actions.declare_file(ctx.label.name + "/" + src.basename)
    payload = ctx.actions.declare_file(ctx.label.name + ".payload")
    ctx.actions.write(payload, "staleVMA")
    cc_toolchain = find_cc_toolchain(ctx)
    args = ctx.actions.args()
    args.add_all(["--add-section", ".dd_mbuckets=" + payload.path, "--set-section-flags", ".dd_mbuckets=readonly", src, out])
    ctx.actions.run(
        executable = cc_toolchain.objcopy_executable,
        arguments = [args],
        inputs = [src, payload],
        tools = [cc_toolchain.all_files],
        outputs = [out],
    )
    return [DefaultInfo(files = depset([out]))]

seed_stale_mbuckets = rule(
    implementation = _seed_stale_mbuckets_impl,
    attrs = {"src": attr.label(allow_single_file = True, mandatory = True)} | CC_TOOLCHAIN_ATTRS,
    toolchains = use_cc_toolchain(),
    fragments = ["cpp"],
)

def _test_executable_output(name):
    util.helper_target(
        dd_embed_mbuckets,
        name = name + "_subject",
        src = ":test_exe",
        target_compatible_with = ["@platforms//os:linux"],
        testonly = True,
    )
    analysis_test(
        name = name,
        attr_values = {"target_compatible_with": ["@platforms//os:linux"]},
        impl = _test_executable_output_impl,
        target = name + "_subject",
    )

def _test_executable_output_impl(env, target):
    expected_out = target.label.package + "/" + target.label.name + "/test_exe"
    env.expect.that_target(target).default_outputs().contains_exactly([expected_out])

    executable = target[DefaultInfo].files_to_run.executable
    env.expect.that_str(executable.short_path if executable else "").equals(expected_out)

def _test_strip_sometimes(name, compilation_mode, expected_strip):
    analysis_test(
        name = name,
        attrs = {"expected_strip": attr.bool()},
        attr_values = {
            "expected_strip": expected_strip,
            "target_compatible_with": ["@platforms//os:linux"],
        },
        config_settings = {
            "//command_line_option:compilation_mode": compilation_mode,
            "//command_line_option:strip": "sometimes",
        },
        impl = _test_strip_sometimes_impl,
        target = ":test_strip_policy_embedded",
    )

def _test_strip_sometimes_impl(env, target):
    actions = env.expect.that_target(target).actual.actions
    strip_count = len([a for a in actions if a.mnemonic == "DdStripMbucketsBinary"])
    env.expect.that_int(strip_count).equals(1 if env.ctx.attr.expected_strip else 0)

def _test_strip_sometimes_fastbuild(name):
    _test_strip_sometimes(name, "fastbuild", True)

def _test_strip_sometimes_opt(name):
    _test_strip_sometimes(name, "opt", False)

def dd_mbuckets_test_suite(name):
    test_suite(
        name = name,
        tests = [
            _test_executable_output,
            _test_strip_sometimes_fastbuild,
            _test_strip_sometimes_opt,
        ],
    )
