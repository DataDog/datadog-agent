"""Native OpenSSL libraries, loadable modules and command line tool."""

load("@bazel_lib//lib:copy_to_directory.bzl", "copy_to_directory")
load("@bazel_skylib//rules:copy_file.bzl", "copy_file")
load("@openssl_constants//:constants.bzl", "VERSION")
load("@rules_cc//cc:action_names.bzl", "C_COMPILE_ACTION_NAME")
load("@rules_cc//cc:defs.bzl", "CcInfo", "cc_binary", "cc_common", "cc_library")
load("@rules_cc//cc:find_cc_toolchain.bzl", "find_cc_toolchain")
load("@rules_cc//cc:use_cc_toolchain.bzl", "use_cc_toolchain")
load(":sources.bzl", "DEFINES", "GENERATED", "HEADERS", "SOURCES", "SOURCE_VERSION", "TARGETS")

_LINUX = "@platforms//os:linux"
_MAC = "@platforms//os:macos"
_WIN = "@platforms//os:windows"
_DEFAULT = "//conditions:default"

_PLATFORM_SETTINGS = {
    "linux_x86_64": "@@//:linux_x86_64",
    "linux_arm64": "@@//:linux_arm64",
    "macos_x86_64": "@@//:macos_x86_64",
    "macos_arm64": "@@//:macos_arm64",
    "windows_x86_64": "@@//:windows_x86_64",
}

def _values(groups, platform):
    return groups["common"] + groups.get(platform, [])

def _select(values):
    return select({_PLATFORM_SETTINGS[platform]: value for platform, value in values.items()})

def _prefix(platform):
    return "generated/" + platform + "/"

def _generated(platform):
    return _values(GENERATED["files"], platform)

def _sources(unit, platform):
    generated = _generated(platform)
    return [
        _prefix(platform) + src if src in generated else src
        for src in _values(SOURCES[unit], platform)
    ]

def _modules(os):
    return [s for s in SOURCES if (s.startswith("engines/") or s == "providers/legacy") and (os == _LINUX or s != "engines/afalg")]

def _exports(unit, os):
    return unit + (".def" if os == _WIN else ".ld")

_PERL = "@rules_perl//perl:exec_toolchain_type"

def _codegen_impl(ctx):
    perl = ctx.toolchains[_PERL].perl_runtime
    cc = find_cc_toolchain(ctx)

    # OpenSSL's unix-checker.pm requires Unix file semantics for mingw64.
    # On a Windows executor use the MSYS2 Perl already used by openssl_fips.
    msys = ctx.attr.target == "mingw64" and perl.interpreter.basename.endswith(".exe")
    run = ctx.actions.run_shell if msys else ctx.actions.run
    runner = {"command": '/usr/bin/perl "$@"'} if msys else {"executable": perl.interpreter}
    run(
        arguments = [
            ctx.file.script.path,
            ctx.file.configure.dirname,
            ctx.attr.target,
            ctx.bin_dir.path + "/" + ctx.label.workspace_root + "/" + ctx.attr.prefix,
            cc.compiler_executable,
        ],
        inputs = depset([ctx.file.script], transitive = [ctx.attr.srcs.files]),
        tools = depset(transitive = [perl.runtime, cc.all_files]),
        outputs = ctx.outputs.outs,
        mnemonic = "OpenSSLGenerate",
        progress_message = "Generating OpenSSL sources for " + ctx.attr.target,
        toolchain = _PERL,
        use_default_shell_env = True,
        **runner
    )

_codegen = rule(
    implementation = _codegen_impl,
    attrs = {
        "script": attr.label(allow_single_file = True),
        "configure": attr.label(allow_single_file = True),
        "srcs": attr.label(),
        "target": attr.string(),
        "prefix": attr.string(),
        "outs": attr.output_list(),
    },
    toolchains = [_PERL] + use_cc_toolchain(),
    fragments = ["cpp"],
)

def _os(platform):
    return {"linux": _LINUX, "macos": _MAC, "windows": _WIN}[platform.split("_")[0]]

def _export_files(unit, platform):
    os = _os(platform)
    if os == _MAC or (unit == "engines/afalg" and os != _LINUX):
        return []
    return [_prefix(platform) + _exports(unit, os)]

