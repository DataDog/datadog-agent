"""Generates `bazel run @go_e2e//<directory>` targets, running E2E tests in parallel.

Its root package declares the `go_e2e` CLI, through which each E2E test runs, from `_main.go`, whose leading `_` keeps
it out of the root module's Go packages, as it only builds through Bazel.
Each other package of the generated repo mirrors a workspace directory holding E2E tests, declaring:
- a `<directory>_multirun` of the `go_e2e` commands of the E2E tests in that package, if any,
- an eponymous `command` running that `multirun` through `gotestsum`, configured by `GOTESTSUM_*` env vars,
- likewise, a `recursive_multirun` of the commands of the tests beneath it and a `recursive` `command`
  running it, as `/...` is to `:all`, or a `recursive` alias of the former when there are no other tests beneath.

It runs the `manual` `dd_agent_go_test` targets beneath `test/new-e2e/`, which `buildozer` lists without loading any
package, and whose `<name>_command` the macro declares.
"""

load("@bazel_skylib//lib:paths.bzl", "paths")
load("@buildozer//:buildozer.bzl", "BUILDOZER_LABEL")
load("@rules_python//python/private:repo_utils.bzl", "repo_utils")  # buildifier: disable=bzl-visibility

def _runner(name, labels):
    return """multirun(
    name = "{name}_multirun",
    testonly = True,
    commands = [
        "{commands}",
    ],
    jobs = 0,
)

command(
    name = "{name}",
    testonly = True,
    arguments = [
        "--raw-command",
        "--",
        "$(rootpath :{name}_multirun)",
    ],
    command = "@tools_gotest_gotestsum//:gotestsum",
    data = [":{name}_multirun"],
)
""".format(name = name, commands = '",\n        "'.join(sorted([str(label) for label in labels])))

def _impl(rctx):
    rctx.symlink(rctx.attr._main, "main.go")
    rctx.file("BUILD.bazel", """load("@rules_go//go:def.bzl", "go_binary")

go_binary(
    name = "{name}",
    srcs = ["main.go"],
    visibility = ["//visibility:public"],
    deps = ["@rules_go//go/tools/bzltestutil"],
)
""".format(name = rctx.original_name))
    watched = "test/new-e2e"
    rctx.watch_tree(rctx.workspace_root.get_child(watched))
    records = json.decode(repo_utils.execute_checked_stdout(
        rctx,
        arguments = [
            rctx.path(rctx.attr._buildozer),
            "-output_json",
            "-root_dir={}".format(rctx.workspace_root),
            "-types=dd_agent_go_test",
            "print label tags",
            "//{}/...:*".format(watched),
        ],
        op = "buildozer",
    ))["records"]
    trees = {}
    for record in records:
        test, tags = Label(record["fields"][0]["text"]), record["fields"][1]
        if "text" in tags:  # an expression, which buildozer doesn't evaluate
            fail("{}: `@go_e2e` needs `tags` as a literal list, not `{}`".format(test, tags["text"]))
        if "manual" not in tags.get("list", {}).get("strings", []):
            continue
        label = test.same_package_label("{}_command".format(test.name))
        directory = ""
        for part in test.package.split("/"):
            directory = paths.join(directory, part)
            trees.setdefault(directory, []).append(label)

    for directory, labels in trees.items():
        name = paths.basename(directory)
        package_labels = [label for label in labels if label.package == directory]
        build = ['load("@rules_multirun//:defs.bzl", "command", "multirun")', ""]
        if package_labels:
            build.append(_runner(name, package_labels))
        if package_labels == labels:
            build.append("""alias(
    name = "recursive",
    actual = ":{actual}",
)
""".format(actual = name))
        else:
            build.append(_runner("recursive", labels))
        rctx.file("{}/BUILD.bazel".format(directory), "\n".join(build))

go_e2e = repository_rule(
    implementation = _impl,
    attrs = {
        "_buildozer": attr.label(default = BUILDOZER_LABEL),
        "_main": attr.label(default = ":_main.go"),
    },
)
