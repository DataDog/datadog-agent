"""Read `bazel cquery --output=streamed_proto` without the protobuf library.

The stream is a sequence of length-delimited CqueryResult messages
(src/main/protobuf/analysis_v2.proto). Each one holds either a configured
target or a configuration. This module decodes the few fields the inventory
needs into the same dict shape `--output=jsonproto` uses.

We use the binary format because cquery's jsonproto output writes non-ASCII
attribute strings as Latin-1, so it is not valid UTF-8.
"""

# Wire types.
_VARINT = 0
_I64 = 1
_LEN = 2
_I32 = 5

# Target.Discriminator values (build.proto).
_TARGET_TYPES = {1: "RULE", 2: "SOURCE_FILE", 3: "GENERATED_FILE", 4: "PACKAGE_GROUP", 5: "ENVIRONMENT_GROUP"}


def _varint(buf, pos):
    result = shift = 0
    while True:
        byte = buf[pos]
        pos += 1
        result |= (byte & 0x7F) << shift
        if byte < 0x80:
            return result, pos
        shift += 7


def _fields(buf):
    """Yields (field number, value) for each field of one message."""
    pos = 0
    end = len(buf)
    while pos < end:
        key, pos = _varint(buf, pos)
        number, wire = key >> 3, key & 7
        if wire == _VARINT:
            value, pos = _varint(buf, pos)
        elif wire == _LEN:
            size, pos = _varint(buf, pos)
            value = buf[pos : pos + size]
            pos += size
        elif wire == _I64:
            value = buf[pos : pos + 8]
            pos += 8
        elif wire == _I32:
            value = buf[pos : pos + 4]
            pos += 4
        else:
            raise ValueError("unsupported wire type %d" % wire)
        yield number, value


def _str(value):
    return bytes(value).decode("utf-8")


def _rule(buf):
    # Rule: name = 1, rule_class = 2, rule_input = 5.
    rule = {"ruleInput": []}
    for number, value in _fields(buf):
        if number == 1:
            rule["name"] = _str(value)
        elif number == 2:
            rule["ruleClass"] = _str(value)
        elif number == 5:
            rule["ruleInput"].append(_str(value))
    return rule


def _source_file(buf):
    # SourceFile: name = 1, location = 2.
    sf = {}
    for number, value in _fields(buf):
        if number == 1:
            sf["name"] = _str(value)
        elif number == 2:
            sf["location"] = _str(value)
    return sf


def _generated_file(buf):
    # GeneratedFile: name = 1, generating_rule = 2.
    gf = {}
    for number, value in _fields(buf):
        if number == 1:
            gf["name"] = _str(value)
        elif number == 2:
            gf["generatingRule"] = _str(value)
    return gf


def _target(buf):
    # Target: type = 1, rule = 2, source_file = 3, generated_file = 4.
    target = {}
    for number, value in _fields(buf):
        if number == 1:
            target["type"] = _TARGET_TYPES.get(value, str(value))
        elif number == 2:
            target["rule"] = _rule(value)
        elif number == 3:
            target["sourceFile"] = _source_file(value)
        elif number == 4:
            target["generatedFile"] = _generated_file(value)
    return target


def _configured_target(buf):
    # ConfiguredTarget: target = 1, configuration_id = 3.
    result = {}
    for number, value in _fields(buf):
        if number == 1:
            result["target"] = _target(value)
        elif number == 3:
            result["configurationId"] = value
    return result


def _configuration(buf):
    # Configuration: id = 1, mnemonic = 2, is_tool = 5.
    config = {"isTool": False}
    for number, value in _fields(buf):
        if number == 1:
            config["id"] = value
        elif number == 2:
            config["mnemonic"] = _str(value)
        elif number == 5:
            config["isTool"] = bool(value)
    return config


def read_streamed(f):
    """Reads a streamed_proto cquery result from a binary file into the jsonproto dict shape."""
    data = f.read()
    results = []
    configurations = []
    pos = 0
    while pos < len(data):
        size, pos = _varint(data, pos)
        message = memoryview(data)[pos : pos + size]
        pos += size
        # CqueryResult: results = 1, configurations = 2.
        for number, value in _fields(message):
            if number == 1:
                results.append(_configured_target(value))
            elif number == 2:
                configurations.append(_configuration(value))
    return {"results": results, "configurations": configurations}
