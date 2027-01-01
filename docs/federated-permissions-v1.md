# Option B · Federated permission contract v1

**Draft for [issue 28](https://github.com/ankur1603/ai-inference-mesh/issues/28).** The offline reference package has no live callers. Keep shared mode disabled. Existing enrollment, tunnel grants and service behavior stay unchanged. See [the architecture and design review](federated-connectivity.md).

## Actors and inputs

A trusted mesh ID is the lowercase hexadecimal SHA-256 fingerprint of the verified mesh descriptor's Ed25519 public key. A VPN authority ID uses the same fingerprint rule on a different key. Never substitute one ID for the other. A directory relays records and cannot authorize a mesh peer.

Before calling the verifier, the local adapter must authenticate the selected mesh, prove local key possession, check both membership certificates, roles, current VPN grants and their issuer, and verify the device-to-tunnel key associations. It must also check device consent, local service policy, endpoint egress restrictions and clock health. Refuse a missing check. A device must never accept a caller-supplied Trust object over IPC or from the directory. The reference tests inject these results explicitly. They do not implement those adapters.

A pending enrollment may contact only the pinned HTTPS bootstrap and enrollment services using a single-use, audience-bound invite and fresh proof of possession. It obtains no inference routes, directory peer list, catalog or administrative access. Each owner must approve its own membership. A group rule must be expanded by the owner into explicit pair records before distribution. Wildcards and group IDs are invalid on the wire.

## Signed messages

The normative types and field order are in [permission.go](../internal/federation/permission.go). The input is exactly one compact UTF-8 JSON Proof of at most 16 KiB. Encode with Go encoding/json.Marshal using the fixed structs, including all fields, decimal integers, case-sensitive names and padded standard base64 byte strings. Decode and require byte equality after re-encoding, rejecting duplicates, alternate spellings, unknown fields, extra data and whitespace. A fixture file's final newline is outside the proof.

Each Signed value contains Body and Signature. Use Ed25519 over the ASCII bytes of `mesh-connect/v1/`, the lowercase message kind, a single zero byte, and the encoded Body. Do not sign the envelope. The three kinds have separate purposes.

| Kind | Signer | Required scope |
| --- | --- | --- |
| binding | Pinned mesh owner | Version 1, mesh ID, exact VPN authority public key, pinned lowercase HTTPS origin without path or user info, current epoch, issuance and expiry |
| pair | Same mesh owner | Version 1, mesh and authority IDs, epoch, unique serial, ordered From and To devices, service, port, issuance and expiry |
| endpoint | To membership signing key | Version 1, mesh ID, epoch, pair serial, exact UDP destination and issuance |

A device contains its membership signing public key, WireGuard public key and one private IPv4 host address. The ordered pair permits only From initiating inference TCP to the specified To port. Return traffic requires an established flow. Reverse initiation requires another permission. The offline planner covers outbound candidates only. The receiving device must independently authenticate the caller, selected mesh and role. No implicit discovery, admin, relay or forwarding rights follow. Require separate reviewed policies before supporting other transports.

An endpoint must match an independently screened UDP address. The adapter must deny loopback, link-local, LAN, reserved, metadata, device-local and otherwise disallowed destinations, including after roaming. Documentation IPs in the fixtures are synthetic. Endpoint changes require a newer signed timestamp. Identical retransmission is allowed. Keep the last accepted endpoint per mesh, epoch, serial and target across restarts. Reject a timestamp rollback or a different payload at the same timestamp.

## Timing and revocation

All times are Unix seconds. The following are proposed defaults for shared mode.

| Decision | Rule |
| --- | --- |
| Maximum pair lifetime | 24 hours from signed issuance, within the binding, never longer than either membership or VPN grant |
| Renewal | Request a fresh owner-signed pair halfway through its effective lifetime, at most 12 hours after issue. Retry with jitter and backoff capped at 15 minutes. Never extend an old serial. |
| Endpoint | Refresh every 10 minutes. Valid for at most 30 minutes after the device signs it. A fresh endpoint never extends the pair. |
| Clock | Each participant must maintain a clock within 60 seconds of trusted time. Reject timestamps more than 60 seconds ahead of the verifier. Subtract 120 seconds from every expiration to account for issuer and verifier error. Fail closed on untrusted time or rollback. |

The local exclusive cutoff is the minimum of pair expiry, both membership and grant expiries, and endpoint issuance plus 1,800 seconds, minus 120 seconds. Enforce it during sessions and before accepting new traffic. Recheck on wake before releasing a route. A disconnected owner can miss renewal. A directory outage can also invalidate the endpoint first, after at most 28 minutes by the local clock from its signed time. No cached success or storage TTL extends a deadline.

A revoked device that receives no notice could continue within the remaining 24-hour authorization window if it keeps refreshing endpoints. To uphold that bound, prohibit future-dated issuance, preissued renewals and signing after revocation. Serialize revocation and issuance at the owner. Reject a grant if the issuer's clock or revocation state is untrusted. Receipt of a verified revocation immediately overrides all timers. Terminate affected sessions, remove its permissions, and retain only independently authorized access. A compromised owner can issue new permissions in its own mesh. This design does not protect users from that owner within its own authority.

Persist accepted policy epochs, current pair serials, endpoint watermarks and signed revocation tombstones before enabling traffic. Use nonzero, increasing, mesh-wide unique serials within each epoch. Refuse conflicting statements for a serial. Compare against the current serial for the ordered pair and service. Discard obsolete epochs and reject rollback after restart. Loss of durable state requires authenticated resynchronization. No first-use trust from a cached directory response.

VPN authority rotation requires a new binding signed by the pinned mesh owner, explicit local confirmation, a higher epoch, new grants and new pair permissions. A changed mesh signing key changes the mesh ID and requires explicit re-enrollment. Membership or tunnel key rotation requires possession proof, revocation of the previous association and new signed records. Never silently reuse the old serial.

## Planning and release gates

The [pure planner](../internal/federation/plan.go) consumes a complete candidate set and a snapshot of unrelated routes. The runtime must restrict data candidates to the selected mesh. Cross-mesh combinations in the test suite exercise overlap detection and provenance only. Exact duplicate host routes may share a peer if the same tunnel key and endpoint apply. Keep each permission's source, service port, mesh, epoch, serial and deadline. Reject competing keys, endpoint conflicts, overlapping local subnets and broad routes. Recompute from scratch on withdrawal. An invalid set returns no partial plan. Never preserve revoked access while attempting rollback.

Require verified per-service filtering, forwarding denial, IPv6 containment, unrelated route inventory and reversible updates. Capability flags are simulated in tests. No platform is certified. Before any host change, review authenticated companion IPC, persistent state recovery, fail-closed traffic filters and restrictions on local services. Test actual inbound and outbound behavior on every supported OS.

Sharing a tunnel key or endpoint may let independent owners correlate memberships. Show this before opt-in. Users may retain isolated profiles and independent tunnel keys. Never expose other memberships through lookup, logs or approval screens.

## Reproduction

Run `go test -race -count=1 ./internal/federation` in each checkout. Both use the same reference implementation and [synthetic corpus](../internal/federation/testdata/v1.json). For each vector, take the named samples, encode each Proof separately, use the synthetic Trust and specified clock and blocked prefixes, and enable all simulated capabilities. Compare Allow, Peers and Permissions in both input orders. Never import test identities into live services.

An independent reviewer must evaluate the trust adapter boundary, offline bound, rotation, failure recovery, correlation risks and isolation tests before enablement. Matching fixtures alone do not approve release.
