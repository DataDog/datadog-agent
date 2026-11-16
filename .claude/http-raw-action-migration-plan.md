# Plan: move raw mode from http.request to a new raw HTTP action

Goal: create a new action for Datadog-driven HTTP through a runner, move every raw-mode
caller to it, then remove the raw fields from `com.datadoghq.http.request`.

Proposed name: `com.datadoghq.http.rawRequest`. It stays in the `com.datadoghq.http`
bundle on purpose, for three reasons:
- Execution policies govern HTTP actions by the `com.datadoghq.http` prefix
  (`policyevaluation/integration_registry.go`, `INTEGRATION_NONE`, field mappings `verb`
  and `url`). The new action gets HTTP-scope policies for free. This only holds if it keeps
  the input names `verb` and `url`.
- The Agent's credentials resolver treats `com.datadoghq.http` as the HTTP bundle
  (`credentials_resolver.go`, `actions_adapter.go`).
- Runner allowlists usually say `com.datadoghq.http.*` (schema default), so runners
  allow it without a config change.

## Who uses raw mode today (dd-source main + open PRs)

| Where | What | Status |
| --- | --- | --- |
| `domains/web-integrations/libs/go/partransport/transport.go` | `RequestFQN = "com.datadoghq.http.request"`, sends `responseMode: raw`, `encryptResponseTo` | merged (#194070) |
| mcpproxy, account-service, accountauth, oauth-client | go through `partransport` only | merged |
| #204722 `oauth/tokenendpoint`, `runner_exchange.go` | go through `partransport` | open POC |
| `wf-actions-worker/.../com.datadoghq.http/actions/request.ts` + `manifest.gen.json` (+ graphql manifest) | raw inputs and outputs declared on http.request; the worker refuses raw mode | merged (#194062, #194063) |
| `policies/runnerauth/aliases.go` | `prepareEncryption` is authorized through `http.request` | merged (#194063) |
| `deploy/k8s/values/apps/wf-actions-server/values-authz.yaml` | mcpproxy, account-service and oauth-client may enqueue `http.request` + `prepareEncryption` | merged (#194064) |
| datadog-agent `bundles/http/raw_request.go`, `request.go` | raw mode inside http.request | #60608 draft, also in #60705 |
| ddbuild Agent runners (`apps-on-prem-agent-runner`) | run the #60608 image | deployed POC |

Not affected: the standalone runner (no raw mode on main; #185067 is secret inputs only).

## Order

The new action must exist everywhere before callers switch, and callers must switch before
the old fields go.

### Step 1: add the new action (no caller yet)

datadog-agent (rework #60608, "feat(par): raw HTTP action for Datadog services"):
1. `bundles/http/entrypoint.go`: register `"rawRequest": NewHttpRawRequestAction(cfg).WithEncryptionStore(...)`.
2. Move the raw path out of `request.go` into its own handler (`raw_request.go` already holds
   most of it): its own `RawRequestInputs` (`verb`, `url`, `requestHeaders`, `bodyBase64`,
   `encryptResponseTo`, `encryptionContext`, `encryptedCredentials`) and
   `RawRequestOutputs` (`status`, `headers`, `bodyBase64`, `encryptedBody`, `bodyTruncated`).
   No `responseMode` input: the action is always raw.
3. Keep every raw-mode guarantee: no templates, no redirects followed, every status
   returned, 8 MiB body cap, runner allowlist, connection headers and credentials only on the
   base URL host, `OAUTH2_USER_TOKEN` token only on its host.
4. Move redirect and allowlist helpers shared by both actions into a common file.
5. Tests: move `raw_request_test.go` to the new action. Add a test that
   `com.datadoghq.http.*` allows it and `com.datadoghq.http.request` alone does not.

dd-source (new PR, "[actionplatform] Add com.datadoghq.http.rawRequest for runner traffic"):
6. Worker bundle: `actions/raw-request.ts` that always fails with "only supported on a Private
   Action Runner" (the same message as today's raw guard), plus its manifest entry and
   regeneration. Mark it hidden from the catalog and the Workflows / App Builder UI, using the
   mechanism `prepareEncryption` uses (check the manifest generator for the exact flag).
7. `shared/libs/go/actions/names.go`: `HTTPRawRequestAction = "com.datadoghq.http.rawRequest"`.
8. `policies/runnerauth/aliases.go`: `prepareEncryption` is also authorized through
   `HTTPRawRequestAction`.
9. `values-authz.yaml`: add `com.datadoghq.http.rawRequest` next to `com.datadoghq.http.request`
   for mcpproxy, account-service and oauth-client. Keep `http.request` until step 3.
10. Execution-policy tests: an HTTP-scope policy (verb + domain) applies to `rawRequest`, and a
    policy listing only `http.request` by FQN doesn't grant it.

### Step 2: switch the callers

11. `partransport/transport.go`: `RequestFQN = actions.HTTPRawRequestAction`. Drop
    `responseMode` from the inputs. Update `transport_test.go`.
12. #204722: no code change, since tokenendpoint uses `partransport`. Check its tests and the
    execution check that refuses an `http.request` without `encryptedCredentials`; it must
    apply to `http.request` only.
13. ddbuild runners: build an Agent image from the reworked #60608/#60705 and pin it in
    `apps-on-prem-agent-runner/config/k8s/BUILD.bazel`. Execution policies on org 2 that list
    `http.request` by FQN need `rawRequest` added.
14. Deploy order: runners with the new action first, then wf-actions-server authz, then the
    `partransport` callers. An old runner refuses an unknown action, so the order matters.

### Step 3: remove raw mode from http.request

dd-source:
15. `request.ts`: drop `responseMode`, `bodyBase64`, `encryptResponseTo` and the raw guard.
    Drop `encryptedCredentials` and `encryptionContext` too, because the user OAuth plan moves
    the token into `ConnectionInfo`. Regenerate the http and graphql manifests.
16. `values-authz.yaml`: remove `com.datadoghq.http.request` from the three services if
    nothing else of theirs uses it (verify: today only `partransport` does).
17. `aliases.go`: decide whether `prepareEncryption` still needs the `http.request` alias.
    With `ConnectionInfo`, the user OAuth step still runs `prepareEncryption` for
    `http.request`, so keep it.

datadog-agent:
18. `request.go`: remove `ResponseMode`, `BodyBase64`, `EncryptResponseTo`,
    `EncryptionContext`, `EncryptedCredentials`, `validateResponseMode` and `isRawMode`.
    Remove the raw outputs. `http.request` is back to main's inputs, plus the redirect checks
    on every hop.

## Coordination

- "Design POC plan and PR" is reworking #60705 and #204722 for `OAUTH2_USER_TOKEN` right now.
  #60705 touches the same files (`request.go`, `raw_request.go`). Agent-side step 1 has to come
  after that, or be done by the same session.
- Branch order suggestion: rework #60608 into the new action, then rebase #60705 on it.
  #60705 then carries only the `OAUTH2_USER_TOKEN` work.

## Open questions

- Name: `com.datadoghq.http.rawRequest`, or something like `forwardRequest`?
- The manifest flag that hides an action from the catalog and the UI: which one?
- Should the standalone runner get the same action later, for BYO MCP through it?
