"""Convert LICENSE-3rdparty.csv into the manifest used by the third_party_licenses repository rule.

The repository rule needs the unique license names of the CSV to download the
matching standard license texts, but repository rules can only read source
files and Starlark has no off-the-shelf CSV parser. This tool does the parsing
with Python's csv module and writes the sorted unique license names, one per line.
"""

import argparse
import csv

# License column values that are not actual licenses and have no license text to ship.
_NO_LICENSE_TEXT_IDS = frozenset({"Public Domain"})


def unique_licenses(csv_path):
    """Returns the sorted unique values of the License column of a CSV file,
    excluding entries that have no license text to ship.

    Args:
        csv_path: path to a CSV file with Component,Origin,License,Copyright
            columns and a header row.

    Returns:
        A sorted list of the unique license names.
    """
    with open(csv_path, newline="", encoding="utf-8") as f:
        return sorted({row["License"] for row in csv.DictReader(f)} - _NO_LICENSE_TEXT_IDS)


def main():
    parser = argparse.ArgumentParser(description=__doc__.splitlines()[0])
    parser.add_argument("--csv", required=True, help="the input CSV file, e.g. LICENSE-3rdparty.csv")
    parser.add_argument("--out", required=True, help="the output manifest file, one license name per line")
    args = parser.parse_args()

    with open(args.out, "w", encoding="utf-8") as f:
        f.writelines(f"{name}\n" for name in unique_licenses(args.csv))


if __name__ == "__main__":
    main()
