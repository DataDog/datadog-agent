"""Tests for the streamed_proto cquery reader."""

import io
import unittest

from compliance.license_inventory import cquery_proto


def _varint(n):
    out = bytearray()
    while True:
        byte = n & 0x7F
        n >>= 7
        if n:
            out.append(byte | 0x80)
        else:
            out.append(byte)
            return bytes(out)


def _int(number, value):
    return _varint(number << 3) + _varint(value)


def _msg(number, payload):
    if isinstance(payload, str):
        payload = payload.encode("utf-8")
    return _varint(number << 3 | 2) + _varint(len(payload)) + payload


def _stream(*messages):
    return b"".join(_varint(len(m)) + m for m in messages)


class ReadStreamedTest(unittest.TestCase):
    def test_targets_and_configurations(self):
        rule = _msg(1, "@lua//:lua") + _msg(2, "cc_library") + _msg(5, "@lua//:a.c") + _msg(5, "@lua//:b.c")
        # Fields the reader skips (attribute = 4, an i32 and an i64) must not break it.
        rule += _msg(4, _msg(1, "copts")) + bytes([3 << 3 | 5]) + b"\0" * 4 + bytes([6 << 3 | 1]) + b"\0" * 8
        source = _msg(1, "@lua//:a.c") + _msg(2, "/ob/external/lua+/a.c:1:1")
        generated = _msg(1, "@lua//:gen.h") + _msg(2, "@lua//:gen")
        stream = _stream(
            _msg(2, _int(1, 1) + _msg(2, "k8-fastbuild")),
            _msg(2, _int(1, 2) + _msg(2, "k8-opt-exec") + _int(5, 1)),
            _msg(1, _msg(1, _int(1, 1) + _msg(2, rule)) + _int(3, 1)),
            _msg(1, _msg(1, _int(1, 2) + _msg(3, source))),
            _msg(1, _msg(1, _int(1, 3) + _msg(4, generated)) + _int(3, 2)),
        )
        data = cquery_proto.read_streamed(io.BytesIO(stream))
        self.assertEqual(
            data["configurations"],
            [
                {"id": 1, "mnemonic": "k8-fastbuild", "isTool": False},
                {"id": 2, "mnemonic": "k8-opt-exec", "isTool": True},
            ],
        )
        self.assertEqual(
            data["results"],
            [
                {
                    "target": {
                        "type": "RULE",
                        "rule": {"name": "@lua//:lua", "ruleClass": "cc_library", "ruleInput": ["@lua//:a.c", "@lua//:b.c"]},
                    },
                    "configurationId": 1,
                },
                {
                    "target": {
                        "type": "SOURCE_FILE",
                        "sourceFile": {"name": "@lua//:a.c", "location": "/ob/external/lua+/a.c:1:1"},
                    }
                },
                {
                    "target": {"type": "GENERATED_FILE", "generatedFile": {"name": "@lua//:gen.h", "generatingRule": "@lua//:gen"}},
                    "configurationId": 2,
                },
            ],
        )

    def test_utf8_strings(self):
        source = _msg(1, "@x//:döt.c") + _msg(2, "/ob/external/x+/döt–.c:1:1")
        data = cquery_proto.read_streamed(io.BytesIO(_stream(_msg(1, _msg(1, _int(1, 2) + _msg(3, source))))))
        self.assertEqual(data["results"][0]["target"]["sourceFile"]["location"], "/ob/external/x+/döt–.c:1:1")


if __name__ == "__main__":
    unittest.main()
