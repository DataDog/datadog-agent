"""Checks the Linux system-probe package mapping."""

load("@rules_pkg//pkg:providers.bzl", "PackageFilesInfo")
load("@rules_testing//lib:analysis_test.bzl", "analysis_test")

def system_probe_package_test(name):
    analysis_test(
        name = name,
        attr_values = {"target_compatible_with": ["@platforms//os:linux"]},
        impl = _system_probe_package_test_impl,
        target = ":system_probe_binary",
    )

def _system_probe_package_test_impl(env, target):
    files = target[PackageFilesInfo].dest_src_map
    dest = "embedded/bin/system-probe"
    env.expect.that_dict(files).keys().contains_exactly([dest])
    if dest in files:
        env.expect.that_str(str(files[dest].owner)).equals(str(Label("//cmd/system-probe:system-probe_mbuckets")))
