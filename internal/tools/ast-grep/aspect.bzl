"""Bazel validation of checked-in Go test sources with ast-grep."""

load(":allowlists/no_test_time_sleep.bzl", "NO_TEST_TIME_SLEEP")

def _ast_grep_aspect_impl(_target, ctx):
    if ctx.rule.kind != "go_test" or ctx.label.repo_name:
        return []

    srcs = depset([f for f in ctx.rule.files.srcs if f.is_source and f.basename.endswith("_test.go")]).to_list()
    if not srcs:
        return []

    stamp = ctx.actions.declare_file(ctx.label.name + ".ast_grep.ok")
    args = ctx.actions.args()
    args.add("--ast-grep", ctx.executable._ast_grep)
    args.add("--config", ctx.file._config)
    args.add_all(ctx.files._rules, before_each = "--rule")
    args.add("--stamp", stamp)

    # The allowlist is analysis-only: changing another target's ceilings must
    # not change this action's arguments or inputs.
    args.add_all([
        "{}={}".format(src.path, NO_TEST_TIME_SLEEP[src.path])
        for src in srcs
        if src.path in NO_TEST_TIME_SLEEP
    ], before_each = "--ceiling")
    args.add("--")
    args.add_all(srcs)

    ctx.actions.run(
        executable = ctx.attr._runner[DefaultInfo].files_to_run,
        arguments = [args],
        inputs = srcs + [ctx.file._config] + ctx.files._rules,
        tools = [ctx.attr._ast_grep[DefaultInfo].files_to_run],
        outputs = [stamp],
        mnemonic = "AstGrepCheck",
        progress_message = "Checking ast-grep rules for %{label}",
    )

    return [OutputGroupInfo(_validation = depset([stamp]))]

ast_grep_aspect = aspect(
    implementation = _ast_grep_aspect_impl,
    attrs = {
        "_ast_grep": attr.label(
            default = "//internal/tools:ast-grep",
            cfg = "exec",
            executable = True,
        ),
        "_config": attr.label(
            default = "//internal/tools/ast-grep:sgconfig.yml",
            allow_single_file = True,
        ),
        "_rules": attr.label(default = "//internal/tools/ast-grep:scan_rules"),
        "_runner": attr.label(
            default = "//internal/tools/ast-grep:runner",
            cfg = "exec",
            executable = True,
        ),
    },
    doc = "Runs ast-grep on a test target's checked-in source files.",
)
