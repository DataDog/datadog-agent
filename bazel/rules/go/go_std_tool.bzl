"""Rule for compiling a Go standard library cmd/<tool> binary from the registered Go SDK."""

load("@rules_go//go:def.bzl", "go_context")

_GO_TOOLCHAIN = "@rules_go//go:toolchain"

def _go_std_tool_impl(ctx):
    go = go_context(ctx, maybe_needs_cc_toolchain = False)

    out_name = ctx.label.name
    if go.mode.goos == "windows" and not out_name.endswith(".exe"):
        out_name += ".exe"
    out = ctx.actions.declare_file(out_name)

    args = ctx.actions.args()
    args.add("--go", go.sdk.go)
    args.add("--goroot", go.sdk.root_file.dirname)
    args.add("--out", out)
    args.add("--tool", ctx.attr.tool)

    ctx.actions.run(
        executable = ctx.executable._launcher,
        arguments = [args],
        inputs = depset(
            [go.sdk.root_file],
            transitive = [
                go.sdk.srcs,
                go.sdk.headers,
                go.sdk.libs,
            ],
        ),
        tools = depset(
            [go.sdk.go],
            transitive = [go.sdk.tools],
        ),
        outputs = [out],
        env = {
            "CGO_ENABLED": "0",
            "GO111MODULE": "off",
            "GOARCH": go.mode.goarch,
            "GOENV": "off",
            "GOEXPERIMENT": go.sdk.experiments,
            "GOOS": go.mode.goos,
            "GOTELEMETRY": "off",
            "GOTOOLCHAIN": "local",
            "GOWORK": "off",
        },
        mnemonic = "GoStdTool",
        progress_message = "Building Go stdlib tool cmd/%s (%s/%s)" % (
            ctx.attr.tool,
            go.mode.goos,
            go.mode.goarch,
        ),
        toolchain = _GO_TOOLCHAIN,
    )

    return [DefaultInfo(
        files = depset([out]),
        executable = out,
    )]

go_std_tool = rule(
    implementation = _go_std_tool_impl,
    doc = "Compiles a Go standard library cmd/<tool> executable from the registered Go SDK.",
    attrs = {
        "tool": attr.string(
            mandatory = True,
            doc = "Name of the standard library tool under cmd/ to build (e.g. 'test2json').",
        ),
        "_launcher": attr.label(
            default = Label("//bazel/rules/go:build_std_tool"),
            executable = True,
            cfg = "exec",
        ),
    },
    executable = True,
    toolchains = [_GO_TOOLCHAIN],
)
