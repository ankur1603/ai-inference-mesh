# Discover QUIC stage peers with Kademlia

The requester pins a model alias and a Safetensors bundle manifest. Each stage publishes a Kademlia provider record for its model alias, bundle digest, and stage number once its MLX worker and QUIC listener are ready. The requester uses discovery to find candidate addresses, then validates the same bundle and reserves the complete route over authenticated QUIC. A serving peer can also act as a bootstrap peer.

## Try it on one Mac

Use the certificate and binary build commands from the [QUIC setup](static-quic-route.md#try-it-on-one-mac). Keep the variables `MESH_BIN`, `MESH_TLS`, and `MESH_BUNDLE`. Use the same cluster ID and a different persistent libp2p identity file for each daemon.

```sh
stage() {
  RANK=$1 PORT=$2 NAME=$3
  shift 3
  "$MESH_BIN" -model-id qwen3 -python .venv/bin/python \
    -stage-root "$MESH_BUNDLE" -stage-index "$RANK" -peer-listen "127.0.0.1:$PORT" \
    -peer-ca "$MESH_TLS/ca.pem" -peer-cert "$MESH_TLS/$NAME.pem" -peer-key "$MESH_TLS/$NAME.key" \
    -cluster-id lab -discovery-key "$MESH_TLS/$NAME.identity" "$@"
}

stage 0 34410 a -discovery-listen /ip4/127.0.0.1/tcp/34500 &
```

Copy A's full `discovery address .../p2p/...` log line, taking only the address, and set `MESH_SEED` to that value. Then start B, C, and the requester:

```sh
stage 1 34411 b -discovery-seeds "$MESH_SEED" &
stage 2 34412 c -discovery-seeds "$MESH_SEED" &

"$MESH_BIN" -model-id qwen3 -listen 127.0.0.1:8084 \
  -cluster-id lab -discovery-bundle "$MESH_BUNDLE/bundle-manifest.json" \
  -discovery-key "$MESH_TLS/requestor.identity" -discovery-seeds "$MESH_SEED" \
  -peer-ca "$MESH_TLS/ca.pem" -peer-cert "$MESH_TLS/requestor.pem" \
  -peer-key "$MESH_TLS/requestor.key"
```

Send the same [chat request](static-quic-route.md#try-it-on-one-mac) to port `8084`. While a stage is missing or its advertisement is propagating, the local API returns `503 model_unavailable` with `Retry-After`. A replacement stage can start on a different QUIC address with the same bundle. The requester discovers it on the next lookup.

## LAN setup

Give each stage a reachable libp2p address and put the full addresses of one or more existing peers in `-discovery-seeds`. Configure the existing QUIC TLS certificates for the actual LAN hostnames or IPs. If the stage binds its QUIC socket to a wildcard address, use `-peer-advertise` to publish its routable address.

Discovery uses a cluster-specific protocol namespace. The QUIC stage connections continue to require certificates issued by the configured CA. Use this discovery mode within a trusted LAN or VPN. The [signed catalog workflow](model-catalog.md) lets joined requesters discover model aliases using a cluster descriptor. QUIC certificate provisioning remains separate.
