# MLX Inference Mesh

A design for peer-to-peer inference on Apple Silicon. Each peer can serve a whole MLX model or a contiguous range of transformer layers. Any reachable peer can accept a request and coordinate that session, so clients can connect through multiple peers.

Start with the [cluster overview](docs/cluster-overview.excalidraw) for the create/join, inference, and contribution flows. Public and private clusters can run on a LAN or over the internet. Each cluster publishes a signed catalog, and contribution can earn scheduling priority within that cluster.

Open [the architecture scene](docs/architecture.excalidraw) in [Excalidraw](https://excalidraw.com/). Use **Main menu → Open** to load the file. The canvas has three frames for the peer mesh, the inference request, and peer lifecycle and recovery.

The [v0.7 reference architecture](docs/reference-architecture.excalidraw) recreates the shared-gateway diagram, including its model catalog, cluster manifests, model slots, and operational notes.

## How a request moves

- **Membership.** SWIM probes peers and spreads membership changes. Scuttlebutt is optional for reconciling slow-changing placement hints. Each worker decides whether it can take a request when the coordinator asks for a reservation.
- **Discovery.** Kademlia returns provider candidates for a whole-model revision or for each stage in a compatible bundle. Peers publish signed, expiring records after loading their weights. The receiving peer verifies the candidate and reserves capacity before starting prefill.
- **Execution.** A whole-model peer can run inference locally. For a partitioned model, the selected MLX peers pass hidden-state activations directly over QUIC. Each stage holds its own session KV cache. The last stage samples each token and sends its ID to the first stage for the next decode step and to the receiving peer for client streaming.
- **Recovery.** A stale or busy provider can be replaced before prefill. Losing an active stage ends the session. A fresh attempt assembles another complete pipeline and starts with prefill.

The detailed architecture scene starts with a private LAN or VPN, preconfigured peer identities, multiple interchangeable peer addresses for bootstrap, and locally provisioned model bundles. This repository starts with the architecture.

## Implementation principles

- **Give each component one job.** Cluster policy controls admission and approves models. Discovery returns candidate peer IDs. The session coordinator reserves and releases a route. The MLX worker owns capacity and execution. Contribution policy evaluates completed service. Keep these as modules in one peer daemon with a local MLX worker.
- **Keep interfaces small and owned by their callers.** The coordinator needs provider lookup, worker reservation, execution, and release. Keep Kademlia records, QUIC messages, and MLX objects inside their adapters. Add interfaces at these boundaries when they support testing or a real alternative.
- **Preserve behavior across interchangeable implementations.** Whole-model and layer workers share reservation, cancellation, and cleanup semantics. Cluster policies share an admission and priority contract. Test those contracts with real adapters as well as test doubles.
- **Reuse where the behavior matches.** Use the existing model partitioner and MLX stage loader. Keep the scheduler independent of the transport and runtime so it can be tested without a network or GPU.
