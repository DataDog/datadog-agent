"""Compose the project LICENSE file shipped in Bazel agent packages."""

import argparse


def compose(name, version, license, license_text):
    """Return the project license header followed by the verbatim license text."""
    return f'{name} {version} license: "{license}"\n\n{license_text}'


def main():
    parser = argparse.ArgumentParser(description=__doc__.splitlines()[0])
    parser.add_argument("--name", required=True, help="the product name, e.g. agent")
    parser.add_argument("--version", required=True, help="the agent version string")
    parser.add_argument("--license", required=True, help="the project license ID, e.g. Apache-2.0")
    parser.add_argument("--license-text", required=True, help="the project license text file")
    parser.add_argument("--out", required=True, help="the output project LICENSE file")
    args = parser.parse_args()

    with open(args.license_text, newline="", encoding="utf-8") as f:
        license_text = f.read()
    with open(args.out, "w", newline="", encoding="utf-8") as f:
        f.write(compose(args.name, args.version, args.license, license_text))


if __name__ == "__main__":
    main()
