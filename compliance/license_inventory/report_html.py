"""Render the inventory report as one self-contained HTML page.

The page is written without <!doctype>, <html>, <head> or <body> so it can be
published as-is as a claude.ai Artifact, which adds that skeleton. Browsers
render it the same way when the file is opened directly.
"""

import collections
import html

from compliance.license_inventory import licenses
from compliance.license_inventory.declared import MISMATCH_STATUSES

_CATEGORY_TITLES = (
    (licenses.STRONG_COPYLEFT, "Strong copyleft", "strong"),
    (licenses.WEAK_COPYLEFT, "Weak copyleft", "weak"),
)

_STYLE = """
/* Layout: one reading column; summary figures, then one table per category, scrolling sideways on phones. */
:root {
  --bg: #f6f7f9;
  --surface: #ffffff;
  --ink: #1b2430;
  --muted: #5b6676;
  --line: #d9dee6;
  --accent: #2c5d8a;
  --strong: #a8322d;
  --strong-bg: #f8e4e2;
  --weak: #8a5a00;
  --weak-bg: #f8edd5;
  --font-body: "IBM Plex Sans", "Segoe UI", system-ui, sans-serif;
  --font-mono: "IBM Plex Mono", ui-monospace, "SFMono-Regular", Menlo, monospace;
}
@media (prefers-color-scheme: dark) {
  :root:not([data-theme="light"]) {
    --bg: #12161c; --surface: #1a2028; --ink: #e4e8ee; --muted: #9aa5b4; --line: #2c3440;
    --accent: #7fb0dd; --strong: #f08a83; --strong-bg: #3a1f1e; --weak: #e5b75c; --weak-bg: #352a12;
    color-scheme: dark;
  }
}
:root[data-theme="dark"] {
  --bg: #12161c; --surface: #1a2028; --ink: #e4e8ee; --muted: #9aa5b4; --line: #2c3440;
  --accent: #7fb0dd; --strong: #f08a83; --strong-bg: #3a1f1e; --weak: #e5b75c; --weak-bg: #352a12;
  color-scheme: dark;
}
body { background: var(--bg); color: var(--ink); font-family: var(--font-body); font-size: 15px; line-height: 1.5; }
.page {
  max-width: 1200px; margin: 0 auto; display: grid; gap: 28px;
  padding-block: 32px 48px;
  padding-left: max(16px, env(safe-area-inset-left, 0px));
  padding-right: max(16px, env(safe-area-inset-right, 0px));
}
header { display: grid; gap: 8px; }
h1 { font-size: 1.75rem; font-weight: 600; margin: 0; text-wrap: balance; }
h2 { font-size: 1.2rem; font-weight: 600; margin: 0; display: flex; gap: 10px; align-items: baseline; flex-wrap: wrap; }
.lede { color: var(--muted); max-width: 68ch; margin: 0; }
.roots { font-family: var(--font-mono); font-size: 0.85rem; color: var(--muted); margin: 0; overflow-wrap: anywhere; }
code, .mono { font-family: var(--font-mono); font-size: 0.84rem; }
.stats { display: grid; grid-template-columns: repeat(auto-fit, minmax(150px, 1fr)); gap: 12px; margin: 0; }
.stat { background: var(--surface); border: 1px solid var(--line); border-radius: 6px; padding: 12px 14px; display: grid; gap: 2px; }
.stat dt { color: var(--muted); font-size: 0.78rem; text-transform: uppercase; letter-spacing: 0.04em; }
.stat dd { margin: 0; font-size: 1.5rem; font-weight: 600; font-variant-numeric: tabular-nums; }
.stat.strong dd { color: var(--strong); }
.stat.weak dd { color: var(--weak); }
.filter { display: flex; gap: 10px; align-items: center; flex-wrap: wrap; }
.filter label { color: var(--muted); font-size: 0.9rem; }
.filter input {
  flex: 1 1 260px; min-width: 0; font: inherit; color: var(--ink); background: var(--surface);
  border: 1px solid var(--line); border-radius: 6px; padding: 8px 10px;
}
.filter input:focus-visible { outline: 2px solid var(--accent); outline-offset: 1px; }
.count { color: var(--muted); font-size: 0.9rem; font-weight: 400; font-variant-numeric: tabular-nums; }
section { display: grid; gap: 12px; min-width: 0; }
.table-wrap { overflow-x: auto; background: var(--surface); border: 1px solid var(--line); border-radius: 6px; }
table { border-collapse: collapse; width: 100%; min-width: 820px; }
th, td { text-align: left; vertical-align: top; padding: 9px 12px; border-bottom: 1px solid var(--line); }
th { font-size: 0.78rem; text-transform: uppercase; letter-spacing: 0.04em; color: var(--muted); font-weight: 600; background: var(--surface); position: sticky; top: 0; }
tr:last-child td { border-bottom: 0; }
td.target { overflow-wrap: anywhere; max-width: 340px; }
.pill { display: inline-block; border-radius: 999px; padding: 1px 8px; font-size: 0.8rem; font-family: var(--font-mono); margin: 0 4px 4px 0; }
.pill.strong { color: var(--strong); background: var(--strong-bg); }
.pill.weak { color: var(--weak); background: var(--weak-bg); }
.pill.other { color: var(--muted); border: 1px solid var(--line); }
.evidence { color: var(--muted); font-size: 0.88rem; }
details summary { cursor: pointer; color: var(--accent); }
details summary:focus-visible { outline: 2px solid var(--accent); outline-offset: 2px; }
details ul { margin: 6px 0 0; padding-left: 18px; }
.files { overflow-wrap: anywhere; max-width: 300px; }
.empty { color: var(--muted); margin: 0; }
footer { color: var(--muted); font-size: 0.85rem; max-width: 68ch; }
"""

