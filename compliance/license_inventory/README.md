# License inventory

Lists the external code under copyleft licenses (GPL, LGPL, AGPL, MPL, EPL, ...) that
our shipped targets use, and the lowest target in our repository that pulls each one in.
Goals: [ABLD-105](https://datadoghq.atlassian.net/browse/ABLD-105).

The report states what the source files say about themselves. It gives no legal opinion.

## Running

```bash
bazel run //compliance/license_inventory -- \
    --target //packages/agent/linux:everything --out_dir /tmp/inventory
```

Arguments after a second `--` go to `bazel cquery` and to the `bazel build` of step 5, for example `-- --platforms=...`.
Linux targets must be analyzed on Linux (macOS has no Linux C++ toolchain to resolve).
`--cquery_output FILE` reuses a saved `bazel cquery 'deps(...)'` result, run with the flags in `graph.CQUERY_FLAGS`.
`--declarations FILE` (repeatable) reuses saved `*.declared_licenses.json` files from step 5, with `--execroot`
the execution root their paths are relative to (default: `bazel info execution_root`).
`--repo_mapping FILE` reuses a saved `repo_mapping.json` (default: `bazel mod dump_repo_mapping ''`).
Relative `--out_dir`, `--cquery_output` and `--declarations` paths are relative to where you ran `bazel run`.

Outputs in `--out_dir`:

| file | content |
|---|---|
| `cquery.pb` | the cquery result, reusable with `--cquery_output` |
| `declared_bep.json` | build events of the step 5 build, which name the `*.declared_licenses.json` files |
| `repo_mapping.json` | the main repository's apparent names, used to match the aspects' canonical labels to cquery's |
| `inventory.json` | every external target with each file's licenses, permissive ones included |
| `report.csv` | one row per (external target, licenses found, lowest in-repo target): copyleft, and declarations that disagree with the code |
| `spdx_and.csv` | one row per built file whose `SPDX-License-Identifier` joins licenses with AND, suspect ones first |
| `report.md` | the same rows for people, plus the AND files and binary inputs that could not be scanned |
| `report.html` | the same as one self-contained page, with a filter, ready to publish as a shareable page |

## How it works

1. `bazel cquery 'deps(<targets>)' --output=proto --transitions=lite --notool_deps --noimplicit_deps`
   gives every configured target and, per rule, its dependencies in the configuration it uses
   them in, so `select()` branches for other platforms are not followed. It is read with the
   protos in `//third_party/bazel`. The binary format is used because cquery's `jsonproto` output
   is not valid UTF-8 for non-ASCII attribute strings, and cquery has no `streamed_jsonproto`.
   - `--notool_deps` drops dependencies in exec (tool) configurations: compilers and generators
     do not ship. Source files have no configuration, so cquery keeps a file listed in an exec
     attribute. A file is dropped when it appears only in explicitly set attributes that, for the
     same rule class, name a tool dependency somewhere in the graph (a genrule's `tools`, for
     example). The run prints the attributes it treated this way.
   - `--noimplicit_deps` drops implicit dependencies: toolchains (whose sysroot headers and
     runtimes every C/C++ rule would otherwise reach) and attribute default values. That also
     drops implicit inputs that do ship, such as the kernel headers `_ebpf_prog` compiles into
     eBPF objects.
2. Each external source file is read from its `location` in the output base. It gets the licenses it
   declares (SPDX tags, the standard notices, distinctive permissive sentences). A full license
   text is recognized by its heading. A file that declares nothing inherits from the nearest
   `LICENSE`/`COPYING` above it. Suffixed files (`LICENSE-BUILDTOOLS`, `COPYING.GPLv2`) count only
   when there is no primary one, since they usually cover part of the repository.
   A GPL file with the Bison exception (parser code Bison copies into its output) counts as
   permissive and is not reported; `inventory.json` still records it.
3. Files are grouped by external target. A group that covers all files of the target is reported as
   the target; small groups list their files.
4. For each flagged target, the lowest in-repo targets are the main-repository rules that reach it
   through external targets only.
5. A `license()` declaration (in the `package_metadata` a rule's package sets) is the reviewed answer
   for that target, including which side of a dual license we use. cquery `--noimplicit_deps` keeps the
   `package_metadata` attribute value but not the edge, so the aspects in `declared.bzl` read them:
   `bazel build <targets>` with `declared.ASPECT_FLAGS` and `--remote_download_outputs=toplevel`, so the
   files are on disk even with `--config=rbe`. The run fails when a root has no file. They walk the configured graph with
   supply_chain_tools' traversal, as `license_csv` does, and write one `<root>.declared_licenses.json`
   per root that maps each target to its `package_metadata` and `license()` files. A declared target
   is reported only when:
   - the declared license is copyleft (`declared`);
   - the declared text reads as another license, and one of the two is copyleft (`declared, text differs`).
     A text that offers the declared license as one choice agrees with it;
   - a built file's own header names a copyleft license the declaration does not allow
     (`declared, file differs`). Files that inherit from a license file are covered by the declaration.

   An "-or-later" grant allows a later declared version (LGPL-2.0-or-later code under LGPL-2.1).
   A file's SPDX expression is read as its list of licenses, so `MIT AND GPL-2.0-only` agrees with a
   declared MIT the way `MIT OR GPL-2.0-only` does: our reviewed declaration wins. Files whose tag uses
   AND are listed on their own instead (`spdx_and.csv`), whatever the target declares. AND says that every
   license applies, so a permissive license joined with a copyleft one is marked suspect: either the tag
   is wrong or the copyleft terms apply.
   Targets without a declaration (`not declared`) are reported as in steps 2 and 3. Today only
   hand-written `deps/` packages declare licenses: Go modules and Rust crates get a `package_metadata`
   with a purl and no `license()`.

Files in our own repository are not scanned yet.

This package must not depend on the rest of the repository, other than the Bazel protos in
`//third_party/bazel`, because it may
move to its own repository.

## Rerunning cheaply (design for ABLD-44)

[ABLD-44](https://datadoghq.atlassian.net/browse/ABLD-44) wants the same data as a recurring check:
post-merge on a schedule, and at PR time when dependencies change, compared against `package_metadata()`.
The costs, from largest: analysis (`cquery`, minutes, ~170 MB of proto for the agent), fetching
external repositories, then scanning (~25 s for ~50k files).

`bazel cquery` runs outside any build graph, so nothing built from its output can be cached by Bazel.
The two ways to avoid repeated work follow from that:

- **The tool keeps its own cache, keyed by repository definition.** An external repository's contents
  are fixed by its definition: version and sum for Go modules, url and integrity for archives, all
  recorded in `MODULE.bazel.lock`. Store each repository's per-file results under that key (for
  example next to the baseline artifacts below). A rerun still pays for the cquery, but rescans only
  repositories whose definition changed. Repository `.marker` files are not a usable key: Go repos from
  the repository contents cache have none.
- **Or drop cquery and let Bazel cache it.** An aspect walks the same graph at analysis time and runs the
  per-target scan as an action, with the target's source files as inputs. The action cache and the
  remote cache then key on file contents, CI and developers share results, and the aspect sees
  `PackageMetadataInfo`, which ABLD-44 needs for the metadata comparison. This is the likely end state.
  The cquery CLI stays for ad hoc runs on a saved `cquery.pb`.
- **Baseline and diff.** The post-merge run stores `inventory.json` (and `cquery.pb`) for its commit,
  as a CI artifact. A PR run diffs against the baseline and reports only new or changed rows. It can be
  skipped when no `MODULE.bazel*`, `deps/`, or `BUILD.bazel` dependency edges changed.
- **Allowlists** for ABLD-44 (accepted copyleft targets, subprocess-only binaries) live as checked-in
  data next to this package, keyed by external target, so the check is a pure function of
  (inventory, allowlist).