def _generate(platform, target):
    os = _os(platform)
    outputs = _generated(platform)
    if os == _WIN:
        outputs += [unit + ".rc" for unit in _RESOURCES]
    if os != _MAC:
        outputs += [_exports(unit, os) for unit in ["libcrypto", "libssl"] + _modules(os)]
    _codegen(
        name = "generate_" + platform,
        srcs = ":all_srcs",
        configure = "Configure",
        script = "generate.pl",
        target = target,
        prefix = _prefix(platform),
        outs = [_prefix(platform) + f for f in outputs],
        tags = ["manual"],
    )

def _objects(unit):
    cc_library(
        name = unit + "_objects",
        srcs = _select({p: _sources(unit, p) for p in TARGETS}),
        includes = [
            ".",
            "apps/include",
            "crypto",
            "include",
            "providers/common/include",
            "providers/fips/include",
            "providers/implementations/include",
        ] + _select({p: [_prefix(p) + d for d in ["include", "apps", "crypto", "providers/common/include"]] for p in TARGETS}),
        local_defines = [
            "OPENSSL_BUILDING_OPENSSL",
            "NDEBUG",
            "OPENSSL_PIC",
            "L_ENDIAN",
        ] + _select({p: _values(DEFINES[unit], p) for p in TARGETS}) + select({
            _WIN: ["UNICODE", "_UNICODE", "WIN32_LEAN_AND_MEAN", "_MT", "SIO_UDP_NETRESET=_WSAIOW(IOC_VENDOR,15)"],
            _DEFAULT: ["ZLIB", "ZLIB_SHARED"],
        }) + select({
            _LINUX: ["OPENSSL_USE_NODELETE"],
            _MAC: ["_REENTRANT"],
            _DEFAULT: [],
        }) + select({
            ":fips_windows": ["OSSL_WINCTX=datadog-fips-agent"],
            _DEFAULT: [],
        }),
        copts = [
            '-DENGINESDIR=\\"/invalid/runtime/path/lib/engines-3\\"',
            '-DMODULESDIR=\\"/invalid/runtime/path/lib/ossl-modules\\"',
        ] + select({
            ":fips_windows": ["'-DOPENSSLDIR=\"C:/Program Files/Datadog/Datadog Agent/embedded3/ssl\"'"],
            _DEFAULT: ['-DOPENSSLDIR=\\"/invalid/runtime/path/ssl\\"'],
        }),
        deps = [":internal_headers"] + (select({_WIN: [], _DEFAULT: ["@zlib"]}) if unit == "libcrypto" else []),
        alwayslink = not unit.endswith(".a"),
        tags = ["manual"],
    )

_RESOURCES = ["libcrypto", "libssl", "providers/legacy", "apps/openssl"]

def _cc_env(ctx):
    cc = find_cc_toolchain(ctx)
    feature_configuration = cc_common.configure_features(
        ctx = ctx,
        cc_toolchain = cc,
        requested_features = ctx.features,
        unsupported_features = ctx.disabled_features,
    )
    env = cc_common.get_environment_variables(
        feature_configuration = feature_configuration,
        action_name = C_COMPILE_ACTION_NAME,
        variables = cc_common.empty_variables(),
    )
    return env, cc

def _win_resource_impl(ctx):
    tool = ctx.executable._tool
    args = ctx.actions.args()
    inputs = [ctx.file.src]
    tools = [tool]
    env = {}
    if tool.basename.endswith(".exe"):
        env, cc = _cc_env(ctx)

        # --use-temp-file bypasses popen()/cmd.exe under --incompatible_strict_action_env.
        args.add("--use-temp-file")
        args.add("--target=pe-x86-64")
        args.add("-i", ctx.file.src)
        args.add("-O", "coff")
        args.add("-o", ctx.outputs.out)
        tools = depset(tools, transitive = [cc.all_files])
    else:
        args.add("windres")
        args.add("--preprocessor=" + tool.path)
        args.add("--preprocessor-arg=clang")
        args.add("--preprocessor-arg=-target")
        args.add("--preprocessor-arg=x86_64-w64-mingw32")
        args.add("--preprocessor-arg=-E")
        args.add("--preprocessor-arg=-xc")
        args.add("--preprocessor-arg=-DRC_INVOKED")
        args.add("--target=pe-x86-64")
        args.add("--include-dir=" + ctx.attr._headers.label.workspace_root + "/x86_64-w64-mingw32/include")
        args.add("-i", ctx.file.src)
        args.add("-o", ctx.outputs.out)
        inputs = depset(inputs, transitive = [ctx.attr._headers.files])
    ctx.actions.run(
        executable = tool,
        arguments = [args],
        env = env,
        inputs = inputs,
        tools = tools,
        outputs = [ctx.outputs.out],
        mnemonic = "OpenSSLWindRes",
        progress_message = "Compiling Windows resource " + ctx.file.src.short_path,
    )
    return [DefaultInfo(files = depset([ctx.outputs.out]))]

