load("@bazel_skylib//rules:native_binary.bzl", "native_binary", "native_test")
load("@rules_go//go:def.bzl", "go_test")
load("@with_cfg.bzl", "with_cfg")
load(
    "//tasks:build_tags.bzl",
    "AIX_EXCLUDED_TAGS",
    "BASE_TEST_TAGS",
    "DARWIN_EXCLUDED_TAGS",
    "LINUX_ONLY_TAGS",
    "WINDOWS_EXCLUDED_TAGS",
)

# Short target-name suffixes for gotags sets whose joined form is too long to fit in
# a Windows runfiles path (see _test_tag_set_check_name). Only needed for sets
# that build on Windows.
_TAG_SET_SUFFIX_ALIASES = {
    "cel+clusterchecks+kubeapiserver+kubelet": "dca",
    "cel+clusterchecks+docker+kubeapiserver+kubelet": "dca_docker",
    "cel+clusterchecks+containerd+docker+kubeapiserver+kubelet": "dca_containerd_docker",
    "cel+clusterchecks+docker+kubeapiserver+kubelet+python": "dca_docker_python",
}

# Windows caps a process's current directory at MAX_PATH even where longer paths
# are otherwise allowed, and Bazel's test wrapper chdirs into
# <name>_/<name>.exe.runfiles (tools/test/windows/tw.cc) before spawning the test
# binary — so a name is spent twice and an over-long one fails at test time, not
# at build time. The budget is measured against the CI execroot layout
# C:\bob\execroot\_main\bazel-out\x64_windows-fastbuild-ST-<12 hex>\bin.
_WINDOWS_MAX_PATH = 260
_WINDOWS_BIN_PREFIX_LEN = 73

# Separators plus the "_" and ".exe.runfiles\_main" the wrapper appends.
_WINDOWS_RUNFILES_OVERHEAD = 23

def _tag_set_key(gotags):
    return "+".join(sorted(gotags))

def _excluded_os(gotags):
    tags = set(gotags)
    excluded = []
    if tags & LINUX_ONLY_TAGS:
        excluded.extend(["macos", "windows"])
    if tags & WINDOWS_EXCLUDED_TAGS:
        excluded.append("windows")
    if tags & DARWIN_EXCLUDED_TAGS:
        excluded.append("macos")
    if tags & AIX_EXCLUDED_TAGS:
        excluded.append("aix")
    return excluded

def _test_tag_set_tags(gotags = None):
    if gotags == None:
        return BASE_TEST_TAGS
    return sorted(set(BASE_TEST_TAGS) | set(gotags))

def _test_tag_set_suffix(gotags):
    key = _tag_set_key(gotags)
    alias = _TAG_SET_SUFFIX_ALIASES.get(key)
    if alias:
        return alias
    return "_".join(gotags)

def _test_tag_set_check_name(name, gotags = None):
    if gotags != None and "windows" in _excluded_os(gotags):
        return

    length = _WINDOWS_BIN_PREFIX_LEN + len(native.package_name()) + 2 * len(name) + _WINDOWS_RUNFILES_OVERHEAD
    if length > _WINDOWS_MAX_PATH:
        fail(
            ("test target %s would need a %d-character Windows runfiles path (max %d), so it " +
             "cannot run there. Shorten the target name, or give its gotags set a short suffix in " +
             "_TAG_SET_SUFFIX_ALIASES in //bazel/rules/go:dd_agent_go_test.bzl.") % (name, length, _WINDOWS_MAX_PATH),
        )

_e2e_go_test, _ = with_cfg(go_test).set(Label("@rules_go//go/toolchain:sdk_name"), "go_civisibility_sdk").build()

