# Go live-debugger string expressions

-----

Strings can be used in probe conditions, message-template expressions, and capture expressions. The JSON DSL supports:

| Operation | Example |
| --- | --- |
| Equality / ordering against a literal | `{"eq":[{"ref":"s"},"ready"]}` |
| Equality / ordering against another string | `{"lt":[{"ref":"s"},{"ref":"t"}]}` |
| Prefix | `{"startsWith":[{"ref":"s"},"pre"]}` |
| Suffix | `{"endsWith":[{"ref":"s"},"suffix"]}` |
| Substring containment | `{"contains":[{"ref":"s"},"needle"]}` |
| Regex search | `{"matches":[{"ref":"s"},"[0-9]+"]}` |
| Substring extraction | `{"substring":[{"ref":"s"},1,4]}` |
| Length / emptiness | `{"len":{"ref":"s"}}`, `{"isEmpty":{"ref":"s"}}` |

Comparisons support `eq`, `ne`, `lt`, `le`, `gt`, and `ge`. Ordering is lexicographic by byte. Both operands must be available at the same probe event; a single comparison cannot combine an entry parameter with a return value. Separate leaves of a compound condition may still span entry and return.

`contains` retains its existing collection semantics for maps, slices, and arrays. When its source is a string it performs a case-sensitive substring search. Prefix, suffix, and containment needles must be string literals. The empty needle matches every string.

`substring` selects a half-open **byte** range `[start, end)`. Bounds must be non-negative integer literals that fit in a `uint32`, with `start <= end`. The runtime checks `end <= len(s)`; an out-of-range selection is an evaluation error, not a panic or a silently clamped range. The resulting string can be captured, printed, compared, or passed to another string operator. Lengths and substring bounds are byte counts, not Unicode character counts.

## Bounded execution

- String literals and regex patterns are limited to 255 bytes.
- Prefix and suffix tests read only the region needed by the literal. A suffix is checked at the actual end, including on strings longer than 255 bytes.
- Containment and regex searches require the complete source to fit in 255 bytes. Larger sources produce an evaluation error, never a search over a truncated prefix. An empty literal needle needs no source read.
- Two runtime strings are compared using at most 255 bytes from each. A result established by differing lengths (equality), identical backing pointers, or a differing byte in that prefix is exact. If the result depends on unread bytes, evaluation fails rather than treating the prefixes as equal.
- Regexes use Go/RE2 syntax and search semantics: use `^` and `$` when a full match is needed. Unicode literals, classes, case folding, anchors, and word boundaries are supported. Invalid UTF-8 is decoded like Go's `regexp`. Lookaround and backreferences are not supported.
- Regexes are compiled in userspace to a deterministic automaton: no regex parsing, allocation, or backtracking occurs in the eBPF program. Compilation rejects regexes exceeding 1,024 NFA instructions, 128 DFA states, or 256 rune classes. This can reject otherwise valid but complex regexes (including some large Unicode property classes).

These limits are independent of snapshot string-capture limits. Negating a condition does not turn an evaluation error into a match.

## Implementation and testing

The pipeline is <<<repo("pkg/dyninst/exprlang", "`exprlang` AST")>>> → <<<repo("pkg/dyninst/irgen", "`irgen` operations")>>> → <<<repo("pkg/dyninst/compiler", "`compiler` bytecode")>>> → <<<repo("pkg/dyninst/ebpf/stack_machine.h")>>>. Regex wire-format definitions and limits are shared by convention between <<<repo("pkg/dyninst/exprlang/regex.go")>>> and <<<repo("pkg/dyninst/ebpf/string_expressions.h")>>>.

Parser, regex differential, IR-resolution, and encoding tests cover the kernel-independent logic. The `simple` test-program probes exercise the real stack-machine path in the existing dynamic-instrumentation integration suite. Verifier acceptance and runtime behavior still require running that suite on Linux through KMT, including both architectures and debug/non-debug objects.
