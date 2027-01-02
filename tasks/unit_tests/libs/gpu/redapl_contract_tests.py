import json
import unittest
from unittest.mock import MagicMock, patch

from invoke.context import Context
from invoke.exceptions import Exit

from tasks.libs.gpu.redapl_contract import (
    ContractError,
    build_contract,
    content_hash,
    render,
    same_schema,
)

REF = "0123456789abcdef0123456789abcdef01234567"

SPEC = """\
name: gpu_widget
kind: resource
metadata:
  public: true
  producer:
    team_name: some-team
    slack_channel: some-channel
  description: >
    Not copied.
bases:
  - type: resource
    mapping:
      _display_name:
        source: .name
  - type: generic_resource
relationships:
  - cardinality: single
    references: host_v2
    type: contains
    direction: inbound
    source: .hostname
  - cardinality: many
    references: gpu_widget
    type: connects
    source: "[.peers[]?.id] | unique"
properties:
  hostname:
    type: string
    required: true
    documentation: Not copied either.
  kind:
    type: string
    enum: [a, b]
  ports:
    type: array
    items:
      type: object
      properties:
        number:
          type: int32
          required: true
        up:
          type: boolean
  sizes:
    type: array
    items:
      type: int64
"""


class TestBuildContract(unittest.TestCase):
    def test_copies_types_and_relationships_only(self):
        contract = build_contract(SPEC, REF, "gpu_widget")
        self.assertEqual(contract["dd_source_ref"], REF)
        self.assertEqual(contract["resource_type"], "gpu_widget")
        self.assertEqual(contract["schema_path"], "domains/redapl/shared/udm/specs/resources/generic/gpu_widget.yaml")
        self.assertEqual(
            contract["properties"],
            {
                "hostname": {"type": "string", "required": True},
                "kind": {"type": "string", "enum": ["a", "b"]},
                "ports": {
                    "type": "array",
                    "items": {
                        "type": "object",
                        "properties": {
                            "number": {"type": "int32", "required": True},
                            "up": {"type": "boolean"},
                        },
                    },
                },
                "sizes": {"type": "array", "items": {"type": "int64"}},
            },
        )
        self.assertEqual(
            contract["relationships"],
            [
                {
                    "cardinality": "single",
                    "references": "host_v2",
                    "type": "contains",
                    "direction": "inbound",
                    "source": ".hostname",
                },
                {
                    "cardinality": "many",
                    "references": "gpu_widget",
                    "type": "connects",
                    "source": "[.peers[]?.id] | unique",
                },
            ],
        )
        rendered = render(contract)
        for leaked in ("Not copied", "some-team", "some-channel", "_display_name"):
            self.assertNotIn(leaked, rendered)

    def test_hash_and_rendering_are_deterministic(self):
        first = render(build_contract(SPEC, REF, "gpu_widget"))
        second = render(build_contract(SPEC, REF, "gpu_widget"))
        self.assertEqual(first, second)
        self.assertTrue(first.endswith("}\n"))
        loaded = json.loads(first)
        self.assertEqual(loaded["content_sha256"], content_hash(loaded))

    def test_hash_changes_with_content(self):
        contract = build_contract(SPEC, REF, "gpu_widget")
        edited = json.loads(render(contract))
        edited["properties"]["hostname"]["type"] = "int64"
        self.assertNotEqual(content_hash(edited), contract["content_sha256"])
        self.assertNotEqual(build_contract(SPEC, "f" * 40, "gpu_widget")["content_sha256"], contract["content_sha256"])

    def test_rejects(self):
        cases = {
            "branch instead of sha": (SPEC, "main", "gpu_widget"),
            "short sha": (SPEC, REF[:12], "gpu_widget"),
            "name mismatch": (SPEC, REF, "gpu_other"),
            "invalid yaml": ("name: [", REF, "gpu_widget"),
            "no properties": ("name: gpu_widget\nkind: resource\n", REF, "gpu_widget"),
            "unknown type": (SPEC.replace("type: int64", "type: float64"), REF, "gpu_widget"),
            "unknown property key": (
                SPEC.replace("    enum: [a, b]", "    enum: [a, b]\n    format: x"),
                REF,
                "gpu_widget",
            ),
            "array without items": (SPEC.replace("    items:\n      type: int64\n", ""), REF, "gpu_widget"),
            "object without properties": (
                SPEC.replace("  kind:\n    type: string\n    enum: [a, b]", "  kind:\n    type: object"),
                REF,
                "gpu_widget",
            ),
            "enum on a non-string": (
                SPEC.replace("type: int32", "type: int32\n          enum: [a]"),
                REF,
                "gpu_widget",
            ),
            "unknown relationship key": (
                SPEC.replace("    direction: inbound", "    direction: inbound\n    hidden: true"),
                REF,
                "gpu_widget",
            ),
            "relationship without source": (SPEC.replace("    source: .hostname\n", ""), REF, "gpu_widget"),
            "non-ascii": (SPEC.replace("enum: [a, b]", "enum: [a, \u00e9]"), REF, "gpu_widget"),
        }
        for name, (spec, ref, resource_type) in cases.items():
            with self.subTest(name), self.assertRaises(ContractError):
                build_contract(spec, ref, resource_type)