_win_resource_rule = rule(
    implementation = _win_resource_impl,
    attrs = {
        "src": attr.label(mandatory = True, allow_single_file = [".rc"]),
        "out": attr.output(mandatory = True),
        "_tool": attr.label(default = ":_windres_tool", cfg = "exec", executable = True, allow_files = True),
        "_headers": attr.label(default = Label("@winlibs_mingw64//:mingw_headers")),
    },
    toolchains = use_cc_toolchain(),
    fragments = ["cpp"],
)

def _win_resource(unit):
    # File versions used by the installer and Windows inventory tools.
    _win_resource_rule(
        name = unit + "_resource",
        src = _prefix("windows_x86_64") + unit + ".rc",
        out = unit + ".res.o",
        tags = ["manual"],
        target_compatible_with = [_WIN],
    )

def _win_import_lib_impl(ctx):
    tool = ctx.executable._tool
    args = ctx.actions.args()
    tools = [tool]
    env = {}
    if tool.basename.endswith(".exe"):
        env, cc = _cc_env(ctx)

        # Keep dlltool temp files isolated per output under Windows --strategy=standalone.
        args.add("--deterministic-libraries")
        args.add("--as", tool.dirname + "/as.exe")
        args.add("-t", ctx.outputs.out.dirname + "/" + ctx.outputs.out.basename.removesuffix(".lib") + "_")
        tools = depset(tools, transitive = [cc.all_files])
    else:
        args.add("dlltool")
    args.add("-m", "i386:x86-64")
    args.add("-d", ctx.file.src)
    args.add("-D", ctx.attr.dllname)
    args.add("-l", ctx.outputs.out)
    ctx.actions.run(
        executable = tool,
        arguments = [args],
        env = env,
        inputs = [ctx.file.src],
        tools = tools,
        outputs = [ctx.outputs.out],
        mnemonic = "OpenSSLDllTool",
        progress_message = "Generating Windows import library " + ctx.outputs.out.short_path,
    )
    return [DefaultInfo(files = depset([ctx.outputs.out]))]

_win_import_lib_rule = rule(
    implementation = _win_import_lib_impl,
    attrs = {
        "src": attr.label(mandatory = True, allow_single_file = [".def"]),
        "dllname": attr.string(mandatory = True),
        "out": attr.output(mandatory = True),
        "_tool": attr.label(default = ":_dlltool_tool", cfg = "exec", executable = True, allow_files = True),
    },
    toolchains = use_cc_toolchain(),
    fragments = ["cpp"],
)

def _binary(unit, os):
    lib = unit in ["libssl", "libcrypto"]
    cli = unit == "apps/openssl"
    filename = unit.split("/")[-1]
    if lib:
        filename += {_LINUX: ".so.3", _MAC: ".3.dylib", _WIN: "-3-x64.dll"}[os]
    elif not cli:
        filename += {_LINUX: ".so", _MAC: ".dylib", _WIN: ".dll"}[os]
    if cli or (lib and os == _WIN):
        directory = "bin"
    elif lib:
        directory = "lib"
    elif unit == "providers/legacy":
        directory = "lib/ossl-modules"
    else:
        directory = "lib/engines-3"
    name = ("openssl/" if cli or lib else "plugins/") + directory + "/" + filename
    deps = [":" + unit + "_objects"]
    if unit == "libcrypto":
        deps += [":providers/libdefault.a_objects", ":providers/libcommon.a_objects"]
    elif unit == "providers/legacy":
        deps += [":providers/liblegacy.a_objects", ":providers/libcommon.a_objects"]
    elif cli:
        deps.append(":apps/libapps.a_objects")
    inputs = []
    flags = {
        _LINUX: ["-pthread", "-ldl", "-Wl,-z,noexecstack,-z,defs"],
        _WIN: ["-static-libgcc", "-lws2_32", "-lgdi32", "-lcrypt32"],
        _MAC: [],
    }
    if unit != "libcrypto":
        relative = "/../lib" if cli else "" if lib else "/.."
        flags[_LINUX].append("-Wl,-rpath,$$ORIGIN" + relative)
        flags[_MAC].append("-Wl,-rpath,@loader_path" + relative)
    opts = select(flags) if cli else flags[os]
    if not cli and os != _MAC:
        export = ":" + unit + "_exports"
        inputs.append(export)
        opts.append(("-Wl,--version-script=" if os == _LINUX else "") + "$(location " + export + ")")
    if os == _LINUX and not cli:
        opts.append("-Wl,-z,nodelete")
    if os == _LINUX and lib:
        opts += ["-Wl,-soname," + filename, "-Wl,-Bsymbolic"]
    if os == _MAC and lib:
        opts += ["-Wl,-install_name,@rpath/" + filename, "-Wl,-current_version,3,-compatibility_version,3"]
    if unit != "libcrypto":
        for dep in ([":ssl_link"] if cli else []) + [":crypto_link"]:
            inputs.append(dep)
            opts = opts + ["$(location " + dep + ")"]
    cc_binary(
        name = name,
        srcs = select({_WIN: [":" + unit + "_resource"], _DEFAULT: []}) if unit in _RESOURCES else [],
        deps = deps,
        additional_linker_inputs = inputs,
        linkopts = opts,
        linkshared = not cli,
        linkstatic = True,
        target_compatible_with = [] if cli else [os],
        tags = ["manual"],
    )
    return ":" + name

