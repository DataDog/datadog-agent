"""Inventory the licenses of external code that a set of Bazel targets uses.

Usage:
    bazel run //compliance/license_inventory -- \\
        --target //packages/agent/linux:everything \\
        --out_dir /tmp/inventory -- --config=linux

Everything after a bare "--" goes to `bazel cquery`. Pass --cquery_output to
reuse a saved `bazel cquery 'deps(...)'` result instead (run with the flags
in graph.CQUERY_FLAGS).

The tool reads each external source file the targets depend on and records the
licenses it declares. A file that declares nothing inherits the license of the
nearest LICENSE/COPYING file above it in its repository. Files in our own
repository are not scanned.

Outputs, in --out_dir:
  cquery.pb       the cquery result, reusable with --cquery_output.
  inventory.json  raw data: every external target, its files and licenses,
                  permissive ones included.
  report.csv      one row per (external target, non-permissive license,
                  lowest in-repo target that depends on it).
  report.md       the same rows for people, plus unscanned binary inputs.
  report.html     the same as one page, ready to publish and share.

The report states what the files say. It gives no legal opinion.
"""

import argparse
import collections
import csv
import datetime
import json
import os
import subprocess
import sys

from compliance.license_inventory import graph as graph_lib
from compliance.license_inventory import licenses, report_html

NOASSERTION = "NOASSERTION"
LICENSE_SEPARATOR = ", "

# Up to this many files are listed one by one in a report row.
MAX_LISTED_FILES = 10


class LicenseFileIndex:
    """Finds and scans the license files that govern a directory."""

    def __init__(self):
        self._dir_cache = {}

    def licenses_for_dir(self, directory, stop_at):
        """Licenses from the license files in the nearest directory, up to stop_at, that has any.

        Returns (spdx_ids, [license file paths]).
        """
        directory = os.path.normpath(directory)
        stop_at = os.path.normpath(stop_at)
        if directory in self._dir_cache:
            return self._dir_cache[directory]
        found = self._scan_dir(directory)
        if not found[1] and directory != stop_at and directory.startswith(stop_at + os.sep):
            found = self.licenses_for_dir(os.path.dirname(directory), stop_at)
        self._dir_cache[directory] = found
        return found

    @staticmethod
    def _scan_dir(directory):
        try:
            names = sorted(os.listdir(directory))
        except OSError:
            return [], []
        candidates = [
            n for n in names if licenses.is_license_file_name(n) and os.path.isfile(os.path.join(directory, n))
        ]
        # LICENSE or COPYING governs the directory. Suffixed files (LICENSE-BUILDTOOLS,
        # COPYING.GPLv2) cover parts of it, so they count only when there is no primary file.
        primary = [n for n in candidates if licenses.is_primary_license_file_name(n)]
        ids = set()
        paths = []
        for name in primary or candidates:
            path = os.path.join(directory, name)
            found, _ = licenses.scan_file(path, is_license_text=True)
            paths.append(path)
            ids.update(found)
        return sorted(ids), paths


def repo_root(path, label):
    """The external repository directory holding `path`, from its label.

    '@zlib//a:b.c' at '/ob/external/zlib+/a/b.c' -> '/ob/external/zlib+'.
    """
    rel = graph_lib.package_of(label)
    name = label.split(":", 1)[1] if ":" in label else os.path.basename(path)
    rel_file = os.path.join(rel, name) if rel else name
    if path.endswith(rel_file):
        return path[: -len(rel_file)].rstrip(os.sep) or os.sep
    return os.path.dirname(path)


def scan(graph, roots):
    """Scan the external files reachable from roots.

    Returns (edges, units) where units maps each external unit (an external
    rule, or an external file used directly by a main-repo rule) to
    {"files": {label: {"path", "licenses", "source"}}}.
    """
    edges, rule_files = graph.reachable(roots)
    index = LicenseFileIndex()
    units = {}
    for rule, files in sorted(rule_files.items()):
        for label in sorted(files):
            if not graph_lib.is_external(label):
                continue
            unit = rule if graph_lib.is_external(rule) else label
            path = graph.source_files[label]
            entry = _scan_one(label, path, index)
            units.setdefault(unit, {"files": {}})["files"][label] = entry
            if unit == label:
                # The file is its own unit; record who uses it directly.
                edges.setdefault(label, set())
                edges[rule].add(label)
    return edges, units


def _scan_one(label, path, index):
    ids, binary = licenses.scan_file(path)
    if binary:
        return {"path": path, "licenses": [NOASSERTION], "source": "binary, not scanned"}
    if licenses.is_license_file_name(os.path.basename(path)):
        return {"path": path, "licenses": ids or [NOASSERTION], "source": "license file"}
    if ids:
        return {"path": path, "licenses": ids, "source": "file"}
    root = repo_root(path, label)
    inherited, lic_paths = index.licenses_for_dir(os.path.dirname(path), root)
    if lic_paths:
        return {
            "path": path,
            "licenses": inherited or [NOASSERTION],
            "source": "inherited from " + ", ".join(os.path.relpath(p, root) for p in lic_paths),
        }
    return {"path": path, "licenses": [NOASSERTION], "source": "none found"}


