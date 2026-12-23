"""Check that an SPDX document covers the third-party code in a build.

Compares the purls in an SPDX document (YAML or JSON, as written by
@supply_chain_tools//sbom:spdx.bzl) with the external repositories that
expected_components.bzl found in the build graph, and reports what is present,
missing and extra for C, Go and Rust.

This is a development tool for the MVP SBOM effort. It is stdlib-only on purpose.
"""

import argparse
import json
import os
import re
import sys
import urllib.parse

# Repositories that have C targets but are toolchains, rule sets or build
# infrastructure rather than code we ship. Listed by prefix of the apparent
# repository name.
NOT_SHIPPED_C_PREFIXES = (
    "apple_support",
    "bazel_",
    "local_config_",
    "llvm",
    "platforms",
    "protobuf",
    "rules_",
    "toolchains_",
)

_ARCH_SUFFIX_RE = re.compile(r"_(arm64|aarch64|amd64|x86_64)$")
_GIT_CRATE_RE = re.compile(r"crates__[A-Za-z0-9-]+\.[A-Za-z]{2,}_")
_PURL_RE = re.compile(r"referenceLocator:\s*(pkg:\S+)")


def apparent_name(repo):
    """Turns a canonical repository name into its apparent name.

    '+http_archive+openssl' -> 'openssl'
    'gazelle++go_deps+org_golang_x_sys' -> 'org_golang_x_sys'
    'rules_rs++crate+crates__serde-1.0.229' -> 'crates__serde-1.0.229'
    'zlib+' -> 'zlib'

    Crate repository names keep everything after 'crates__', because crate
    versions may contain '+' (e.g. 'serde_yaml-0.9.34+deprecated').
    """
    repo = repo.lstrip("@")
    if "crates__" in repo:
        return repo[repo.index("crates__") :]
    return [part for part in repo.split("+") if part][-1]


def read_purls(path):
    with open(path, encoding="utf-8") as f:
        text = f.read()
    if path.endswith(".json"):
        doc = json.loads(text)
        purls = []
        for pkg in doc.get("packages") or []:
            for ref in pkg.get("externalRefs") or []:
                if ref.get("referenceType") == "purl":
                    purls.append(ref["referenceLocator"])
        return purls
    return _PURL_RE.findall(text)


def parse_purl(purl):
    """Returns (type, name, version) with qualifiers and subpath removed."""
    body = purl[len("pkg:") :].split("?", 1)[0].split("#", 1)[0]
    ptype, _, rest = body.partition("/")
    name, _, version = rest.rpartition("@")
    if not name:
        name, version = rest, ""
    return ptype, urllib.parse.unquote(name), urllib.parse.unquote(version)


def go_repo_name(module_path):
    """Gazelle's default repository name for a Go module path."""
    parts = module_path.split("/")
    host = parts[0].split(".")
    host.reverse()
    return re.sub(r"[^a-zA-Z0-9]", "_", "_".join(host + parts[1:])).lower()


def _crate_key(name):
    # rules_rs turns '+' in crate versions into '-' in repository names.
    return name.replace("+", "-")


def _git_crate_key(crate_name):
    return "git:" + crate_name.replace("_", "-").lower()


def _is_git_crate_repo(repo):
    # Git sources are named after their host: 'crates__github.com_DataDog_saluki_bae45899'.
    return _GIT_CRATE_RE.match(apparent_name(repo)) is not None


def sbom_keys(purls, c_aliases):
    keys = {"c": set(), "go": set(), "rust": set(), "rust_names": {}, "other": set()}
    for purl in purls:
        ptype, name, version = parse_purl(purl)
        if ptype == "golang":
            keys["go"].add(go_repo_name(name))
        elif ptype == "cargo":
            key = _crate_key(f"crates__{name}-{version}")
            keys["rust"].add(key)
            keys["rust_names"][_git_crate_key(name)] = key
        elif ptype == "generic":
            keys["c"].add(c_aliases.get(name, name))
        else:
            keys["other"].add(f"{ptype}/{name}")
    return keys


