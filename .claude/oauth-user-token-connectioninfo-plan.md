# Plan: carry the user's OAuth token in ConnectionInfo as OAUTH2_USER_TOKEN

POC PRs updated by this plan:
- ddoghq/dd-source#204722 (backend)
- DataDog/datadog-agent#60705 (runner)
- ddoghq/web-ui#51571 (no change expected)

## Why

- `http.request` gets no new user-facing inputs for OAuth (Gabriel's criterion). The token
  travels with the task's connection, like every other connection credential.
- The Agent runner gets its own credentials type, `OAUTH2_USER_TOKEN`, distinct from the
  standalone runner's types (`OAUTH2_AUTHORIZATION_CODE = 3`, `OAUTH2_CLIENT_CREDENTIALS = 4`)
  and from its secret-input contract (`encryptedCredentials` with `requestHeaders`,
  dd-source#185067). No shared field names between the two runners.
- Fixes a mismatch: #204722 sends `TOKEN_AUTH`, so #60705's `OAUTH2_USER_TOKEN` handling
  never runs. dd-source has no value 6 yet.

## Target shape of a task

```
ConnectionInfo{
  connection_id:    <execgroup target with embeddedConnectionId>,
  runner_id:        <runner>,
  credentials_type: OAUTH2_USER_TOKEN,                       // 6
  tokens:           base URL, headers, parameters (no secret)
  tokens_v2: [{
    name_segments: ["headers", "Authorization"],
    sealed: { encrypted_value, encryption_context_id, key_type },
  }],
}
```

`http.request` inputs carry no token and no `encryptedCredentials` / `encryptionContext`.

## Checked already

`tokenendpoint.RunnerTarget` drops the embedded connection, so sign-in and refresh through
the runner never carry the OAuth connection. The runner never needs an `OAUTH2_USER_TOKEN`
connection without a token. That fallback can go.

## Changes

### Protos (same field numbers in both repos)

1. dd-source `domains/actionplatform/proto/private_actions/private_actions.proto`:
   - `CredentialsType`: add `OAUTH2_USER_TOKEN = 6`.
   - `ConnectionTokenV2.source`: add `Sealed sealed = 6;` with
     `message Sealed { string encrypted_value = 1; string encryption_context_id = 2; string key_type = 3; }`.
   - Regenerate the Go, Python and TS outputs the repo checks in.
2. datadog-agent `pkg/proto/datadog/privateactionrunner/private_actions.proto`: the same
   `Sealed` source (value 6 already exists in #60705). Regenerate `private_actions.pb.go`.

### dd-source (#204722)

3. Carry the sealed token from the execution service to the courier queue without using
   inputs. Add a field to `ExecuteInfo` (`domains/workflow/proto/actions`), for example
   `sealed_connection_token { encrypted_value, encryption_context_id, key_type }`. It must
   never be logged or stored in clear. It's already sealed, but keep it out of logs anyway.
4. `execution/runner_oauth.go`, `injectRunnerOAuthCredentials`: keep token lookup, refresh
   and `prepareRunnerEncryption`. Seal the bare header value (`Bearer <token>`), not the
   `requestHeaders` JSON. Write it to the new `ExecuteInfo` field instead of calling
   `mergeEncryptedCredentials`. Delete `runnerSecretInputs`, `runnerHeader` and the
   inputs merge.
5. `taskstore/courier_task_queue.go`, `cloudOAuth2EmbeddedConnectionInfo`:
   - set `CredentialsType_OAUTH2_USER_TOKEN`;
   - keep base URL, headers and parameters in `tokens`;
   - add the `Sealed` `tokens_v2` entry for `headers/Authorization` from the `ExecuteInfo`
     field;
   - for `http.request`, refuse when that field is empty (replaces the
     `encryptedCredentials` inputs check). `prepareEncryption` stays allowed without it.
6. Unchanged: `oauth/runner_exchange.go` and `oauth/tokenendpoint` (raw mode through
   `partransport`, with its own sealed inputs and `encryptResponseTo`). Bits MCP is
   unchanged too.
7. Tests: update `runner_oauth_test.go`; add a courier queue test for the
   `OAUTH2_USER_TOKEN` connection info (sealed entry present, refused when missing, no
   token in the inputs).

### datadog-agent (#60705)

8. `credentials/resolver/credentials_resolver.go`:
   - inject the encryption store into the resolver (wired in `bundles/registry.go` and
     `registry_kubeapiserver.go`, as the HTTP bundle is);
   - in `resolveConnectionTokensV2`, open a `Sealed` source with
     `encryptioncontext` (single-use key), giving a plain token;
   - `case OAUTH2_USER_TOKEN`: require a base URL and exactly one sealed
     `headers/Authorization`, and fail without it. Return `PrivateCredentials` of type
     `UserOAuth2TokenAuthType` with the header and `HttpDetails`;
   - a `Sealed` source on any other credentials type fails.
   - Check that the runner-credential `allowed_actions` checks don't apply to `Sealed`
     entries (they're task-scoped, not catalog entries).
9. `bundles/http/request.go`:
   - remove `addSecretHeaders` and the default-mode `encryptedCredentials` /
     `encryptionContext` support (restore #60608's behavior: raw mode only);
   - `UserOAuth2TokenAuthType`: apply the Authorization header from the credential only
     when the URL is on the base URL host (existing check), and keep refusing a plain
     `Authorization` input;
   - remove the "no token means no-auth, skip base URL check" fallback;
   - keep the redirect checks on every hop.
10. `bundles/http/raw_request.go`: in raw mode, the same `OAUTH2_USER_TOKEN` rule (token
    only to its base URL host, no plain `Authorization`). The raw `encryptedCredentials`
    for `partransport` stays as is.
11. Tests: drop `secret_inputs_test.go`'s default-mode cases. Add resolver tests (sealed
    opened once, wrong context, missing entry, sealed on another type) and `http.request`
    tests for `OAUTH2_USER_TOKEN` (sent on host, refused off host or through a redirect,
    plain `Authorization` refused).
12. Run `dda inv test --targets=./pkg/privateactionrunner/...` and
    `dda inv linter.go --targets=./pkg/privateactionrunner/...`, and `bazel run //:gazelle`
    if files or imports change.

### web-ui (#51571)

13. No change expected. The connection picker and the "Token endpoint runner" field don't
    depend on how the token reaches the runner.

## PR descriptions

14. Update #204722 and #60705:
    - the token travels in `ConnectionInfo` as `OAUTH2_USER_TOKEN` with a `Sealed`
      `tokens_v2` entry, not in `http.request` inputs;
    - list the proto changes in both repos and say they must stay in sync;
    - #60705 functional table: drop the "default mode opens secret inputs" and "no token
      means no-auth" rows; add "OAUTH2_USER_TOKEN connection sends its sealed token only to
      its base URL host";
    - state that the standalone runner's contract is unchanged and not reused.

## Unchanged limitations (keep in the PR descriptions)

- Two tasks per call (`prepareEncryption`, then the request); Decision 2 removes them.
- The `prepareEncryption` key lives in one runner process (replicas, agent-tag targets).

## Open questions

- Is `ConnectionInfo` covered by the task's `SignedEnvelope`? The sealed token is safe
  either way, but the base URL next to it should be signed.
- Should the standalone runner adopt the same `Sealed` source later, or stay on secret inputs?
