---
name: e2e-audit
description: Judge whether proposed or existing Agent behavior belongs in a new-e2e, binary, integration, or unit test. Use when asked "does this need E2E?", "can this E2E suite move to an integration or binary test?", or to review the test level of a suite. Not for writing tests (write-test, write-e2e).
allowed-tools: Read, Glob, Grep, Bash
argument-hint: "<behavior description> | <path-to-test-file-or-dir> [more paths...]"
model: sonnet
---

Decide whether assertions about proposed or existing Agent behavior belong in
a full `new-e2e` test, a binary test, an integration test, or a unit test.
Produce only verdicts, or the check that owns a question, with their rationale.
Never edit, move, or delete tests.

**Owning team:** `@DataDog/agent-devx`

## Criteria

Read `doc/guidelines/testing/test-categories.md` before classifying anything.
It defines what each test category owns, the questions that decide between
them, and when running the same assertion across multiple levels is worth
keeping. Put each assertion in the cheapest category that still catches its
failure.

The doc defines four test categories — **Unit**, **Integration**, **Binary
test**, and **E2E** — and this skill maps directly to them. **Binary test** is
backed by the `rules_itest` harness documented in
`doc/guidelines/testing/test-categories.md`: classify an assertion there when
it needs only the built binaries running on one machine with a local
configuration and fakeintake, and none of the E2E boundaries (installed
package, service manager, root or a specific kernel, cloud API, orchestrator,
or hard-coded system paths that lack a configuration override — a path that
can be redirected with a configuration override while preserving the failure
can still be a binary test). A question the doc assigns to its other checks,
such as package size, gets no verdict: name the check that owns it.

## Procedure

### Proposed behavior

1. List the observable claims that the proposed test would assert.
2. For each assertion, state the failure it is intended to catch.
3. Identify the smallest environment that preserves each failure mode: the
   components it must keep real, and whether they depend on the deployed
   platform.
4. Classify each assertion using the per-assertion entries in Output: a
   test-level verdict (naming the real boundary lost at a lower level when E2E
   is justified, or the binaries for a binary test), **Uncertain** (naming the
   missing evidence or boundary), or **No verdict — owned by `<check>`**
   (naming the owning check).
5. Derive the overall verdict from the non-check assertions using the broadest
   real boundary (`E2E justified` > `Should be a binary test` > `Should be an
   integration test` > `Should be a unit test`):
   - Exclude assertions owned by another check; when every assertion is owned by
     another check, give no overall verdict and name those checks.
   - If any assertion is **Uncertain** and resolving it could raise the overall
     verdict (that is, no other assertion already establishes `E2E justified`),
     return **Uncertain** as the overall verdict and list the missing evidence
     or boundaries. When another assertion already establishes
     `E2E justified`, keep **E2E justified** as the overall verdict and still
     surface each uncertain assertion separately so callers resolve it before
     routing it.
   - When assertions span multiple classifications, state the overall verdict
     and note the split so callers can route each assertion without re-auditing.

### Existing tests

1. Resolve every concrete suite. For directories, find all `*_test.go` files.
   Follow shared suites, setup code, helpers, and provisioners rather than
   judging files in isolation.
2. Read each test and subtest, including setup, gating, environment updates,
   and cleanup. Inspect the production code it exercises before deciding that
   an assertion can be tested at a lower level.
3. Inventory the observable claims in each test. Include implicit claims from
   setup and lifecycle operations, and group checks that cover the same
   contract.
4. For each assertion, state the failure it catches, identify the smallest
   environment that preserves that failure (the components it must keep real,
   and whether they depend on the deployed platform), note equivalent
   lower-level coverage, and classify it using the criteria doc.
5. Give the suite-level verdict:
   - If any assertion is E2E justified, the suite remains E2E; name the
     assertion and boundary that determine this verdict.
   - If none is, recommend a binary, integration, or unit test from the
     broadest classified assertion. When every question belongs to another
     check, give no suite verdict and name those checks.
6. Recommend running suitable assertions at a lower level as well when that
   would provide faster PR feedback, more deterministic failures, or easier
   debugging, even if the suite initially remains E2E. Running the same
   assertion at multiple levels (for example, in both a binary test and E2E) is
   acceptable only when the assertion logic is defined once and shared across
   both loops rather than duplicated into separate implementations (see
   `doc/guidelines/testing/test-categories.md` § Layered coverage).
7. After accounting for that lower-level coverage (unit, integration, and
   binary tests), identify the failure modes and real boundaries that only the
   E2E test preserves. If nearly all material assertions are covered lower down
   and no meaningful E2E-only boundary remains, recommend removing the E2E
   test — after proving coverage equivalence with a failure probe (for any
   downgrade) and, during the initial binary-test rollout, confirming the
   replacement is stable and flake-free in the dedicated `main` CI job. Weigh its residual value against runtime,
   provisioning, flakiness, and maintenance cost; do not assume all cost is
   paid only once at suite setup.