def repo_relative_path(label):
    """'@zlib//a/b:c.h' -> 'a/b/c.h'."""
    package = graph_lib.package_of(label)
    name = label.split(":", 1)[1] if ":" in label else os.path.basename(package)
    return f"{package}/{name}" if package else name


def license_groups(unit):
    """Group a unit's files by the licenses found and how.

    Returns {(licenses, inherited): [file labels]}. The licenses are a list,
    not an SPDX expression: "either A or B" and "A and B" both show as "A, B".
    """
    groups = collections.defaultdict(list)
    for label, entry in sorted(unit["files"].items()):
        expr = LICENSE_SEPARATOR.join(entry["licenses"])
        groups[(expr, entry["source"].startswith("inherited"))].append(label)
    return dict(groups)


def _category(expr):
    """Most restrictive category of an expression's parts."""
    cats = [licenses.classify(part) for part in expr.split(LICENSE_SEPARATOR)]
    for cat in (licenses.STRONG_COPYLEFT, licenses.WEAK_COPYLEFT, licenses.UNKNOWN):
        if cat in cats:
            return cat
    return licenses.PERMISSIVE


def report_rows(edges, units):
    """Rows for non-permissive licenses: one per (unit, license, in-repo includer)."""
    flagged = {}
    for name, unit in units.items():
        groups = license_groups(unit)
        copyleft = {
            k: f for k, f in groups.items() if _category(k[0]) in (licenses.STRONG_COPYLEFT, licenses.WEAK_COPYLEFT)
        }
        if copyleft:
            flagged[name] = (groups, copyleft)
    includers = graph_lib.lowest_internal_includers(edges, flagged)
    rows = []
    for name in sorted(flagged):
        groups, copyleft = flagged[name]
        total = sum(len(f) for f in groups.values())
        for (expr, inherited), files in sorted(copyleft.items()):
            if inherited:
                evidence = "inherited from " + unit_license_files(units[name], files)
            else:
                evidence = "declared in file"
            if len(files) == total:
                where = f"all {total} files"
            elif len(files) <= MAX_LISTED_FILES:
                where = " ".join(repo_relative_path(f) for f in files)
            else:
                where = f"{len(files)} of {total} files"
            for includer in sorted(includers[name]) or ["(none)"]:
                rows.append(
                    {
                        "external_target": name,
                        "license": expr,
                        "category": _category(expr),
                        "files": where,
                        "evidence": evidence,
                        "in_repo_target": includer,
                    }
                )
    return rows


def unit_license_files(unit, files):
    sources = sorted({unit["files"][f]["source"][len("inherited from ") :] for f in files})
    return "; ".join(sources)


def unscanned_rows(edges, units):
    binary = {}
    for name, unit in units.items():
        files = [label for label, e in unit["files"].items() if e["source"].startswith("binary")]
        if files:
            binary[name] = files
    includers = graph_lib.lowest_internal_includers(edges, binary)
    return [
        {"external_target": name, "files": len(files), "in_repo_target": ", ".join(sorted(includers[name])) or "(none)"}
        for name, files in sorted(binary.items())
    ]


def write_outputs(out_dir, roots, edges, units, generated=None):
    os.makedirs(out_dir, exist_ok=True)
    rows = report_rows(edges, units)
    unscanned = unscanned_rows(edges, units)

    raw = {
        "roots": roots,
        "units": {
            name: {
                "repository": graph_lib.repo_of(name),
                "licenses": {
                    ("inherited: " if inherited else "") + expr: len(f)
                    for (expr, inherited), f in license_groups(unit).items()
                },
                "files": unit["files"],
            }
            for name, unit in sorted(units.items())
        },
    }
    with open(os.path.join(out_dir, "inventory.json"), "w") as f:
        json.dump(raw, f, indent=1, sort_keys=True)

    fields = ["external_target", "license", "category", "files", "evidence", "in_repo_target"]
    with open(os.path.join(out_dir, "report.csv"), "w", newline="") as f:
        w = csv.DictWriter(f, fieldnames=fields)
        w.writeheader()
        w.writerows(rows)

    with open(os.path.join(out_dir, "report.md"), "w") as f:
        f.write(render_markdown(roots, units, rows, unscanned))

    if generated is None:
        generated = datetime.datetime.now(datetime.timezone.utc).strftime("%Y-%m-%d %H:%M UTC")
    with open(os.path.join(out_dir, "report.html"), "w") as f:
        f.write(report_html.render(roots, units, rows, unscanned, generated))
    return rows


