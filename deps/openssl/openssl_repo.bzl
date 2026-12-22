"""Repository rule for fetching OpenSSL and normalizing parent-directory #includes."""

load("@bazel_skylib//lib:paths.bzl", "paths")

_REWRITE_ROOTS = ("apps", "crypto", "engines", "providers", "ssl")

def _normalize_path(dir_rel, inc_path, rel_path):
    normalized = paths.normalize(paths.join(dir_rel, inc_path))
    if normalized == ".." or normalized.startswith("../"):
        fail("{}: include '{}' escapes repository root".format(rel_path, inc_path))
    return normalized

def _rewrite_include_line(line, dir_rel, rel_path):
    start = line.find('"../')
    if start < 0:
        return line
    end = line.find('"', start + 1)
    if end < 0:
        return line
    prefix = line[:start]
    if prefix.replace(" ", "").replace("\t", "") != "#include":
        return line
    normalized = _normalize_path(dir_rel, line[start + 1:end], rel_path)
    return prefix + '"' + normalized + line[end:]

def _rewrite_file(ctx, dir_rel, entry):
    content = ctx.read(entry)
    if '"../' not in content:
        return
    rel_path = paths.join(dir_rel, entry.basename)
    changed = False
    out = []
    for line in content.split("\n"):
        rewritten = _rewrite_include_line(line, dir_rel, rel_path)
        if rewritten != line:
            changed = True
        out.append(rewritten)
    if changed:
        ctx.file(rel_path, "\n".join(out), executable = False)

def _rewrite_parent_includes(ctx):
    # MinGW GCC on Windows dereferences Bazel's external/ junction via GetFinalPathNameByHandle outside execroot.
    stack = []
    for root in _REWRITE_ROOTS:
        root_path = ctx.path(root)
        if root_path.exists and root_path.is_dir:
            stack.append((root, root_path))
    for _ in range(10000):
        if not stack:
            break
        dir_rel, dir_path = stack.pop()
        for entry in dir_path.readdir():
            if entry.is_dir:
                stack.append((paths.join(dir_rel, entry.basename), entry))
            elif entry.basename.endswith((".c", ".h")):
                _rewrite_file(ctx, dir_rel, entry)
    if stack:
        fail("Directory traversal limit exceeded with {} directories remaining".format(len(stack)))

def _openssl_archive_impl(ctx):
    ctx.download_and_extract(
        url = ctx.attr.urls,
        sha256 = ctx.attr.sha256,
        stripPrefix = ctx.attr.strip_prefix,
    )
    for patch in ctx.attr.patches:
        ctx.patch(patch, strip = ctx.attr.patch_strip)

    _rewrite_parent_includes(ctx)

    ctx.symlink(ctx.attr.build_file, "BUILD.bazel")
    for dest, src in ctx.attr.files.items():
        ctx.symlink(src, dest)

    return ctx.repo_metadata(reproducible = True)

openssl_archive = repository_rule(
    implementation = _openssl_archive_impl,
    attrs = {
        "build_file": attr.label(
            allow_single_file = True,
            mandatory = True,
            doc = "BUILD file to symlink at the repository root.",
        ),
        "files": attr.string_keyed_label_dict(
            default = {},
            doc = "Overlay files to symlink into the repository (relative dest path -> file label).",
        ),
        "patch_strip": attr.int(
            default = 0,
            doc = "Number of leading path components to strip when applying patches.",
        ),
        "patches": attr.label_list(
            default = [],
            doc = "Patch files to apply after extracting the archive.",
        ),
        "sha256": attr.string(
            mandatory = True,
            doc = "SHA-256 checksum of the OpenSSL source archive.",
        ),
        "strip_prefix": attr.string(
            default = "",
            doc = "Directory prefix to strip from the extracted archive.",
        ),
        "urls": attr.string_list(
            mandatory = True,
            doc = "Archive URLs in priority order.",
        ),
    },
    doc = "Downloads OpenSSL, applies patches, rewrites parent-directory #includes, and symlinks overlay files.",
)
