load("@bazel_skylib//rules:native_binary.bzl", "native_binary")
load("@bazel_skylib//rules:write_file.bzl", "write_file")

def _home_impl(ctx):
    return [DefaultInfo(runfiles = ctx.runfiles(root_symlinks = {
        "home/{}/{}".format(dir, src.basename): src
        for target, dir in ctx.attr.srcs.items()
        for src in target.files.to_list()  # depset.to_list() is fine as each holds 1 file
    }))]

pulumi_home = rule(
    implementation = _home_impl,
    attrs = {"srcs": attr.label_keyed_string_dict(allow_files = True, mandatory = True)},
)

def _project_impl(name, visibility, _launcher, description, binary):
    dir = "projects/{}".format(name)
    write_file(
        name = "{}_yaml".format(name),
        out = "{}_yaml/Pulumi.yaml".format(name),
        content = ["""name: "{name}"
description: "{description}"
runtime:
  name: go
  options:
    binary: "{binary}"
config:
  pulumi:disable-default-providers: ["*"]
""".format(name = name, description = description, binary = binary.name)],
    )
    pulumi_home(
        name = "{}_home".format(name),
        srcs = {":{}_yaml".format(name): dir, binary: dir},
    )
    native_binary(
        name = name,
        src = _launcher,
        data = [":{}_home".format(name)],
        env = {"E2E_PULUMI_PROJECT": dir},
        visibility = visibility,
    )

pulumi_project = macro(
    attrs = {
        "_launcher": attr.label(configurable = False, default = ":pulumi"),
        "description": attr.string(configurable = False, mandatory = True),
        "binary": attr.label(configurable = False, mandatory = True),
    },
    implementation = _project_impl,
)
