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


class TestSyncRedaplContractTask(unittest.TestCase):
    def _ctx(self, spec: str = SPEC):
        ctx = MagicMock(spec=Context)

        def run(cmd, **_):
            if "rev-parse" in cmd:
                return MagicMock(ok=True, stdout=REF + "\n")
            return MagicMock(ok=True, stdout=spec)

        ctx.run.side_effect = run
        return ctx

    def test_check_fails_on_stale_fixture_and_passes_when_current(self):
        from tasks.gpu import sync_redapl_contract

        with patch("tasks.gpu.Path") as path_cls:
            target = path_cls.return_value
            target.exists.return_value = True
            target.read_text.return_value = "{}\n"
            with self.assertRaises(Exit) as raised:
                sync_redapl_contract(self._ctx(), ref="main", dd_source="/dd-source", types="gpu_widget", check=True)
            self.assertEqual(raised.exception.code, 1)
            target.write_text.assert_not_called()

            target.read_text.return_value = render(build_contract(SPEC, REF, "gpu_widget"))
            sync_redapl_contract(self._ctx(), ref="main", dd_source="/dd-source", types="gpu_widget", check=True)
            target.write_text.assert_not_called()

    def test_check_accepts_same_contract_at_a_later_commit(self):
        from tasks.gpu import sync_redapl_contract

        pinned = render(build_contract(SPEC, "a" * 40, "gpu_widget"))
        with patch("tasks.gpu.Path") as path_cls:
            target = path_cls.return_value
            target.exists.return_value = True
            target.read_text.return_value = pinned
            # main resolves to REF, a later commit with the same spec apart from documentation.
            later = SPEC.replace("Not copied either.", "Reworded.")
            sync_redapl_contract(self._ctx(later), ref="main", dd_source="/dd-source", types="gpu_widget", check=True)
            target.write_text.assert_not_called()

            changed = SPEC.replace("type: int32", "type: int64")
            with self.assertRaises(Exit):
                sync_redapl_contract(
                    self._ctx(changed), ref="main", dd_source="/dd-source", types="gpu_widget", check=True
                )

    def test_writes_pinned_sha(self):
        from tasks.gpu import sync_redapl_contract

        with patch("tasks.gpu.Path") as path_cls:
            target = path_cls.return_value
            target.exists.return_value = False
            sync_redapl_contract(self._ctx(), ref="main", dd_source="/dd-source", types="gpu_widget")
            written = json.loads(target.write_text.call_args.args[0])
            self.assertEqual(written["dd_source_ref"], REF)

    def test_unresolvable_ref_fails(self):
        from tasks.gpu import sync_redapl_contract

        ctx = MagicMock(spec=Context)
        ctx.run.return_value = MagicMock(ok=False, stdout="")
        with self.assertRaises(Exit) as raised:
            sync_redapl_contract(ctx, ref="nope", dd_source="/dd-source", types="gpu_widget")
        self.assertEqual(raised.exception.code, 1)

    def test_invalid_spec_fails(self):
        from tasks.gpu import sync_redapl_contract

        with patch("tasks.gpu.Path"), self.assertRaises(Exit) as raised:
            sync_redapl_contract(
                self._ctx("name: gpu_widget\nkind: resource\n"), ref="main", dd_source="/dd-source", types="gpu_widget"
            )
        self.assertEqual(raised.exception.code, 1)


if __name__ == "__main__":
    unittest.main()
