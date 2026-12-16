# DatadogInstrumentation (DDI) Controller & Platform

This package implements the **DatadogInstrumentation (DDI) platform**: a shared
Cluster Agent controller that watches `DatadogInstrumentation` custom resources and
dispatches per-product events to pluggable **handlers**. It is a *platform* meant to
be extended by future teams. It currently supports Autodiscovery checks, logs,
and APM SSI through registered handlers.

- Components: `github.com/DataDog/datadog-agent/comp/instrumentation`
- Shared contract and conversion helpers: `github.com/DataDog/datadog-agent/pkg/clusteragent/instrumentation`
- Build tag: `//go:build kubeapiserver` (all component and shared contract files)
- CRD type: `github.com/DataDog/datadog-operator/api/datadoghq/v1alpha1.DatadogInstrumentation`
- GVR: `datadoghq.com/v1alpha1`, resource `datadoginstrumentations` (namespace-scoped)

## Why this exists

Customers configure workload-specific Datadog features (Autodiscovery checks, APM
SSI, AppSec) through pod annotations, container labels, or static Agent config.
Those approaches require workload/Agent rollouts, fail silently on bad input, and
each product reinvents its own targeting and validation. The DDI CRD replaces this
with one declarative, namespace-scoped resource per workload that:

- targets a single workload via `spec.targetRef` (1:1, bounded blast radius),
- carries product-specific config under `spec.config.<section>`,
- validates synchronously at admission (immediate feedback, no silent failures),
- reports per-product readiness back as Kubernetes status conditions.

