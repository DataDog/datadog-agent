# testdata

## redis_obfuscation.jsonl

Test cases for the Redis obfuscator (`redis.go`), one JSON object per line:

```json
{"fn":"obfuscate","in":"AUTH my-secret-password","out":"AUTH ?"}
```

| Field | Meaning |
|---|---|
| `fn` | The function under test: `quantize` (`QuantizeRedisString`), `obfuscate` (`ObfuscateRedisString`) or `remove_all_args` (`RemoveAllRedisArgs`) |
| `in` | The Redis command passed to the function |
| `out` | What the function must return |

`redis_test.go` runs every line. Unknown fields or functions fail the test.

This file is the source of truth for Redis obfuscation across implementations.
[libdatadog](https://github.com/DataDog/libdatadog)'s Rust obfuscator
(`libdd-trace-obfuscation`) tests against a copy, and a libdatadog workflow
compares that copy with this file. So when you change Redis obfuscation
behavior, change it here: add or edit lines rather than writing Go test tables,
and expect libdatadog to pick up the change. Adding a field changes the format
for both repositories.
