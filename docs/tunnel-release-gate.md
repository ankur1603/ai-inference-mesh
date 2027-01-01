# macOS tunnel recovery release gate

Use the exact signed and notarized package planned for publication. Record the app version, package SHA-256, Mesh source commit, bundled WireGuard version or digest, macOS versions, and the network used by each Mac. Run with the office Mac’s normal network policy. Use a separate test membership for grant expiry and recovery. Keep a working owner online and use a model that requires stages on both Macs.

Track outstanding recovery work and test evidence in [issue #36](https://github.com/ankur1603/ai-inference-mesh/issues/36).

## Baseline and proof of recovery

On the joined Mac, open **Meshes → View enrollment** and check the service, assigned address, grant expiry, and owner enrollment status. On either Mac, open **Mesh status** and check that all model stages are ready. Send a request to its local Mesh proxy. Replace the model ID with the staged model used for this test.

```sh
curl -sS --fail-with-body --max-time 60 -i \
  http://127.0.0.1:8086/v1/chat/completions \
  -H 'Content-Type: application/json' \
  -d '{"model":"qwen3.6-27b-4bit","messages":[{"role":"user","content":"Reply with only READY. /no_think"}],"max_tokens":16,"temperature":0}'
```

Save the HTTP result and `X-Request-ID`. Use the requester’s reservation logs to confirm both Macs served the request. Record the time to recover and any manual action for each scenario. Keep grants, invites and device keys out of the evidence.

| Scenario | Expected result |
| --- | --- |
| Install over the previous release and relaunch | Existing memberships and cached stages are used. The owner endpoint and a two-Mac inference request succeed. Record any one-time authorization required for an older WireGuard service. |
| Sleep and wake each Mac separately | The other device stays on its current network. After wake, the Mesh app reconnects and the inference check passes without restarting the app or re-importing an invite. |
| Change networks on each Mac separately, then both | The peer endpoints recover and inference resumes without restarting the tunnel manually. Record which networks changed and keep the office policy enabled. |
| Renew a still-valid grant | Record the old and new expiry, tunnel interface or service identity, and inference result. Renewal on an already authorized running service has no additional admin prompt. |
| Recover after grant expiry | On the isolated test membership, start with an expired grant and an available renewal gateway. Keep the owner online. Confirm the same device recovers its grant via HTTPS, stays enrolled and passes the inference check. Record the visible reason and next action if recovery stalls. |
| Owner enrollment listener temporarily unavailable | With a recent WireGuard handshake, verify the failed enrollment endpoint is shown independently of the tunnel service. Restore the listener and verify recovery and inference without re-enrollment. |
| Both the Mesh certificate and WireGuard grant expire while the owner is asleep | Use the isolated test membership across separate networks. Verify the worker waits for the owner. Wake the owner and verify both credentials recover through HTTPS, the device retains its identity, and both stages serve a fresh request. |
| Primary renewal gateway interruption | On a staging mesh, interrupt only the gateway. Verify a working direct route can continue and an expired grant stays blocked. Restore the gateway and confirm renewal and inference resume. Exercise backup endpoint discovery separately when configured. |
| Reboot, service crash and explicit Stop | Verify that the authorized service recovers after a reboot or crash. Then explicitly stop it and reboot. Confirm it stays stopped until the user starts it. |
| Update the enrollment port on the owner | Import the updated invite on the worker and check the portal connection and the background probe. Exercise deferring the one-time service update and then applying it from **Update tunnel health check**. Check that the device identity and downloaded stages survive. |
| Switch between profiles with overlapping routes | On isolated test meshes, confirm the active route and interface match the selected mesh, and switching back restores reachability. Record stale routes as failures. |
| Recovery denied or unavailable | A declined or revoked request or a missing local key must not restore access. Test a network with no approved direct peer path as an expected failure. Verify the UI points to the current problem without renewing a stopped or revoked connection. |

Use five minutes after connectivity or the owner becomes available as an initial recovery test budget. Save the observed time and relevant status if a case exceeds it. Inference requests that were already in flight during an interruption can fail. The gate checks a new request after recovery.

Record each scenario as **Pass**, **Fail**, or **Blocked**. Publish after all cases pass on the target package. Local package smoke and automated fixtures provide separate evidence for the build and recovery logic.