Design references (read before non-trivial changes):
- RFC: [DatadogInstrumentation CRD for Workload-Scoped Product Enablement](https://datadoghq.atlassian.net/wiki/spaces/CONTP/pages/6564659495)
- [Autodiscovery Handler for DatadogInstrumentation](https://datadoghq.atlassian.net/wiki/spaces/CONTP/pages/6579552410)

## The CRD

Defined in the datadog-operator API module, **not** in this repo. Changing the
schema means bumping the `github.com/DataDog/datadog-operator/api` dependency; you
cannot edit the type here.

```yaml
apiVersion: datadoghq.com/v1alpha1
kind: DatadogInstrumentation
metadata:
  name: example
  namespace: default
spec:
  targetRef:                 # shared: one workload per CR, immutable after create
    apiVersion: apps/v1
    kind: Deployment
    name: my-service
  config:                    # each key is one product "section", owned by a handler
    checks: [...]
    logs: [...]
    apm:
      enabled: true
status:
  conditions:                # one condition per handler that acted
    - type: ChecksReady
      status: "True"
```

Shared fields (`spec.targetRef`, `status.conditions`) are the platform's concern.
Everything under `spec.config` is owned and defined by individual handlers.

## Package layout

### Platform core (product-agnostic)

| File | Responsibility |
|------|----------------|
| `pkg/clusteragent/instrumentation/types.go` | `Handler` interface, `EventType`, `HandlerStatus`, `ValidationError`, `DatadogInstrumentationGVR`. The platform contract. |
| `comp/instrumentation/controller/impl/controller.go` | Private controller: informer wiring, workqueue, reconcile loop, `lastSeen` cache, status writes. |
| `controller/impl/events.go` | `classifySectionEvent` (old/new to Create/Update/Delete/skip). |
| `pkg/clusteragent/instrumentation/events.go` | `DatadogInstrumentationFromObject` (typed/unstructured/tombstone to typed). |
| `controller/impl/status.go` | `updateStatusConditions`: first-writer-wins (per generation), conflict-retried write of one condition per `HandlerStatus`. |
| `pkg/clusteragent/instrumentation/conversion.go` | Unstructured/typed conversion helpers (the informer is dynamic/unstructured). |

The core imports nothing product-specific: only the CRD type, client-go, and
`pkg/util/log`. All product knowledge lives in handlers.

### `comp/instrumentation/` components

`controller/`, `checks/`, `logs/`, and `apm/` each follow the `def`/`fx`/`impl`
pattern. Each handler module registers itself in the `instrumentation_handlers` Fx
value group; the controller consumes the group directly, and `bundle.go` exposes it
as `common.Handlers` for the admission webhook. Both consumers sort handlers by
`Name()` because Fx does not guarantee group order. `bundle.go` also provides the
shared stores. Both reconciliation and admission use these
same instances.
`common/` contains the shared check, service-template, and APM stores, plus workload
targeting helpers. Checks and logs receive `ConfigWriter`; checks also receives
`ServiceTemplateWriter`. The bundle exposes these interfaces using the same store
instances supplied to readers. Keep store construction independent of handlers and
Autodiscovery to avoid dependency cycles.

The controller component owns its whole lifecycle and has no methods; its Fx
module invokes it so including the bundle is enough to run it. Its `OnStart` hook
checks the config gates and returns immediately, then a background goroutine waits
for the Kubernetes API client (`apiserver.WaitForAPIClient`), then for the CRD,
registers the informer, starts it, and runs reconciliation. Its `OnStop` hook cancels
that goroutine and waits for it, including any in-flight reconcile, within the Fx stop
deadline. Component construction must not contact the API server: Fx starts
components before the start command creates the API client. The checks handler
reads EndpointSlice support with `apiserver.UseEndpointSlicesCached()`, which never
blocks: it returns the result the start command caches when it calls
`apiserver.UseEndpointSlices()`, and true until then.

## How reconciliation works

1. Informer events enqueue the CR key. Updates where `metadata.generation` is
   unchanged are skipped (status-only updates, resyncs).
2. `reconcile(key)` loads the current CR from the lister and the previously
   reconciled CR from the in-memory `lastSeen` map.
3. For each handler, `classifySectionEvent` compares `handler.HasSection(old)` vs
   `handler.HasSection(new)`:

   | HasSection(old) | HasSection(new) | Event |
   |---|---|---|
   | false | true | `EventCreate` |
   | true | true | `EventUpdate` |
   | true | false | `EventDelete` |
   | false | false | skip |

   One CR update can produce different events for different handlers. On a delete
   event the handler receives the **old** CR (the new one is gone).
4. `handler.Handle(ctx, event, cr)` returns a `HandlerStatus`. A handler error
   aborts the reconcile and requeues (rate-limited, up to `maxRetries=3`).
5. `setLastSeen` records the new state for next round.
6. `updateStatusConditions` sets one condition per non-empty `HandlerStatus.Type`,
   stamped with the reconciled CR's generation (see Multi-replica semantics).

### Multi-replica semantics (important)

**Handlers run on every replica**, and every replica attempts the status write. The
first replica to write a generation's conditions wins; the others skip:

- If the informer's cached CR already has every condition at this generation, no
  API call is made.
- Otherwise the CR is fetched live and checked again (the cache can lag another
  replica's write), then written with that `resourceVersion`. A concurrent write
  makes it fail with a conflict; the retry re-fetches, sees the conditions, and skips.
- If the live CR has a newer generation, the write is skipped; that generation's
  reconcile writes its own status.
- Consequence: status reflects whichever replica wrote first. A handler result that
  differs between replicas for the same generation is not reflected. Conditions are
  not rewritten until the generation changes.
- The platform does not elect a leader. A handler with cluster-wide side effects
  (creating k8s objects, calling external APIs) must make them idempotent across
  replicas or coordinate them itself.

### Idempotency

`Handle` must be idempotent. The controller may deliver duplicate events for the
same change (resyncs, requeues).

## Validation webhook

`pkg/clusteragent/admission/validate/datadoginstrumentation/webhook.go` is a
validating admission webhook that shares the same handler list as the controller and
validates in ordered stages:

1. `targetRef` immutability (Update only).
2. Unique `targetRef` per namespace.
3. Target compatibility: for each handler where `HasSection` is true, reject if
   `SupportsTarget(targetRef)` is false.
4. Product validation: `handler.Validate(cr)`; any `ValidationError` rejects.

Because the webhook and controller share the handler list, your handler's
`Validate` and `SupportsTarget` are the single source of truth for both admission
and reconcile.

## Extending the platform: building a new handler

### 1. Add the CRD section (operator API)
Add `spec.config.<yours>` to the type in the datadog-operator API module and bump
`github.com/DataDog/datadog-operator/api` in `go.mod` (`dda inv tidy`). The schema
cannot be defined in this repo.

### 2. Implement the `Handler` interface
Create a component under `comp/instrumentation/<yours>/` (`//go:build kubeapiserver`) and implement all methods:

```go
type Handler interface {
    Name() string                                                  // unique, stable
    HasSection(*datadoghq.DatadogInstrumentation) bool             // does the CR carry my section?
    SupportsTarget(autoscalingv2.CrossVersionObjectReference) bool // target kinds I accept
    Handle(context.Context, EventType, *datadoghq.DatadogInstrumentation) (HandlerStatus, error)
    Validate(*datadoghq.DatadogInstrumentation) []ValidationError  // synchronous admission checks
}
```

Contract:
- `HasSection` must be a pure, cheap predicate on the CR (e.g.
  `len(cr.Spec.Config.Checks) > 0`). It drives event classification in *both* the
  controller and the webhook.
- `Handle` must be idempotent and handle all three `EventType`s, including
  `EventDelete` (clean up whatever the earlier events created). Return a
  `HandlerStatus` with a stable `Type` that becomes the CR status condition. Return
  an `error` only for transient failures worth a rate-limited requeue; prefer a
  false status for product-level failures you do not want retried.
- `Handle` runs on every replica; keep cluster-wide side effects safe to repeat
  (see Multi-replica semantics).
- `Validate` returns `ValidationError`s keyed to the offending field for good
  `kubectl` feedback.

How a handler applies its config (delivering to Node Agents, mutating pods, etc.) is
entirely handler-specific. The platform only dispatches events and records status.

### 3. Register the handler

Add the component's Fx module to `bundle.go`, and register the handler in the value
group from its `Provides`:

```go
type Provides struct {
    Comp    yours.Component
    Handler instrumentation.Handler `group:"instrumentation_handlers"`
}
```

Add shared dependencies to the component's `Requires` struct. Registering once covers both reconcile and admission; keep the controller
implementation independent of product components.

## Wiring / entry points

| Concern | Location |
|---------|----------|
| Controller lifecycle (config gates, API client and CRD wait, start/stop) | `comp/instrumentation/controller/impl/constructor.go`, `crd.go` |
| Handler registration (value group) and shared stores | `comp/instrumentation/bundle.go` |
| Validating webhook | `pkg/clusteragent/admission/validate/datadoginstrumentation/webhook.go` |

## Configuration & gating

- `admission_controller.enabled` **and** `admission_controller.validation.enabled`
  must be true; the controller component does not start otherwise.
- `instrumentation_crd_controller.enabled` (default `false`, declared in
  `pkg/config/schema/yaml/core_schema.yaml`) gates the controller, the webhook, and related
  node-agent wiring.
- The controller starts only after the DDI CRD exists in the cluster
  (`waitForInstrumentationCRD` retries with backoff; a missing CRD is not fatal).

## Testing

Run `dda inv test --targets=./comp/instrumentation/...` (the
`kubeapiserver` tag is applied automatically). Core tests use a `dynamic/fake`
client. When adding a handler, cover event classification for your section
(Create/Update/Delete/skip), idempotent re-apply, delete cleanup, `Validate`
rejections, and `SupportsTarget` for each kind you accept and reject.

## Gotchas

- Handlers run on all replicas, and the first replica to write a generation's status
  wins. Status for a generation is not rewritten later, even if a handler result changes.
- `Handle` must be idempotent; duplicate events are expected.
- `HasSection` drives event dispatch in both the controller and the webhook. A wrong
  predicate silently drops events.
- `targetRef` is immutable and unique per namespace, enforced only at the webhook.
- The CRD schema lives in the operator module, not here.
- The informer is dynamic/unstructured; always convert via
  `DatadogInstrumentationFromObject` and handle the tombstone case (the helpers do).
