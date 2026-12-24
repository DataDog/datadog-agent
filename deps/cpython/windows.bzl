"""Windows x64 MSVC source lists, rules, and transitions for the native CPython build."""

load("@bazel_skylib//rules/directory:providers.bzl", "DirectoryInfo")
load("@rules_cc//cc/common:cc_shared_library_info.bzl", "CcSharedLibraryInfo")
load("//deps/cpython:srcs.bzl", "LIBEXPAT_SRCS", "LIBMPDEC_SRCS")

_FEATURES = "//command_line_option:features"
_PLATFORMS = "//command_line_option:platforms"
_WINDOWS_MSVC = Label("//bazel/platforms:windows_x86_64_msvc")

_FDO_CLEAR = {
    "//command_line_option:cs_fdo_absolute_path": None,
    "//command_line_option:cs_fdo_instrument": None,
    "//command_line_option:cs_fdo_profile": None,
    "//command_line_option:fdo_instrument": None,
    "//command_line_option:fdo_optimize": None,
    "//command_line_option:fdo_profile": None,
    "//command_line_option:xbinary_fdo": None,
}

# Used for exec tools (e.g. _freeze_module) and PGO-shared targets that do not depend on FIPS.
_to_windows_msvc_plain = transition(
    implementation = lambda _settings, _attr: _FDO_CLEAR | {_PLATFORMS: [str(_WINDOWS_MSVC)]},
    inputs = [],
    outputs = [_PLATFORMS] + _FDO_CLEAR.keys(),
)

def _windows_msvc_exec_tool_impl(ctx):
    dep = ctx.attr.target[0]
    exe = dep[DefaultInfo].files_to_run.executable
    out = ctx.actions.declare_file(ctx.label.name + "/" + ctx.label.name + ".exe")
    ctx.actions.symlink(output = out, target_file = exe, is_executable = True)
    staged_dlls = []
    for dll in ctx.files.runtime_dlls:
        staged = ctx.actions.declare_file(ctx.label.name + "/" + dll.basename)
        ctx.actions.symlink(output = staged, target_file = dll)
        staged_dlls.append(staged)
    runfiles = ctx.runfiles(files = staged_dlls).merge(dep[DefaultInfo].default_runfiles)
    return [DefaultInfo(
        executable = out,
        runfiles = runfiles,
    )]

windows_msvc_exec_tool = rule(
    implementation = _windows_msvc_exec_tool_impl,
    doc = "Wraps a Windows MSVC binary as an uninstrumented exec tool with co-located runtime DLLs.",
    executable = True,
    attrs = {
        "runtime_dlls": attr.label_list(
            allow_files = True,
            cfg = _to_windows_msvc_plain,
        ),
        "target": attr.label(
            cfg = _to_windows_msvc_plain,
            executable = True,
            mandatory = True,
        ),
    },
)

def _windows_msvc_plain_shared_library_impl(ctx):
    dep = ctx.attr.target[0]
    if_libs = [
        lib.interface_library
        for lib in dep[CcSharedLibraryInfo].linker_input.libraries
        if lib.interface_library != None
    ]
    return [
        dep[DefaultInfo],
        dep[CcSharedLibraryInfo],
        # Re-expose interface_library so consumers can use filegroup(output_group = "interface_library")
        # on llvm_fdo_shared_library, which does not forward cc_shared_library's OutputGroupInfo.
        OutputGroupInfo(interface_library = depset(if_libs)),
    ]

windows_msvc_plain_shared_library = rule(
    implementation = _windows_msvc_plain_shared_library_impl,
    doc = "Forwards a CcSharedLibraryInfo target built on windows_x86_64_msvc (non-FIPS) so FIPS and non-FIPS share one PGO-trained python313.dll.",
    attrs = {
        "target": attr.label(
            cfg = _to_windows_msvc_plain,
            mandatory = True,
            providers = [CcSharedLibraryInfo],
        ),
    },
    provides = [CcSharedLibraryInfo],
)

def _to_windows_msvc_static_crt_impl(settings, _attr):
    features = [f for f in settings[_FEATURES] if f != "dynamic_link_msvcrt"]
    for flag in ("-dynamic_link_msvcrt", "static_link_msvcrt"):
        if flag not in features:
            features.append(flag)
    return _FDO_CLEAR | {
        _FEATURES: features,
        _PLATFORMS: [str(_WINDOWS_MSVC)],
    }

