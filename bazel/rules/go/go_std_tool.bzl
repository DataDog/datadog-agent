"""Rule for compiling a Go standard library cmd/<tool> binary from the registered Go SDK."""

load("@rules_go//go:def.bzl", "go_context")

_GO_TOOLCHAIN = "@rules_go//go:toolchain"

def _go_std_tool_impl(ctx):
    go = go_context(ctx, maybe_needs_cc_toolchain = False)

    out_name = ctx.label.name
    if go.mode.goos == "windows" and not out_name.endswith(".exe"):
        out_name += ".exe"
    out = ctx.actions.declare_file(out_name)

    sdk_inputs = depset(
        [go.sdk.root_file],
        transitive = [
            go.sdk.srcs,
            go.sdk.headers,
            go.sdk.libs,
        ],
    )
    sdk_tools = depset(
        [go.sdk.go],
        transitive = [go.sdk.tools],
    )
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
    }
    progress_message = "Building Go stdlib tool cmd/%s (%s/%s)" % (
        ctx.attr.tool,
        go.mode.goos,
        go.mode.goarch,
    )

    # go build requires absolute GOROOT and GOCACHE paths at execution time,
    # so we wrap the invocation in a minimal native script per execution OS.
    if go.sdk.goos == "windows":
        gotmp = ctx.actions.declare_directory(ctx.label.name + "_gotmp")
        bat = ctx.actions.declare_file(ctx.label.name + "_build.bat")
        gotmp_win = gotmp.path.replace("/", "\\")
        ctx.actions.write(
            output = bat,
            is_executable = True,
            content = "\r\n".join([
                "@echo off",
                "setlocal",
                "set GOROOT=%cd%\\" + go.sdk.root_file.dirname.replace("/", "\\"),
                "set GOCACHE=%cd%\\" + gotmp_win + "\\gocache",
                "set GOPATH=%cd%\\" + gotmp_win + "\\gopath",
                "set HOME=%cd%\\" + gotmp_win,
                '"{go}" build -trimpath "-ldflags=-buildid= -s -w" -o "{out}" cmd/{tool}'.format(
                    go = go.sdk.go.path.replace("/", "\\"),
                    out = out.path.replace("/", "\\"),
                    tool = ctx.attr.tool,
                ),
                "set GO_EXIT=%ERRORLEVEL%",
                'rmdir /s /q "{gotmp}" 2>nul'.format(gotmp = gotmp_win),
                'mkdir "{gotmp}"'.format(gotmp = gotmp_win),
                "exit /b %GO_EXIT%",
                "",
            ]),
        )
        ctx.actions.run(
            executable = bat,
            inputs = sdk_inputs,
            tools = sdk_tools,
            outputs = [out, gotmp],
            env = env,
            mnemonic = "GoStdTool",
            progress_message = progress_message,
            toolchain = _GO_TOOLCHAIN,
        )
    else:
        ctx.actions.run_shell(
            inputs = sdk_inputs,
            tools = sdk_tools,
            outputs = [out],
            command = """\
set -eu
tmp=$(mktemp -d)
trap 'rm -rf "$tmp"' EXIT
export GOROOT="$PWD/$1" GOCACHE="$tmp/gocache" GOPATH="$tmp/gopath" HOME="$tmp"
"$2" build -trimpath "-ldflags=-buildid= -s -w" -o "$3" "cmd/$4"
""",
            arguments = [go.sdk.root_file.dirname, go.sdk.go.path, out.path, ctx.attr.tool],
            env = env,
            mnemonic = "GoStdTool",
            progress_message = progress_message,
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
    },
    executable = True,
    toolchains = [_GO_TOOLCHAIN],
)
