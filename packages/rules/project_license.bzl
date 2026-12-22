"""Generate the project LICENSE file shipped in the agent packages."""

load("@bazel_skylib//rules:run_binary.bzl", "run_binary")
load("@rules_pkg//pkg:mappings.bzl", "pkg_files")
load("//packages/rules:package_naming.bzl", "make_version")

def _project_license_impl(name, project, out, third_party_licenses, visibility):
    srcs = ["//:LICENSE"]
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
        "$(execpath {})".format(out),
    ]
    if third_party_licenses:
        srcs.append(third_party_licenses)
        args += [
            "--csv",
            "$(execpath {})".format(third_party_licenses),
        ]

    run_binary(
        name = name + "_gen",
        srcs = srcs,
        outs = [out],
        args = args,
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
        "out": attr.string(
            doc = "Name of the generated license file.",
            default = "LICENSE",
            configurable = False,
        ),
        "third_party_licenses": attr.string(
            doc = "Label of the LICENSE-3rdparty.csv to credit third-party dependencies from; an empty string omits the section.",
            default = "//:LICENSE-3rdparty.csv",
            configurable = False,
        ),
    },
)