_to_windows_msvc_static_crt = transition(
    implementation = _to_windows_msvc_static_crt_impl,
    inputs = [_FEATURES],
    outputs = [_FEATURES, _PLATFORMS] + _FDO_CLEAR.keys(),
)

def _windows_msvc_static_crt_binary_impl(ctx):
    return [DefaultInfo(files = ctx.attr.target[0][DefaultInfo].files)]

windows_msvc_static_crt_binary = rule(
    implementation = _windows_msvc_static_crt_binary_impl,
    doc = "Builds a Windows MSVC executable with static CRT (/MT) so copied launchers (e.g. venvlauncher) do not depend on vcruntime140.dll.",
    attrs = {
        "target": attr.label(
            cfg = _to_windows_msvc_static_crt,
            executable = True,
            mandatory = True,
        ),
    },
)

def _windows_rc_impl(ctx):
    src = ctx.file.src
    pp = ctx.actions.declare_file(ctx.label.name + ".rc.pp")
    res = ctx.actions.declare_file(ctx.label.name + ".res")

    pkg_root = ctx.label.workspace_root
    if ctx.label.package:
        pkg_root = (pkg_root + "/" + ctx.label.package) if pkg_root else ctx.label.package

    sdk_dirs = [d[DirectoryInfo] for d in ctx.attr._winsdk_includes]

    pp_args = ctx.actions.args()
    pp_args.add_all(["-E", "-xc", "-DRC_INVOKED"])
    for d in ctx.attr.defines:
        pp_args.add("-D" + d)
    for inc in ctx.attr.includes:
        pp_args.add("-I", (pkg_root + "/" + inc) if pkg_root else inc)
    for sdk in sdk_dirs:
        pp_args.add("-isystem", sdk.path)
    pp_args.add(src)
    pp_args.add("-o", pp)

    ctx.actions.run(
        executable = ctx.executable._clang,
        arguments = [pp_args],
        inputs = depset(
            [src] + ctx.files.headers,
            transitive = [sdk.transitive_files for sdk in sdk_dirs],
        ),
        outputs = [pp],
        mnemonic = "WindowsRcPreprocess",
        progress_message = "Preprocessing Windows resource " + src.short_path,
    )

    rc_args = ctx.actions.args()
    rc_args.add_all(["/no-preprocess", "/C", "1252", "/L", "0x0409", "/I", src.dirname, "/FO", res, pp])

    ctx.actions.run(
        executable = ctx.executable._llvm_rc,
        arguments = [rc_args],
        inputs = [pp] + ctx.files.data,
        outputs = [res],
        mnemonic = "WindowsRcCompile",
        progress_message = "Compiling Windows resource %{output}",
    )

    return [DefaultInfo(files = depset([res]))]

windows_rc = rule(
    implementation = _windows_rc_impl,
    doc = "Preprocesses a Windows .rc script with Clang and compiles it to a COFF .res file with llvm-rc.",
    attrs = {
        "data": attr.label_list(allow_files = True),
        "defines": attr.string_list(),
        "headers": attr.label_list(allow_files = True),
        "includes": attr.string_list(default = ["PC", "Include"]),
        "src": attr.label(allow_single_file = [".rc"], mandatory = True),
        "_clang": attr.label(
            allow_single_file = True,
            cfg = "exec",
            default = Label("@llvm//tools:clang"),
            executable = True,
        ),
        "_llvm_rc": attr.label(
            allow_single_file = True,
            cfg = "exec",
            default = Label("@llvm//tools:llvm-rc"),
            executable = True,
        ),
        "_winsdk_includes": attr.label_list(
            default = [
                Label("@llvm//runtimes/msvc:winsdk_um_include"),
                Label("@llvm//runtimes/msvc:winsdk_shared_include"),
                Label("@llvm//runtimes/msvc:winsdk_ucrt_include"),
            ],
            providers = [DirectoryInfo],
        ),
    },
)

WINDOWS_MSVC_COMPATIBLE = [
    "@llvm//constraints/windows/abi:msvc",
    "@platforms//os:windows",
]

WINDOWS_COPTS = [
    "/utf-8",
    # Dynamic value-profile allocation avoids static vnode exhaustion and stderr warnings during PGO training.
    "/clang:-mllvm",
    "/clang:-vp-static-alloc=false",
    "-Wno-deprecated-non-prototype",
    "-Wno-unused-label",
    "-Wno-pointer-sign",
    "-Wno-incompatible-pointer-types-discards-qualifiers",
    "-Wno-unused-function",
    "-Wno-incompatible-pointer-types",
]

