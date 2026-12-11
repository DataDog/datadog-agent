"""Compose the project LICENSE file shipped in Bazel agent packages."""

import argparse
import csv


def third_party_stanzas(csv_file):
    """Renders the third-party stanza section from a CSV file.

    One stanza per unique Origin (last row wins), sorted by origin.
    """
    licenses = {}
    for row in csv.DictReader(csv_file):
        licenses[row["Origin"]] = row["License"]
    if not licenses:
        return ""
    return (
        "\n\n".join(
            f'This product bundles the third-party transitive dependency {origin},\n'
            f'which is available under a "{licenses[origin]}" License.'
            for origin in sorted(licenses)
        )
        + "\n"
    )


def compose(name, version, license, license_text, stanzas=""):
    """Return the project license header, license text and stanzas."""
    out = f'{name} {version} license: "{license}"\n\n{license_text}'
    if stanzas:
        out += "\n" + stanzas
    return out


def main(argv=None):
    parser = argparse.ArgumentParser(description=__doc__.splitlines()[0])
    parser.add_argument("--name", required=True, help="the product name, e.g. agent")
    parser.add_argument("--version", required=True, help="the agent version string")
    parser.add_argument("--license", required=True, help="the project license ID, e.g. Apache-2.0")
    parser.add_argument("--license-text", required=True, help="the project license text file")
    parser.add_argument("--csv", help="the LICENSE-3rdparty.csv crediting third-party dependencies")
    parser.add_argument("--out", required=True, help="the output project LICENSE file")
    args = parser.parse_args(argv)

    with open(args.license_text, newline="", encoding="utf-8") as f:
        license_text = f.read()
    stanzas = ""
    if args.csv:
        with open(args.csv, newline="", encoding="utf-8") as f:
            stanzas = third_party_stanzas(f)

    with open(args.out, "w", newline="", encoding="utf-8") as f:
        f.write(
            compose(
                name=args.name,
                version=args.version,
                license=args.license,
                license_text=license_text,
                stanzas=stanzas,
            )
        )


if __name__ == "__main__":
    main()