def native_openssl(name):
    """Build the shared libraries and expose the Agent installation layout.

    Args:
        name: Target exposing CcInfo and the installation output groups.
    """
    if SOURCE_VERSION != VERSION:
        fail("Regenerate the OpenSSL source lists with deps/openssl/overlay/update.py for " + VERSION)

    # Exec-configured tool aliases so Windows hosts use WinLibs directly and Unix cross-builds use //:llvm.
    native.alias(
        name = "_windres_tool",
        actual = select({
            _WIN: "@winlibs_mingw64//:windres",
            _DEFAULT: "@@//:llvm",
        }),
        tags = ["manual"],
    )
    native.alias(
        name = "_dlltool_tool",
        actual = select({
            _WIN: "@winlibs_mingw64//:dlltool",
            _DEFAULT: "@@//:llvm",
        }),
        tags = ["manual"],
    )
    for platform, target in TARGETS.items():
        _generate(platform, target)
    for unit in _RESOURCES:
        _win_resource(unit)

    cc_library(
        name = "internal_headers",
        textual_hdrs = HEADERS + _select({p: [_prefix(p) + f for f in _generated(p) if f.endswith(".h")] for p in TARGETS}),
        tags = ["manual"],
    )
    for unit in SOURCES:
        _objects(unit)
    for unit in ["libcrypto", "libssl"] + _modules(_LINUX):
        native.filegroup(
            name = unit + "_exports",
            srcs = _select({p: _export_files(unit, p) for p in TARGETS}),
            tags = ["manual"],
        )
    for unit, alias_name in [("libcrypto", "crypto_file"), ("libssl", "ssl_file")]:
        native.alias(
            name = alias_name,
            actual = select({os: _binary(unit, os) for os in [_LINUX, _MAC, _WIN]}),
            tags = ["manual"],
        )
    native.alias(
        name = "cli_file",
        actual = _binary("apps/openssl", None),
        tags = ["manual"],
    )
    for folder in ["engines-3", "ossl-modules"]:
        copy_to_directory(
            name = folder,
            srcs = select({
                os: [_binary(unit, os) for unit in _modules(os) if unit.startswith("engines/") == (folder == "engines-3")]
                for os in [_LINUX, _MAC, _WIN]
            }),
            root_paths = ["plugins/lib/" + folder],
            out = "openssl/lib/" + folder,
            tags = ["manual"],
        )
    _install(name)