WINDOWS_DEFAULT_LIBS = [
    "kernel32.lib",
    "user32.lib",
    "gdi32.lib",
    "winspool.lib",
    "comdlg32.lib",
    "advapi32.lib",
    "shell32.lib",
    "ole32.lib",
    "oleaut32.lib",
    "uuid.lib",
    "odbc32.lib",
    "odbccp32.lib",
]

WINDOWS_VPATH = 'VPATH=\\"..\\\\..\\"'

WINDOWS_CORE_SRCS = [
    "PC/config.c",
    "PC/dl_nt.c",
    "PC/invalid_parameter_handler.c",
]

WINDOWS_BUILTIN_MODULE_SRCS = [
    "Modules/_abc.c",
    "Modules/_bisectmodule.c",
    "Modules/_blake2/blake2module.c",
    "Modules/_blake2/blake2b_impl.c",
    "Modules/_blake2/blake2s_impl.c",
    "Modules/_codecsmodule.c",
    "Modules/_collectionsmodule.c",
    "Modules/_contextvarsmodule.c",
    "Modules/_csv.c",
    "Modules/_functoolsmodule.c",
    "Modules/_hacl/Hacl_Hash_MD5.c",
    "Modules/_hacl/Hacl_Hash_SHA1.c",
    "Modules/_hacl/Hacl_Hash_SHA2.c",
    "Modules/_hacl/Hacl_Hash_SHA3.c",
    "Modules/_heapqmodule.c",
    "Modules/_json.c",
    "Modules/_localemodule.c",
    "Modules/_lsprof.c",
    "Modules/_pickle.c",
    "Modules/_randommodule.c",
    "Modules/_sre/sre.c",
    "Modules/_stat.c",
    "Modules/_struct.c",
    "Modules/_suggestions.c",
    "Modules/_weakref.c",
    "Modules/arraymodule.c",
    "Modules/atexitmodule.c",
    "Modules/binascii.c",
    "Modules/cmathmodule.c",
    "Modules/_datetimemodule.c",
    "Modules/errnomodule.c",
    "Modules/faulthandler.c",
    "Modules/itertoolsmodule.c",
    "Modules/mathmodule.c",
    "Modules/md5module.c",
    "Modules/mmapmodule.c",
    "Modules/_opcode.c",
    "Modules/_operator.c",
    "Modules/posixmodule.c",
    "Modules/rotatingtree.c",
    "Modules/sha1module.c",
    "Modules/sha2module.c",
    "Modules/sha3module.c",
    "Modules/signalmodule.c",
    "Modules/_statisticsmodule.c",
    "Modules/symtablemodule.c",
    "Modules/_sysconfig.c",
    "Modules/_threadmodule.c",
    "Modules/_tracemalloc.c",
    "Modules/_typingmodule.c",
    "Modules/timemodule.c",
    "Modules/xxsubtype.c",
    "Modules/_interpretersmodule.c",
    "Modules/_interpchannelsmodule.c",
    "Modules/_interpqueuesmodule.c",
    "Modules/_io/fileio.c",
    "Modules/_io/bytesio.c",
    "Modules/_io/stringio.c",
    "Modules/_io/bufferedio.c",
    "Modules/_io/iobase.c",
    "Modules/_io/textio.c",
    "Modules/_io/winconsoleio.c",
    "Modules/_io/_iomodule.c",
    "Modules/cjkcodecs/_codecs_cn.c",
    "Modules/cjkcodecs/_codecs_hk.c",
    "Modules/cjkcodecs/_codecs_iso2022.c",
    "Modules/cjkcodecs/_codecs_jp.c",
    "Modules/cjkcodecs/_codecs_kr.c",
    "Modules/cjkcodecs/_codecs_tw.c",
    "Modules/cjkcodecs/multibytecodec.c",
    "Modules/_winapi.c",
    "PC/winreg.c",
    "PC/msvcrtmodule.c",
    "Modules/zlibmodule.c",
]

