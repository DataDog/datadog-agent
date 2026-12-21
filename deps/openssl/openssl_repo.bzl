"""Repository rule for fetching OpenSSL and normalizing parent-directory #includes."""

_REWRITE_ROOTS = ("apps", "crypto", "engines", "providers", "ssl")

def _normalize_path(dir_parts, inc_path, rel_path):
    parts = list(dir_parts)
    for seg in inc_path.split("/"):
        if seg == "" or seg == ".":
            continue
        if seg == "..":
            if not parts:
                fail("{}: include '{}' escapes repository root".format(rel_path, inc_path))
            parts.pop()
        else:
            parts.append(seg)
    return "/".join(parts)

def _rewrite_include_line(line, dir_parts, rel_path):
    if '"../' not in line:
        return line
    stripped = line.lstrip(" \t")
    if not stripped.startswith("#"):
        return line
    after_hash = stripped[1:].lstrip(" \t")
    if not after_hash.startswith("include"):
        return line
    after_inc = after_hash[len("include"):]
    if not after_inc or after_inc[0] not in (" ", "\t"):
        return line
    after_ws = after_inc.lstrip(" \t")
    if not after_ws.startswith('"../'):
        return line
    close_quote = after_ws.find('"', 1)
    if close_quote < 0:
        return line
    normalized = _normalize_path(dir_parts, after_ws[1:close_quote], rel_path)
    prefix_len = len(line) - len(after_ws)
    return line[:prefix_len] + '"' + normalized + after_ws[close_quote:]

def _rewrite_file(ctx, dir_parts, entry):
    content = ctx.read(entry)
    if '"../' not in content:
        return
    rel_path = "/".join(dir_parts + [entry.basename])
    changed = False
    out = []
    for line in content.split("\n"):
        rewritten = _rewrite_include_line(line, dir_parts, rel_path)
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
            stack.append(([root], root_path))
    for _ in range(10000):
        if not stack:
            break
        dir_parts, dir_path = stack.pop()
        for entry in dir_path.readdir():
            if entry.is_dir:
                stack.append((dir_parts + [entry.basename], entry))
            elif entry.basename.endswith((".c", ".h")):
                _rewrite_file(ctx, dir_parts, entry)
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
