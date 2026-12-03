# OTTL processing rules for logs

The Logs Agent supports OTTL (OpenTelemetry Transformation Language) conditions
for filtering JSON logs and statements for masking sensitive fields or message
text.

OTTL is an alternative expression language for the existing `include_at_match`,
`exclude_at_match`, and `mask_sequences` rules. Put a regular expression in
`pattern`, or an OTTL expression in `ottl`; a rule must set exactly one of them.
`replace_placeholder` applies only to regex `mask_sequences` rules, because an
OTTL masking statement contains its own replacement.

## Integration configuration

Configure rules in the log source's `log_processing_rules` list, for example in
`conf.d/my_app.d/conf.yaml`:

```yaml
logs:
  - type: file
    path: /var/log/my_app.json
    service: my_app
    source: my_app
    log_processing_rules:
      - type: include_at_match
        name: keep_production
        ottl: 'attributes["env"] == "production"'
      - type: exclude_at_match
        name: drop_health_checks
        ottl: 'attributes["http"]["path"] == "/health" and attributes["http"]["status"] < 400'
      - type: mask_sequences
        name: redact_password
        ottl: 'set(attributes["credentials"]["password"], "[REDACTED]") where IsMap(attributes["credentials"])'
```

These rules retain production logs, remove successful health checks, and redact
password fields. JSON fields come from the message content. Agent tags and
source metadata are separate from these attributes.

## Global configuration

Use `logs_config.processing_rules` in `datadog.yaml` to apply rules to every
log source:

```yaml
logs_enabled: true
logs_config:
  processing_rules:
    - type: exclude_at_match
      name: drop_debug
      ottl: 'attributes["level"] == "debug"'
```