WINDOWS_SHARED_MODULES = {
    "winsound": {"srcs": ["PC/winsound.c"], "linkopts": ["winmm.lib"]},
    "_decimal": {
        "srcs": ["Modules/_decimal/_decimal.c"] + LIBMPDEC_SRCS,
        "defines": ["BUILD_LIBMPDEC", "_CRT_SECURE_NO_WARNINGS", "CONFIG_64", "ANSI"],
        "deps": [":win_libmpdec_headers"],
    },
    "_ctypes": {
        "srcs": [
            "Modules/_ctypes/_ctypes.c",
            "Modules/_ctypes/callbacks.c",
            "Modules/_ctypes/callproc.c",
            "Modules/_ctypes/cfield.c",
            "Modules/_ctypes/malloc_closure.c",
            "Modules/_ctypes/stgdict.c",
        ],
        "defines": ["USING_MALLOC_CLOSURE_DOT_C=1"],
        "deps": ["@libffi//:ffi"],
        "dynamic_deps": ["@libffi//:libffi-8"],
        "linkopts": [
            "/EXPORT:DllGetClassObject,PRIVATE",
            "/EXPORT:DllCanUnloadNow,PRIVATE",
        ],
    },
    "_elementtree": {
        "srcs": ["Modules/_elementtree.c"] + LIBEXPAT_SRCS,
        "defines": ["XML_STATIC", "_CRT_SECURE_NO_WARNINGS"],
        "deps": [":win_expat_headers"],
    },
    "_socket": {"srcs": ["Modules/socketmodule.c"], "linkopts": ["Rpcrt4.lib", "iphlpapi.lib", "ws2_32.lib"]},
    "_ssl": {
        "srcs": ["Modules/_ssl.c"],
        "linkopts": ["crypt32.lib", "ws2_32.lib"],
        "deps": ["@openssl//:openssl_msvc"],
    },
    "_hashlib": {
        "srcs": ["Modules/_hashopenssl.c"],
        "linkopts": ["ws2_32.lib"],
        "deps": ["@openssl//:openssl_msvc"],
    },
    "_sqlite3": {
        "srcs": [
            "Modules/_sqlite/connection.c",
            "Modules/_sqlite/cursor.c",
            "Modules/_sqlite/microprotocols.c",
            "Modules/_sqlite/module.c",
            "Modules/_sqlite/prepare_protocol.c",
            "Modules/_sqlite/row.c",
            "Modules/_sqlite/statement.c",
            "Modules/_sqlite/util.c",
            "Modules/_sqlite/blob.c",
        ],
        "defines": ["PY_SQLITE_ENABLE_LOAD_EXTENSION", "PY_SQLITE_HAVE_SERIALIZE"],
        "deps": ["@sqlite3//:libsqlite3_dll"],
        "dynamic_deps": ["@sqlite3"],
    },
    "_bz2": {
        "srcs": ["Modules/_bz2module.c"],
        "defines": ["_CRT_NONSTDC_NO_DEPRECATE", "_CRT_SECURE_NO_DEPRECATE", "_FILE_OFFSET_BITS=64"],
        "deps": ["@bzip2//:libbz2"],
    },
    "select": {"srcs": ["Modules/selectmodule.c"], "linkopts": ["ws2_32.lib"]},
    "_lzma": {
        "srcs": ["Modules/_lzmamodule.c"],
        "defines": ["LZMA_API_STATIC", "_CRT_NONSTDC_NO_DEPRECATE", "_CRT_SECURE_NO_DEPRECATE", "_FILE_OFFSET_BITS=64"],
        "deps": ["@xz//:liblzma"],
    },
    "unicodedata": {"srcs": ["Modules/unicodedata.c"]},
    "pyexpat": {
        "srcs": ["Modules/pyexpat.c"] + LIBEXPAT_SRCS,
        "defines": ["PYEXPAT_EXPORTS", "XML_STATIC", "_CRT_SECURE_NO_WARNINGS"],
        "deps": [":win_expat_headers"],
    },
    "_multiprocessing": {
        "srcs": ["Modules/_multiprocessing/multiprocessing.c", "Modules/_multiprocessing/semaphore.c"],
        "linkopts": ["ws2_32.lib"],
    },
    "_overlapped": {"srcs": ["Modules/overlapped.c"], "linkopts": ["ws2_32.lib"]},
    "_asyncio": {"srcs": ["Modules/_asynciomodule.c"]},
    "_zoneinfo": {"srcs": ["Modules/_zoneinfo.c"]},
    "_queue": {"srcs": ["Modules/_queuemodule.c"]},
    "_uuid": {"srcs": ["Modules/_uuidmodule.c"], "linkopts": ["rpcrt4.lib"]},
    "_wmi": {
        "srcs": ["PC/_wmimodule.cpp"],
        "linkopts": [
            "propsys.lib",
            "wbemuuid.lib",
        ],
    },
}
