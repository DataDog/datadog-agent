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
        ottl: 'set(attributes["credentials"]["password"], "[REDACTED]") where attributes["credentials"] != nil'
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

By default, an evaluation error passes the message through the filter and
later rules still run. Errors include malformed JSON, unsupported conversions,
and out-of-range array indexes. Missing fields evaluate to `nil`, allowing
conditions such as `attributes["env"] != nil`.

Set `on_error: drop` on an OTTL `include_at_match` rule to require a successful
match. This example keeps production JSON logs and drops messages when it
cannot evaluate the condition, including plain text and malformed JSON.

```yaml
log_processing_rules:
  - type: include_at_match
    name: require_production
    ottl: 'attributes["env"] == "production"'
    on_error: drop
```

With either setting, a true condition passes the message to later rules and a
false condition drops it. When the condition errors, the Agent counts a
`dropped` failure for `on_error: drop` and a `skipped` failure by default.

Deploy `on_error: drop` only to Agent versions that support it on include
rules. Earlier versions may ignore an unknown rule option. Versions that
support `on_error` only on masks reject it on include rules. Verify the emitted
logs on the Agent version you deploy.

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
replaces them before sending, and a raw control character inside a string, such
as a tab, as if it were escaped: strict JSON forbids those characters, but some
producers write them. Only evaluation and edited output see these repairs:
`body` and a message that nothing rewrites keep their original bytes, while a
record that a JSON field mask rewrites is written with U+FFFD in place of the
invalid bytes and with the control characters escaped. An unpaired surrogate
escape such as `\ud800` is an evaluation error, because decoding it could merge
distinct keys. Duplicate keys use the last value; shadowed values are ignored.

The registered converters are `IsMatch`, `HasPrefix`, `HasSuffix`, `IsString`,
`IsInt`, `IsDouble`, `IsBool`, `IsMap`, `IsList`, `Len`, `Int`, `Double`, and
`String`. Masking adds the three editors below. Other functions are unregistered.

`String()` uses Go's standard JSON encoder for objects, arrays, and numbers.
For example, `String(0.000000001)` returns `"1e-9"`. The OTTL compatibility
tests compare this output with the upstream encoder.

## Masking

Use `mask_sequences` with an OTTL statement in `ottl`. The replacement is part of
the statement, so `replace_placeholder` must not be set.

```yaml
log_processing_rules:
  - type: mask_sequences
    name: redact_password
    ottl: 'set(attributes["credentials"]["password"], "[REDACTED]") where attributes["credentials"] != nil'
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

On a source that emits JSON objects, use `where attributes["credentials"] != nil`
when an absent or null `credentials` parent means there is nothing to redact.
If `credentials` is present with the wrong type, the assignment fails and the
Agent drops the log by default. The guard reads `attributes`, so it also errors
on plain text or malformed JSON.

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

### Mask evaluation errors

Set `on_error` on an individual OTTL `mask_sequences` rule to control what
happens when its statement or `where` condition fails to evaluate.

| Setting | Behavior |
| --- | --- |
| `drop` (default when `on_error` is omitted or empty) | Drop the message and stop processing. |
| `continue` | Record the failure as `continued`, log a rate-limited warning, and let later rules process the message. |

**Use `continue` only if the log can be sent after masking fails.** A later rule
can still redact or drop the message. If the message is sent, it may contain
unredacted data. For example, the following rule continues processing after an
error in optional debug-ID masking.

```yaml
log_processing_rules:
  - type: mask_sequences
    name: mask_debug_id
    ottl: 'replace_pattern(attributes["message"], "debug-id=[0-9]+", "debug-id=[ID]")'
    on_error: continue