Each list may mix OTTL with existing processing rule types. Regex and legacy
rules run before OTTL rules; see [Mixing regex and OTTL rules](#mixing-regex-and-ottl-rules).

## Filtering

| Rule type | Behavior |
| --- | --- |
| `exclude_at_match` with `ottl` | Drop the message when the condition is true. |
| `include_at_match` with `ottl` | Drop the message when the condition is false. |

Filtering rules require a name and a nonempty, valid OTTL condition in `ottl`.
Invalid conditions are rejected during configuration validation.

For filtering, an evaluation error passes the message through that rule; later
rules still execute. Errors include malformed JSON, unsupported conversions, and
out-of-range array indexes. Missing fields evaluate to `nil`, allowing conditions
such as `attributes["env"] != nil`. Include rules therefore do not guarantee
exclusion of malformed or non-JSON messages.

## Available data

- `attributes["field"]` reads a field from the message's JSON object.
- `attributes["http"]["status"]` reads a nested field.
- `attributes["events"][0]["name"]` reads an array element.
- `body` reads the complete message text, including non-JSON messages.
- `log.attributes` and `log.body` are aliases for these paths.

String keys, integer array indexes, and computed keys are supported. Object
fields use bracket notation. JSON integers retain `int64` precision, including
IDs larger than 2^53. Reading an integer outside that range directly produces an
evaluation error, so IDs are never silently rounded. Inside an object or list that
is read as a whole (for example `IsMap`, `Len`, or `String` on a parent), such an
integer reads as a double instead, so an unrelated field cannot make a type check
fail. Masking a different field preserves that integer's original token. The
same applies to doubles: a number beyond the double range is an evaluation error
when read directly, and reads as positive or negative infinity inside a parent.

Rules evaluate invalid UTF-8 bytes in a record as U+FFFD, as the encoder
replaces them before sending. Only evaluation and edited output see the
replacement: `body` and a message that nothing rewrites keep their original
bytes, while a record that a JSON field mask rewrites is written with U+FFFD in
place of the invalid bytes. An unpaired surrogate escape such as `\ud800` is an
evaluation error, because decoding it could merge distinct keys. Duplicate keys
use the last value; shadowed values are ignored.

The registered converters are `IsMatch`, `HasPrefix`, `HasSuffix`, `IsString`,
`IsInt`, `IsDouble`, `IsBool`, `IsMap`, `IsList`, `Len`, `Int`, `Double`, and
`String`. Masking adds the three editors below. Other functions are unregistered.

`String()` uses Go's standard JSON encoding for objects, arrays, and numbers; for
example, `String(0.000000001)` returns `"1e-9"`. This matches upstream OTTL with
`goccy/go-json` v0.12.0 or later. String and byte conversions otherwise follow
OTTL semantics.

## Masking

Use `mask_sequences` with an OTTL statement in `ottl`. The replacement is part of
the statement, so `replace_placeholder` must not be set.

```yaml
log_processing_rules:
  - type: mask_sequences
    name: redact_password
    ottl: 'set(attributes["credentials"]["password"], "[REDACTED]") where IsMap(attributes["credentials"])'
  - type: mask_sequences
    name: redact_message
    ottl: 'replace_pattern(attributes["message"], "password=[^ ]+", "password=***")'
  - type: mask_sequences
    name: redact_body
    ottl: 'replace_match(body, "password=*", "password=***")'
```

The supported masking editors are:

- `replace_pattern(target, regex, replacement)` replaces matching string sections.
- `replace_match(target, glob, replacement)` replaces a whole matching string.
- `set(target, value)` assigns a string, integer, finite double, boolean, or JSON
  null. Body assignments require a string.

For `replace_pattern` and `replace_match`, `replacement` must be a string literal.

Statements support optional `where` conditions using the same paths and
converters as filters. Fields inside existing objects and array elements can be
masked; `set` can also add a final object field. Parent objects and array indexes
must already exist. Assigning objects or arrays is unsupported.

**Setup rejects writes that can never succeed.** A rule fails to compile if its
target is the whole `attributes` object, an integer as the first `attributes`
key (the root is an object), or a negative literal array index; if `set` assigns
a literal that the target cannot store (a non-string to `body`, or an object,
list, or non-finite number to a JSON field); if `replace_pattern` or
`replace_match` uses a non-literal replacement; or if either one sets the
optional function or replacement-format argument that upstream OTTL accepts
(for example `replace_pattern(body, "a", "x", Len)`), which the Agent does not
support. Reading `attributes` as a whole, for example `IsMap(attributes)`,
remains valid. Checks that depend on the record, such as a missing parent or an
array index past the end, are runtime errors.

**Masking errors drop the message.** This follows the original OTTL masking rule
and differs from filtering's pass-through behavior. Errors include malformed
JSON (including unpaired surrogate escapes) when a JSON field is accessed, a
directly read number outside the double range, invalid parent types or array indexes, and
unsupported computed assignment types. Missing or non-string targets for
`replace_pattern` and `replace_match` are no-ops. A false `where`
condition leaves the message unchanged. Body-only statements can mask plain text
without parsing it as JSON. Verbose Agent status and the Agent log report each
drop; see [Global rules and non-JSON logs](#global-rules-and-non-json-logs).

One exception to a false `where` leaving the message unchanged: a statement that
targets a JSON field normalizes duplicate object keys to their last value
whenever the record parsed as JSON, even if the `where` condition is false or
the selected field needs no replacement. A condition reads the last value, so
without this a shadowed copy of a secret would survive behind it. With
`{"password":"hunter2","password":null}`, the statement
`set(attributes["password"], "***") where IsString(attributes["password"])`
does not run, and the output is still `{"password":null}`. Shadowed copies are
omitted from output. Body-only statements never normalize, even if an earlier
rule parsed the record, and a field statement whose `where` only reads `body`
leaves a record that nothing parsed untouched. Untouched integer tokens retain
their precision, including values larger than the OTTL `int64` range.

## Processing behavior

Filtering conditions are read-only. Later conditions and masking statements see
earlier edits. Existing `mask_sequences` rules can be mixed with OTTL rules; all
regex and legacy rules run first, then all OTTL rules.

JSON parsing is lazy and shared across rules. Adjacent JSON field masks update
the shared context and serialize once when a body/legacy rule or final output
needs bytes. Body edits invalidate the JSON cache. Output bytes belong to the
message and remain valid when the context returns to its pool.

Messages retain their original bytes when no edit or duplicate-key normalization
is needed. Changed JSON may be compacted and have normalized escaping. The
[benchmark notes](../../how-to/test/log-processing-ottl.md) describe the
implementation and performance measurements.

### Mixing regex and OTTL rules

Rules run in two stages. Stage 1 runs every regex and legacy rule
(`exclude_at_match`, `include_at_match`, `mask_sequences`, `exclude_truncated`,
`remap_source`): global rules first, then the source's rules, each list top to
bottom. Stage 2 runs every OTTL rule in the same order: global, then source,
each top to bottom. Where an OTTL rule sits relative to a regex rule in the
configuration does not matter; regex rules always go first. The first rule that
drops a message stops processing. Keep these interactions in mind:

- **Regex rules always see the original layout.** They run before any OTTL edit
  can compact whitespace or normalize escapes, so a regex written for the
  original JSON, such as `"password" : "[^"]*"`, keeps matching even when a
  global OTTL rule edits the same message.
- **A regex mask can turn JSON into non-JSON.** A placeholder such as
  `token=[MASKED]` replacing `"token":"abc"` makes OTTL field access fail for
  every OTTL rule, since they all run afterwards: an OTTL filter keeps the
  message, and an OTTL mask drops it. On JSON
  logs, prefer `replace_pattern(attributes["token"], ...)` to whole-message
  regex, or keep placeholders valid JSON (`"token":"[MASKED]"`).
- **A source's regex rules run before the global OTTL rules.** Stage 1 covers
  the source's own rules too, so a regex mask configured on one integration
  changes what the global OTTL rules see for that integration's logs, and only
  those. If its placeholder breaks the JSON, a global OTTL filter skips those
  messages (they pass through it), and a global OTTL mask on a JSON field drops
  them, while other sources are unaffected. Check global OTTL rules against the
  regex masks of every source, or keep those placeholders valid JSON.
- **Masks change what later filters see.** Regex masks always run before OTTL
  filters, so an OTTL filter compares against the regex-masked value; a regex
  filter never sees OTTL edits. Within a kind, a filter placed after a mask sees
  the masked value; filter first if the decision depends on the original value.
  To filter on the original value with OTTL, use a regex filter instead.
- **An OTTL `include_at_match` is not a strict allowlist.** A message that can't
  be evaluated, such as plain text, is kept, because filter errors pass the
  message through. Use a regex `include_at_match` when non-JSON input must be
  dropped.

### Global rules and non-JSON logs

A global rule runs on every source, including sources that don't write JSON. A
rule that reads `attributes` can't run on a log that isn't a JSON object, such
as `failed login bob`, a line truncated at the size limit, or a bare array. An
OTTL filter skips that log, and an OTTL mask drops it. To keep a global mask from
dropping plain text:

- **Put JSON-field rules on the sources that emit JSON**, in their
  `log_processing_rules`, instead of in `logs_config.processing_rules`.
- **Use `body` in global rules.** `replace_pattern(body, "password=[^ ]+", "password=***")`
  works on any text.
- **Or guard the rule with `where HasPrefix(body, "{")`**, which reads the text
  without parsing it. A line that starts with `{` but isn't valid JSON still
  fails. A guard such as `where IsMap(attributes["credentials"])` does not help,
  because reading `attributes` is what fails.

Verbose Agent status (`agent status -v`) lists these failures under the source's
Processing Rules, apart from the rules that were applied; plain `agent status`
doesn't show per-source rules:

```text
Rule [mask_sequences:redact_password] could not run on 45 log(s): not JSON (dropped)
```

The reason is `not JSON`, or `evaluation error` for any other error, such as an
array index past the end. The outcome is `dropped` for masks and `skipped` for
filters. When a mask drops a log, the Agent log also warns, once for each rule,
then at most every 10 minutes; a filter that can't run is only counted. Neither
includes log content.

### Validation and compilation

Shared configuration parsing checks names, rule types, required fields, and regular expressions. The logs runtime compiles OTTL separately: global rules are checked when the logs agent or synchronous sender starts, and source rules are checked before the source is delivered to a launcher. `agent analyze-logs` uses the same full validation. Invalid global OTTL prevents logs startup; an invalid source remains visible with its rule name and parser error in Agent status and is not tailed. A structural config check alone does not validate OTTL syntax.

Compilation happens during setup, once for each rule definition. Compiled rules are shared by processing pipelines and inherited container sources. Global and source rules still share a pooled context and a lazy JSON parse per message. The shared config package only knows a small execution interface; it does not import OTTL, its parser, or its supported functions. This keeps those dependencies out of binaries that only consume logs configuration.
