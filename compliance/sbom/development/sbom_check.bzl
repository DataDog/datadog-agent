"""Coverage test for a product SBOM."""

load("@rules_python//python:py_test.bzl", "py_test")
load(":expected_components.bzl", "expected_components")

visibility("private")

def sbom_coverage_test(name, spdx, target, **kwargs):
    """Checks that `spdx` names every third-party C, Go and Rust component of `target`.

    The test is always `manual`: building `target` and its SBOM is expensive.
    Collect the tests in a test_suite so they can be run together.

    Args:
        name: name of the test
        spdx: the spdx() target to check
        target: the target the SBOM was generated for
        **kwargs: passed to py_test (e.g. target_compatible_with)
    """
    expected_components(
        name = name + "_expected",
        target = target,
        tags = ["manual"],
        target_compatible_with = kwargs.get("target_compatible_with"),
    )
    py_test(
        name = name,
        srcs = [":sbom_check.py"],
        main = ":sbom_check.py",
        args = [
            "--name",
            name,
            "--spdx",
            "$(rootpath %s)" % spdx,
            "--expected",
            "$(rootpath :%s_expected)" % name,
            "--c_aliases",
            "$(rootpath :c_aliases.json)",
        ],
        data = [
            spdx,
            ":c_aliases.json",
            ":%s_expected" % name,
        ],
        tags = ["manual"] + kwargs.pop("tags", []),
        **kwargs
    )