def dd_agent_go_test(
        name,
        gotags_sets = None,
        include_default = True,
        pulumi = False,
        tags = None,
        target_compatible_with = None,
        **kwargs):
    """Wraps go_test with a default target and relevant gotags-set variants.

    Args:
        name: Default target name and prefix for gotags-set variants.
        gotags_sets: Lists of Go build tags, such as [["docker", "kubelet"]].
        include_default: Whether to emit the minimally tagged default test.
        pulumi: Whether the default test runs Pulumi, with a writable copy of `@pulumi//:home` as its home and backend.
        tags: Optional user-supplied Bazel tags.
        target_compatible_with: Optional user-supplied target_compatible_with.
        **kwargs: Remaining attrs forwarded to each go_test (srcs, embed, deps, …).
    """
    user_tags = tags or []
    if "go_link:enormous" in user_tags:  # `GoLink` peaks at 6.1 GiB RSS when dragging most of the pulumi-kubernetes SDK
        # A tag, unlike `exec_properties`, doesn't become a remote execution platform property that no worker advertises.
        user_tags = user_tags + ["resources:memory:6144"]
    user_tcw = [] if target_compatible_with == None else target_compatible_with

    #TODO(regis): make our Gazelle extension manage the following attributes (didn't want to bloat #56569)
    importpath = "github.com/DataDog/datadog-agent/" + native.package_name()
    if kwargs.get("importpath") not in (None, importpath):
        fail('{}: expected `importpath = "{}"`, got `importpath = "{}"`'.format(name, importpath, kwargs["importpath"]))
    test_kind = go_test
    if native.package_name().startswith("test/new-e2e/"):
        kwargs["importpath"] = importpath  # for CI Visibility's module-identity parity
        if "manual" in user_tags:
            test_kind = _e2e_go_test
    visibility = ["//test/new-e2e/tests:__subpackages__"]  # for e2e suites running test binaries remotely
    if pulumi and (gotags_sets or not include_default):
        fail("{}: `pulumi` only runs the default test".format(name))
    launched = {key: kwargs.pop(key) for key in ("env", "size") if pulumi and key in kwargs}

    tests = []
    if include_default:
        default = "{}_bin".format(name) if pulumi else name
        _test_tag_set_check_name(default)
        tests.append(default)
        test_kind(
            name = default,
            gotags = _test_tag_set_tags(),
            tags = user_tags + (["manual"] if pulumi else ["dd_agent_go_test"]),
            target_compatible_with = user_tcw,
            visibility = visibility,
            **kwargs
        )

    for gotags in gotags_sets or []:
        suffix = _test_tag_set_suffix(gotags)
        variant = "{}_{}".format(name, suffix)
        _test_tag_set_check_name(variant, gotags)
        tests.append(variant)
        test_kind(
            name = variant,
            gotags = _test_tag_set_tags(gotags),
            tags = user_tags + ["dd_agent_go_test", "tagset_" + suffix],
            target_compatible_with = user_tcw,
            visibility = visibility,
            **kwargs
        )

    if pulumi:
        native_test(
            name = name,
            src = "//deps/pulumi/launcher",
            args = ["$(rlocationpath :{})".format(tests[0])],
            data = [":" + tests[0]],
            tags = user_tags + ["dd_agent_go_test"],
            target_compatible_with = user_tcw,
            **launched
        )

    # Transitional, for `@go_e2e` to `bazel run` E2E tests until they run through `bazel test`
    if test_kind == _e2e_go_test:
        if len(tests) != 1:
            fail("`@go_e2e` runs 1 test per `manual` dd_agent_go_test, got {}".format(tests))
        native_binary(
            name = "{}_command".format(name),
            testonly = True,
            src = "@go_e2e",
            args = ["-p", importpath, "$(rootpath //deps/pulumi/launcher)", "$(rlocationpath :{})".format(tests[0])],
            data = ["//deps/pulumi/launcher", ":{}".format(tests[0])],
            env = {
                "GO_TEST_RUN_FROM_BAZEL": "1",  # like `go test`, rules_go's test main then `chdir`s to the package
                "RUNFILES_DIR": "..",  # relative to `_main` in the runfiles, where `bazel run` starts
                "TEST_SRCDIR": "..",
                "TEST_WORKSPACE": "_main",
            },
            tags = ["manual"],
            visibility = ["@go_e2e//:__subpackages__"],
        )
