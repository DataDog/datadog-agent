"""Analysis tests verifying Microsoft Go FIPS build tags reach GoStdlib."""

load("@rules_testing//lib:analysis_test.bzl", "analysis_test", "test_suite")

def _test_msgo_fips_tags_reach_stdlib(name):
    analysis_test(
        name = name,
        impl = _test_msgo_fips_tags_reach_stdlib_impl,
        target = "@rules_go//:stdlib",
        config_settings = {
            str(Label("@rules_go//go/config:tags")): [
                "ms_skipfipscheck",
                "netcgo",
                "requirefips",
                "unrelated_non_stdlib_tag",
            ],
        },
    )

def _test_msgo_fips_tags_reach_stdlib_impl(env, target):
    stdlib_actions = [a for a in target.actions if a.mnemonic == "GoStdlib"]
    env.expect.that_int(len(stdlib_actions)).equals(1)
    if not stdlib_actions:
        return

    argv = stdlib_actions[0].argv
    tags = []
    for i in range(len(argv) - 1):
        if argv[i] == "-tags":
            tags = argv[i + 1].split(",")
            break

    env.expect.that_collection(tags).contains_at_least([
        "ms_skipfipscheck",
        "netcgo",
        "requirefips",
    ])
    env.expect.that_collection(tags).not_contains("unrelated_non_stdlib_tag")

def stdlib_tags_test_suite(name):
    test_suite(
        name = name,
        tests = [
            _test_msgo_fips_tags_reach_stdlib,
        ],
    )