8. When reviewing several suites, briefly note redundant provisioners or
   equivalent coverage that could be consolidated.

For large reviews, inspect files in parallel if possible, then verify and
synthesize the results.

## Output

Classify each assertion with one of these per-assertion entries:

- **E2E justified** — name the deployed-system boundary that would be lost at a
  lower level.
- **Should be a binary test** — name the binaries involved (for example `agent`,
  or `agent` and `trace-agent`), since the `rules_itest` harness declares the
  binaries each `service_test` runs (see
  `doc/guidelines/testing/test-categories.md#binary-test`).
- **Should be an integration test**
- **Should be a unit test**
- **Uncertain** — name the missing evidence, assertion detail, or boundary
  needed to classify it.
- **No verdict — owned by `<check>`** — name the check from
  `test-categories.md` § Other checks that owns the question (for example,
  `artifact verification (static quality gates)` or `static checks`).

Give each assertion its own entry—never fold an uncertain or other-check item
into another verdict—so callers (`write-test` and `write-e2e`) can route every
assertion reliably.

For proposed behavior, classify each expected assertion and return an overall
verdict derived from the non-check assertions by broadest real boundary
(`E2E justified` > `Should be a binary test` > `Should be an integration test`
> `Should be a unit test`), with a short reason naming the deciding boundary
and summarizing any split across lower levels or other checks. If every
assertion is owned by another check, give no overall verdict and name those
checks. If any assertion is **Uncertain** and resolving it could raise the
overall verdict, return **Uncertain** as the overall verdict with the missing
evidence; if another assertion already establishes `E2E justified`, keep
**E2E justified** and list the uncertain assertion separately.

For existing tests, classify each material assertion and return one verdict per
concrete suite, naming the assertion and boundary that determine it. State what
the E2E test uniquely validates after accounting for lower-level coverage, or
say that no material E2E-only boundary remains. When several assertions differ,
use a concise table with these columns: assertion, failure caught, smallest
environment, and classification. Add only material uncertainty, lower-level
candidates, or consolidation opportunities.

### Examples

**Input:** Verify that installing the Agent package creates a running service
with the expected permissions and that data reaches fakeintake after a reboot.

**Output:** **E2E justified** — The package installation, service lifecycle,
permissions, reboot, and forwarding path are the behavior under test; a
lower-level test would not preserve those deployed-system boundaries.

**Input:** Verify that the assembled Agent components transform a payload and
send it to a local fakeintake.

**Output:** **Should be an integration test** — A locally assembled component
graph and fakeintake preserve the component wiring and payload boundary without
provisioning remote infrastructure.

**Input:** Verify that `agent config` prints the configuration the running
Agent merged from `datadog.yaml` and `DD_*` environment variables.

**Output:** **Should be a binary test** (`agent`) — The CLI and the running
`agent` binary must both be real, talking over the Agent's IPC, but nothing
needs the installed package, service manager, root, or a cloud host: the built
`agent` binary started with a local configuration on one machine under
`rules_itest` preserves the failure.

**Input:** Verify that the configuration parser rejects a negative timeout and
applies the default when the field is absent.

**Output:** **Should be a unit test** — This is isolated parsing and validation
logic that does not require a real component graph, process, or external
dependency.

**Input:** Verify that the installed Agent package stays under its size limit.

**Output:** **No verdict — owned by artifact verification (static quality
gates)** — package size is checked by artifact verification, not by a test
category.

**Input:** Verify that the new proxy setting works as expected.

**Output:** **Uncertain** — missing assertion and boundary: specify whether
this checks URL parsing, component config wiring against a local proxy, or
traffic routing from the installed Agent service.

**Input (mixed proposed behavior):** Verify that `agent config` prints the
configuration the running Agent merged from `datadog.yaml` and `DD_*`
variables, that invalid settings in `datadog.yaml` reach fakeintake as health
issues without leaking their values, and that the installed Agent package stays
under its size limit.

**Output:**

| Assertion | Failure caught | Smallest environment | Classification |
| --- | --- | --- | --- |
| `agent config` prints config merged from `datadog.yaml` and `DD_*` | CLI or running Agent IPC/config-sync mismatch | Built `agent` binary on one machine with local config | **Should be a binary test** (`agent`) |
| Invalid settings in `datadog.yaml` reach fakeintake as health issues without leaking values | Config, schema, healthplatform, or forwarder disagreement | In-process Fx component graph + local fakeintake | **Should be an integration test** |
| Installed Agent package stays under its size limit | Package size regression | Build artifact metadata | **No verdict — owned by artifact verification (static quality gates)** |

**Overall verdict:** **Should be a binary test** (`agent`) — the `agent config`
assertion requires the built `agent` binary talking over IPC under
`rules_itest`. Route the invalid-config assertion to an integration test, and
leave package size to artifact verification (static quality gates).

Do not propose implementation changes unless the user asks for them.
