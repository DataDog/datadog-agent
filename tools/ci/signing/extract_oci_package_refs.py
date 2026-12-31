#!/usr/bin/env python3
"""Verify an OCI package archive index digest and write immutable signing refs.

Hashes index.json inside the local .oci.tar archive, asserts it matches the
digest printed by `datadog-package push`, and writes deduplicated
`<repo>@sha256:...` lines (index first, then every platform child manifest)
for the dedicated docker_x64 signing job.

Stdlib-only and Python 3.6+ compatible (gitlab_agent_deploy runs Ubuntu 18.04).
"""

import argparse
import hashlib
import json
import os
import re
import sys
import tarfile

DIGEST_RE = re.compile(r"^sha256:[0-9a-f]{64}$")
INDEX_MEDIA_TYPES = frozenset(
    {
        "application/vnd.oci.image.index.v1+json",
        "application/vnd.docker.distribution.manifest.list.v2+json",
    }
)


def parse_args(argv=None):
    parser = argparse.ArgumentParser(
        description=(
            "Verify an OCI package archive index digest against the pushed digest "
            "and write immutable repo@sha256:... refs to an output file."
        )
    )
    parser.add_argument("--repo", required=True, help="OCI repository path without a digest")
    parser.add_argument("--oci-tar", required=True, help="Path to local .oci.tar archive")
    parser.add_argument(
        "--expected-index-digest",
        required=True,
        help="Expected sha256:<64 hex> index digest printed by datadog-package push",
    )
    parser.add_argument("--output", required=True, help="Destination file for immutable refs")
    return parser.parse_args(argv)


def extract_refs(repo, oci_tar, expected_index_digest, output_file):
    if not repo or "@" in repo:
        sys.exit(f"ERROR: repo must be a repository path without a digest: '{repo}'")

    if not os.path.isfile(oci_tar):
        sys.exit(f"ERROR: OCI archive not found: '{oci_tar}'")

    if not DIGEST_RE.match(expected_index_digest):
        sys.exit(f"ERROR: expected index digest must be sha256:<64 hex>, got: '{expected_index_digest}'")

    with tarfile.open(oci_tar, "r:*") as tf:
        member = next(
            (m for m in tf.getmembers() if m.isfile() and os.path.normpath(m.name) == "index.json"),
            None,
        )
        if member is None:
            sys.exit(f"ERROR: index.json not found in {oci_tar}")
        extracted = tf.extractfile(member)
        if extracted is None:
            sys.exit(f"ERROR: index.json not readable in {oci_tar}")
        raw = extracted.read()

    actual_digest = "sha256:" + hashlib.sha256(raw).hexdigest()
    if actual_digest != expected_index_digest:
        sys.exit(f"ERROR: local index.json digest ({actual_digest}) != pushed digest ({expected_index_digest})")

    doc = json.loads(raw.decode("utf-8"))
    manifests = doc.get("manifests") if isinstance(doc, dict) else None
    if not isinstance(manifests, list) or not manifests:
        sys.exit(f"ERROR: index.json in {oci_tar} has no child manifests")

    seen = {actual_digest}
    refs = [f"{repo}@{actual_digest}"]
    for entry in manifests:
        if not isinstance(entry, dict):
            sys.exit(f"ERROR: invalid manifest entry in {oci_tar}: {entry!r}")
        media_type = entry.get("mediaType", "")
        if media_type in INDEX_MEDIA_TYPES:
            sys.exit(f"ERROR: nested index manifest not supported: {media_type}")
        digest = entry.get("digest", "")
        if not isinstance(digest, str) or not DIGEST_RE.match(digest):
            sys.exit(f"ERROR: invalid child manifest digest in {oci_tar}: {digest!r}")
        if digest not in seen:
            seen.add(digest)
            refs.append(f"{repo}@{digest}")

    parent = os.path.dirname(output_file)
    if parent:
        os.makedirs(parent, exist_ok=True)

    with open(output_file, "w", encoding="utf-8") as f:
        for ref in refs:
            f.write(ref + "\n")


def main(argv=None):
    args = parse_args(argv)
    extract_refs(args.repo, args.oci_tar, args.expected_index_digest, args.output)


if __name__ == "__main__":
    main()