```

Evaluation errors include malformed JSON (including unpaired surrogate escapes)
when a JSON field is accessed, a directly read number outside the double range,
invalid parent types or array indexes, and unsupported computed assignment
types. Missing or non-string targets for `replace_pattern` and `replace_match`
are no-ops. `replace_match` only evaluates a dynamic glob when the target is a
string. A false `where` condition skips the edit. Body-only statements can mask
plain text without parsing it as JSON. See
[Global rules and non-JSON logs](#global-rules-and-non-json-logs) for how the Agent
reports failures.

A statement that targets a JSON field normalizes duplicate object keys to their
last value whenever the record parsed as a JSON object, even if the `where`
condition is false or the selected field needs no replacement. A condition reads
the last value, so without normalization a shadowed copy of a secret could
survive. With
`{"password":"hunter2","password":null}`, the statement
`set(attributes["password"], "***") where IsString(attributes["password"])`
does not run, and the output is `{"password":null}`.

On a continued error, the Agent also normalizes duplicate keys if the message
has already been parsed as a JSON object. Later rules and any emitted output
see the last value for each key. The Agent can normalize only messages it
successfully parses as a JSON object. For messages processed without errors, a
body-only statement does not normalize JSON, and a field statement whose
`where` only reads `body` leaves an unparsed message untouched. Untouched
integer tokens retain their precision, including values larger than the OTTL
`int64` range.

## Processing behavior

Filtering conditions are read-only. Later conditions and masking statements see
earlier edits. Existing `mask_sequences` rules can be mixed with OTTL rules; all
regex and legacy rules run first, then all OTTL rules.

JSON parsing is lazy and shared across rules. Adjacent JSON field masks update
the shared context and serialize once when a body rule or final output
needs bytes. Body edits invalidate the JSON cache. Output bytes belong to the
message and remain valid when the context returns to its pool.

Messages retain their original bytes when no edit or duplicate-key normalization
is needed. Changed JSON may be compacted and have normalized escaping. The
[benchmark notes](ottl-experiment.md) describe the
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
  later OTTL rules. By default, a filter passes the message through and a mask
  drops it. An include filter with `on_error: drop` also drops it. On JSON
  logs, prefer `replace_pattern(attributes["token"], ...)` to whole-message
  regex, or keep placeholders valid JSON (`"token":"[MASKED]"`).
- **A source's regex rules run before the global OTTL rules.** Stage 1 covers
  the source's own rules too, so a regex mask configured on one integration
  changes what the global OTTL rules see for that integration's logs, and only
  those. If its placeholder breaks the JSON, each global OTTL rule uses its
  evaluation-error behavior. Check global OTTL rules against the regex masks
  of every source, or keep those placeholders valid JSON.
- **Masks change what later filters see.** Regex masks always run before OTTL
  filters, so an OTTL filter compares against the regex-masked value; a regex
  filter never sees OTTL edits. Within a kind, a filter placed after a mask sees
  the masked value; filter first if the decision depends on the original value.
  To filter on the original value with OTTL, use a regex filter instead.

### Global rules and non-JSON logs

A global rule runs on every source, including sources that don't write JSON. A
rule that reads `attributes` can't run on a log that isn't a JSON object, such
as `failed login bob`, a line truncated at the size limit, or a bare array. An
OTTL filter passes the log through by default. An OTTL include filter with
`on_error: drop` drops it. An OTTL mask drops it by default. With
`on_error: continue` on the mask, later rules still process the log, which may
be sent unredacted. To keep a global mask from dropping plain text while still
masking it where needed:

- **Put JSON-field rules on the sources that emit JSON objects**, in their
  `log_processing_rules`, instead of in `logs_config.processing_rules`.
- **Use `body` when the same sensitive text pattern appears across sources.**
  For example, `replace_pattern(body, "password=[^ ]+", "password=***")`
  masks matching password values in the raw text without parsing it as JSON.

Verbose Agent status (`agent status -v`) lists these failures under the source's
Processing Rules, apart from the rules that were applied; plain `agent status`
doesn't show per-source rules:

```text
Rule [mask_sequences:redact_password] could not run on 45 log(s): not JSON (dropped)
Rule [mask_sequences:mask_debug_id] could not run on 5 log(s): not JSON (continued)
Rule [include_at_match:require_production] could not run on 3 log(s): not JSON (dropped)
```

The reason is one of the following.

- `not JSON` for plain text, malformed JSON, or a JSON value other than an object.
- `missing parent` when a mask attempts to assign to a field whose parent is
  absent or null.
- `evaluation error` for other errors, such as an invalid parent type or an
  array index past the end.

Mask failures have outcome `dropped` or `continued` according to the rule's
`on_error` setting. Filter failures have outcome `skipped` by default, or
`dropped` for an include filter with `on_error: drop`. The Agent log warns on
the first failure for a mask rule and at most once every 10 minutes thereafter,
using the same reason as status. Filter failures are counted in verbose status
without mask warnings. Neither the warning nor the status entry includes log
content.

### Validation and compilation

Shared configuration parsing checks names, rule types, required fields, and regular expressions. The logs runtime compiles OTTL separately: global rules are checked when the logs agent or synchronous sender starts, and source rules are checked before the source is delivered to a launcher. `agent analyze-logs` uses the same full validation. Invalid global OTTL prevents logs startup; an invalid source remains visible with its rule name and parser error in Agent status and is not tailed. A structural config check alone does not validate OTTL syntax.

`on_error` applies only to runtime evaluation failures. Invalid configuration,
including unsupported `on_error` values, still fails validation.

Compilation happens during setup, once for each rule definition. Compiled rules are shared by processing pipelines and inherited container sources. Global and source rules still share a pooled context and a lazy JSON parse per message. The shared config package only knows a small execution interface; it does not import OTTL, its parser, or its supported functions. This keeps those dependencies out of binaries that only consume logs configuration.

## What OTTL rules support

**Agents.** OTTL rules run where the logs pipeline is built with the OTTL
runtime: the Agent on Linux, Windows, and macOS, the FIPS Agent, the Heroku
Agent, serverless, and the DDOT logs pipeline (global rules). The IoT Agent
doesn't include it, so any OTTL rule is a configuration error there: a global
one prevents logs startup and a source one keeps that source from being tailed.
Rules are never skipped silently.

**Get pod logs.** The private action runner's Kubernetes "Get pod logs" action
applies the global `mask_sequences` rules of the process that runs it, such as
the cluster agent, to the logs it returns. It doesn't run OTTL, so a single
global OTTL mask, even a body-only one such as
`replace_pattern(body, "password=[^ ]+", "password=***")`, makes **every** Get
pod logs request fail with an error rather than return logs that might be
unmasked. The runner logs a warning naming the rule when it starts. Write global
masks for that process as regex `pattern` rules; regex masks keep working, and
filters don't affect the action.

**Rule types.** `ottl` is accepted on `include_at_match`, `exclude_at_match`, and
`mask_sequences`. It is a configuration error on `multi_line`,
`exclude_truncated`, and `remap_source`, together with `pattern`, or together
with `replace_placeholder`. `on_error: drop` is available on OTTL
`include_at_match` and `mask_sequences` rules. `on_error: continue` is available
on OTTL `mask_sequences` rules.

**Log sources.** Rules see the log content after decoding and multiline
aggregation: a file or socket line, a container's log line without the runtime's
envelope, or, by default (`process_raw_message: true`), the whole journald entry
or Windows event as JSON. Agent tags, `service`, `source`, and host metadata are
not part of `attributes`.

| Content | Filters on `attributes` | Masks on `attributes` | Rules on `body` |
| --- | --- | --- | --- |
| JSON object | Evaluated | Applied | Evaluated or applied |
| JSON array or scalar, plain text, broken JSON | Passed to later rules by default or dropped by `include_at_match` with `on_error: drop` | Dropped by default or passed to later rules with `on_error: continue` | Evaluated or applied |
| Invalid UTF-8 bytes | Evaluated as if they were U+FFFD | Applied as if they were U+FFFD; an edited record is written with U+FFFD | Evaluated or applied on the original bytes |
| Raw control characters, such as a tab, inside a string | Evaluated as if escaped | Applied as if escaped; an edited record is written with the escape | Evaluated or applied on the original bytes |

**Language.** Paths are `attributes[...]` (nested keys and array indexes),
`body`, and the aliases `log.attributes` and `log.body`. Conditions, in filters
and in a mask's `where`, can use the 13 converters listed under
[Available data](#available-data). Masks use one `set`, `replace_pattern`, or
`replace_match` statement.

Not supported:

- other OTTL functions, such as `ParseJSON`, `Concat`, `delete_key`,
  `keep_keys`, or `merge_maps`;
- resource, scope, or instrumentation paths;
- assigning objects or arrays, creating missing parents, or deleting fields;
- computed replacements, and the optional function and format arguments of
  `replace_pattern` and `replace_match`;
- more than one statement per rule.
