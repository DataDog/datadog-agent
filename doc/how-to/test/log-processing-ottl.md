# OTTL log processing experiment

This implementation adds OTTL filtering conditions and masking statements to the
Agent's log-processing rules. The experiment measures condition evaluation,
message preparation, and JSON masking. The initial measurements below cover the
filter-only prototype before the rebase and masking addition.

## Configuration

For integration-level rules, use `log_processing_rules` in the log source.
For global rules, use `logs_config.processing_rules` in `datadog.yaml`. See the
[configuration reference](../../reference/logs/ottl-processing.md) for complete examples.

An integration-level rule list looks like:

```yaml
log_processing_rules:
  - type: exclude_at_match
    name: drop_successful_health_checks
    ottl: 'attributes["http"]["path"] == "/health" and attributes["http"]["status"] < 400'
  - type: include_at_match
    name: keep_production
    ottl: 'attributes["env"] == "production"'
```

`exclude_at_match` with `ottl` drops matching messages. `include_at_match` with
`ottl` drops nonmatching messages. As in the summer prototype, runtime errors pass the message
through that rule; later rules still execute. Invalid conditions reject the
configuration. Missing JSON fields evaluate to `nil`. Malformed JSON and
out-of-range indexes produce runtime errors. The pass-through behavior means an
include rule is not a strict enforcement boundary on malformed input.

The context exposes:

- `attributes`: the JSON object in the message content. Nested bracket notation,
  array indexes, and computed keys are supported. Duplicate object keys use the
  last value, matching `encoding/json`. Integer values remain `int64`; integers
  outside that range cause an evaluation error when accessed directly, and read
  as doubles when nested inside an object or list converted as a whole.
- `body`: the original message text, including for non-JSON logs.
- `log.attributes` and `log.body`: aliases for those paths.

The registered converters are `IsMatch`, `HasPrefix`, `HasSuffix`, `IsString`,
`IsInt`, `IsDouble`, `IsBool`, `IsMap`, `IsList`, `Len`, `Int`, `Double`, and
`String`. These are upstream OTTL implementations. Masking additionally
registers replace_pattern, replace_match, and set. These functions use the
Agent's JSON/body context described in the configuration reference.

Rules run in two stages: first every regex/legacy rule, then every OTTL rule.
Within each stage, global rules run before source rules, in their configured
order. Legacy masks run before the Agent creates the OTTL context. If an OTTL
rule needs JSON, it parses the content after legacy masking. Filtering preserves
the original bytes. JSON masks share the cached tree with filters and defer
serialization until bytes are needed. A body edit invalidates
that tree. Masking errors drop messages, matching Ralph's original OTTL masking
behavior; filter errors keep them.

## Implementation choices

- Compile upstream OTTL conditions and masking statements during configuration processing.
- Register converters explicitly instead of retaining `StandardFuncs`.
- Evaluate against an Agent context instead of allocating Collector log,
  resource, and scope records for each rule.
- Borrow a context from a concurrency-safe pool for each message that reaches an
  OTTL rule. Parse and validate JSON lazily, once until the message changes.
- Reuse the JSON parser's arena between messages. Convert only fields requested by
  a predicate into OTTL values; object/list converters may materialize subtrees.
- Leave compiled predicates shareable across pipelines; mutable JSON state belongs
  to the borrowed message context.

## Correctness checks

The `_otlp` targets enable the `otlp` Go build tag required by the OTTL
runtime tests and benchmarks.

```shell
bazel test --config=dd-agent-go-tests-only \
  //comp/logs-library/processor/ottl:ottl_test_otlp \
  //comp/logs-library/processor:processor_test_otlp \
  --test_output=errors
```

Use `--config=gorace` to check concurrent use. The tests cover nested and array
access, escaping, duplicate keys, integer precision, invalid input, rule ordering,
source rules, and cache invalidation after masking.

## Masking implementation

