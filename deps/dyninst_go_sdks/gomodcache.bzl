"""Lazy repository rule that pre-downloads pkg/dyninst/testprogs/progs Go module deps."""

def _exec_checked(rctx, arguments, environment, op, working_directory = ""):
    res = rctx.execute(
        arguments,
        environment = environment,
        working_directory = working_directory,
    )
    if res.return_code != 0:
        fail("{} failed (exit {}):\nstdout:\n{}\nstderr:\n{}".format(
            op,
            res.return_code,
            res.stdout,
            res.stderr,
        ))
    return res

def _impl(rctx):
    sdk = rctx.path(rctx.attr._go_sdk).dirname
    is_windows = rctx.os.name.lower().startswith("windows")
    go = sdk.get_child("bin/go.exe" if is_windows else "bin/go")

    rctx.file("_work/go.mod", rctx.read(rctx.attr.go_mod))
    rctx.file("_work/go.sum", rctx.read(rctx.attr.go_sum))

    # Rename away from the leading underscore because cmd/go ignores _*.go even when passed explicitly to go run.
    rctx.file("pack_tar.go", rctx.read(rctx.attr._packer))

    env = {
        "GOCACHE": str(rctx.path("_gocache")),
        "GOFLAGS": "-modcacherw",
        "GOMODCACHE": str(rctx.path("_gomodcache")),
        "GOPATH": str(rctx.path("_gopath")),
        "GOROOT": str(sdk),
        "GOTOOLCHAIN": "local",
        "GOWORK": "off",
        "HOME": str(rctx.path("_home")),
    }
    for var in ("GOPROXY", "GONOSUMDB", "GOPRIVATE"):
        val = rctx.os.environ.get(var)
        if val:
            env[var] = val

    _exec_checked(
        rctx,
        arguments = [go, "mod", "download"],
        environment = env,
        op = "go mod download for dyninst testprogs",
        working_directory = "_work",
    )

    # Pin the packer build to the host SDK's OS/arch and disable GOENV so inherited
    # cross-compilation variables or saved `go env -w` settings cannot make `go run`
    # produce an unexecutable binary on the repository host.
    pack_env = dict(env)
    pack_env["GOENV"] = "off"
    host_res = _exec_checked(
        rctx,
        arguments = [go, "env", "GOHOSTOS", "GOHOSTARCH"],
        environment = pack_env,
        op = "query host Go SDK GOOS/GOARCH",
    )
    host_lines = [line.strip() for line in host_res.stdout.splitlines() if line.strip()]
    if len(host_lines) != 2:
        fail("unexpected output from `go env GOHOSTOS GOHOSTARCH`: {!r}".format(host_res.stdout))
    pack_env["CGO_ENABLED"] = "0"
    pack_env["GOOS"] = host_lines[0]
    pack_env["GOARCH"] = host_lines[1]

    _exec_checked(
        rctx,
        arguments = [
            go,
            "run",
            str(rctx.path("pack_tar.go")),
            str(rctx.path("_gomodcache")),
            str(rctx.path("gomodcache.tar.gz")),
        ],
        environment = pack_env,
        op = "pack dyninst testprogs gomodcache.tar.gz",
    )

    for tmp in ("_work", "_gomodcache", "_gocache", "_gopath", "_home", "pack_tar.go"):
        rctx.delete(tmp)

    rctx.file(
        "BUILD.bazel",
        'exports_files(["gomodcache.tar.gz"], visibility = ["//visibility:public"])\n',
    )

dyninst_progs_gomodcache = repository_rule(
    implementation = _impl,
    attrs = {
        "go_mod": attr.label(allow_single_file = True, mandatory = True),
        "go_sum": attr.label(allow_single_file = True, mandatory = True),
        "_go_sdk": attr.label(default = "@go_work_sdk//:ROOT"),
        "_packer": attr.label(default = "//deps/dyninst_go_sdks:_pack_tar.go"),
    },
    environ = [
        "GOPROXY",
        "GONOSUMDB",
        "GOPRIVATE",
    ],
)
