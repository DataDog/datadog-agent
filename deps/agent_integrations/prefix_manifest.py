#!/usr/bin/env python3
import argparse
from pathlib import Path

HEADER = "# DO NOT REMOVE/MODIFY - used by package removal tasks"


def parse_args() -> argparse.Namespace:
    parser = argparse.ArgumentParser()
    parser.add_argument("--manifest", required=True, type=Path)
    parser.add_argument("--prefix", required=True)
    parser.add_argument("--output", required=True, type=Path)
    return parser.parse_args()


def main():
    args = parse_args()
    paths = [f"{args.prefix}/{line}" for line in args.manifest.read_text().splitlines()]
    args.output.write_text("\n".join([HEADER, *paths]) + "\n")


if __name__ == "__main__":
    main()