def graph_keys(expected):
    keys = {}
    keys["go"] = {apparent_name(r).lower() for r in expected["go"]}
    keys["rust"] = set()
    for entry in expected["rust"]:
        repo, _, target_name = entry.partition("|")
        if "crates__" not in repo:
            continue
        if _is_git_crate_repo(repo):
            keys["rust"].add(_git_crate_key(target_name))
        else:
            keys["rust"].add(_crate_key(apparent_name(repo)))
    # C code inside a Go or Rust repository (cgo, -sys crates) is covered by
    # that repository's Go or Rust purl.
    other_langs = set(expected["go"]) | {r.partition("|")[0] for r in expected["rust"]}
    keys["c"] = {
        _ARCH_SUFFIX_RE.sub("", apparent_name(r))
        for r in expected["c"]
        if r not in other_langs and not apparent_name(r).startswith(NOT_SHIPPED_C_PREFIXES)
    }
    return keys


def compare(sbom, graph):
    # Crates from git sources are matched by crate name, without a version.
    git_matches = {sbom["rust_names"][k] for k in graph["rust"] if k in sbom["rust_names"]}
    sbom = dict(sbom, rust=sbom["rust"] | {k for k in graph["rust"] if k in sbom["rust_names"]})
    report = {}
    for lang in ("c", "go", "rust"):
        extra = sbom[lang] - graph[lang]
        if lang == "rust":
            extra -= git_matches
        report[lang] = {
            "present": sorted(graph[lang] & sbom[lang]),
            "missing": sorted(graph[lang] - sbom[lang]),
            "extra": sorted(extra),
        }
    report["other"] = sorted(sbom["other"])
    return report


def format_report(name, report):
    lines = [f"# SBOM coverage: {name}", "", "| language | present | missing | extra |", "|---|---|---|---|"]
    for lang in ("c", "go", "rust"):
        r = report[lang]
        lines.append(f"| {lang} | {len(r['present'])} | {len(r['missing'])} | {len(r['extra'])} |")
    for lang in ("c", "go", "rust"):
        for kind in ("missing", "extra"):
            if report[lang][kind]:
                lines += ["", f"## {lang} {kind}", ""]
                lines += [f"- {x}" for x in report[lang][kind]]
    if report["other"]:
        lines += ["", "## other purl types", ""]
        lines += [f"- {x}" for x in report["other"]]
    return "\n".join(lines) + "\n"


def main(argv=None):
    parser = argparse.ArgumentParser(description=__doc__)
    parser.add_argument("--spdx", required=True, help="SPDX document (.yml/.yaml or .json)")
    parser.add_argument("--expected", required=True, help="JSON written by expected_components")
    parser.add_argument("--c_aliases", help="JSON map of purl package name to repository name")
    parser.add_argument("--name", default="sbom", help="name used in the report")
    args = parser.parse_args(argv)

    c_aliases = {}
    if args.c_aliases:
        with open(args.c_aliases, encoding="utf-8") as f:
            c_aliases = json.load(f)
    with open(args.expected, encoding="utf-8") as f:
        expected = json.load(f)

    purls = read_purls(args.spdx)
    if not purls:
        print(f"ERROR: no purls found in {args.spdx}", file=sys.stderr)
        return 2

    report = compare(sbom_keys(purls, c_aliases), graph_keys(expected))
    text = format_report(args.name, report)
    print(text)
    out_dir = os.environ.get("TEST_UNDECLARED_OUTPUTS_DIR")
    if out_dir:
        with open(os.path.join(out_dir, "coverage.md"), "w", encoding="utf-8") as f:
            f.write(text)

    missing = sum(len(report[lang]["missing"]) for lang in ("c", "go", "rust"))
    if missing:
        print(f"FAIL: {missing} components are in the build but not in the SBOM", file=sys.stderr)
        return 1
    return 0


if __name__ == "__main__":
    sys.exit(main())
