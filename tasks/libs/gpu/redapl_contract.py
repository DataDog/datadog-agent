"""Generate the REDAPL contract fixtures of pkg/gpu/resources from the dd-source UDM specs.

The fixtures pin, for each GPU resource type the Agent publishes, the property types and the
relationship sources of one dd-source commit. They are generated, never edited: the contract test
in pkg/gpu/resources recomputes content_sha256 and fails on a hand edit.

datadog-agent is public and dd-source is not, so only what the contract test needs is copied:
types, required flags, enums, nested items and properties, and relationships. Documentation and
producer metadata stay in dd-source.

This module holds the pure logic so it can be unit-tested without invoke; tasks/gpu.py reads the
specs and writes the files.
"""

from __future__ import annotations

import hashlib
import json
import re
from typing import Any

import yaml

DD_SOURCE_REPO = "ddoghq/dd-source"
SPEC_DIR = "domains/redapl/shared/udm/specs/resources/generic"
FIXTURE_DIR = "pkg/gpu/resources/testdata"
FIXTURE_SUFFIX = "_contract.json"

# Resource types the Agent publishes, one fixture each. Add a type here in the PR that starts
# publishing it.
RESOURCE_TYPES = ("gpu_device", "gpu_fabric_switch")
GENERATED_BY = "dda inv gpu.sync-redapl-contract"
CONTENT_HASH_KEY = "content_sha256"

# Property types the contract test knows how to check. Anything else fails generation, so a new
# schema type is handled on purpose rather than silently ignored.
SCALAR_TYPES = frozenset({"string", "boolean", "int32", "int64"})
CONTAINER_TYPES = frozenset({"array", "object"})

# Property and relationship keys copied to the fixture, and keys deliberately left behind.
# An unknown key fails generation for the same reason.
_PROPERTY_KEYS = frozenset({"type", "required", "enum", "items", "properties"})
_DROPPED_PROPERTY_KEYS = frozenset({"documentation"})
_RELATIONSHIP_KEYS = ("cardinality", "references", "type", "direction", "source")

_SHA_RE = re.compile(r"^[0-9a-f]{40}$")


class ContractError(Exception):
    """The spec cannot be turned into a contract fixture."""


def spec_path(resource_type: str) -> str:
    return f"{SPEC_DIR}/{resource_type}.yaml"


def fixture_path(resource_type: str) -> str:
    return f"{FIXTURE_DIR}/{resource_type}{FIXTURE_SUFFIX}"


def content_hash(contract: dict[str, Any]) -> str:
    """Return the SHA-256 of the canonical JSON of contract without its content_sha256.

    Canonical means sorted keys, no whitespace and ASCII only. contract_test.go computes the
    same value with encoding/json, which sorts map keys and, with HTML escaping disabled, emits
    ASCII strings exactly as Python does.
    """
    body = {k: v for k, v in contract.items() if k != CONTENT_HASH_KEY}
    canonical = json.dumps(body, sort_keys=True, separators=(",", ":"), ensure_ascii=True)
    return hashlib.sha256(canonical.encode("ascii")).hexdigest()


def _convert_property(prop: Any, where: str) -> dict[str, Any]:
    if not isinstance(prop, dict):
        raise ContractError(f"{where}: expected a mapping, got {type(prop).__name__}")
    unknown = set(prop) - _PROPERTY_KEYS - _DROPPED_PROPERTY_KEYS
    if unknown:
        raise ContractError(f"{where}: unsupported keys {sorted(unknown)}; teach the generator about them")
    kind = prop.get("type")
    if kind not in SCALAR_TYPES | CONTAINER_TYPES:
        raise ContractError(f"{where}: unsupported type {kind!r}; teach the generator and contract_test.go about it")

    out: dict[str, Any] = {"type": kind}
    required = prop.get("required", False)
    if not isinstance(required, bool):
        raise ContractError(f"{where}: required must be a boolean")
    if required:
        out["required"] = True
    if "enum" in prop:
        enum = prop["enum"]
        if kind != "string" or not isinstance(enum, list) or not all(isinstance(v, str) for v in enum):
            raise ContractError(f"{where}: enum must be a list of strings on a string property")
        out["enum"] = list(enum)
    if kind == "array":
        if "items" not in prop:
            raise ContractError(f"{where}: array without items")
        out["items"] = _convert_property(prop["items"], f"{where}[]")
    elif "items" in prop:
        raise ContractError(f"{where}: items on a {kind} property")
    if kind == "object":
        props = prop.get("properties")
        if not isinstance(props, dict) or not props:
            raise ContractError(f"{where}: object without properties")
        out["properties"] = {name: _convert_property(p, f"{where}.{name}") for name, p in props.items()}
    elif "properties" in prop:
        raise ContractError(f"{where}: properties on a {kind} property")
    return out


