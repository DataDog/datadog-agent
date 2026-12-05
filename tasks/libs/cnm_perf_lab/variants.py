"""The agent images a run measures: released images only, each pinned to a digest when the run starts."""

from __future__ import annotations

import os
import re
import shlex
from dataclasses import dataclass
from pathlib import Path

from invoke import Context, Exit

from tasks.libs.common.utils import retry_function
from tasks.libs.releasing.json import load_release_json

# A fixed older release, so a regression that already shipped stays visible against it
ANCHOR_VERSION = "7.82.1"
NIGHTLY_MAIN = "datadog/agent-dev:nightly-main-py3"
SLOTS = ("A", "B", "C")
PINNED = re.compile(r"@sha256:[0-9a-f]{64}$")


@dataclass(frozen=True)
class Variant:
    role: str  # ga, anchor, main, or custom
    given: str  # the ref as configured
    pinned: str  # repo@sha256:...

    @property
    def label(self) -> str:
        return f"{self.role}:{self.given}"

    def tags(self) -> list[str]:
        """Metric tags; the full repo@sha256:... doesn't survive as a tag value."""
        repo, _, digest = self.pinned.partition("@")
        return [
            f"variant_role:{self.role}",
            f"variant_image:{repo}",
            f"variant_digest:{digest.removeprefix('sha256:')[:12]}",
        ]


def release_defaults() -> dict[str, tuple[str, str]]:
    """Slot -> (role, ref): latest 7.x GA from release.json, the anchor release, and main's nightly."""
    ga = load_release_json()["last_stable"]["7"]
    return {
        "A": ("ga", f"datadog/agent:{ga}"),
        "B": ("anchor", f"datadog/agent:{ANCHOR_VERSION}"),
        "C": ("main", NIGHTLY_MAIN),
    }


def is_pinned(ref: str) -> bool:
    return PINNED.search(ref) is not None


def _repository(ref: str) -> str:
    """The ref without its tag; a registry port isn't a tag."""
    name, sep, tag = ref.rpartition(":")
    return name if sep and "/" not in tag else ref


@retry_function("crane digest {1}", max_retries=3, retry_delay=5)
def crane_digest(ctx: Context, ref: str) -> str:
    digest = ctx.run(f"crane digest {shlex.quote(ref)}", hide=True).stdout.strip()
    if not digest.startswith("sha256:"):
        raise ValueError(f"crane digest {ref} returned {digest!r}")
    return digest


def pin(ctx: Context, ref: str) -> str:
    """Resolve a tag to repo@digest, so a run measures exactly one image."""
    if is_pinned(ref):
        return ref
    return f"{_repository(ref)}@{crane_digest(ctx, ref)}"


def _read_refs(path: str) -> tuple[dict[str, str], str | None]:
    """Parse "<slot> <image ref>" lines (slot A, B, C or loadgen); # starts a comment."""
    slots, loadgen = {}, None
    for line in Path(path).read_text().splitlines():
        key, _, ref = line.split("#", 1)[0].strip().partition(" ")
        ref = ref.strip()
        if not key:
            continue
        if key == "loadgen" and ref:
            loadgen = ref
        elif key in SLOTS and ref:
            slots[key] = ref
        else:
            raise Exit(f"bad line in {path}: {line!r}", code=2)
    return slots, loadgen


def resolve(ctx: Context, refs: str | None = None) -> tuple[dict[str, Variant], str | None]:
    """Slot -> Variant, and the load generator image if one is given (else the submitter picks the latest).

    CNM_PERF_LAB_REF_<slot> overrides a release slot, and a --refs file overrides both.
    """
    configured = release_defaults()
    for slot in SLOTS:
        if os.environ.get(f"CNM_PERF_LAB_REF_{slot}"):
            configured[slot] = ("custom", os.environ[f"CNM_PERF_LAB_REF_{slot}"])
    loadgen = os.environ.get("CNM_PERF_LAB_LOADGEN_IMAGE") or None
    if refs:
        slots, refs_loadgen = _read_refs(refs)
        configured.update({slot: ("custom", ref) for slot, ref in slots.items()})
        loadgen = refs_loadgen or loadgen

    variants = {slot: Variant(role, ref, pin(ctx, ref)) for slot, (role, ref) in sorted(configured.items())}
    unpinned = [v.pinned for v in variants.values() if not is_pinned(v.pinned)]
    if loadgen is not None and not is_pinned(loadgen):
        unpinned.append(loadgen)
    if unpinned:
        raise Exit(f"images must be pinned by digest (repo@sha256:...): {', '.join(unpinned)}", code=2)
    return variants, loadgen
