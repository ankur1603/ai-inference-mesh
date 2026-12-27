# Networking and hosted services

[All journeys](README.md) · [Architecture](../../README.md#architecture)

A private LAN mesh can use a local invitation, bootstrap addresses and multicast discovery. For devices on different networks, the managed WireGuard option lets each device run the `mesh-wireguard` companion (`mesh-vpn`) and join the owner's existing network.

![The portal uses public discovery for listings and applications. The grant gateway forwards signed WireGuard requests to a private directory. Each service has separate Firestore state.](../diagrams/networking.svg)

| Service | What it handles | What the device does |
| --- | --- | --- |
| Public discovery on Cloud Run | Opt-in listings, expiring applications and encrypted invitations in Firestore | The owner reviews applications. An approved applicant decrypts its invitation locally. |
| WireGuard grant gateway on Cloud Run | HTTPS access to the private directory through a service identity with Cloud Run invoker permission | The portal submits signed bootstrap or renewal requests. The owner signs grant decisions. |
| Private WireGuard directory on Cloud Run | Proof checks, endpoint leases, replay protection and temporary exchanges in Firestore | The companion publishes and looks up endpoints for the tunnel. |

Once peers have connectivity, Mesh authenticates members and discovers stage providers through the cluster's Kademlia network. A requester reserves a route and workers exchange activations over peer connections. An enrolled relay can forward traffic when configured. The hosted directories stay outside the inference route.

If the owner sleeps, a queued renewal still needs the owner's signature. The gateway can carry a recovery request over ordinary HTTPS after the tunnel expires. A timed-out request must be retried.

See [public discovery deployment](../../deploy/public-discovery/README.md), [WireGuard Cloud Run deployment](https://github.com/ankur1603/mesh-wireguard/blob/e999e273cf4d73f87563ffa8fb1e4be029ed9e68/deploy/cloud-run/README.md), [enrollment flows](enrollment.md) and [recovery flows](recovery.md).
