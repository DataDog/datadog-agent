# Agent OTTL function subset

These function implementations are copied from
`github.com/open-telemetry/opentelemetry-collector-contrib/pkg/ottl v1.5.0`,
under `ottlfuncs/`. Their OpenTelemetry copyright and Apache-2.0 SPDX headers
are preserved; the upstream license is included in `LICENSE`. The canonical package import comment is removed. `func_is_list.go` and
`func_len.go` additionally omit Collector log, metric, and trace slice types:
the Agent context exposes JSON/body values and cannot return those wrappers.
Native JSON and pcommon container handling is retained.

`func_replace_match.go` checks the target before evaluating a dynamic glob so
missing and non-string targets remain no-ops even when the glob is invalid.

The Agent registers 13 converters and three masking editors. Importing even one
factory from the upstream `ottlfuncs` package brings in initialization code and
data from unrelated XML, grok, and user-agent parsers. A reduced registry alone
does not remove those dependencies. This package copies only the required
factories and `regex_helpers.go`, leaving the OTTL parser and typed getters in
the upstream module.

`agent_mask_args.go` is Agent-only and not an upstream copy. It gives the
setup-time masking checks typed access to the copies' unexported argument
structs, so an upstream rename fails to compile instead of failing at runtime.
It also reports whether a replace editor sets its optional function or format
argument, which setup rejects. Keep it in sync when recopying `func_set.go`,
`func_replace_pattern.go` or `func_replace_match.go`.

## Updating

When changing the OTTL dependency version:

1. Compare each `func_*.go` and `regex_helpers.go` here with the corresponding
   upstream file at the selected module version. Recopy upstream changes,
   removing the canonical package import comment and retaining the documented
   Agent adaptations above. Update `LICENSE`.
2. Update the version in this file.
3. Run `TestOTTLFunctionsMatchUpstream` with the logs runtime package's normal
   tests. It compares compilation, evaluation, errors, and masking output with
   the upstream factories across the Agent's JSON/body context.
4. Run Gazelle for `comp/logs-library/processor/ottl` and inspect the production dependency
   graph and binary-size delta. The upstream `ottlfuncs` import is intentional
   only in tests and benchmarks; do not reintroduce it in production.

Keep function bodies aligned with upstream instead of independently optimizing
or extending them. Configuration examples and the parser's supported function
registry remain the public contract.
