# Tier-B tag-enrichment integration harness (proof of concept)

This package is a working proof of concept for replacing the tag-assertion part of
the Kubernetes containers E2E suite with a fast, in-process integration test. See
`docs/dev/k8s-e2e-lightweight-alternatives.md` for the full rationale.

## What it does

It wires the **real** agent tagging pipeline in-process and asserts the metrics
(and their tags) that reach an **in-process fakeintake** — the same end-state the
containers E2E suite asserts, but with no cluster, VM or container runtime.

```
workloadmeta (seeded)  →  tagger  →  aggregator → serializer → forwarder  →  fakeintake
     FAKE boundary          REAL        REAL         REAL        REAL          FAKE intake
```

Only the two cluster boundaries are faked: workloadmeta entities are seeded
directly (standing in for the kubelet/apiserver collectors), and the Datadog
intake is the in-process fakeintake. Everything between them is production code,
including the real HTTP forwarder (the logs show `200 OK` posts to
`/api/v2/series`).

- `harness.go` — the reusable `Harness` (`NewHarness` with config overrides,
  `Seed`, `EmitGauge`, `EmitGaugeWithCardinality`, `Flush`, `Intake`,
  `WaitForTags`).
- `nginx_test.go` — ports the container-entity tag assertions of `TestNginx`
  (`test/new-e2e/tests/containers/k8s_test.go`) and reuses the E2E `assertTags`
  regex semantics verbatim.
- `config_test.go` — proves agent **config changes change behavior** observable at
  the intake: same workload, same metric, different config → different tags.

## Config impact

Because the harness uses the real config component and the real tagger/forwarder
read it, `NewHarness(t, overrides)` makes config-driven behavior directly
testable. `config_test.go` demonstrates two knobs:

- `checks_tag_cardinality`: `high` keeps per-container tags (`container_id`,
  `display_container_name` → 14 tags); `low` drops them (→ 9 tags).
- `kubernetes_pod_labels_as_tags`: a pod label surfaces as a tag on the metric
  only when the config maps it (`owner_team:contp` present ⇔ mapped).

```bash
bazel test //test/integration/tagenrichment:tagenrichment_test \
  --test_output=all --test_arg=-test.v --test_arg=-test.run=TestConfig
```

## Running it

Passing proof of concept (runs in ~6s):

```bash
bazel test //test/integration/tagenrichment:tagenrichment_test \
  --test_output=all \
  --test_arg=-test.run=TestNginxTagsReachIntakeThroughRealPipeline
```

Falsifiability / mutation check — proves the harness really distinguishes a
present tag from an absent one. It asserts a tag the correct pipeline never
produces, so it is **expected to FAIL**. It is skipped in CI and only runs when
the env var is set:

```bash
bazel test //test/integration/tagenrichment:tagenrichment_test \
  --test_output=all \
  --test_arg=-test.run=TestFalsifiability_WrongTagFails \
  --test_env=RUN_TAGENRICHMENT_MUTATION=1 \
  --nocache_test_results
```

When run, it fails with output that lists every tag the pipeline actually
produced and the one bogus expected tag as "missing" — confirming the assertion
reads real intake data and is not a no-op.
