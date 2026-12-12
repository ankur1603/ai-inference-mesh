# MLX Inference Mesh

A design for peer-to-peer inference on Apple Silicon. Each peer can serve a whole MLX model or a contiguous range of transformer layers. Any reachable peer can accept a request and coordinate that session, so clients can connect through multiple peers.

Open [the architecture scene](docs/architecture.excalidraw) in [Excalidraw](https://excalidraw.com/). Use **Main menu → Open** to load the file. The canvas has three frames for the peer mesh, the inference request, and peer lifecycle and recovery.

The [v0.7 reference architecture](docs/reference-architecture.excalidraw) recreates the shared-gateway diagram, including its model catalog, cluster manifests, model slots, and operational notes.

## How a request moves

- **Membership.** SWIM probes peers and spreads membership changes. Scuttlebutt reconciles versioned metadata such as endpoints and capacity hints.
- **Discovery.** Kademlia returns provider candidates for a whole-model revision or for each stage in a compatible bundle. Peers publish signed, expiring records after loading their weights. The receiving peer verifies the candidate and reserves capacity before starting prefill.
- **Execution.** A whole-model peer can run inference locally. For a partitioned model, the selected MLX peers pass hidden-state activations directly over QUIC. Each stage holds its own session KV cache. The last stage samples each token and sends its ID to the first stage for the next decode step and to the receiving peer for client streaming.
- **Recovery.** A stale or busy provider can be replaced before prefill. Losing an active stage ends the session. A fresh attempt assembles another complete pipeline and starts with prefill.

The first design assumes a private LAN or VPN, preconfigured peer identities, multiple interchangeable peer addresses for bootstrap, and locally provisioned model bundles. This repository starts with the architecture.