def _convert_relationship(rel: Any, where: str) -> dict[str, Any]:
    if not isinstance(rel, dict):
        raise ContractError(f"{where}: expected a mapping")
    unknown = set(rel) - set(_RELATIONSHIP_KEYS)
    if unknown:
        raise ContractError(f"{where}: unsupported keys {sorted(unknown)}; teach the generator about them")
    for key in ("references", "type", "source"):
        if not isinstance(rel.get(key), str) or not rel[key]:
            raise ContractError(f"{where}: missing {key}")
    return {key: rel[key] for key in _RELATIONSHIP_KEYS if key in rel}


def build_contract(spec_text: str, ref: str, resource_type: str) -> dict[str, Any]:
    """Build the contract fixture of resource_type from its UDM spec at dd-source commit ref."""
    if not _SHA_RE.match(ref):
        raise ContractError(f"ref must be a full 40-character commit SHA, got {ref!r}")
    try:
        spec = yaml.safe_load(spec_text)
    except yaml.YAMLError as err:
        raise ContractError(f"{resource_type}: invalid YAML: {err}") from err
    if not isinstance(spec, dict):
        raise ContractError(f"{resource_type}: spec is not a mapping")
    if spec.get("name") != resource_type or spec.get("kind") != "resource":
        raise ContractError(f"{resource_type}: spec declares name={spec.get('name')!r} kind={spec.get('kind')!r}")
    properties = spec.get("properties")
    if not isinstance(properties, dict) or not properties:
        raise ContractError(f"{resource_type}: spec has no properties")
    relationships = spec.get("relationships") or []
    if not isinstance(relationships, list):
        raise ContractError(f"{resource_type}: relationships must be a list")

    contract: dict[str, Any] = {
        "generated_by": GENERATED_BY,
        "dd_source_ref": ref,
        "schema_path": spec_path(resource_type),
        "resource_type": resource_type,
        "relationships": [
            _convert_relationship(r, f"{resource_type}.relationships[{i}]") for i, r in enumerate(relationships)
        ],
        "properties": {name: _convert_property(p, f"{resource_type}.{name}") for name, p in properties.items()},
    }
    try:
        json.dumps(contract, ensure_ascii=False).encode("ascii")
    except UnicodeEncodeError as err:
        raise ContractError(f"{resource_type}: non-ASCII content would make content_sha256 ambiguous") from err
    contract[CONTENT_HASH_KEY] = content_hash(contract)
    return contract


# Keys that record where a fixture came from rather than what the schema says.
PROVENANCE_KEYS = frozenset({"dd_source_ref", CONTENT_HASH_KEY})


def same_schema(current_text: str | None, contract: dict[str, Any]) -> bool:
    """Whether the committed fixture pins the same contract, whatever commit it was generated from.

    A later dd-source commit that leaves the spec unchanged, or changes only its documentation,
    produces the same contract under another ref; that is not drift. A fixture that fails its
    integrity check (content_sha256 missing or wrong, for example after editing dd_source_ref) is
    never the same, so regenerating repairs it.
    """
    if current_text is None:
        return False
    try:
        current = json.loads(current_text)
    except json.JSONDecodeError:
        return False
    if not isinstance(current, dict):
        return False
    if current.get(CONTENT_HASH_KEY) != content_hash(current):
        return False

    def strip(doc: dict[str, Any]) -> dict[str, Any]:
        return {k: v for k, v in doc.items() if k not in PROVENANCE_KEYS}

    return strip(current) == strip(contract)


def render(contract: dict[str, Any]) -> str:
    """Render a contract as the committed file: 2-space indent, key order as built, trailing newline."""
    return json.dumps(contract, indent=2, ensure_ascii=True) + "\n"
