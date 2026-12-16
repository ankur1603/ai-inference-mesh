# How a request moves through Mesh

Each laptop joins one cluster. A cluster can approve several models. A laptop can host the local portal and requester, contribute storage, run inference, or combine those roles. Each requester coordinates its own sessions through its local OpenAI-compatible API.

```mermaid
sequenceDiagram
    actor User
    participant Admin as Owner portal
    participant DHT as Cluster discovery
    participant A as Worker A · stage 0
    participant B as Worker B · stage 1
    participant C as Worker C · stage 2
    participant R as Local requester

    User->>Admin: Create cluster and approve a model
    Admin->>DHT: Publish signed catalog
    A->>Admin: Enroll with local key and resource limits
    Admin-->>A: Issue membership certificate
    Note over A,C: Workers find peers, read the catalog, and choose stages that fit
    A->>DHT: Claim stage 0 before downloading
    B->>DHT: Claim stage 1 before downloading
    C->>DHT: Claim stage 2 before downloading
    Note over A,C: Download from the approved origin, verify and load
    A->>DHT: Advertise stage 0 ready
    B->>DHT: Advertise stage 1 ready
    C->>DHT: Advertise stage 2 ready
    User->>R: Send a chat request
    R->>DHT: Find providers for each rank
    R->>C: Reserve output stage
    R->>B: Reserve middle stage
    R->>A: Reserve ingress stage
    R->>A: Send prompt tokens for prefill
    A->>B: Pass activations
    B->>C: Pass activations
    C-->>R: Return the sampled token
    loop Decode until the model stops
        R-->>User: Stream new text
        R->>A: Feed the sampled token into the next pass
        A->>B: Pass activations
        B->>C: Pass activations
        C-->>R: Return the next token
    end
```

## 1. Start or join

The first laptop opens the portal and can create a new cluster or reopen its saved one. The owner chooses public or private enrollment, selects a reachable address, and sets the disk and compute budgets. It keeps the catalog signing key and enrollment authority.

A second laptop imports the signed invitation and checks the cluster ID. It creates its own private key locally, then asks the issuer to certify the matching public key. A private cluster waits for approval. A public cluster can approve holders of the current invite automatically. **Cluster status** shows the signed catalog and coverage from the perspective of the laptop viewing it.

On Apple Silicon, an MLX worker can host a stage. A device with the native llama.cpp adapter can serve Qwen3 middle stages. The memory offer covers model weights. The runtime and KV cache also use memory.

## 2. Discover peers and check liveness

| Signal | What another peer learns |
| --- | --- |
| Invite bootstrap address or LAN multicast discovery | How to establish a connection to a peer in this cluster |
| Signed catalog | Which model versions are approved and where their artifacts come from |
| Stage claim | A live worker is preparing a stage, so another worker can try a different eligible rank |
| Serving advertisement | A worker finished loading and can be contacted for that stage |
| Live status or reservation | Whether a candidate can take work at the moment |

Workers refresh their serving advertisements through Kademlia. Peer discovery proves enrolled membership before exchanging cluster data on a non-loopback listener. A dead laptop can still have a provider record in the DHT, so the requester checks the endpoint and attempts a fresh reservation. A reachable worker can report **Busy**. Grafana’s **Online nodes** counts metrics scrapes. Use **Cluster status** for model coverage and backup availability.

The enrollment key keeps the peer identity stable on an IP change. Managed LAN peers try multicast discovery and reachable bootstrap addresses. When those paths are unavailable, an existing peer can import a refreshed signed invitation to update its connection settings.

## 3. Place stages

The admin approves an artifact or a pinned Hugging Face revision. Workers reconcile the catalog, filter stages by their offered disk and weight budgets, then prefer eligible ranks that have no ready provider. Each contender publishes a short-lived claim before downloading. On a collision visible to both peers, an established claim wins or peer identity breaks a tie between tentative claims.

The winner fetches the files it needs directly from the approved origin. When the source layout makes this worthwhile, Hugging Face installs can use byte ranges. The worker verifies and loads the stage before publishing it as ready. Claims expire or stop counting when the claimant disappears. A worker with spare capacity can deliberately add a replica once eligible primary stages are covered. During network partitions, workers can see different claims and duplicate a download.

With only one copy per rank, losing any of the three example workers breaks that model’s route. A backup on the same laptop can cover a worker-process failure. A backup on another laptop can also cover loss of the original laptop if a complete compatible route survives.

## 4. Run and recover a session

The requester selects one compatible worker per rank and reserves the route from output to ingress. It binds each downstream stage to its assigned upstream worker’s authenticated key. The prompt is sent once for prefill, potentially in chunks. Decode then adds one sampled token per pass, with each intermediate activation sent directly to the next worker. The last stage returns its result to the requester, which owns the client stream.

Each stage keeps its live KV cache in its own runtime. For staged recovery, the requester can store a bounded post-prefill checkpoint of the inputs needed to rebuild the stage state. If a stage fails during decode and a compatible replacement is available, the requester can reserve a replacement route, restore those inputs, and replay already emitted token IDs once. The client continues on the same stream if recovery succeeds. Sessions release their slots and remove temporary checkpoint files when they finish. An idle checkpoint also expires by TTL.