The OTTL masking rule follows [Ralph's combined benchmark PR](https://github.com/DataDog/datadog-agent/pull/53809)
for statement execution and dropping messages on masking errors. It parses an upstream OTTL statement, including an optional where
clause. Writes are tracked by parent/key location instead of replacing shared
fastjson boolean/null singletons. Values come from a reusable arena. Scalar
writes and nested reads see the latest values without reparsing.

Modified documents serialize with last-key-wins duplicate handling. JSON field
masks also remove shadowed duplicate values whenever the record parsed, even when
their editor otherwise does nothing or their where clause is false, because a
guard reads the last value and would hide an earlier copy. A where clause that
reads only the body leaves an unparsed record's original bytes. Unrelated numbers
are emitted directly from their parsed tokens, avoiding a float64 round trip.

Run BenchmarkOTTLMasking in the OTTL runtime target to measure a roughly 2 KiB
message with 1, 5, or 20 distinct field redactions, including final encoding.
Compilation is outside the timed loop.

## Microbenchmarks

Wait for builds and other heavy work to finish before timing. Run each target
separately so the two benchmark processes do not compete for CPU:

```shell
bazel test --config=dd-agent-go-tests-only \
  //comp/logs-library/processor/ottl:ottl_test_otlp \
  --nocache_test_results --test_output=streamed \
  --test_arg=-test.run=^$ --test_arg=-test.bench=BenchmarkOTTLFiltering \
  --test_arg=-test.benchmem --test_arg=-test.benchtime=200ms \
  --test_arg=-test.count=3 --test_arg=-test.cpu=1

bazel test --config=dd-agent-go-tests-only \
  //comp/logs-library/processor:processor_test_otlp \
  --nocache_test_results --test_output=streamed \
  --test_arg=-test.run=^$ --test_arg=-test.bench=BenchmarkOTTLProcessor \
  --test_arg=-test.benchmem --test_arg=-test.benchtime=200ms \
  --test_arg=-test.count=3 --test_arg=-test.cpu=1
```

The comparison includes regex, Ralph's pinned fastjq version, a reconstruction of
his per-rule JSON-to-Collector context, that same context shared between rules,
and the new Agent context. The original context uses the current OTTL version,
so this is a comparison of integration approaches, not a reproduction of the
summer's exact numbers. fastjq is a benchmark-only dependency.

The synthetic payloads are roughly 256 B, 2 KiB, and 16 KiB. Each contains 1, 5,
or 20 evaluations of a nonmatching `level == "debug"` condition; every rule is
reached. Padding precedes the selected field. Compilation is outside the timing.
The processor benchmark additionally covers actual global/source rule dispatch
and context pooling. These timings exclude network, encoding, and intake costs
and cannot establish an end-to-end Agent CPU percentage or a VRL comparison.

## Binary-size comparison

Build `//cmd/agent:agent` at the same base commit, on the same platform, with the
same Bazel flags, once with and once without the implementation. Record exact
byte sizes and whether symbols are stripped. Adding a module requirement does
not imply its whole module is linked, and preexisting dependencies can reduce the
incremental cost. Also compare against a build registering `StandardFuncs` if
measuring the benefit of the restricted function registry.

Before a production decision, repeat the comparison on the Linux release build
and run SMP with realistic matching ratios, varied predicates, mixed legacy
rules, and a no-processing baseline. Measure CPU, allocations, PSS, and
`missed_bytes` below pipeline saturation. Benchmark VRL under the same conditions
before claiming parity with it.

## Rebase onto current main (2026-11-04)

The integration now uses OTTL v1.3.1 and Collector component/pdata v1.70.0,
already selected by `main`, instead of the experiment's OTTL v0.159.0. Rule
evaluation lives in `applyProcessingRules`, shared by the synchronous and
asynchronous processors. The Linux file-tailing fixture includes both upstream
tag filters and the global OTTL condition.

The initial measurements below predate this rebase and dependency update. They
are retained as historical experiment results, not measurements of the current
binary. Repeat timings and binary-size comparisons on the new base before using
them for a release decision.

## Initial measurements (2026-10-29)

Both Agent builds use base commit `e790a15653edee5ea25f864c7e56cd3e075655a3`
on macOS/arm64 and the default `bazel build //cmd/agent:agent` settings. The
registry comparison keeps the Agent JSON context unchanged and changes only the
function registration. These are executable file sizes, excluding runfiles:

| Build | Bytes | Increase over baseline |
| --- | ---: | ---: |
| Unchanged Agent | 107,329,426 | — |
| OTTL with filtering converters | 109,899,858 | 2.45 MiB (+2.39%) |
| OTTL with `StandardFuncs` | 112,090,706 | 4.54 MiB (+4.44%) |

Registering filtering converters instead of `StandardFuncs` saves **2.09 MiB**
in this controlled comparison. The resulting executable has no DWARF debug
sections. These sizes do not establish the Linux release/package delta and are
not directly comparable to the summer's different Agent/OTTL versions.

Raw build logs and benchmark output are saved under
`bin/benchmarks/ottl-filtering/` in the experiment checkout (ignored by Git).

### Filtering timings

Apple M5 Pro, macOS/arm64, one benchmark CPU, median of three 200 ms runs.
Values are **microseconds per message**, excluding compilation. `fastjq` below
uses its reusable-buffer API. The original OTTL column reconstructs Ralph's
per-rule JSON-to-Collector context using the current OTTL version.

| JSON bytes | Rules | fastjq | Agent OTTL | Original OTTL integration |
| ---: | ---: | ---: | ---: | ---: |
| 250 | 1 | 0.104 | 0.270 | 1.750 |
| 250 | 5 | 0.516 | 0.452 | 8.641 |
| 250 | 20 | 2.047 | 1.113 | 35.672 |
| 2,042 | 1 | 0.135 | 0.729 | 6.793 |
| 2,042 | 5 | 0.699 | 0.942 | 33.730 |
| 2,042 | 20 | 2.720 | 1.601 | 128.427 |
| 16,378 | 1 | 0.430 | 4.669 | 45.694 |
| 16,378 | 5 | 2.167 | 4.898 | 220.967 |
| 16,378 | 20 | 8.696 | 5.521 | 914.652 |

For the 2,042-byte payload, five OTTL rules are about 35% slower than fastjq,
while twenty are about 41% faster. A single rule remains about 5.4 times slower.
For the 16,378-byte payload, a single rule is about 10.9 times slower. These
results support shared parsing as a useful integration optimization, not an
intrinsic language ranking: fastjq runs each configured rule separately here,
and combining its predicates could change the comparison.

At five rules on the 2,042-byte payload, the Agent context allocates 100 B and
10 objects per message, versus 17,400 B and 180 objects for the reconstructed
original integration. This is allocation churn, not resident-memory measurement.

### Remaining input-preparation cost

`BenchmarkOTTLValidation` isolates the long-string case. At roughly 16 KiB,
arena parsing alone takes about 0.32 microseconds, while `fastjson.ValidateBytes`
takes about 4.18 microseconds. Strict validation dominates this workload. The
already-pinned experimental JSON library's `jsontext.Value.IsValid` took about
4.74 microseconds and allocated once; `encoding/json.Valid` took about
24.73 microseconds. The logs runtime now validates with `jsontext.Value.IsValid`,
which rejects unpaired surrogate escapes and invalid UTF-8 that
`fastjson.ValidateBytes` accepted; a failed check repairs a copy (invalid UTF-8,
raw control characters inside strings) and validates it again.

These validation results use well-formed inputs. The validators differ in some
Unicode/duplicate-key policies, so the benchmark is not a conformance claim.
Production code also uses the experimental library to escape strings when a field
mask rewrites a log.

### Processor dispatch and cleanup

The actual processor benchmark uses a 68-byte log and splits its rules between
one global rule and the remaining source rules. Median timings in nanoseconds
per message after moving context cleanup out of the rule loop:

| Rules | Regex | OTTL | OTTL bytes / allocations per message |
| ---: | ---: | ---: | ---: |
| 1 | 123.2 | 201.3 | 20 B / 2 |
| 5 | 584.8 | 441.9 | 100 B / 10 |
| 20 | 2330.0 | 1110.0 | 400 B / 40 |

Cleanup no longer allocates a deferred call per message. Regex-only processing
still allocates zero objects in this benchmark. Full Agent builds, both unit-test
suites, race-enabled runs, and build-file formatting checks passed. Linux release
size, SMP load behavior, and an equivalent current VRL implementation remain
unmeasured.

## Masking measurements (2026-11-05)

Apple M5 Pro, macOS/arm64, OTTL v1.3.1, one benchmark CPU, median of three
200 ms runs. Each statement sets a different string field to "***". The input
contains a 2 KiB padding string plus the selected fields; parsing and final JSON
serialization are timed, while compilation and building the input are excluded.

| Input bytes | Field masks | Microseconds/message | Bytes allocated | Allocations |
| ---: | ---: | ---: | ---: | ---: |
| 2,080 | 1 | 1.956 | 2,344 | 5 |
| 2,152 | 5 | 3.079 | 2,472 | 17 |
| 2,432 | 20 | 8.298 | 4,272 | 65 |

These synthetic context benchmarks exclude Agent envelope encoding and network
costs. They do not compare masking against fastjq or VRL. Raw output is in
bin/benchmarks/ottl-filtering/masking-benchmarks.log in the experiment checkout.

## Reducing unused function dependencies (2026-11-05)

CI for commit `e236d4e1d07253d8078a3c38fc3c9f7dc79be9c5` reported large
on-disk package increases. Registering a limited set of functions did not prevent
upstream `ottlfuncs` from importing XML, grok, and user-agent packages with
initialization code and data. Those imports reached other binaries through the
shared logs configuration package.

Production now uses `comp/logs-library/processor/ottl/internal/ottlfuncs`, a small subset
of the upstream v1.3.1 implementations with attribution and license preserved.
`IsList` and `Len` omit Collector signal slices that the Agent JSON/body context
cannot return. The OTTL parser and typed getters remain upstream. Supported
configuration, conversions, matching, masking, and error policies are unchanged.
The full upstream function registry is used only in compatibility tests and the
reference benchmark.

With identical default Bazel build flags on macOS/arm64, before and after the
import change at the same branch revision, executable sizes were:

| Binary | Before (bytes) | After (bytes) | Saved |
| --- | ---: | ---: | ---: |
| Agent | 114,668,338 | 113,791,906 | 876,432 bytes (0.836 MiB) |
| DogStatsD | 27,232,210 | 26,552,594 | 679,616 bytes (0.648 MiB) |

These are executable sizes excluding runfiles, not Linux package/image deltas.
Both builds used the repository's default release settings. A strings inspection
found XML, grok, and user-agent package initializers in the before binaries and
none in the after binaries. The configuration library's production dependency
graph no longer contains these packages or the Collector log/metric/trace slice
packages. Repository-wide module tidying also removed the unused requirements
from consumer modules.

Configuration and processor tests, including upstream compatibility comparisons,
pass under the race detector. The local Linux/amd64 cross-build cannot resolve a
Linux C/C++ toolchain for rtloader on this Mac. CI must establish the actual Linux
and Windows package savings and whether any static size gates still exceed their
limits. This first reduction does not establish that the package gates pass; the
upstream OTTL parser and common pdata types still enter shared configuration.

Raw logs, size data, and dependency-query output are under
`bin/benchmarks/ottl-filtering/size-*` (ignored by Git).

## Logs runtime boundary (November 2026)

The compiler, pooled JSON context, supported functions, and compatibility/engine benchmarks now live in `comp/logs-library/processor/ottl`. Shared configuration keeps structural/regex checks and small execution interfaces. The logs setup paths compile global rules; source admission compiles source rules before notifying launchers. `agent analyze-logs` also performs full OTTL validation. Compilation is not deferred to a message. Rejected sources stay visible in status but cannot reach either current or future launcher subscriptions.

With identical default Bazel flags on macOS/arm64:

| Executable | Original baseline (`ded8910234c`) | Before boundary (`c64d7575ca6`) | After boundary | Net addition |
| --- | ---: | ---: | ---: | ---: |
| Agent | 111,865,122 B | 113,791,906 B | 113,775,506 B | 1,910,384 B (1.82 MiB) |
| DogStatsD | 25,307,106 B | 26,552,594 B | 25,307,138 B | 32 B |

This boundary removes 1,245,456 bytes (1.19 MiB) from DogStatsD and 16,400 bytes from Agent relative to the preceding commit. Agent still links the OTTL engine to execute logs rules. These measurements exclude runfiles and package contents; Linux/Windows quality-gate deltas need CI. Local Linux analysis is blocked by the missing C/C++ cross-toolchain.

The processor benchmark on Apple M5 Pro used one CPU, five samples of 300 ms, and the preceding commit as the baseline. It includes global/source dispatch and one shared parse of a roughly 70-byte nonmatching JSON message. Medians:

| Rules | Before | After | After allocations |
| --- | ---: | ---: | ---: |
| 1 | 231.9 ns | 227.2 ns | 20 B / 2 allocations |
| 5 | 528.6 ns | 475.8 ns | 100 B / 10 allocations |
| 20 | 1,315 ns | 1,429 ns | 400 B / 40 allocations |

Allocation counts are unchanged. Timing varies between samples; the 20-rule median is 8.7% slower in this microbenchmark. This measures dispatch on a small message, not sustained pipeline throughput or a renewed FastJQ comparison.

## Reusing the standard JSON encoder (2026-11-06)

OTTL v1.3.1's core `StandardStringLikeGetter` imports `goccy/go-json` to encode
objects, lists, and scalars. That retains a second JSON encoder even when the
Agent never registers `ParseJSON`. The Agent now pins [a two-line change in the
DataDog OTel fork](https://github.com/DataDog/opentelemetry-collector-contrib/commit/e230f349774cfd9d0f0884873bdeb3944232d32e)
to use `encoding/json` for those conversions. `ParseJSON` retains its own upstream
dependency; it is not registered in the Agent's structured-log processor.

The replacement is in the root and logs-library `go.mod` files, so it applies to
legacy Go package builds as well as Bazel. A Bazel repository patch alone would
not affect the Omnibus Agent builds used by the static quality gates. The fork
is based exactly on upstream v1.3.1 and changes no dependency versions or parser
behavior. It also affects OTTL core conversions in other Collector consumers
built in the root workspace.

`TestOTTLStringJSONCompatibility` compares the new conversion with the original
encoder for native and pdata containers, ordering, escaping, Unicode, integer
precision, float boundaries, nil containers, and errors. `TestOTTLStringJSONMask`
exercises compilation and the resulting body edit. The deliberate difference is
standard small-exponent spelling (`1e-9` rather than `1e-09`), including numbers
inside containers; numeric values are unchanged. String equality against a
serialized number can therefore differ from upstream. JSON field parsing and
ordinary field masking continue to use the shared fastjson context.

When upgrading OTTL, rebase the import change on the selected upstream release,
publish a new immutable fork commit, and update both replacements. Run the
Agent's compatibility and masking suites, the upstream OTTL core suite, and
Collector pipeline tests. Recheck binary size and `BenchmarkOTTLStringJSONEncoding`;
the standard encoder can cost more CPU when a rule explicitly stringifies a
container.

With identical default Bazel release settings on macOS/arm64, the final fork pin
reproduced the initial experiment:

| Agent executable | Bytes | Growth versus original baseline |
| --- | ---: | ---: |
| Original baseline (`ded8910234c`) | 111,865,122 | — |
| Before encoder change (`40ce40259c9`) | 113,775,506 | 1.82 MiB |
| With standard encoder | 112,980,370 | 1.06 MiB |

The saving is 795,136 bytes (0.758 MiB), about 42% of the remaining Agent growth.
DogStatsD remains 25,307,138 bytes, 32 bytes above the original baseline. These
are executable sizes, not Linux/Windows package measurements. The remaining
Agent growth still exceeds the 600 KiB per-PR budget; no gate limits or
exceptions were changed. Package CI must establish the platform-specific result.

`BenchmarkOTTLStringJSONEncoding` on Apple M5 Pro used one CPU and five samples
of 300 ms. It measures the encoder only, excluding context handling:

| Value | Original encoder (ns/op) | Standard encoder (ns/op) | Standard allocations |
| --- | ---: | ---: | ---: |
| Integer | 34.46 | 41.28 | 16 B / 1 |
| Three-field object | 310.2 | 373.3 | 272 B / 8 |
| 2 KiB object | 1,023 | 1,755 | 2,528 B / 9 |

The extra cost applies to rules that explicitly stringify numbers or containers.
The shared JSON parse and fastjson field-mask serialization paths are unchanged.
Raw measurements are in `bin/benchmarks/ottl-filtering/json-fork-*` (ignored by Git).

## Moving the fork to OTTL v1.4.1 (2026-11-18)

`main` moved `pkg/ottl` to v1.4.1 with the Collector v0.165.0 update (#60483).
Because the fork replacement lives in the root `go.mod`, keeping the v1.3.1-based
fork would have pinned every OTTL consumer in the root workspace, including the
Collector components `main` had just upgraded, back to v1.3.1. The same two-line
change is now applied on top of upstream v1.4.1
([DataDog fork commit](https://github.com/DataDog/opentelemetry-collector-contrib/commit/4efa93beb221851c9ad62d830da09ee74e5d39e5),
branch `yoon/ottl-v1.4.1-std-json`); the old v1.3.1-based commit is no longer used.

Of the copied functions, only `func_is_match.go`, `func_replace_pattern.go`, and
`regex_helpers.go` changed between v1.3.1 and v1.4.1: upstream added a literal
fast path that uses `strings.Contains` when a regex is a plain string. They were
recopied unchanged apart from the removed import comment.

## Small exponents now match upstream (2026-11-24)

`main` moved `goccy/go-json` to v0.12.0, which spells small negative exponents
the stdlib way (`1e-9`). The fork's `encoding/json` output and upstream OTTL now
agree, so `TestOTTLStringJSONCompatibility` no longer special-cases the
`small exponent` row, and the exponent difference described above no longer
applies.

## Moving the encoder patch to OTTL v1.5.0 (2026-12-08)

The Agent and DDOT use OTTL v1.5.0 with Collector v0.166.0. The OTTL
replacement in both `go.mod` files carries forward the standard-library JSON
encoder change on the v1.5.0 base. The copied OTTL functions are identical in
v1.4.1 and v1.5.0.

A Linux ARM64 release build of the Agent at `160f6359adc` was 1,944,736 bytes
larger after packaging stripped the binary when it used the upstream encoder.
The comparison used identical build flags and varied only the core OTTL JSON
encoder. Verify package sizes on the final merge candidate.

## Configuration schema: `ottl` field on existing rules (2026-11-24)

Following review (r4496711352), OTTL no longer adds rule types. The existing
`include_at_match`, `exclude_at_match`, and `mask_sequences` rules take an OTTL
expression in a new `ottl` field instead of a regex in `pattern`; a rule sets
exactly one of them, and `replace_placeholder` is rejected with `ottl`. New
expression languages can be added the same way, as one field each, instead of
three rule types each. Older Agents reject these rules loudly ("no pattern
provided") instead of misreading the OTTL expression as a regex.
