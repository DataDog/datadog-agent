"""Unit tests for rewrite_rpath."""

load("@bazel_lib//lib:copy_to_directory.bzl", "copy_to_directory")
load("@bazel_skylib//lib:unittest.bzl", "asserts", "unittest")
load("@bazel_skylib//rules:write_file.bzl", "write_file")
load("@rules_testing//lib:analysis_test.bzl", "analysis_test", "test_suite")
load("@rules_testing//lib:util.bzl", "util")
load("//bazel/rules/rewrite_rpath:rewrite_rpath.bzl", "relative_rpath", "rewrite_rpath")

_EMBEDDED = "/opt/datadog-agent/embedded"
_LIB = _EMBEDDED + "/lib"

def _regular_file(destination):
    return struct(
        target = struct(is_directory = False),
        destination = destination,
    )

def _tree_artifact(destination):
    return struct(
        target = struct(is_directory = True),
        destination = destination,
    )

def relative_rpath_regular_library_same_dir_test_impl(ctx):
    env = unittest.begin(ctx)
    asserts.equals(
        env,
        "./",
        relative_rpath(_regular_file(_LIB + "/libpython3.13.dylib"), _LIB),
    )
    return unittest.end(env)

def relative_rpath_regular_binary_sibling_dir_test_impl(ctx):
    env = unittest.begin(ctx)
    asserts.equals(
        env,
        "./../lib",
        relative_rpath(_regular_file(_EMBEDDED + "/bin/python3.13"), _LIB),
    )
    return unittest.end(env)

def relative_rpath_tree_root_parent_dir_test_impl(ctx):
    env = unittest.begin(ctx)
    asserts.equals(
        env,
        "./..",
        relative_rpath(_tree_artifact(_LIB + "/python3.13"), _LIB),
    )
    return unittest.end(env)

def relative_rpath_tree_root_nested_parent_dir_test_impl(ctx):
    env = unittest.begin(ctx)
    asserts.equals(
        env,
        "./../..",
        relative_rpath(_tree_artifact(_LIB + "/python3.13/lib-dynload"), _LIB),
    )
    return unittest.end(env)

def relative_rpath_regular_library_child_dir_test_impl(ctx):
    env = unittest.begin(ctx)
    asserts.equals(
        env,
        "./msodbcsql18/lib64",
        relative_rpath(_regular_file(_LIB + "/libfoo.dylib"), _LIB + "/msodbcsql18/lib64"),
    )
    return unittest.end(env)

relative_rpath_regular_library_same_dir_test = unittest.make(relative_rpath_regular_library_same_dir_test_impl)
relative_rpath_regular_binary_sibling_dir_test = unittest.make(relative_rpath_regular_binary_sibling_dir_test_impl)
relative_rpath_tree_root_parent_dir_test = unittest.make(relative_rpath_tree_root_parent_dir_test_impl)
relative_rpath_tree_root_nested_parent_dir_test = unittest.make(relative_rpath_tree_root_nested_parent_dir_test_impl)
relative_rpath_regular_library_child_dir_test = unittest.make(relative_rpath_regular_library_child_dir_test_impl)

_NON_WINDOWS = select({
    "@platforms//os:windows": ["@platforms//:incompatible"],
    "//conditions:default": [],
})

def _test_file_action_mnemonic(name):
    util.helper_target(
        write_file,
        name = name + "_input",
        out = name + "_input.bin",
        content = [""],
    )
    util.helper_target(
        rewrite_rpath,
        name = name + "_subject",
        inputs = [":" + name + "_input"],
        use_relative_rpaths = False,
        target_compatible_with = _NON_WINDOWS,
    )
    analysis_test(
        name = name,
        impl = _test_file_action_mnemonic_impl,
        target = name + "_subject",
    )

def _test_file_action_mnemonic_impl(env, target):
    env.expect.that_collection([a.mnemonic for a in target.actions]).contains_exactly(["DdRewriteRpath"])

def _test_tree_action_mnemonic(name):
    util.helper_target(
        write_file,
        name = name + "_file",
        out = name + "_file.bin",
        content = [""],
    )
    util.helper_target(
        copy_to_directory,
        name = name + "_input",
        srcs = [":" + name + "_file"],
    )
    util.helper_target(
        rewrite_rpath,
        name = name + "_subject",
        inputs = [":" + name + "_input"],
        use_relative_rpaths = False,
        target_compatible_with = _NON_WINDOWS,
    )
    analysis_test(
        name = name,
        impl = _test_tree_action_mnemonic_impl,
        target = name + "_subject",
    )

def _test_tree_action_mnemonic_impl(env, target):
    env.expect.that_collection([a.mnemonic for a in target.actions]).contains_exactly(["DdRewriteRpathTree"])

def rewrite_rpath_test_suite(name):
    unittest.suite(
        name + "_unit",
        relative_rpath_regular_library_same_dir_test,
        relative_rpath_regular_binary_sibling_dir_test,
        relative_rpath_tree_root_parent_dir_test,
        relative_rpath_tree_root_nested_parent_dir_test,
        relative_rpath_regular_library_child_dir_test,
    )
    test_suite(
        name = name + "_analysis",
        tests = [
            _test_file_action_mnemonic,
            _test_tree_action_mnemonic,
        ],
    )
    native.test_suite(
        name = name,
        tests = [
            ":" + name + "_unit",
            ":" + name + "_analysis",
        ],
    )
