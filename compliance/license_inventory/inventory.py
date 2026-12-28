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

from compliance.license_inventory import declared as declared_lib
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
            found = licenses.scan_file(path, is_license_text=True).licenses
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
    ids, binary, conjunctions = licenses.scan_file(path)
    if binary:
        return {"path": path, "licenses": [NOASSERTION], "source": "binary, not scanned"}
    if licenses.is_license_file_name(os.path.basename(path)):
        return {"path": path, "licenses": ids or [NOASSERTION], "source": "license file"}
    if ids:
        entry = {"path": path, "licenses": ids, "source": "file"}
        if conjunctions:
            entry["spdx_and"] = conjunctions
        return entry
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


NOT_DECLARED = declared_lib.NOT_DECLARED
DECLARED = declared_lib.DECLARED
TEXT_DIFFERS = declared_lib.TEXT_DIFFERS
FILE_DIFFERS = declared_lib.FILE_DIFFERS
MISMATCH_STATUSES = declared_lib.MISMATCH_STATUSES


def attach_declarations(units, declarations):
    """Records on each unit the license() declarations of its rule, and what their texts say."""
    for name, unit in units.items():
        unit["declared"] = [
            {
                "label": d.label,
                "licenses": d.kinds,
                "text": d.text,
                "text_licenses": licenses.scan_file(d.text_path, is_license_text=True).licenses if d.text_path else [],
            }
            for d in declarations.for_target(name)
            if d.kinds
        ]


def _where(files, total):
    if len(files) == total:
        return f"all {total} files"
    if len(files) <= MAX_LISTED_FILES:
        return " ".join(repo_relative_path(f) for f in files)
    return f"{len(files)} of {total} files"


def _scanned_findings(unit):
    """(licenses, files, evidence, status) for the copyleft licenses the files show."""
    groups = license_groups(unit)
    total = sum(len(f) for f in groups.values())
    for (expr, inherited), files in sorted(groups.items()):
        if _category(expr) not in (licenses.STRONG_COPYLEFT, licenses.WEAK_COPYLEFT):
            continue
        if inherited:
            evidence = "inherited from " + unit_license_files(unit, files)
        else:
            evidence = "declared in file"
        yield expr, _where(files, total), evidence, NOT_DECLARED


def _declared_findings(unit):
    """What a unit with license() declarations is reported for.

    The declaration is the reviewed answer, so a license text or file that agrees with
    it, or offers it as one choice, is not reported. Left: copyleft licenses we declared,
    a declared text that reads as another license when either is copyleft, and built
    files whose own header names a copyleft license the declaration does not allow.
    Differences between permissive licenses are out of this inventory's scope (and are
    mostly our matcher knowing fewer licenses than we declare); inventory.json still has
    the data. Files that inherit from a license file are covered by the declaration.
    """
    declared_ids = sorted({i for d in unit["declared"] for i in d["licenses"]})
    declared_copyleft = _is_copyleft(LICENSE_SEPARATOR.join(declared_ids))
    decl_expr = LICENSE_SEPARATOR.join(declared_ids)
    labels = ", ".join(d["label"] for d in unit["declared"])
    total = len(unit["files"])
    if declared_copyleft:
        yield decl_expr, f"all {total} files", "declared in " + labels, DECLARED
    differing = collections.defaultdict(list)
    for label, entry in sorted(unit["files"].items()):
        if entry["source"] != "file":
            continue
        if declared_lib.covers(declared_ids, entry["licenses"]):
            continue
        if _is_copyleft(LICENSE_SEPARATOR.join(entry["licenses"])):
            differing[LICENSE_SEPARATOR.join(entry["licenses"])].append(label)
    for expr, files in sorted(differing.items()):
        yield expr, _where(files, total), f"declared in file; {labels} declares {decl_expr}", FILE_DIFFERS


def text_mismatch(declaration):
    """The licenses a declaration's text reads as, when they disagree with it and one side is copyleft."""
    found = declaration["text_licenses"]
    if not found or declared_lib.covers(declaration["licenses"], found):
        return None
    expr = LICENSE_SEPARATOR.join(found)
    if _is_copyleft(expr) or _is_copyleft(LICENSE_SEPARATOR.join(declaration["licenses"])):
        return expr
    return None


