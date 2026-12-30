# Federated connectivity validation

[Tracker](https://github.com/ankur1603/ai-inference-mesh/issues/27) · [Permission contract](federated-permissions-v1.md)

This is a pre-release checklist. The installed desktop and mobile apps do not yet run the shared data path. The single-active desktop profile switcher can continue using separate connections. The portal only offers key reuse with an attached compatible companion and an approved WireGuard membership. A saved preference is never evidence of authorization.

## Desktop and migration

1. Run `go test -race -count=1 ./cmd/mesh ./internal/federation ./internal/enrollment ./ios/bridge` in an isolated checkout. Use a temporary device directory. Preserve the original profile, credential references and cache.
2. Test a new device, an existing owner, an approved member, a pending invite, a stopped tunnel and a revoked membership. Verify the displayed selection, grant status and worker availability independently.
3. When an authenticated companion is available, select an inactive approved mesh. Record informed consent only after validating the owner binding and a successful preflight. A failed preflight must retain the current connection. Revoke the previous consent and verify the old profile can still open with valid credentials.
4. Interrupt the switch before commit, after traffic blocking, before confirmation and after selection persistence. Verify restart revalidates the saved selection. If either authorization changed, access must remain blocked until the new state is verified. Confirm no second enrollment or blanket cache deletion.

## Physical test gate

Use three real devices, two independent owners A and B and one member C. Put the owners on different networks. Capture versions and aggregate timings only. Do not record prompts, private keys, public addresses or invitation contents.

| Exercise | Evidence required |
| --- | --- |
| A to B | Start a streamed request on A. Confirm it finishes on A, new requests wait or are rejected, A withdraws and a second real inference completes entirely on B. |
| Route conflict | Assign competing host routes during preflight. The active route remains intact. Verify unauthorized services cannot be reached. |
| Shared peer | Revoke A and retain B's independent approval. Check session termination, endpoint replay rejection and persistence after restart. |
| Service failure | Stop the directory and let the endpoint expire. Sleep and wake the client. Verify no traffic flows on stale permissions. |
| Network change | Change Wi-Fi and verify new endpoint proof, authenticated reconnect and no unexpected administrator prompts. |
| Recovery | Simulate a failed switch and a revoked previous membership. Confirm no automatic recovery onto an unauthorized route. |

Include native Windows DPAPI, service identity and packet isolation checks. Do not treat cross-compilation or in-memory devices as physical results.

## Mobile gate

The mobile session policy accepts one verified foreground permission and cancels it on suspension, withdrawal or deadline. Recheck durable state before selection on wake. Test requester-only and worker credentials separately. Use the bundled transport, never an unreviewed manual fallback.

Build the iOS enrollment bridge for simulator and device with `bash ios/build-enrollment.sh iphonesimulator` and `bash ios/build-enrollment.sh iphoneos`. The existing mobile enrollment path still rejects VPN invitations until the native transport is connected. An unsigned bridge does not establish packet-tunnel entitlement. Verify provisioning before a signed device run. Android arm64 enrollment and policy packages require a native adapter, app packaging and a physical device test before enabling the feature.
