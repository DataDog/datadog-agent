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

## sql_obfuscation.jsonl

Test cases for the SQL obfuscator (`sql.go`), one JSON object per line. Each line
runs one query through every obfuscation mode (wrapped here for readability):

```json
{"in":"SELECT * FROM users WHERE id = $1;","dbms":"postgresql",
 "opts":{"keep_positional_parameter":true},
 "out":{"default":"SELECT * FROM users WHERE id = ?",
        "obfuscate_only":"SELECT * FROM users WHERE id = $1;",
        "obfuscate_and_normalize":"SELECT * FROM users WHERE id = $1",
        "normalize_only":"SELECT * FROM users WHERE id = $1"}}
```

| Field | Meaning |
|---|---|
| `in` | The query to obfuscate |
| `dbms` | Optional. `SQLConfig.DBMS`: `mssql`, `postgresql`, `mysql` or `oracle` |
| `opts` | Optional. Other `SQLConfig` options that change the obfuscated query, by JSON name |
| `out` | The result for each `obfuscation_mode`. `default` is the empty mode, which uses the Agent's own tokenizer; the other modes use [go-sqllexer](https://github.com/DataDog/go-sqllexer). `null` means that obfuscation must fail |
| `note` | Optional. Why the case exists, when the query doesn't make it clear |

`sql_corpus_test.go` runs every line. All four modes are required, and unknown fields
fail the test.

The default mode only uses `dbms`, `replace_digits`, `keep_sql_alias`,
`dollar_quoted_func` and `table_names`, and ignores the other options. `table_names`
collects metadata, but with `replace_digits` it also makes the default mode replace
digits in quoted table names.

`out` records what the Agent does today, which is not always what it should do. A
`note` that starts with `known leak:` or `known bug:` marks output to fix, not to
copy into another implementation. Upgrading go-sqllexer can change its three outputs.

Keep this file small. Add a line for a new behavior, option or bug fix, with the
shortest query that shows it, and extend an existing line when that is enough. Don't
add real-world queries that only repeat covered syntax. Metadata (table names,
commands, comments and procedures), error messages and tokenizer internals are tested
in Go, in `sql_test.go` and `sql_tokenizer_test.go`.
