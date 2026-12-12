# MLX inference mesh build breakdown

Start with a CLI, one Go peer daemon per node, and a long-lived Python/MLX worker on each serving Mac. Any admitted peer can coordinate a request. The first implementation uses a private LAN, manually provisioned bundles, and authenticated peer connections. Public internet operation follows once the same pipeline works across real machines and survives failures. Contribution accounting and priority are outside this build scope.

## Components and ownership

| Component | Owns | Initial interface or deliverable |
|---|---|---|
| Peer CLI and client API | Operator commands and the client request lifecycle | Create or join a cluster, load or drain a bundle, inspect peer status, and stream a generation request. Accept a model reference, prompt, and generation limits. Propagate client cancellation. |
| Cluster identity and admission | Cluster IDs, persistent peer keys, bootstrap, and join policy | Create and verify a signed descriptor. Admit peer identities using an explicit allowlist on the first private LAN. Start a peer using any reachable seed from the descriptor. Keep cluster admission separate from network reachability. |
| Signed catalog and local bundle store | Approved model revisions and compatible layouts | Resolve an approved model to either a whole checkpoint or an ordered stage layout. Verify catalog signatures, artifact digests, and stage compatibility before serving. Cache the highest accepted catalog revision locally and serve verified copies to peers. Reuse the existing Safetensors partitioner and manifest layout. |
| MLX worker and local admission | Loaded weights, session KV caches, and memory reservations | Load a whole model or physical stage. Provide reserve, start, and release operations over a Unix-domain socket. Keep leases, memory budgets, and cancellation inside the worker. Reuse the MLX stage loader and deterministic baseline. |
| Worker access and peer transport | Local IPC and authenticated remote worker sessions | Implement the same worker session contract for local IPC and libp2p QUIC. Send bounded, versioned frames. Activation frames carry the session, phase, position, tensor shape and dtype, and binary payload. Keep wire types inside the adapters. |
| Session coordinator | Provider choice, route validation, and end-to-end lifecycle | Prefer an available whole-model worker. Otherwise, select a compatible worker for every slot in one bundle. Reserve the full route before prefill. Hold route state until completion, cancellation, or failure, then release it. |
| Discovery and provider publication | Candidate lookup and the serving advertisement lifecycle | Begin with a static provider map behind the coordinator's lookup interface. Add cluster-scoped Kademlia lookup and publish only for workers that are ready. Verify the candidate's identity and exact serving capabilities before reserving. Stop refreshing advertisements when draining. |
| Membership and internet connectivity | Liveness hints and routes between peers | Add SWIM within trusted membership groups. Keep provider availability checks on the worker path. For internet operation, add interchangeable reachable seeds, relay fallback, and direct connections where possible. Apply public or private admission at the authenticated session boundary. |
| Diagnostics and verification | Evidence that a session worked and cleaned up | Correlate logs by request, session, peer, and stage. Record time to first token, inter-token latency, reservation failures, and cleanup outcomes. Compare deterministic token IDs against a whole-model baseline and capture a trace for the physical handoffs. |

## Contracts that keep the modules independent

- **Provider lookup.** The coordinator passes a cluster ID and exact serving identity. Whole-model candidates use the approved checkpoint identity. Stage candidates also include the bundle digest and stage ID. Lookup returns candidates. A successful worker reservation establishes current availability.
- **Worker lease.** Reserve a specific artifact and request budget with an expiry. Starting a session consumes its reservation. Release is idempotent and expiry handles abandoned reservations. The local adapter and QUIC adapter expose the same behavior to the coordinator. The worker owns the capacity decision.
- **Execution.** Select and pin a complete route for each session. The first stage embeds tokens, intermediate stages transfer activations directly, and the final stage returns sampled token IDs to the first stage and the receiving peer. Every stage retains its own cache. Before prefill, retry an unavailable candidate after releasing partial reservations. After prefill begins, end a failed session and require fresh prefill on a new route.
- **Dependency direction.** The coordinator owns the small lookup and worker interfaces it consumes. Local IPC, QUIC, and Kademlia satisfy those interfaces. Cluster policy resolves approved artifacts, and the Python process keeps MLX objects and cache handling private. Add extension points where an existing caller needs them.

## Build order and acceptance checks

| Milestone | Build | Done when |
|---|---|---|
| **1. One Mac, whole model** | CLI, local catalog and bundle verification, Go-to-Python worker calls, reservations, streaming | The CLI streams output from a loaded MLX model. Fixed-input greedy output matches the baseline. Cancellation and lease expiry free capacity for another request. |
| **2. Three Macs, pinned stages** | Partition a small Qwen3 checkpoint into three stages. Add QUIC transport, session routing, and a static provider map. | A single request matches the unsplit baseline with greedy decoding. Traces show direct stage handoffs. A failed reservation releases the partial route, and killing an active stage ends the stream and clears the surviving sessions. |
| **3. Self-discovering private LAN** | Make cluster create/join and signed catalog replication work across peers. Replace static discovery with Kademlia; add SWIM within the trusted group. | A new node can join through a different seed. A request entering through any admitted peer finds a valid serving route. An incompatible bundle is rejected, and a ready replica can replace a stale or busy candidate before prefill. |
| **4. Public and private internet clusters** | Add internet bootstrap and relays, public discovery, private invitation checks, and per-peer resource limits. | Peers on different networks can join and serve. A public cluster is discoverable, a private cluster rejects an uninvited identity, and a relayed connection works when direct reachability is unavailable. |

After milestone 3, use measured replica shortages and routing traces to decide when demand-driven placement is worth adding. Manual placement keeps the initial work focused on correctness of routing and execution. Scuttlebutt remains optional for exchanging slow-changing placement hints.