def findings(unit):
    if unit.get("declared"):
        return list(_declared_findings(unit))
    return list(_scanned_findings(unit))


def _is_copyleft(expr):
    return _category(expr) in (licenses.STRONG_COPYLEFT, licenses.WEAK_COPYLEFT)


def report_rows(edges, units):
    """Report rows: one per (unit, finding, in-repo includer).

    A unit without a license() declaration is reported for the copyleft licenses its
    files show. A unit with one is reported as _declared_findings says.
    """
    flagged = {name: f for name, f in ((n, findings(u)) for n, u in units.items()) if f}
    # A declaration whose text disagrees is reported once, under the license() target,
    # for every in-repo target that reaches code it covers.
    texts = {}
    for name, unit in units.items():
        for d in unit.get("declared", ()):
            if text_mismatch(d):
                texts.setdefault(d["label"], (d, set()))[1].add(name)
    includers = graph_lib.lowest_internal_includers(
        edges, set(flagged) | {u for _, names in texts.values() for u in names}
    )
    rows = []
    for label in sorted(texts):
        d, names = texts[label]
        for includer in sorted(set().union(*(includers[n] for n in names))) or ["(none)"]:
            rows.append(
                {
                    "external_target": label,
                    "license": text_mismatch(d),
                    "category": _category(text_mismatch(d)),
                    "status": TEXT_DIFFERS,
                    "files": d["text"],
                    "evidence": "{} declares {}, its text reads as another license".format(
                        label, ", ".join(d["licenses"])
                    ),
                    "in_repo_target": includer,
                }
            )
    for name in sorted(flagged):
        for expr, where, evidence, status in flagged[name]:
            for includer in sorted(includers[name]) or ["(none)"]:
                rows.append(
                    {
                        "external_target": name,
                        "license": expr,
                        "category": _category(expr),
                        "status": status,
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


def is_suspect_conjunction(expr):
    """True when an AND joins a permissive license and one that is only copyleft.

    AND means every part applies to the file, so the permissive part grants nothing the
    copyleft part does not already require. Either the tag is wrong, or the file is
    under the copyleft license whatever we declared. A part that offers a choice
    ('MIT OR GPL-2.0-only') counts as permissive when one of its choices is.
    """
    cats = [{licenses.classify(i) for i in part} for part in licenses.conjuncts(expr)]
    copyleft = {licenses.STRONG_COPYLEFT, licenses.WEAK_COPYLEFT}
    return any(licenses.PERMISSIVE in c for c in cats) and any(c and c <= copyleft for c in cats)


def conjunction_rows(edges, units):
    """One row per built file whose SPDX-License-Identifier joins licenses with AND.

    A unit's license() declaration still decides its findings; these list the files
    whose own tag says that more than one license applies, suspect ones first.
    """
    found = {}
    for name, unit in units.items():
        for label, entry in unit["files"].items():
            for expr in entry.get("spdx_and", ()):
                found.setdefault(name, []).append((label, expr))
    includers = graph_lib.lowest_internal_includers(edges, found)
    rows = []
    for name, files in found.items():
        declared = sorted({i for d in units[name].get("declared", ()) for i in d["licenses"]})
        for label, expr in sorted(files):
            rows.append(
                {
                    "external_target": name,
                    "file": repo_relative_path(label),
                    "expression": expr,
                    "suspect": is_suspect_conjunction(expr),
                    "declared": LICENSE_SEPARATOR.join(declared) or NOT_DECLARED,
                    "in_repo_target": ", ".join(sorted(includers[name])) or "(none)",
                }
            )
    rows.sort(key=lambda r: (not r["suspect"], r["external_target"], r["file"], r["expression"]))
    return rows


def write_outputs(out_dir, roots, edges, units, generated=None):
    os.makedirs(out_dir, exist_ok=True)
    rows = report_rows(edges, units)
    unscanned = unscanned_rows(edges, units)
    conjunctions = conjunction_rows(edges, units)

    raw = {
        "roots": roots,
        "units": {
            name: {
                "repository": graph_lib.repo_of(name),
                "licenses": {
                    ("inherited: " if inherited else "") + expr: len(f)
                    for (expr, inherited), f in license_groups(unit).items()
                },
                "declared": unit.get("declared", []),
                "files": unit["files"],
            }
            for name, unit in sorted(units.items())
        },
    }
    with open(os.path.join(out_dir, "inventory.json"), "w") as f:
        json.dump(raw, f, indent=1, sort_keys=True)

    fields = ["external_target", "license", "category", "status", "files", "evidence", "in_repo_target"]
    with open(os.path.join(out_dir, "report.csv"), "w", newline="") as f:
        w = csv.DictWriter(f, fieldnames=fields)
        w.writeheader()
        w.writerows(rows)

    fields = ["external_target", "file", "expression", "suspect", "declared", "in_repo_target"]
    with open(os.path.join(out_dir, "spdx_and.csv"), "w", newline="") as f:
        w = csv.DictWriter(f, fieldnames=fields)
        w.writeheader()
        w.writerows(conjunctions)

    with open(os.path.join(out_dir, "report.md"), "w") as f:
        f.write(render_markdown(roots, units, rows, unscanned, conjunctions))

    if generated is None:
        generated = datetime.datetime.now(datetime.timezone.utc).strftime("%Y-%m-%d %H:%M UTC")
    with open(os.path.join(out_dir, "report.html"), "w") as f:
        f.write(report_html.render(roots, units, rows, unscanned, generated, conjunctions))
    return rows


def render_markdown(roots, units, rows, unscanned, conjunctions=()):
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
    out.append(f"| targets with a license() declaration | {sum(1 for u in units.values() if u.get('declared'))} |")
    out.append(f"| targets with unscanned binary files | {len(unscanned)} |")
    out.append(
        f"| files with AND in their SPDX tag (suspect) | {len(conjunctions)} ({sum(r['suspect'] for r in conjunctions)}) |\n"
    )

    mismatches = [r for r in rows if r["status"] in MISMATCH_STATUSES]
    for cat, title in ((licenses.STRONG_COPYLEFT, "Strong copyleft"), (licenses.WEAK_COPYLEFT, "Weak copyleft")):
        cat_rows = [r for r in rows if r["category"] == cat and r["status"] not in MISMATCH_STATUSES]
        out.append(f"## {title}\n")
        if not cat_rows:
            out.append("None found.\n")
            continue
        out.append(
            "| external target | licenses found | status | files | evidence | lowest in-repo target |\n"
            "|---|---|---|---|---|---|"
        )
        for r in cat_rows:
            out.append(
                "| `{}` | {} | {} | {} | {} | `{}` |".format(
                    r["external_target"], r["license"], r["status"], r["files"], r["evidence"], r["in_repo_target"]
                )
            )
        out.append("")

    out.append("## Declarations that disagree with the code\n")
    if not mismatches:
        out.append("None.\n")
    else:
        out.append(
            "A license() declaration names one license, but its text or a built file's own header names another.\n"
        )
        out.append(
            "| external target | licenses found | category | status | files | evidence | lowest in-repo target |\n"
            "|---|---|---|---|---|---|---|"
        )
        for r in mismatches:
            out.append(
                "| `{}` | {} | {} | {} | {} | {} | `{}` |".format(
                    r["external_target"],
                    r["license"],
                    r["category"],
                    r["status"],
                    r["files"],
                    r["evidence"],
                    r["in_repo_target"],
                )
            )
        out.append("")

    out.append("## Files whose SPDX tag joins licenses with AND\n")
    if not conjunctions:
        out.append("None.\n")
    else:
        out.append(
            "AND means every license applies to the file. A license() declaration still decides the "
            "target's findings, so these are listed for review. A permissive license joined with a "
            "copyleft one is suspect.\n"
        )
        out.append(
            "| external target | file | expression | suspect | declared | lowest in-repo target |\n"
            "|---|---|---|---|---|---|"
        )
        for r in conjunctions:
            out.append(
                "| `{}` | `{}` | {} | {} | {} | `{}` |".format(
                    r["external_target"],
                    r["file"],
                    r["expression"],
                    "yes" if r["suspect"] else "",
                    r["declared"],
                    r["in_repo_target"],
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
    print("Running: " + " ".join(cmd), file=sys.stderr)
    with open(out_path, "wb") as out:
        subprocess.run(cmd, cwd=_bazel_cwd(), stdout=out, check=True)


def _bazel_cwd():
    return os.environ.get("BUILD_WORKSPACE_DIRECTORY") or os.getcwd()


def run_declarations_aspect(roots, bazel, bazel_args, out_dir, execroot):
    """Builds the declared.bzl aspects on the roots. Returns the files they wrote."""
    bep = os.path.join(out_dir, "declared_bep.json")
    # Our flags go last so that they win over a --config in bazel_args: the files must be
    # on disk to be read, which --remote_download_minimal (as in --config=rbe) prevents.
    cmd = (
        [bazel, "build"]
        + roots
        + bazel_args
        + declared_lib.ASPECT_FLAGS
        + ["--remote_download_outputs=toplevel", "--build_event_json_file=" + bep]
    )
    print("Running: " + " ".join(cmd), file=sys.stderr)
    subprocess.run(cmd, cwd=_bazel_cwd(), stdout=sys.stderr, check=True)
    found = aspect_outputs(bep, execroot)
    missing = [p for p in found if not os.path.isfile(p)]
    if len(found) < len(roots) or missing:
        sys.exit(
            "error: expected a {} file for each of the {} roots, found {} in {}{}. Without them every "
            "target would be reported as not declared.".format(
                declared_lib.ASPECT_OUTPUT_SUFFIX,
                len(roots),
                len(found) - len(missing),
                bep,
                "; not on disk: " + ", ".join(missing) if missing else "",
            )
        )
    return found


def aspect_outputs(bep_path, execroot):
    """The files write_declarations wrote, from a build event JSON file.

    Paths come from each file's pathPrefix and name, relative to execroot, not from its
    URI, which is a remote (bytestream://) one when the build used a remote cache.
    """
    found = []
    with open(bep_path, encoding="utf-8") as f:
        for line in f:
            event = json.loads(line)
            for entry in event.get("namedSetOfFiles", {}).get("files", ()):
                name = entry.get("name", "")
                if name.endswith(declared_lib.ASPECT_OUTPUT_SUFFIX):
                    found.append(os.path.join(execroot, *entry.get("pathPrefix", ()), name))
    return sorted(set(found))


def repo_mapping(bazel):
    """The main repository's mapping of apparent to canonical repository names."""
    cmd = [bazel, "mod", "dump_repo_mapping", ""]
    out = subprocess.run(cmd, cwd=_bazel_cwd(), stdout=subprocess.PIPE, check=True, text=True).stdout
    return json.loads(out)


def execution_root(bazel, bazel_args):
    cmd = [bazel, "info", "execution_root"] + bazel_args
    return subprocess.run(cmd, cwd=_bazel_cwd(), stdout=subprocess.PIPE, check=True, text=True).stdout.strip()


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
    parser.add_argument(
        "--declarations",
        action="append",
        help="Saved *.declared_licenses.json from the declared.bzl aspects to use instead of running bazel. Repeatable.",
    )
    parser.add_argument("--execroot", help="Execution root the --declarations paths are relative to.")
    parser.add_argument(
        "--repo_mapping", help="Saved `bazel mod dump_repo_mapping ''` output (repo_mapping.json) to use instead."
    )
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
    execroot = args.execroot or execution_root(args.bazel, bazel_args)
    if args.declarations:
        declaration_files = [_user_path(p) for p in args.declarations]
    else:
        os.makedirs(out_dir, exist_ok=True)
        declaration_files = run_declarations_aspect(roots, args.bazel, bazel_args, out_dir, execroot)
    if args.repo_mapping:
        with open(_user_path(args.repo_mapping), encoding="utf-8") as f:
            mapping = json.load(f)
    else:
        mapping = repo_mapping(args.bazel)
        os.makedirs(out_dir, exist_ok=True)
        with open(os.path.join(out_dir, "repo_mapping.json"), "w", encoding="utf-8") as f:
            json.dump(mapping, f, indent=1, sort_keys=True)
    declarations = declared_lib.Declarations.from_aspect_files(declaration_files, execroot, mapping)
    attach_declarations(units, declarations)
    rows = write_outputs(out_dir, roots, edges, units)
    print(f"{len(units)} external targets, {len(rows)} report rows, written to {out_dir}", file=sys.stderr)


if __name__ == "__main__":
    main()
