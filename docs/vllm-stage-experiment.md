# vLLM middle-stage experiment

Use a three-stage full-attention Qwen3 Safetensors bundle and an NVIDIA GPU on Linux with compute capability 8.0 or higher. MLX serves the first and last stages. The experimental worker calls vLLM's Qwen3 decoder layers and FlashAttention with FP16 weights and KV pages. Mesh still owns the QUIC route, request lifecycle, and input replay. The experiment uses one session per stage and runs eager execution. It does not run the vLLM scheduler, continuous batching, or prefix caching.

## Start the middle worker

On the Linux machine, follow the [vLLM 0.19 GPU requirements](https://docs.vllm.ai/en/v0.19.0/getting_started/installation/gpu/) and install the pinned dependencies into a dedicated CUDA environment. The default Mesh installer uses its existing platform selection.

```sh
python3 -m venv .mesh-runtime/vllm-pilot
.mesh-runtime/vllm-pilot/bin/pip install -r worker/requirements-vllm-stage.txt
.mesh-runtime/vllm-pilot/bin/python -c 'import torch; assert torch.cuda.is_available(); print(torch.cuda.get_device_name(0))'
go build -o /tmp/mesh-vllm-pilot ./cmd/mesh
```

Copy the bundle manifest and `stage-001/` from the same three-stage bundle used by the MLX peers. Use the [static QUIC route guide](static-quic-route.md) to create distinct identities. Issue the Linux worker a certificate with its actual reachable LAN IP or DNS name in the server certificate's subject alternative names. Copy its own leaf certificate, private key, and the public CA certificate to Linux.

```sh
CUDA_VISIBLE_DEVICES=0 /tmp/mesh-vllm-pilot -runtime vllm \
  -python .mesh-runtime/vllm-pilot/bin/python -model-id qwen3 \
  -stage-root "$MESH_BUNDLE" -stage-index 1 -peer-listen "$LINUX_LAN_IP:34401" \
  -peer-ca "$MESH_TLS/ca.pem" -peer-cert "$MESH_TLS/vllm.pem" -peer-key "$MESH_TLS/vllm.key"
```

The worker verifies its assigned tensors and runs a prefill and decode probe before it opens its QUIC listener. To exercise checkpoint recovery, add a known-good MLX replica of rank 1 to the candidate slot with the `|` syntax and stop one middle worker during an active stream. Keep the candidate slot restricted to the vLLM address when measuring performance.

## Compare routes

Run two requesters on the Mac using the same entry and exit workers and the same Qwen3 bundle. Point one at the existing middle worker and the other at the Linux vLLM worker. Use ports `8082` and `8083` for their loopback APIs. For a comparison that holds the network path constant, run a llama.cpp middle worker on the same Linux host as a baseline. Test each route sequentially when the endpoints share stages.

```sh
python3 scripts/benchmark_stage_routes.py \
  --baseline http://127.0.0.1:8082/v1 --candidate http://127.0.0.1:8083/v1 \
  --model qwen3 --requests 8 --concurrency 4 --tokens 64
```

The benchmark warms each route and reports latency to first visible text, estimated decode rate, aggregate completion tokens per second, and errors. A single three-stage route can reject overlapping requests with HTTP 503 while its slots are reserved. The concurrent trial measures that admission behavior and the throughput of completed requests. Before interpreting speed, send the same deterministic chat request to both routes and verify that both complete with sensible output. FP16 execution can change individual output tokens relative to MLX.
