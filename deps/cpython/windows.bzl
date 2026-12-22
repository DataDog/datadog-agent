"""Windows x64 MSVC source lists, rules, and transitions for the native CPython build."""

load("@rules_cc//cc/common:cc_info.bzl", "CcInfo")
load("@rules_cc//cc/common:cc_shared_library_info.bzl", "CcSharedLibraryInfo")
load("//deps/cpython:srcs.bzl", "LIBEXPAT_SRCS", "LIBMPDEC_SRCS")

_PLATFORMS = "//command_line_option:platforms"
_WINDOWS_GNU_FIPS = Label("//bazel/platforms:windows_x86_64_fips")
_WINDOWS_MSVC = Label("//bazel/platforms:windows_x86_64_msvc")
_WINDOWS_MSVC_FIPS = Label("//bazel/platforms:windows_x86_64_msvc_fips")

_FDO_CLEAR = {
    "//command_line_option:cs_fdo_absolute_path": None,
    "//command_line_option:cs_fdo_instrument": None,
    "//command_line_option:cs_fdo_profile": None,
    "//command_line_option:fdo_instrument": None,
    "//command_line_option:fdo_optimize": None,
    "//command_line_option:fdo_profile": None,
    "//command_line_option:xbinary_fdo": None,
}

def _to_windows_msvc_impl(settings, _attr):
    cur = settings[_PLATFORMS]
    if cur and Label(str(cur[0])) in (_WINDOWS_GNU_FIPS, _WINDOWS_MSVC_FIPS):
        return {_PLATFORMS: [str(_WINDOWS_MSVC_FIPS)]}
    return {_PLATFORMS: [str(_WINDOWS_MSVC)]}

_to_windows_msvc = transition(
    implementation = _to_windows_msvc_impl,
    inputs = [_PLATFORMS],
    outputs = [_PLATFORMS],
)

# Used for exec tools (e.g. _freeze_module) and PGO-shared targets that do not depend on FIPS.
_to_windows_msvc_plain = transition(
    implementation = lambda _settings, _attr: _FDO_CLEAR | {_PLATFORMS: [str(_WINDOWS_MSVC)]},
    inputs = [],
    outputs = [_PLATFORMS] + _FDO_CLEAR.keys(),
)

def _windows_msvc_filegroup_impl(ctx):
    files = depset(transitive = [src[DefaultInfo].files for src in ctx.attr.srcs])
    return [DefaultInfo(files = files)]

windows_msvc_filegroup = rule(
    implementation = _windows_msvc_filegroup_impl,
    doc = "Builds Windows MSVC targets from a default Windows (MinGW) configuration, preserving FIPS.",
    attrs = {
        "srcs": attr.label_list(
            cfg = _to_windows_msvc,
            mandatory = True,
        ),
    },
)

def _windows_msvc_single_file_impl(ctx):
    dep = ctx.attr.src[0]
    files = dep[DefaultInfo].files.to_list()
    if len(files) != 1:
        fail("Expected exactly 1 file from %s, got %d" % (dep.label, len(files)))
    src = files[0]
    out = ctx.actions.declare_file(ctx.attr.out)
    ctx.actions.symlink(output = out, target_file = src)
    return [DefaultInfo(files = depset([out]))]

windows_msvc_single_file = rule(
    implementation = _windows_msvc_single_file_impl,
    doc = "Exposes a single file from a Windows MSVC target to a default Windows consumer.",
    attrs = {
        "out": attr.string(mandatory = True),
        "src": attr.label(
            cfg = _to_windows_msvc,
            mandatory = True,
        ),
    },
)

def _windows_msvc_exec_tool_impl(ctx):
    dep = ctx.attr.target[0]
    exe = dep[DefaultInfo].files_to_run.executable
    out = ctx.actions.declare_file(ctx.label.name + ".exe")
    ctx.actions.symlink(output = out, target_file = exe, is_executable = True)
    return [DefaultInfo(
        executable = out,
        runfiles = dep[DefaultInfo].default_runfiles,
    )]

windows_msvc_exec_tool = rule(
    implementation = _windows_msvc_exec_tool_impl,
    doc = "Wraps a Windows MSVC binary as an uninstrumented exec tool on Windows hosts.",
    executable = True,
    attrs = {
        "target": attr.label(
            cfg = _to_windows_msvc_plain,
            executable = True,
            mandatory = True,
        ),
    },
)

def _windows_msvc_plain_shared_library_impl(ctx):
    dep = ctx.attr.target[0]
    return [dep[DefaultInfo], dep[CcSharedLibraryInfo]]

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

def _cc_shared_library_files_impl(ctx):
    info = ctx.attr.dep[CcSharedLibraryInfo]
    kind = ctx.attr.kind
    files = []
    for lib in info.linker_input.libraries:
        f = getattr(lib, kind, None)
        if f != None:
            files.append(f)
    if not files:
        fail("No %s found in CcSharedLibraryInfo of %s" % (kind, ctx.attr.dep.label))
    return [DefaultInfo(files = depset(files))]

cc_shared_library_files = rule(
    implementation = _cc_shared_library_files_impl,
    doc = "Exposes dynamic_library or interface_library files from a CcSharedLibraryInfo target (including llvm_fdo_shared_library).",
    attrs = {
        "dep": attr.label(
            mandatory = True,
            providers = [CcSharedLibraryInfo],
        ),
        "kind": attr.string(
            mandatory = True,
            values = ["dynamic_library", "interface_library"],
        ),
    },
)

def _cc_interface_libraries_impl(ctx):
    return [DefaultInfo(files = depset([
        library.interface_library
        for dep in ctx.attr.deps
        for linker_input in dep[CcInfo].linking_context.linker_inputs.to_list()
        for library in linker_input.libraries
        if library.interface_library
    ]))]

cc_interface_libraries = rule(
    implementation = _cc_interface_libraries_impl,
    doc = "Exposes the interface libraries (.lib) of its CcInfo deps as files.",
    attrs = {
        "deps": attr.label_list(
            mandatory = True,
            providers = [CcInfo],
        ),
    },
)

def _select_files_by_suffix_impl(ctx):
    outputs = []
    for suffix, out_name in ctx.attr.mapping.items():
        matches = [f for f in ctx.files.srcs if f.path.endswith(suffix)]
        if len(matches) != 1:
            fail("Expected exactly 1 file ending with %r in %s, got %d" % (suffix, ctx.label, len(matches)))
        out = ctx.actions.declare_file(out_name)
        ctx.actions.symlink(output = out, target_file = matches[0])
        outputs.append(out)
    return [DefaultInfo(files = depset(outputs))]

select_files_by_suffix = rule(
    implementation = _select_files_by_suffix_impl,
    doc = "Symlinks individual files matched by path suffix without invoking a shell.",
    attrs = {
        "mapping": attr.string_dict(mandatory = True),
        "srcs": attr.label_list(
            allow_files = True,
            mandatory = True,
        ),
    },
)

WINDOWS_MSVC_COMPATIBLE = [
    "@llvm//constraints/windows/abi:msvc",
    "@platforms//os:windows",
]

WINDOWS_COPTS = [
    "/utf-8",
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
        "deps": [":win_openssl"],
    },
    "_hashlib": {
        "srcs": ["Modules/_hashopenssl.c"],
        "linkopts": ["ws2_32.lib"],
        "deps": [":win_openssl"],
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
        "deps": ["@sqlite3//:libsqlite3"],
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