_SCRIPT = """
(function () {
  var input = document.getElementById("filter");
  var rows = Array.prototype.slice.call(document.querySelectorAll("tbody tr"));
  function apply() {
    var q = input.value.trim().toLowerCase();
    var shown = {};
    rows.forEach(function (row) {
      var hit = !q || row.textContent.toLowerCase().indexOf(q) !== -1;
      row.hidden = !hit;
      var table = row.closest("table").id;
      shown[table] = (shown[table] || 0) + (hit ? 1 : 0);
    });
    document.querySelectorAll("[data-count-for]").forEach(function (el) {
      var id = el.getAttribute("data-count-for");
      el.textContent = (shown[id] || 0) + " of " + el.getAttribute("data-total") + " rows";
    });
  }
  input.addEventListener("input", apply);
})();
"""


def _e(text):
    return html.escape(str(text), quote=True)


def _license_pills(expr):
    out = []
    for part in expr.split(", "):
        cat = licenses.classify(part)
        cls = {licenses.STRONG_COPYLEFT: "strong", licenses.WEAK_COPYLEFT: "weak"}.get(cat, "other")
        out.append(f'<span class="pill {cls}">{_e(part)}</span>')
    return "".join(out)


def _list_or_details(items, noun):
    items = sorted(items)
    if len(items) == 1:
        return f'<code>{_e(items[0])}</code>'
    lis = "".join(f"<li><code>{_e(i)}</code></li>" for i in items)
    return f"<details><summary>{len(items)} {noun}</summary><ul>{lis}</ul></details>"


def _group_rows(rows):
    """Merges rows that differ only in their in-repo target."""
    groups = collections.OrderedDict()
    for r in rows:
        key = (r["external_target"], r["license"], r["status"], r["files"], r["evidence"])
        groups.setdefault(key, []).append(r["in_repo_target"])
    return groups


