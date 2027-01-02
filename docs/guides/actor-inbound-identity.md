---
title: "Actor Inbound Identity"
weight: 19
---

# Actor inbound identity

An actor can verify which frontend or service called its inbound API. The caller
gets a token for one actor activation. The actor reads a public verification
document from a read-only SystemInfo volume.

## Opt in

Enable the `ActorInboundIdentity` preview gate. For template creation and token
minting, send the `Ate-Preview-Allowed: true` request header.

Add a dedicated volume to the ActorTemplate. Mount it in each container that
checks inbound tokens. Use `ROOTFS` snapshot fidelity, or use `VOLUMES` with a
durable directory volume.

```yaml
snapshotConfig:
  preferredFidelity: SNAPSHOT_FIDELITY_ROOTFS
volumes:
- name: inbound-identity
  systemInfo:
    dataSources:
    - inboundIdentity:
        profile: inbound-identity-v1
        allowedCallerSpiffeIds:
        - spiffe://example.test/frontend
containers:
- name: main
  # Add this mount to the container that serves the inbound API.
  volumeMounts:
  - name: inbound-identity
    mountPath: /run/ate-inbound-identity
```

List 1 to 16 exact caller SPIFFE IDs. The system rejects unsupported profiles
and memory snapshots. Golden actors receive no inbound identity document.

## Mint and verify a token

The caller must authenticate to ate-api-server with mTLS. Its SPIFFE ID must
have at least the viewer role in the actor's atespace and appear in the template's
caller list. The ingress router must also admit the caller separately.

Call `Control.MintActorInboundJwt` with `actor` and `actor_uid`. The actor must
be in `RUNNING` state. Use the returned `inbound_jwt` in the inbound request's
`Authorization: Bearer` header. Use `expire_time` to decide when to mint again.

The actor must check the token on each request. The Go package
`go.ate.dev/substrate/pkg/inboundidentity` exposes `Verify(ctx, documentPath,
token, now)`. Pass `/run/ate-inbound-identity/inbound.json` as the document path
for the mount above. Pass only the token, without the `Bearer` prefix. On
success, `Verify` returns the caller's SPIFFE ID, activation ID, token ID, and
expiry. Refuse the request if verification fails.

## Document fields

| Field | Value |
| --- | --- |
| `schema_version` | `substrate.inbound-identity/v1` |
| `profile` | `inbound-identity-v1` |
| `issuer` | The actor JWT issuer |
| `audience` | `urn:ate:actor-inbound:<atespace>/<actor_name>` |
| `atespace`, `actor_name`, `actor_uid` | The actor's identity |
| `activation_id` | The current worker assignment's activation ID |
| `allowed_callers` | The allowed caller SPIFFE IDs |
| `valid_until` | The document expiry in Unix seconds |
| `jwks` | The public keys for signature verification |

## Verification in other languages

Refuse the token if any check fails.

1. Read the document again on each request. Limit the token to 8 KiB and the
   document to 64 KiB. Accept one JSON object with all fields and no unknown
   fields. Require the exact schema version and profile shown above.
2. Require the current time to be before `valid_until`. Use no grace period.
3. Use the token header's `kid` to select a key from the document's `jwks`.
   Verify the signature with an algorithm that matches the key type. Require `iss` to
   equal `issuer` and `aud` to contain `audience`.
4. Require the `inbound-caller.ate.dev` claim. Refuse a token with another
   Substrate claim. Match the claim's `atespace`, `actorName`, `actorUID`, and
   `activationID` exactly to the document values.
5. Require the claim's `caller` to match an `allowed_callers` entry exactly.
6. Require the current time to be before `exp`, without grace. Allow `iat` and
   `nbf` up to 30 seconds in the future. Require `exp` to be after `iat` by no
   more than 300 seconds.

## Rotation and limits

| Material | Rotation | When the actor refuses the old token |
| --- | --- | --- |
| Caller token | The caller mints another token. | At `exp`, within 300 seconds of issue. A new token leaves earlier tokens valid until they expire. |
| Activation | Suspend and resume the actor, or assign a new worker. | As soon as the new activation starts. |
| Signing key | Add, activate, and remove keys with [the signing key rotation procedure](actor-jwt-key-rotation.md). | At the next successful document refresh after ate-api-server reads the change, or at document expiry if refresh fails. |

Atelet refreshes the public document each minute. A document expires 600 seconds
after issue. The actor must refuse requests if the document is absent or expired.

A stolen token can authorize requests for up to 300 seconds. It works against
one activation, and only if the router also admits the party with the token.
The actor must never log the `Authorization` header or write it to a volume.

To roll back, disable the preview gate first. Delete the opted-in actors, then
their templates. Roll back atelet, then ate-api-server.