def _install(name):
    headers = [h for h in HEADERS if h.startswith("include/openssl/")] + _select({
        p: [_prefix(p) + f for f in _generated(p) if f.startswith("include/openssl/")]
        for p in TARGETS
    })
    copy_to_directory(
        name = "public_headers",
        srcs = headers,
        root_paths = ["include"] + [_prefix(p) + "include" for p in TARGETS],
        out = "openssl/include",
        tags = ["manual"],
    )
    cc_library(
        name = "headers",
        hdrs = headers,
        includes = ["include"] + _select({p: [_prefix(p) + "include"] for p in TARGETS}),
        tags = ["manual"],
    )

    # Generate deterministic COFF import libraries usable by both MinGW and
    # MSBuild (the CPython build). These also work when cross-linking with LLD.
    for lib in ["crypto", "ssl"]:
        exports = ":lib" + lib + "_exports"
        _win_import_lib_rule(
            name = lib + "_import",
            src = exports,
            dllname = "lib" + lib + "-3-x64.dll",
            out = "openssl/lib/lib" + lib + ".lib",
            tags = ["manual"],
            target_compatible_with = [_WIN],
        )
        native.alias(
            name = lib + "_link",
            actual = select({_WIN: ":" + lib + "_import", _DEFAULT: ":" + lib + "_file"}),
            tags = ["manual"],
        )
        for os, suffix in [(_LINUX, ".so"), (_MAC, ".dylib")]:
            copy_file(
                name = lib + suffix,
                src = ":" + lib + "_file",
                out = "openssl/lib/lib" + lib + suffix,
                allow_symlink = True,
                tags = ["manual"],
                target_compatible_with = [os],
            )
    copy_to_directory(
        name = "ssl_config",
        srcs = ["apps/openssl.cnf", "apps/ct_log_list.cnf"],
        root_paths = ["apps"],
        out = "openssl/ssl",
        tags = ["manual"],
    )
    extras = [":public_headers"] + select({
        _WIN: [":ssl_import", ":crypto_import"],
        "@@//bazel/platforms:fips": [":ssl_config"],
        ":fips_windows": [":ssl_import", ":crypto_import"],
        _DEFAULT: [],
    })
    copy_to_directory(
        name = "native_prefix",
        srcs = extras + [":ssl_file", ":crypto_file", ":cli_file", ":engines-3", ":ossl-modules"] + select({
            _LINUX: [":ssl.so", ":crypto.so"],
            _MAC: [":ssl.dylib", ":crypto.dylib"],
            _WIN: [],
        }) + select({
            ":fips_windows": [],
            "@@//bazel/platforms:fips": [],
            _WIN: [],
            _DEFAULT: [":ssl_config"],
        }),
        root_paths = ["openssl"],
        out = "install",
        tags = ["manual"],
    )
    _installation(
        name = name,
        headers = ":headers",
        libraries = [":ssl_file", ":crypto_file"],
        interface_libraries = select({
            _WIN: [":ssl_import", ":crypto_import"],
            _DEFAULT: [],
        }),
        executables = [":ssl_file", ":crypto_file", ":cli_file"],
        extras = extras,
        modules = [":engines-3", ":ossl-modules"],
        prefix = ":native_prefix",
        tags = ["manual"],
    )

def _installation_impl(ctx):
    # Preserve the output groups used by packaging, CPython and openssl-sys.
    groups = {f.basename: depset([f]) for f in ctx.files.executables + ctx.files.modules}
    groups["gen_dir"] = depset(ctx.files.prefix)
    cc_toolchain = find_cc_toolchain(ctx)
    feature_configuration = cc_common.configure_features(
        ctx = ctx,
        cc_toolchain = cc_toolchain,
        requested_features = ctx.features,
        unsupported_features = ctx.disabled_features,
    )
    interface_libs = ctx.files.interface_libraries
    libs = [
        cc_common.create_library_to_link(
            actions = ctx.actions,
            feature_configuration = feature_configuration,
            cc_toolchain = cc_toolchain,
            dynamic_library = lib,
            interface_library = interface_libs[i] if i < len(interface_libs) else None,
        )
        for i, lib in enumerate(ctx.files.libraries)
    ]
    linker_input = cc_common.create_linker_input(owner = ctx.label, libraries = depset(libs))
    headers_cc = ctx.attr.headers[CcInfo]
    return [
        DefaultInfo(files = depset(ctx.files.executables + ctx.files.extras + ctx.files.modules)),
        OutputGroupInfo(**groups),
        CcInfo(
            compilation_context = headers_cc.compilation_context,
            linking_context = cc_common.create_linking_context(
                linker_inputs = depset([linker_input], transitive = [headers_cc.linking_context.linker_inputs]),
            ),
        ),
    ]

_installation = rule(
    implementation = _installation_impl,
    attrs = {
        "headers": attr.label(providers = [CcInfo]),
        "libraries": attr.label_list(allow_files = True),
        "interface_libraries": attr.label_list(allow_files = True),
        "executables": attr.label_list(),
        "extras": attr.label_list(),
        "modules": attr.label_list(),
        "prefix": attr.label(),
    },
    toolchains = use_cc_toolchain(),
    fragments = ["cpp"],
)
