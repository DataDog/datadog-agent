"""Analysis tests verifying Windows FIPS compiler_flags for crypto/buildinf.h."""

load("@rules_testing//lib:analysis_test.bzl", "analysis_test", "test_suite")

def _test_fips_windows_compiler_flags(name):
    analysis_test(
        name = name,
        impl = _test_fips_windows_compiler_flags_impl,
        target = "@openssl//:generate_windows_x86_64",
        config_settings = {
            "//command_line_option:platforms": [Label("//bazel/platforms:windows_x86_64_fips")],
        },
    )

def _test_fips_windows_compiler_flags_impl(env, target):
    action = env.expect.that_target(target).action_named("OpenSSLGenerate")
    env.expect.that_str(action.actual.argv[-1]).equals("Bazel -DOSSL_WINCTX=datadog-fips-agent")

def _test_non_fips_windows_compiler_flags(name):
    analysis_test(
        name = name,
        impl = _test_non_fips_windows_compiler_flags_impl,
        target = "@openssl//:generate_windows_x86_64",
        config_settings = {
            "//command_line_option:platforms": [Label("//bazel/platforms:windows_x86_64")],
        },
    )

def _test_non_fips_windows_compiler_flags_impl(env, target):
    action = env.expect.that_target(target).action_named("OpenSSLGenerate")
    env.expect.that_str(action.actual.argv[-1]).equals("Bazel")

def buildinf_test_suite(name):
    """Register analysis tests for OpenSSL crypto/buildinf.h compiler flags.

    Args:
        name: Name of the test suite.
    """
    test_suite(
        name = name,
        tests = [
            _test_fips_windows_compiler_flags,
            _test_non_fips_windows_compiler_flags,
        ],
    )