def render(roots, units, rows, unscanned, generated, conjunctions=()):
    """Returns the page. generated: a short date/time string shown on the page."""
    targets_by_cat = collections.defaultdict(set)
    for r in rows:
        targets_by_cat[r["category"]].add(r["external_target"])
    files_scanned = sum(len(u["files"]) for u in units.values())

    out = []
    out.append("<title>Copyleft Inventory</title>")
    out.append('<meta name="claude:viewport-fit-sides" content="cover">')
    out.append('<link rel="preconnect" href="https://fonts.googleapis.com">')
    out.append(
        '<link rel="stylesheet" href="https://fonts.googleapis.com/css2?'
        'family=IBM+Plex+Mono:wght@400;500&family=IBM+Plex+Sans:wght@400;600&display=swap">'
    )
    out.append(f"<style>{_STYLE}</style>")
    out.append('<div class="page">')
    out.append("<header>")
    out.append("<h1>Copyleft licenses in external dependencies</h1>")
    out.append(
        '<p class="lede">What the source files of the external code these targets build into say about '
        "their own licenses. A file with no license statement inherits the nearest LICENSE or COPYING file "
        "of its repository. Where we declared the license of a dependency with license(), that declaration "
        "is taken as reviewed: only copyleft declarations and code that disagrees with them are listed. "
        "Code used only as a build tool is left out. This is an inventory, not a legal opinion.</p>"
    )
    out.append('<p class="roots">{} · generated {}</p>'.format(" ".join(_e(r) for r in roots), _e(generated)))
    out.append("</header>")

    out.append('<dl class="stats">')
    for label, value, cls in (
        ("External targets", len(units), ""),
        ("Files scanned", files_scanned, ""),
        ("Strong copyleft targets", len(targets_by_cat[licenses.STRONG_COPYLEFT]), "strong"),
        ("Weak copyleft targets", len(targets_by_cat[licenses.WEAK_COPYLEFT]), "weak"),
        ("Targets with a license() declaration", sum(1 for u in units.values() if u.get("declared")), ""),
        ("Unscanned binary targets", len(unscanned), ""),
        ("Files with AND in their SPDX tag", len(conjunctions), ""),
    ):
        out.append('<div class="stat {}"><dt>{}</dt><dd>{}</dd></div>'.format(cls, _e(label), f"{value:,}"))
    out.append("</dl>")

    out.append(
        '<div class="filter"><label for="filter">Filter</label>'
        '<input id="filter" type="search" placeholder="Target, license, file or in-repo target" autocomplete="off"></div>'
    )

    mismatches = [r for r in rows if r["status"] in MISMATCH_STATUSES]
    sections = [
        (title, slug, [r for r in rows if r["category"] == cat and r["status"] not in MISMATCH_STATUSES], "")
        for cat, title, slug in _CATEGORY_TITLES
    ]
    sections.append(
        (
            "Declarations that disagree with the code",
            "mismatch",
            mismatches,
            "A license() declaration names one license, but its text or a built file's own header names another.",
        )
    )
    for title, slug, section_rows, lede in sections:
        groups = _group_rows(section_rows)
        out.append("<section>")
        out.append(
            f'<h2>{_e(title)} <span class="count" data-count-for="t-{slug}" data-total="{len(groups)}">'
            f"{len(groups)} rows</span></h2>"
        )
        if not groups:
            out.append('<p class="empty">None found.</p></section>')
            continue
        if lede:
            out.append(f'<p class="lede">{_e(lede)}</p>')
        out.append(f'<div class="table-wrap"><table id="t-{slug}"><thead><tr>')
        out.append(
            "<th>External target</th><th>Licenses found</th><th>Status</th><th>Files</th><th>Evidence</th>"
            "<th>Lowest in-repo targets</th>"
        )
        out.append("</tr></thead><tbody>")
        for (target, expr, status, files, evidence), includers in groups.items():
            out.append(
                '<tr><td class="target mono">{}</td><td>{}</td><td class="evidence">{}</td>'
                '<td class="files mono">{}</td><td class="evidence">{}</td><td>{}</td></tr>'.format(
                    _e(target),
                    _license_pills(expr),
                    _e(status),
                    _e(files),
                    _e(evidence),
                    _list_or_details(includers, "targets"),
                )
            )
        out.append("</tbody></table></div></section>")

    suspect = sum(r["suspect"] for r in conjunctions)
    out.append("<section>")
    out.append(
        '<h2>Files whose SPDX tag joins licenses with AND <span class="count" data-count-for="t-and" '
        f'data-total="{len(conjunctions)}">{len(conjunctions)} rows</span></h2>'
    )
    if not conjunctions:
        out.append('<p class="empty">None.</p>')
    else:
        out.append(
            '<p class="lede">AND means every license applies to the file. A license() declaration still '
            "decides the target's findings, so these files are listed for review. A permissive license "
            "joined with a copyleft one is suspect: either the tag is wrong, or the copyleft license "
            f"applies whatever we declared. {suspect} of these are suspect and listed first.</p>"
        )
        out.append('<div class="table-wrap"><table id="t-and"><thead><tr>')
        out.append(
            "<th>External target</th><th>File</th><th>Expression</th><th>Suspect</th><th>Declared</th>"
            "<th>Lowest in-repo targets</th></tr></thead><tbody>"
        )
        for r in conjunctions:
            out.append(
                '<tr><td class="target mono">{}</td><td class="files mono">{}</td><td>{}</td><td>{}</td>'
                "<td>{}</td><td>{}</td></tr>".format(
                    _e(r["external_target"]),
                    _e(r["file"]),
                    _license_pills(", ".join(licenses.expression_ids(r["expression"])))
                    + f'<div class="mono">{_e(r["expression"])}</div>',
                    "yes" if r["suspect"] else "",
                    _e(r["declared"]),
                    _list_or_details(r["in_repo_target"].split(", "), "targets"),
                )
            )
        out.append("</tbody></table></div>")
    out.append("</section>")

    out.append("<section>")
    out.append(
        '<h2>Binary inputs not scanned <span class="count" data-count-for="t-binary" '
        f'data-total="{len(unscanned)}">{len(unscanned)} rows</span></h2>'
    )
    if not unscanned:
        out.append('<p class="empty">None.</p>')
    else:
        out.append('<p class="lede">Prebuilt or archived inputs. Their licenses have to come from elsewhere.</p>')
        out.append('<div class="table-wrap"><table id="t-binary"><thead><tr>')
        out.append("<th>External target</th><th>Files</th><th>Lowest in-repo target</th></tr></thead><tbody>")
        for r in unscanned:
            out.append(
                f'<tr><td class="target mono">{_e(r["external_target"])}</td><td>{r["files"]}</td>'
                f'<td><code>{_e(r["in_repo_target"])}</code></td></tr>'
            )
        out.append("</tbody></table></div>")
    out.append("</section>")

    out.append(
        "<footer>Produced by <code>//compliance/license_inventory</code> in the datadog-agent repository. "
        "Licenses are SPDX identifiers. Evidence says whether the file declares the license itself or "
        "inherits it from a license file in its repository.</footer>"
    )
    out.append("</div>")
    out.append(f"<script>{_SCRIPT}</script>")
    return "\n".join(out) + "\n"
