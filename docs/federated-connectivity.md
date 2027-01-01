# Federated mesh connectivity

**Option B · Proposed design and security review · 2026-12-30**

[Delivery tracker](https://github.com/ankur1603/ai-inference-mesh/issues/27) · [Draft permission contract](federated-permissions-v1.md) · [First protocol milestone](https://github.com/ankur1603/ai-inference-mesh/issues/28)

Each mesh owner controls admission to their own mesh. A device can save multiple memberships and select one for inference. The local companion should reuse one WireGuard interface wherever it can enforce isolation. Conflicts must leave the current connection intact. This document describes proposed behavior. See [enrollment](enrollment.md) for today's workflow.

## What changes

Today the desktop portal associates managed VPN state with a profile. The [joined setup](../internal/catalogui/enrollment_tunnel.go) uses the AI cluster ID and the [owner setup](../internal/enrollment/owner.go) derives a service identity from the VPN authority. A VPN grant alone cannot establish which AI mesh approved a role. Multiple meshes can even use the same authority.

The proposed device service owns one local installation identity, interface lifecycle and peer table. Each profile keeps its own membership keys, signed descriptor, owner pins, roles, limits, cache, grants and revocation state. The device identity must never act as a universal membership credential.

```mermaid
flowchart TB
  A[Owner A] -->|Signed decisions for A| D[Directory or self-hosted relay]
  B[Owner B] -->|Signed decisions for B| D
  D -->|Scoped records| C[Local verifier and policy]
  C -->|Approved peer routes| W[Device WireGuard interface]
  C -->|Selected membership only| M[Mesh portal and worker]
  M -->|Authenticated inference| W
  W <-->|Encrypted peer traffic| P[Authorized remote device]
```

Cloud Run can host a gateway and private directory backed by Firestore. Self-hosted directories follow the same rules. Neither a directory account nor a shared gateway grants membership. Cloud services handle coordination metadata only. Inference payloads, model artifacts and private signing keys stay outside this service.

## Authorization contract

1. Verify the invite against the independently trusted AI mesh ID. Pin the mesh signing key and a mesh-signed binding to the VPN authority, directory origins, protocol version and policy epoch. One issuer cannot modify another mesh's binding. Key rotation requires proof under the current pin or explicit re-enrollment.
2. Generate local keys and prove possession using a fresh challenge. Prefer distinct signing identities for each membership. Show the user the owner and requested role before submission. A pending invite allows only bounded bootstrap traffic to the verified enrollment service.
3. Require a current membership certificate, valid connectivity grant and owner-signed permission covering both peers. Bind the permission to mesh ID, authority, subject and target key IDs, tunnel public keys, exact host addresses, direction, services, epoch, serial, validity window and purpose. A signed group rule may replace pair enumeration only if both memberships and the resulting pair are verifiable. Define versioned encodings and test vectors before enabling this path.
4. Accept endpoint changes only when signed by the bound device with current proof of freshness. Reject unknown versions, replay, stale epochs, wrong audience, unapproved address classes and key substitution. Keep monotonic revocation and freshness state across restarts. Existing grants remain on the legacy path until explicitly upgraded.
5. Verify membership, role and selected mesh again at every application entry point, including discovery, catalog, inference and administrative operations. Bind sessions and caches of authorization decisions to the mesh ID and policy revision. A valid tunnel is insufficient.

## Local routing and isolation

Default to the selected mesh's data peers only. An inactive membership may exchange scoped renewal messages over HTTPS if the user allows it. It cannot advertise a worker, serve inference, discover unrelated peers or process approvals. Never forward traffic between meshes.

An interface can have multiple local addresses. Keep owner-approved addresses per mesh initially. A globally unique device IP would require additional coordination. A shared tunnel public key and endpoint can correlate a device across owners. Explain this before opt-in and retain isolated profiles for users who decline.

For each transition, build a candidate from verified, unexpired permissions. Store the authorizing mesh and grant IDs behind each peer and route. Coalesce identical peer keys and host routes only when endpoint and service policies are compatible. When a membership disappears, remove its permissions and retain only independently valid references. Recompute service access even if the peer remains.

Use exact host routes. Reject overlapping destinations bound to different keys, local address conflicts, conflicting endpoints, default routes, broad subnets and conflicts with existing LAN or VPN routes. Revalidate after roaming. Compare the desired configuration after removing obsolete routes in the plan. Never overwrite unrelated routes. If isolation is impossible, offer the existing separate profile mode or cancel.

WireGuard [cryptokey routing](https://www.wireguard.com/#cryptokey-routing) associates peer keys with IP addresses. Enforce a separate host firewall policy that denies other services, forwarding and unintended IPv6 access. Limit inbound traffic to required Mesh listeners. When two meshes share the same IP and port, require application authentication before serving any data. Block shared mode on platforms where these limits cannot be verified.

## Switch, expiry and recovery

| Event | Required behavior |
| --- | --- |
| Save or enroll | Preserve current work. Store the new profile independently. Mark pending, approved and ready separately. |
| Switch A to B | Preflight B, serialize switches, reject new work and drain A within a deadline. Withdraw A's advertisements. Deny old access before applying B's routes and filters. Verify the applied state and authenticate B before committing the selection. |
| Failure or crash | Keep a recoverable transaction record. Remove partial access and revalidate A before restoring it. If A is revoked or rollback fails, stay disconnected. Never redirect an in-flight request to B. |
| Leave or revoke | Deny new access immediately on receipt. Terminate affected sessions, invalidate cached permissions, remove routes with no remaining authorization and prevent replay after restart. |
| Directory or owner offline | Continue only within the shortest verified validity and freshness window. Queue renewal requests. The gateway cannot mint grants. On expiry, deny traffic even if the interface remains up. |
| Sleep or clock change | Revalidate before accepting traffic on wake. Deny access when freshness cannot be established. Recheck routes after network changes. |

An offline device cannot learn of a new revocation instantly. Before rollout, document the maximum exposure window, clock tolerance and renewal policy. Firestore [TTL deletion is asynchronous](https://firebase.google.com/docs/firestore/ttl). Enforce expiry at the gateway and device independently of storage cleanup. Limit directory reads and writes by issuer, mesh and authorized pair. Minimize metadata retention and redact tokens, keys, addresses and prompts from diagnostics.

## Security review and release gates

| Risk | Required negative test |
| --- | --- |
| Malicious owner B | B signs an A permission, claims A's address or requests a LAN route. Reject without mutating A. |
| Compromised directory | Substitute keys, replay a revoked record, hide renewal or return another mesh's peers. Never expand access. |
| Shared peer | Revoke A while B independently allows the peer. A sessions end and only B's allowed services survive. |
| Privileged companion misuse | Reject unauthenticated local callers, arbitrary commands, filesystem paths and unverified peer or firewall changes. |
| Request leakage | Concurrent streaming, stale UI forms, queued requests and crash recovery never send A's prompt to B. |
| Device loss or linkability | Verify local key protection, independent revocation and rotation. Document correlation risk and test isolated fallback. |

**Review outcome.** Proceed with protocol fixtures and an isolated prototype. Keep shared mode opt-in and disabled by default until the authorization format, offline limits, platform firewall support and rollback behavior pass independent review. This is a design review, not a security certification.

Validate first with synthetic authorities and temporary state. Then use three physical devices on different networks with two owners and one overlapping member. Exercise duplicate private addresses, roaming, sleep, owner outage, expired grants, leave, revocation, crash recovery and a real inference switch. Verify no unexpected administrator prompts during compatible switches. Record platform limitations. Preserve legacy credentials and avoid automatic key export or destructive migration.

Automatic model-based routing, simultaneous inference across meshes, pooled caches and delegated owner signing remain separate work.
