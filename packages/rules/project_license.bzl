"""Generate the project LICENSE file shipped in the agent packages."""

load("@bazel_skylib//rules:run_binary.bzl", "run_binary")
load("@rules_pkg//pkg:mappings.bzl", "pkg_files")
load("//packages/rules:package_naming.bzl", "make_version")

def _project_license_impl(name, project, visibility):
    run_binary(
        name = name + "_gen",
        srcs = ["//:LICENSE"],
        outs = ["LICENSE"],
        args = [
            "--name",
        ] + select({
            "//bazel/platforms:fips": [project + "-fips"],
            "//conditions:default": [project],
        }) + [
            "--version",
            make_version(),
            "--license",
            "Apache-2.0",
            "--license-text",
            "$(execpath //:LICENSE)",
            "--out",
            "$(execpath LICENSE)",
        ],
        tool = "//compliance:project_license",
        tags = ["manual"],
    )
    pkg_files(
        name = name,
        srcs = [name + "_gen"],
        visibility = visibility,
    )

project_license = macro(
    implementation = _project_license_impl,
    doc = """Generates the LICENSE file for an agent product.""",
    attrs = {
        "project": attr.string(
            doc = "The omnibus project name to put in the header.",
            mandatory = True,
            configurable = False,
        ),
    },
)
