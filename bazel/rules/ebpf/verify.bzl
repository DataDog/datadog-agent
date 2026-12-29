"""Build-time verification gates for eBPF objects and C sources.

Attaches validation actions (via Bazel's `_validation` output group) between
eBPF build targets and `pkg_install` / `ebpf_pkg_install`:

  - `ebpf_check_inline`: scans eBPF C/H sources for invalid bare `inline` usage.
  - `ebpf_verify`: wraps `pkg_files` / `pkg_filegroup` targets, passes their
    `PackageFilegroupInfo` and `DefaultInfo` through unchanged, and validates
    that every `.o` file carries a valid `dd_metadata` ELF section (plus any
    attached `inline_check` stamp).
"""

load("@rules_pkg//pkg:providers.bzl", "PackageFilegroupInfo", "PackageFilesInfo", "PackageSymlinkInfo")

def _ebpf_check_inline_impl(ctx):
    if not ctx.files.srcs:
        fail("{}: srcs must not be empty".format(ctx.label))

    stamp = ctx.actions.declare_file(ctx.label.name + ".stamp")
    args = ctx.actions.args()
    args.add("--stamp", stamp)
    args.add_all(ctx.files.srcs, before_each = "--inline-src")
    args.use_param_file("@%s", use_always = True)
    args.set_param_file_format("multiline")

    ctx.actions.run(
        outputs = [stamp],
        inputs = depset(ctx.files.srcs),
        executable = ctx.executable._verify,
        arguments = [args],
        mnemonic = "EbpfCheckInline",
        progress_message = "Checking eBPF C sources for invalid inline usage",
    )
    return [DefaultInfo(files = depset([stamp]))]

ebpf_check_inline = rule(
    implementation = _ebpf_check_inline_impl,
    doc = "Scans eBPF C/H source files to enforce `__always_inline` over bare `inline`.",
    attrs = {
        "srcs": attr.label_list(
            mandatory = True,
            allow_files = [".c", ".h"],
            doc = "eBPF C and header files to scan.",
        ),
        "_verify": attr.label(
            default = "//bazel/rules/ebpf/verify",
            executable = True,
            cfg = "exec",
        ),
    },
)

def _ebpf_verify_impl(ctx):
    pkg_files = []
    pkg_dirs = []
    pkg_symlinks = []
    default_files = []
    for src in ctx.attr.srcs:
        default_files.append(src[DefaultInfo].files)
        if PackageFilesInfo in src:
            pkg_files.append((src[PackageFilesInfo], src.label))
        elif PackageFilegroupInfo in src:
            pfg = src[PackageFilegroupInfo]
            pkg_files.extend(pfg.pkg_files)
            pkg_dirs.extend(pfg.pkg_dirs)
            pkg_symlinks.extend(pfg.pkg_symlinks)
        elif PackageSymlinkInfo in src:
            pkg_symlinks.append((src[PackageSymlinkInfo], src.label))

    object_files = [
        f
        for pfi, _ in pkg_files
        for dest, f in pfi.dest_src_map.items()
        if dest.endswith(".o") or f.extension == "o"
    ]
    if not object_files:
        fail("{}: no .o files found in srcs to validate".format(ctx.label))

    stamp = ctx.actions.declare_file(ctx.label.name + ".stamp")
    args = ctx.actions.args()
    args.add("--stamp", stamp)
    args.add_all(object_files, before_each = "--object")
    args.use_param_file("@%s", use_always = True)
    args.set_param_file_format("multiline")

    ctx.actions.run(
        outputs = [stamp],
        inputs = depset(object_files),
        executable = ctx.executable._verify,
        arguments = [args],
        mnemonic = "EbpfVerifyMetadata",
        progress_message = "Validating dd_metadata in eBPF object files for %{label}",
    )

    validations = [stamp]
    if ctx.file.inline_check:
        validations.append(ctx.file.inline_check)

    return [
        PackageFilegroupInfo(
            pkg_files = pkg_files,
            pkg_dirs = pkg_dirs,
            pkg_symlinks = pkg_symlinks,
        ),
        DefaultInfo(files = depset(transitive = default_files)),
        OutputGroupInfo(_validation = depset(validations)),
    ]

ebpf_verify = rule(
    implementation = _ebpf_verify_impl,
    doc = "Gates pkg_files / pkg_filegroup targets on eBPF dd_metadata (and optional inline) verification.",
    attrs = {
        "srcs": attr.label_list(
            mandatory = True,
            providers = [[PackageFilegroupInfo], [PackageFilesInfo], [PackageSymlinkInfo]],
            doc = "Package file targets whose `.o` objects are validated and forwarded unchanged.",
        ),
        "inline_check": attr.label(
            allow_single_file = True,
            cfg = "exec",
            doc = "Optional `ebpf_check_inline` target whose stamp is attached to `_validation`.",
        ),
        "_verify": attr.label(
            default = "//bazel/rules/ebpf/verify",
            executable = True,
            cfg = "exec",
        ),
    },
)
