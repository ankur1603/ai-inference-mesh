# MLX Inference Mesh

A design for peer-to-peer inference on Apple Silicon. Each peer can serve a whole MLX model or a contiguous range of transformer layers. Any reachable peer can accept a request and coordinate that session, so clients can connect through multiple peers.

Start with the [detailed cluster architecture](docs/cluster-overview.excalidraw). Its four frames cover cluster creation and trust, peer components, inference routing, and recovery. Public and private clusters can run on a LAN or over the internet. Each cluster signs its own catalog, and peers replicate it.

Use **Main menu → Open** in [Excalidraw](https://excalidraw.com/) to load a scene. The [private-LAN architecture sketch](docs/architecture.excalidraw) is the earlier design for a trusted peer group.

The [v0.7 reference architecture](docs/reference-architecture.excalidraw) recreates the shared-gateway diagram, including its model catalog, cluster manifests, model slots, and operational notes.

## Run the local API

The local API can run one whole MLX model or a staged Qwen3 bundle on one Mac. Use Go 1.26 and a Python 3.11 or 3.12 environment on Apple Silicon.

```sh
python3 -m venv .venv
.venv/bin/python -m pip install -r worker/requirements.txt
```

If you have the sibling `distributed-mlx-poc` checkout with the cached Qwen3 model, start the daemon from this repository with:

```sh
go run ./cmd/mesh -python .venv/bin/python \
  -model ../distributed-mlx-poc/models/hf/hub/models--mlx-community--Qwen3-0.6B-4bit/snapshots/73e3e38d981303bc594367cd910ea6eb48349da8 \
  -model-id qwen3
```

For a different model, set `-model` to the directory containing its MLX `config.json`, tokenizer, and Safetensors weights.

Point a text Chat Completions client at `http://127.0.0.1:8080/v1`. List the loaded model with `GET /v1/models`. To try streaming directly:

```sh
curl -N http://127.0.0.1:8080/v1/chat/completions \
  -H 'Content-Type: application/json' \
  -d '{"model":"qwen3","messages":[{"role":"user","content":"Say hello in one sentence."}],"stream":true}'
```

The API supports text chat, streaming or complete responses, token limits, temperature, and top-p. It uses greedy decoding by default and accepts one generation at a time.

### Run three MLX stages

Use the existing three-stage Safetensors bundle from the sibling checkout:

```sh
go run ./cmd/mesh -python .venv/bin/python \
  -stage-root ../distributed-mlx-poc/models/qwen3-0.6b-3stage-v2 \
  -model-id qwen3 -listen 127.0.0.1:8081
```

The daemon reads the number of stages from `bundle-manifest.json`. It starts one process per contiguous layer range and verifies each worker's runtime shards before opening the API. The staged daemon uses the same requests as whole-model mode at `http://127.0.0.1:8081/v1`.

The workers exchange activations over the local MLX ring, which uses consecutive loopback ports starting at 32323. Use `-stage-port` to choose another starting port for a second staged daemon. After prefill, each stage saves its own KV cache in the requesting daemon's private temporary directory. If a stage fails after all snapshots are saved, the daemon rebuilds the local ring once, reloads the checkpoint, and replays emitted token IDs without sending them twice. The same API stream stays open during the attempt. If there is no complete checkpoint or recovery fails, the stream ends with an error.

Checkpoint files are isolated per request. The daemon removes them after completion or cancellation, and expires idle files after five minutes by default (`-checkpoint-ttl 5m`). Workers still keep their active KV cache in memory. Reducing live cache memory requires a separate cache paging design. Use the peer mode below to discover workers over the network.

### Run independent stage peers

See the [static QUIC route guide](docs/static-quic-route.md) for starting three independent stage peers and one local API requester, including the certificate setup and an optional standby stage. The [Kademlia guide](docs/kademlia-discovery.md) shows how to find those peers from a bootstrap address and a pinned model bundle.

## How a request moves

- **Membership.** SWIM probes peers and spreads membership changes within trusted groups. Scuttlebutt is optional for reconciling slow-changing placement hints. Each worker decides whether it can take a request when the coordinator asks for a reservation.
- **Discovery.** Kademlia returns provider candidates for a whole-model revision or for each stage in a compatible bundle. Peers publish signed, expiring records after loading their weights. The receiving peer verifies the candidate and reserves capacity before starting prefill.
- **Execution.** A whole-model peer can run inference locally. For a partitioned model, the selected MLX peers pass hidden-state activations directly over QUIC. Each stage holds its own session KV cache. The last stage samples each token and sends its ID to the first stage for the next decode step and to the receiving peer for client streaming.
- **Recovery.** A stale or busy provider can be replaced before prefill. The local staged runtime can restore a complete post-prefill checkpoint once after worker loss. A fresh request starts with prefill when a checkpoint is unavailable or recovery fails.

Start with manually placed model bundles and interchangeable bootstrap peers. Public internet connectivity can use QUIC with distributed relay peers where direct connections are unavailable.

See the [build breakdown](docs/build-breakdown.md) for component contracts, reuse points, and milestone acceptance checks.

## Implementation principles

- **Give each component one job.** Cluster policy controls admission and approves models. Discovery returns candidate peer IDs. The session coordinator reserves and releases a route. The MLX worker owns capacity and execution. Keep these as modules in one peer daemon with a local MLX worker.
- **Keep interfaces small and owned by their callers.** The coordinator needs provider lookup, worker reservation, execution, and release. Keep Kademlia records, QUIC messages, and MLX objects inside their adapters. Add interfaces at these boundaries when they support testing or a real alternative.
- **Preserve behavior across interchangeable implementations.** Whole-model and layer workers share reservation, cancellation, and cleanup semantics. Cluster policies share an admission contract. Test those contracts with real adapters as well as test doubles.
- **Reuse where the behavior matches.** Use the existing model partitioner and MLX stage loader. Keep the scheduler independent of the transport and runtime so it can be tested without a network or GPU.
