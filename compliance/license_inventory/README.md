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

Arguments after a second `--` go to `bazel cquery`, for example `-- --platforms=...`.
Linux targets must be analyzed on Linux (macOS has no Linux C++ toolchain to resolve).
`--cquery_output FILE` reuses a saved `bazel cquery 'deps(...)' --output=streamed_proto` result.

Outputs in `--out_dir`:

| file | content |
|---|---|
| `cquery.pb` | the cquery result, reusable with `--cquery_output` |
| `inventory.json` | every external target with each file's licenses, permissive ones included |
| `report.csv` | one row per (external target, licenses found, lowest in-repo target), copyleft only |
| `report.md` | the same rows for people, plus binary inputs that could not be scanned |

## How it works

1. `bazel cquery 'deps(<targets>)' --output=streamed_proto` gives every configured target and its inputs.
   `cquery_proto.py` decodes the few fields we need, so the package needs no protobuf library.
   The binary format is used because cquery's `jsonproto` output is not valid UTF-8 for
   non-ASCII attribute strings, and cquery has no `streamed_jsonproto`.
   Targets in exec (tool) configurations are dropped: compilers and generators do not ship.
   cquery reports inputs as unconfigured labels, so an input is followed when it has any
   target-configuration instance.
2. Each external source file is read from its `location` in the output base. It gets the licenses it
   declares (SPDX tags, the standard notices, distinctive permissive sentences). A full license
   text is recognized by its heading. A file that declares nothing inherits from the nearest
   `LICENSE`/`COPYING` above it. Suffixed files (`LICENSE-BUILDTOOLS`, `COPYING.GPLv2`) count only
   when there is no primary one, since they usually cover part of the repository.
3. Files are grouped by external target. A group that covers all files of the target is reported as
   the target; small groups list their files.
4. For each flagged target, the lowest in-repo targets are the main-repository rules that reach it
   through external targets only.

Files in our own repository are not scanned yet.

This package must not depend on the rest of the repository, because it may
move to its own repository.

## Rerunning cheaply (design for ABLD-44)

[ABLD-44](https://datadoghq.atlassian.net/browse/ABLD-44) wants the same data as a recurring check:
post-merge on a schedule, and at PR time when dependencies change, compared against `package_metadata()`.
The costs, from largest: analysis (`cquery`, minutes, ~300 MB of jsonproto for the agent), fetching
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
- **Baseline and diff.** The post-merge run stores `inventory.json` (and `cquery.json`) for its commit,
  as a CI artifact. A PR run diffs against the baseline and reports only new or changed rows. It can be
  skipped when no `MODULE.bazel*`, `deps/`, or `BUILD.bazel` dependency edges changed.
- **Allowlists** for ABLD-44 (accepted copyleft targets, subprocess-only binaries) live as checked-in
  data next to this package, keyed by external target, so the check is a pure function of
  (inventory, allowlist).
