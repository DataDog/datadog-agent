# PAR runner encryption key: implementation plan (v1)

Status: 2026-12-03. Companion to the ADR "Delivering secrets to a verified Private
Action Runner" (Confluence 7491455956), option 2.

## Summary

Each self-enrolled Private Action Runner gets an HPKE P-256 encryption key pair, separate
from its ES256 identity key. The runner generates the pair itself, when it enrolls or, for
runners enrolled before this change, on its first start after the upgrade. It stores the
private key next to the identity key: in the identity file on the Agent, and in the
`private-action-runner-identity` Secret on the Cluster Agent, which the leader writes and
every replica reads. On each start the runner (on the Cluster Agent, only the leader)
registers the public key with a new OPMS endpoint, authenticated by its usual runner JWT,
which is signed with the identity key. wf-actions-server stores the public key in
`on_prem_runners`, seals OAuth tokens to it with HPKE when it queues a task, and refuses
to send secrets to a runner with no registered key. Customers do nothing, there is no
rotation in v1, and the design carries over unchanged when runners move to WIF.

## Decisions

| # | Decision | Why |
|---|---|---|
| D1 | The runner always generates the key pair. Customers never provide it. | Customer-managed keys (option 7) were rejected for onboarding cost. |
| D2 | The private key is stored with the identity key: the identity file on the Agent, the identity Secret on the DCA. | Nothing new to protect. Every DCA replica reads the same Secret, so any replica can decrypt. |
| D3 | The public key is registered only through a new authenticated OPMS endpoint, on every start. Enrollment requests are unchanged. | One code path for new and existing runners, and for WIF. The identity-signed runner JWT authenticates it. |
| D4 | The identity key never decrypts; the encryption key never signs. | No identity key used as an encryption key. |
| D5 | wf-actions-server refuses to send secrets to a runner with no registered key. Never plaintext. | Old Agents and runners mid-upgrade fail closed, with a clear error. |
| D6 | v1 covers self-enrolled runners only (`self_enroll: true`, the default). Runners whose identity comes from config (`urn` and `private_key` set by hand) get no encryption key, so OAuth is refused for them. | Those runners persist nothing today. See "Resolved questions". |
| D7 | No rotation in v1. The key changes only when the runner re-enrolls, which creates a new runner. | Keeps v1 small. The key ID in the wire format leaves room to add rotation later. |

## Key format

- Suite: HPKE DHKEM(P-256), HKDF-SHA256, AES-256-GCM. It is the existing
  `hpke-p256-hkdf-sha256-aes256gcm` suite (`libs/encryptioncontext/decrypt.go:15`), so
  wf-actions-server reuses its sealing code.
- A new key type, `hpke-p256-hkdf-sha256-aes256gcm-runner-key`, in the task's
  `encryptionContext`. Its `encryptionContextId` is the key ID.
- A new HPKE `info`: `dd-par-runner-key-secret-input`. It is separate from the per-task
  info and the raw-response info.
- Key ID: the RFC 7638 JWK thumbprint (SHA-256, base64url) of the public key.
- At rest: the private key is a base64url JWK, the same encoding as `private_key`.

## Runner side (datadog-agent)

1. **Key package** (`pkg/privateactionrunner/libs/runnerkey`). It generates the key,
   encodes and decodes the stored form, computes the thumbprint, and exposes the public
   key as a JWK.
2. **Enrollment** (`enrollment/enrollment.go`, `workload.go`). `SelfEnroll`,
   `SelfEnrollApiKeyOnly` and the workload-token path generate the encryption key and
   return it in `Result`. A new identity always comes with a new key.
3. **Storage** (`enrollment/storage.go`, `k8s_secret.go`):
   - `PersistedIdentity` gains `encryption_private_key`. The Secret gains the same field.
   - `persistIdentityToFile` and `writeIdentitySecret` write it from `Result`.
   - Reads treat it as optional, because older identities don't have it.
   - New `IdentityStorage.PersistEncryptionKey(ctx, key)` for backfill. It updates only
     that field: a read-modify-write of the file, or a get-then-update of the Secret. On
     the DCA it runs on the leader only. RBAC already allows this (see Resolved questions).
4. **Startup** (`comp/privateactionrunner/impl/privateactionrunner.go`, `getRunnerConfig`):
   - Load the key from the persisted identity.
   - If it is missing:
     - Agent, or DCA leader: generate a key and call `PersistEncryptionKey`.
     - DCA follower: start without a key. The key store reloads from the Secret on demand,
       when a task names a key ID it doesn't have.
   - Runners whose identity comes from config: no key (D6).
   - Expose the key on `parconfig.Config`.