class TestSameSchema(unittest.TestCase):
    def test_ignores_provenance_only(self):
        pinned = render(build_contract(SPEC, "a" * 40, "gpu_widget"))
        self.assertTrue(same_schema(pinned, build_contract(SPEC, REF, "gpu_widget")))
        self.assertFalse(
            same_schema(pinned, build_contract(SPEC.replace("enum: [a, b]", "enum: [a]"), REF, "gpu_widget"))
        )
        for current in (None, "{", "[]"):
            with self.subTest(current=current):
                self.assertFalse(same_schema(current, build_contract(SPEC, REF, "gpu_widget")))

    def test_a_fixture_failing_its_integrity_check_is_never_the_same(self):
        pinned = json.loads(render(build_contract(SPEC, "a" * 40, "gpu_widget")))
        hash_removed = {k: v for k, v in pinned.items() if k != "content_sha256"}
        ref_edited = {**pinned, "dd_source_ref": "0" * 40}
        for name, current in (("hash removed", hash_removed), ("ref edited", ref_edited)):
            with self.subTest(name):
                self.assertFalse(same_schema(json.dumps(current), build_contract(SPEC, REF, "gpu_widget")))


class TestSyncRedaplContractTask(unittest.TestCase):
    def _ctx(self, spec: str = SPEC):
        ctx = MagicMock(spec=Context)

        def run(cmd, **_):
            if "/commits/" in cmd:
                return MagicMock(ok=True, stdout=REF + "\n")
            return MagicMock(ok=True, stdout=spec)

        ctx.run.side_effect = run
        return ctx

    def _sync(self, ctx, current: str | None, **kwargs):
        """Run the task on the gpu_widget fixture holding current; return what it wrote, or None."""
        from tasks.gpu import sync_redapl_contract

        with patch("tasks.gpu.RESOURCE_TYPES", ("gpu_widget",)), patch("tasks.gpu.Path") as path_cls:
            target = path_cls.return_value
            target.exists.return_value = current is not None
            target.read_text.return_value = current
            sync_redapl_contract(ctx, **kwargs)
            return target.write_text.call_args.args[0] if target.write_text.called else None

    def test_defaults_to_main_and_writes_the_resolved_sha(self):
        ctx = self._ctx()
        written = self._sync(ctx, None)
        self.assertIn("repos/ddoghq/dd-source/commits/main", ctx.run.call_args_list[0].args[0])
        self.assertEqual(json.loads(written)["dd_source_ref"], REF)

    def test_keeps_a_fixture_whose_contract_is_unchanged(self):
        pinned = render(build_contract(SPEC, "a" * 40, "gpu_widget"))
        # The ref resolves to REF, a later commit whose spec differs only in documentation.
        later = SPEC.replace("Not copied either.", "Reworded.")
        self.assertIsNone(self._sync(self._ctx(later), pinned))

    def test_rewrites_a_fixture_whose_contract_changed(self):
        pinned = render(build_contract(SPEC, "a" * 40, "gpu_widget"))
        changed = SPEC.replace("type: int32", "type: int64")
        written = self._sync(self._ctx(changed), pinned, ref="some-branch")
        self.assertEqual(written, render(build_contract(changed, REF, "gpu_widget")))

    def test_rewrites_a_fixture_edited_by_hand(self):
        pinned = json.loads(render(build_contract(SPEC, "a" * 40, "gpu_widget")))
        pinned["dd_source_ref"] = "0" * 40
        written = self._sync(self._ctx(), json.dumps(pinned))
        self.assertEqual(written, render(build_contract(SPEC, REF, "gpu_widget")))

    def test_unresolvable_ref_fails(self):
        ctx = MagicMock(spec=Context)
        ctx.run.return_value = MagicMock(ok=False, stdout="")
        with self.assertRaises(Exit) as raised:
            self._sync(ctx, None, ref="nope")
        self.assertEqual(raised.exception.code, 1)

    def test_invalid_spec_fails(self):
        with self.assertRaises(Exit) as raised:
            self._sync(self._ctx("name: gpu_widget\nkind: resource\n"), None)
        self.assertEqual(raised.exception.code, 1)


if __name__ == "__main__":
    unittest.main()
