"""Exercise the extension's real parser, including planted invalid manifests."""

load("@bazel_skylib//lib:unittest.bzl", "analysistest", "asserts")
load(":toolchains.bzl", "parse_toolchains", "select_toolchains", "supports_agent")

def _manifest_impl(ctx):
    entries = parse_toolchains(ctx.attr.content)
    versions = select_toolchains(entries, ctx.attr.override)
    if ctx.attr.minimum:
        versions = [v for v in versions if supports_agent(v, ctx.attr.minimum)]
    return [platform_common.TemplateVariableInfo({"versions": ",".join(versions)})]

_manifest = rule(
    implementation = _manifest_impl,
    attrs = {
        "content": attr.string(),
        "minimum": attr.string(),
        "override": attr.string(),
    },
)

def _accepted_impl(ctx):
    env = analysistest.begin(ctx)
    target = analysistest.target_under_test(env)
    asserts.equals(env, ctx.attr.expected, target[platform_common.TemplateVariableInfo].variables["versions"])
    return analysistest.end(env)

_accepted_test = analysistest.make(_accepted_impl, attrs = {"expected": attr.string()})

def _rejected_impl(ctx):
    env = analysistest.begin(ctx)
    asserts.expect_failure(env, ctx.attr.error)
    return analysistest.end(env)

_rejected_test = analysistest.make(_rejected_impl, expect_failure = True, attrs = {"error": attr.string()})

def _entry(version = "go1.27.3", default = True, module_metadata = "required"):
    return {"version": version, "default": default, "module_metadata": module_metadata}

def toolchains_test_suite(name):
    """Test schema rejection, default selection, and arbitrary-version overrides.

    Args:
      name: Name of the test suite and prefix for its generated targets.
    """
    entries = [
        _entry("go1.25.0"),
        _entry("go1.26rc1", module_metadata = ""),
        _entry("go1.26.10", default = False, module_metadata = "optional"),
    ]
    accepted = {
        "defaults": ("", "go1.25.0,go1.26rc1"),
        "optional": ("go1.26.10", "go1.26.10"),
        "unlisted": ("go1.25.1,go1.26rc1", "go1.25.1,go1.26rc1"),
    }
    tests = []
    for case, (override, expected) in accepted.items():
        subject = name + "_" + case + "_subject"
        _manifest(name = subject, content = json.encode(entries), override = override, tags = ["manual"])
        test = name + "_" + case
        _accepted_test(name = test, target_under_test = ":" + subject, expected = expected)
        tests.append(":" + test)
    for case, override, minimum, expected in [
        ("agent_older", "go1.25.0", "1.26.11", ""),
        ("agent_prerelease", "go1.26rc1", "1.26.0", ""),
        ("agent_patch", "go1.26.10,go1.26.11", "1.26.11", "go1.26.11"),
        ("agent_newer", "go1.27rc1,go1.27.3", "1.26.11", "go1.27rc1,go1.27.3"),
    ]:
        subject = name + "_" + case + "_subject"
        _manifest(name = subject, content = json.encode(entries), override = override, minimum = minimum, tags = ["manual"])
        test = name + "_" + case
        _accepted_test(name = test, target_under_test = ":" + subject, expected = expected)
        tests.append(":" + test)
    rejected = {
        "empty": ([], "nonempty list"),
        "object": ({}, "nonempty list"),
        "not_entry": (["go1.27.3"], "needs version, default, and module_metadata"),
        "missing_field": ([{"version": "go1.27.3", "default": True}], "needs version, default, and module_metadata"),
        "version": ([_entry("go1.invalid")], "Invalid dyninst toolchain version"),
        "version_type": ([_entry(123)], "Invalid dyninst toolchain version"),
        "duplicate": ([_entry(), _entry()], "Duplicate dyninst toolchain"),
        "default_type": ([_entry(default = "true")], "default flag must be a boolean"),
        "policy": ([_entry(module_metadata = "unknown")], "Invalid module_metadata policy"),
        "required_not_default": ([_entry(default = False)], "must be built by default"),
        "no_defaults": ([_entry(default = False, module_metadata = "optional")], "must include default and module-metadata"),
        "no_metadata": ([_entry(module_metadata = "")], "must include default and module-metadata"),
    }
    for case, (content, error) in rejected.items():
        subject = name + "_" + case + "_subject"
        _manifest(name = subject, content = json.encode(content), tags = ["manual"])
        test = name + "_" + case
        _rejected_test(name = test, target_under_test = ":" + subject, error = error)
        tests.append(":" + test)
    for case, override, error in [
        ("invalid_override", "go1.invalid", "Invalid dyninst toolchain override"),
        ("empty_override_entry", "go1.27.3,", "Invalid dyninst toolchain override"),
        ("duplicate_override", "go1.27.3,go1.27.3", "Duplicate dyninst toolchain override"),
    ]:
        subject = name + "_" + case + "_subject"
        _manifest(name = subject, content = json.encode(entries), override = override, tags = ["manual"])
        test = name + "_" + case
        _rejected_test(name = test, target_under_test = ":" + subject, error = error)
        tests.append(":" + test)
    subject = name + "_invalid_json_subject"
    _manifest(name = subject, content = "not json", tags = ["manual"])
    _rejected_test(name = name + "_invalid_json", target_under_test = ":" + subject, error = "decode")
    tests.append(":" + name + "_invalid_json")
    native.test_suite(name = name, tests = tests)