def render_markdown(roots, units, rows, unscanned):
    out = []
    out.append("# Non-permissive licenses in external dependencies\n")
    out.append("Roots: {}\n".format(", ".join(f"`{r}`" for r in roots)))
    out.append(
        "This lists what the source files of external dependencies declare. "
        "A file with no license statement inherits the nearest LICENSE/COPYING file of its repository. "
        "It is not a legal opinion.\n"
    )
    by_cat = collections.Counter()
    targets_by_cat = collections.defaultdict(set)
    for r in rows:
        targets_by_cat[r["category"]].add(r["external_target"])
    for cat, targets in targets_by_cat.items():
        by_cat[cat] = len(targets)
    out.append("| | count |\n|---|---|")
    out.append(f"| external targets scanned | {len(units)} |")
    out.append(f"| files scanned | {sum(len(u['files']) for u in units.values())} |")
    out.append(f"| targets with strong copyleft files | {by_cat[licenses.STRONG_COPYLEFT]} |")
    out.append(f"| targets with weak copyleft files | {by_cat[licenses.WEAK_COPYLEFT]} |")
    out.append(f"| targets with unscanned binary files | {len(unscanned)} |\n")

    for cat, title in ((licenses.STRONG_COPYLEFT, "Strong copyleft"), (licenses.WEAK_COPYLEFT, "Weak copyleft")):
        cat_rows = [r for r in rows if r["category"] == cat]
        out.append(f"## {title}\n")
        if not cat_rows:
            out.append("None found.\n")
            continue
        out.append(
            "| external target | licenses found | files | evidence | lowest in-repo target |\n|---|---|---|---|---|"
        )
        for r in cat_rows:
            out.append(
                "| `{}` | {} | {} | {} | `{}` |".format(
                    r["external_target"], r["license"], r["files"], r["evidence"], r["in_repo_target"]
                )
            )
        out.append("")

    out.append("## Binary inputs not scanned\n")
    if not unscanned:
        out.append("None.\n")
    else:
        out.append("Prebuilt or archived inputs. Their licenses must come from elsewhere.\n")
        out.append("| external target | files | lowest in-repo target |\n|---|---|---|")
        for r in unscanned:
            out.append(f"| `{r['external_target']}` | {r['files']} | `{r['in_repo_target']}` |")
        out.append("")
    return "\n".join(out)


def run_cquery(roots, bazel, bazel_args, out_path):
    query = "deps({})".format(" + ".join(roots))
    cmd = [bazel, "cquery", query] + graph_lib.CQUERY_FLAGS + bazel_args
    cwd = os.environ.get("BUILD_WORKSPACE_DIRECTORY") or os.getcwd()
    print("Running: " + " ".join(cmd), file=sys.stderr)
    with open(out_path, "wb") as out:
        subprocess.run(cmd, cwd=cwd, stdout=out, check=True)


def _user_path(path):
    """Resolves a relative path against the directory `bazel run` was started in."""
    if not os.path.isabs(path) and os.environ.get("BUILD_WORKING_DIRECTORY"):
        return os.path.join(os.environ["BUILD_WORKING_DIRECTORY"], path)
    return path


def main(argv=None):
    argv = list(sys.argv[1:] if argv is None else argv)
    bazel_args = []
    if "--" in argv:
        i = argv.index("--")
        argv, bazel_args = argv[:i], argv[i + 1 :]
    parser = argparse.ArgumentParser(description=__doc__, formatter_class=argparse.RawDescriptionHelpFormatter)
    parser.add_argument("--target", action="append", required=True, help="Root target. Repeatable.")
    parser.add_argument("--out_dir", required=True)
    parser.add_argument("--cquery_output", help="Saved cquery proto output to use instead of running bazel.")
    parser.add_argument("--bazel", default=os.environ.get("BAZEL", "bazel"))
    args = parser.parse_args(argv)

    out_dir = _user_path(args.out_dir)
    cquery_output = _user_path(args.cquery_output) if args.cquery_output else None
    roots = [graph_lib.normalize_label(t) for t in args.target]
    if not cquery_output:
        os.makedirs(out_dir, exist_ok=True)
        cquery_output = os.path.join(out_dir, "cquery.pb")
        run_cquery(roots, args.bazel, bazel_args, cquery_output)

    graph = graph_lib.Graph.from_cquery_file(cquery_output)
    exec_attributes = ", ".join(f"{cls}.{attr}" for cls, attr in sorted(graph.exec_attributes)) or "none"
    print(
        f"exec attributes: {exec_attributes}; {len(graph.dropped_exec_files)} source files in them dropped",
        file=sys.stderr,
    )
    edges, units = scan(graph, roots)
    rows = write_outputs(out_dir, roots, edges, units)
    print(f"{len(units)} external targets, {len(rows)} report rows, written to {out_dir}", file=sys.stderr)


if __name__ == "__main__":
    main()