5. **Registration** (`opms/opms.go`):
   - `RegisterEncryptionKey(ctx, publicJWK, keyID)` sends a POST with the runner JWT.
     It also adds an `encryption_key_id` claim through `extraClaims`.
   - It runs once at startup in the background, with retries and backoff, and never
     blocks task polling. On the DCA, only the leader calls it.
   - While OPMS doesn't serve the endpoint yet, a 404 is logged at debug level and not
     retried.
6. **Decryption** (`libs/encryptioncontext/decrypt.go`):
   - `Decrypt` dispatches on `keyType`. The existing type keeps the one-time
     `Store.GetAndDelete` path. The runner-key type uses the runner key store: the key
     is looked up by ID and is not deleted.
   - An unknown key ID triggers one reload attempt, then an error naming both IDs.
7. **Flare.** Make sure the private key never appears in a flare.

## Datadog side (dd-source, separate change)

8. **Table.** A migration on `on_prem_runners`
   (`wf-actions-server/src/connection/migrations`) adds `encryption_public_key TEXT NULL`
   (JWK), `encryption_key_id TEXT NULL` and `encryption_key_registered_at TIMESTAMP NULL`.
   Only public keys are stored.
9. **Endpoint.**
   - OPMS serves `POST /api/v2/on-prem-management-service/runner/encryption-key`, behind
     the runner JWT middleware.
   - It validates: a P-256 key; the thumbprint equals `keyId`, which equals the JWT
     claim; the runner is active.
   - It calls a new wf-actions-server gRPC method, `SetOnPremRunnerEncryptionKey`, which
     overwrites the stored key.
   - It writes an audit log entry.
10. **Sealing.** At queue time, wf-actions-server seals the secret inputs to the runner's
    key and sets `encryptionContext { keyType: runner-key, encryptionContextId: keyId }`.
    If the runner has no key, it refuses (D5).

## Existing runners

| Case | What happens |
|---|---|
| Self-enrolled Agent, upgraded | First start: it generates a key, writes it to the identity file and registers it. Same URN. |
| Self-enrolled DCA, upgraded | The leader adds the key to the Secret and registers it. Followers pick it up on demand. Same URN. |
| Identity from config | No key, so OAuth is refused. Everything else keeps working. |
| Never upgraded | No key, so OAuth is refused with an upgrade message. |
| Containerized Agent with no persistent volume | Losing the file already causes a re-enrollment, which brings a new runner and a new key. |

## Resolved questions

- **Helm and Operator RBAC (checked 2026-12-03).** Both grant the DCA `get` and `update`
  on the identity Secret, and have since PAR first shipped. Backfill only needs those two
  verbs.
  - Helm: `charts/datadog/templates/cluster-agent-rbac.yaml` has a Role
    `<release>-private-action-runner` with `get, update, create` on
    `clusterAgent.privateActionRunner.identitySecretName`, unchanged since #2395 (Feb 2026).
  - Operator: `internal/controller/datadogagent/feature/privateactionrunner/rbac.go`
    grants `get, update` on the Secret since #2611 (Feb 2026), plus `create` with no name
    restriction since #3678 (Oct 2026).
  - Operator versions before #3678 defaulted the RBAC to
    `datadog-private-action-runner-identity`, while the Agent defaults to
    `private-action-runner-identity`. In those versions the identity Secret itself
    doesn't work, so this change is no worse there.
- **Runners whose identity comes from config.** These runners never call `Persist`. On a
  DCA with the shared Secret, a follower waits for a Secret that the leader never writes
  (`waitForLeaderAndSecret`). The identity file reader also rejects a file with no `urn`
  or `private_key`. So these runners have no shared place for a key, and v1 leaves them
  out (D6).
- **Task TTL and lost keys.** Without rotation, a key changes only on re-enrollment, which
  creates a new runner ID. Tasks queued for the old runner were never going to run on the
  new one, so there's no grace period to design.

## Still open, not blocking

- A security review of a long-lived key, compared with the RC secrets design, which
  rotates keys daily.
- The exact OPMS path and payload, to agree with the dd-source change.

## Tests

- Round trips with and without the key, in both file and Secret storage.
- Backfill on the leader, and reload on demand on a follower.
- Enrollment returns a key.
- `Decrypt` dispatch on both key types, including an unknown key ID.
- Registration request shape and JWT claim.
- E2E later: a 2-replica DCA running an OAuth task on the follower, and an upgrade from
  an Agent that has no key.
