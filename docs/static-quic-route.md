# Independent MLX stage peers over QUIC

A requesting daemon exposes the local OpenAI-compatible API. Each independently started stage daemon loads one verified stage bundle and serves it over authenticated QUIC. The configured route lists the stage slots in layer order. The requestor reserves the route before prefill. Stage activations move directly between neighboring peers, while the last stage returns generated token events to the requestor.

## Try it on one Mac

From the repository root, use the Python environment and Qwen3 bundle from the [local API setup](../README.md#run-the-local-api). Create a CA and four distinct test identities. The following certificates cover loopback and expire after one day.

```sh
MESH_TLS=$(mktemp -d)
umask 077
openssl req -x509 -newkey rsa:2048 -nodes -days 1 -subj '/CN=MLX test CA' \
  -keyout "$MESH_TLS/ca.key" -out "$MESH_TLS/ca.pem"
printf 'subjectAltName=IP:127.0.0.1\nextendedKeyUsage=serverAuth,clientAuth\n' > "$MESH_TLS/leaf.ext"
for name in a b c requestor; do
  openssl req -new -newkey rsa:2048 -nodes -subj "/CN=$name" \
    -keyout "$MESH_TLS/$name.key" -out "$MESH_TLS/$name.csr"
  openssl x509 -req -in "$MESH_TLS/$name.csr" -CA "$MESH_TLS/ca.pem" \
    -CAkey "$MESH_TLS/ca.key" -CAcreateserial -days 1 -extfile "$MESH_TLS/leaf.ext" \
    -out "$MESH_TLS/$name.pem"
done

MESH_BIN="$MESH_TLS/mesh"
go build -o "$MESH_BIN" ./cmd/mesh
MESH_BUNDLE=../distributed-mlx-poc/models/qwen3-0.6b-3stage-v2

stage() {
  "$MESH_BIN" -model-id qwen3 -python .venv/bin/python \
    -stage-root "$MESH_BUNDLE" -stage-index "$1" -peer-listen "127.0.0.1:$2" \
    -peer-ca "$MESH_TLS/ca.pem" -peer-cert "$MESH_TLS/$3.pem" -peer-key "$MESH_TLS/$3.key"
}

stage 0 34400 a &
stage 1 34401 b &
stage 2 34402 c &
```

Wait until all three stages print their serving addresses, then start the requester. The API uses port 8082 so it can run alongside the local whole-model and ring examples.

```sh
"$MESH_BIN" -model-id qwen3 -listen 127.0.0.1:8082 \
  -peers '127.0.0.1:34400,127.0.0.1:34401,127.0.0.1:34402' \
  -peer-ca "$MESH_TLS/ca.pem" -peer-cert "$MESH_TLS/requestor.pem" \
  -peer-key "$MESH_TLS/requestor.key"
```

From another terminal, send a request:

```sh
curl -N http://127.0.0.1:8082/v1/chat/completions \
  -H 'Content-Type: application/json' \
  -d '{"model":"qwen3","messages":[{"role":"user","content":"What is the capital of France?"}],"stream":true}'
```

Stop the stage background jobs with `kill %1 %2 %3` in the terminal that launched them, adjusting the job numbers if the shell already had background jobs.

## LAN routing and recovery

Restart the requester and all stage peers together when upgrading from the previous QUIC protocol version.

- Each serving Mac needs the same `bundle-manifest.json` and only its own `stage-NNN` directory. Give each daemon an identity signed by the trusted CA. Include its actual LAN IP or DNS name in the server certificate's subject alternative names and use that address in the requestor's route. The CA certificate can be distributed to peers. Keep the CA private key with the issuer.
- Add a standby by placing another address in the same stage slot, separated by `|`. For example, `'a.example:34400,b.example:34401|b2.example:34401,c.example:34402'`. A standby must report the same bundle, model config, stage, and layer range.
- After prefill, the requester saves the prompt token IDs for the ingress stage and the incoming activations for each downstream stage. The saved records include their original chunk boundaries. When a Float32 activation contains BF16 values, the checkpoint stores their exact 16-bit representation. It keeps full Float32 values when compaction would lose bits.
- If a stage fails, the requester reserves a compatible route, replays each stage's saved inputs to rebuild its KV cache, then replays emitted tokens without duplicating them in the API stream. There is one recovery attempt. Request-scoped files are deleted after completion, cancellation, or an idle TTL of five minutes by default.
- The three-stage BF16 Qwen3 route stores about 8 MiB of inputs for 2,048 tokens, compared with 224 MiB for the full KV cache. Replaying inputs adds recovery compute. Workers still hold their live KV cache in memory. Regular stage-to-stage activations use Float32 on the wire.
