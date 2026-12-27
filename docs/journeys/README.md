# Mesh user journeys

Each diagram follows one operation. Read from top to bottom. Solid arrows show actions, dashed arrows show replies, and branches describe alternatives.

[Architecture](../../README.md#architecture) · [Networking](networking.md) · [Request walkthrough](../user-journey.md)

## [Create or join a mesh](enrollment.md)

- [Check a device before joining](enrollment.md#check-a-device-before-joining)
- [Create a private mesh](enrollment.md#create-a-private-mesh)
- [Publish a public mesh](enrollment.md#publish-a-public-mesh)
- [Join a private LAN by invitation](enrollment.md#join-a-private-lan-by-invitation)
- [Join remotely with a WireGuard invite](enrollment.md#join-remotely-with-a-wireguard-invite)
- [Apply through public discovery](enrollment.md#apply-through-public-discovery)
- [Approve or decline a public application](enrollment.md#approve-or-decline-a-public-application)
- [Join an iPhone as a LAN requester](enrollment.md#join-an-iphone-as-a-lan-requester)

## [Select a model and provision stages](provisioning.md)

- [Approve a published model](provisioning.md#approve-a-published-model)
- [Check architecture and quantization](provisioning.md#check-architecture-and-quantization)
- [Preview model fit](provisioning.md#preview-model-fit)
- [Claim a stage and fetch its weights](provisioning.md#claim-a-stage-and-fetch-its-weights)
- [Verify and advertise readiness](provisioning.md#verify-and-advertise-readiness)
- [Add capacity to a running mesh](provisioning.md#add-capacity-to-a-running-mesh)
- [Restart with cached stages](provisioning.md#restart-with-cached-stages)

## [Run a distributed request](inference.md)

- [Connect OpenCode or a chat client](inference.md#connect-opencode-or-a-chat-client)
- [Reserve a route](inference.md#reserve-a-route)
- [Process a prompt and decode tokens](inference.md#process-a-prompt-and-decode-tokens)
- [Serve concurrent decode steps](inference.md#serve-concurrent-decode-steps)
- [Use a tool from an agent](inference.md#use-a-tool-from-an-agent)
- [Choose another model](inference.md#choose-another-model)

## [Recover a session or connection](recovery.md)

- [Lose a worker during a request](recovery.md#lose-a-worker-during-a-request)
- [Resume from a checkpoint](recovery.md#resume-from-a-checkpoint)
- [Change networks](recovery.md#change-networks)
- [Renew a valid tunnel grant](recovery.md#renew-a-valid-tunnel-grant)
- [Recover a grant over HTTPS](recovery.md#recover-a-grant-over-https)
- [Handle an offline owner](recovery.md#handle-an-offline-owner)
- [Rejoin after reboot](recovery.md#rejoin-after-reboot)

## [Operate a mesh](administration.md)

- [Check stages in Grafana](administration.md#check-stages-in-grafana)
- [Change resource limits](administration.md#change-resource-limits)
- [Pause and resume serving](administration.md#pause-and-resume-serving)
- [Revoke an unused requester invitation](administration.md#revoke-an-unused-requester-invitation)
- [Leave a cluster or remove local state](administration.md#leave-a-cluster-or-remove-local-state)
