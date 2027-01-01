# macOS tunnel recovery release gate

Use the exact signed and notarized package planned for publication. Record the app version, package SHA-256, Mesh source commit, bundled WireGuard version or digest, macOS versions, and the network used by each Mac. Run with the office Mac’s normal network policy. Use a separate test membership for grant expiry and recovery. Keep a working owner online and use a model that requires stages on both Macs.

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
| Change networks on each Mac separately | The peer endpoint recovers and inference resumes without restarting the tunnel manually. Record which network changed and keep the office policy enabled. |
| Renew a still-valid grant | Record the old and new expiry, tunnel interface or service identity, and inference result. Renewal on an already authorized running service has no additional admin prompt. |
| Recover after grant expiry | On the isolated test membership, start with an expired grant and an available renewal gateway. Keep the owner online. Confirm the same device recovers its grant via HTTPS, stays enrolled and passes the inference check. Record the visible reason and next action if recovery stalls. |
| Owner enrollment listener temporarily unavailable | On the test mesh, verify the enrollment screen identifies the failed owner endpoint independently of the tunnel service. Restore the listener and verify recovery and inference without re-enrollment. |

Use five minutes after connectivity or the owner becomes available as an initial recovery test budget. Save the observed time and relevant status if a case exceeds it. Inference requests that were already in flight during an interruption can fail. The gate checks a new request after recovery.

Record each scenario as **Pass**, **Fail**, or **Blocked**. Publish after all cases pass on the target package. Local package smoke and automated fixtures provide separate evidence for the build and recovery logic.
