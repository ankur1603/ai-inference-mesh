# Create a cluster and edit its model catalog

A cluster ID is the SHA-256 fingerprint of the public signing key in its descriptor. A joining peer imports the signed descriptor and pins the expected fingerprint. Catalog revisions spread through the cluster's Kademlia DHT, where peers verify the signature and prefer the newest revision. The requester caches its last verified revision and uses its model alias, bundle hash, and stage count to find a compatible route.

## Create or join from Mesh home

Start the Go portal from the repository root.

```sh
bash scripts/start-portal.sh
```

Open [Mesh home](http://127.0.0.1:8086/) and choose **Create cluster** or **Join a cluster**. Mesh displays the detected peer IP and uses it by default. Open **Advanced** to override it if the other laptops connect through a different network. The owner’s peer listeners default to TCP port 41002 for discovery and port 8094 for HTTPS enrollment. Set `-discovery-port` and `-enroll-port` before creation to use different ports. Use `-peer-port` to give QUIC a fixed UDP port.

When a new cluster starts, **Members and invites**, **Model catalog**, **Cluster status**, and **Test Chat** use the same local address. The **Members** page shows the trusted cluster ID and downloads the signed invite. On the other laptop, start the same portal with its own state directory and import the invite.

The new catalog starts empty. To add staged text models from Hugging Face, use the Model Catalog form. Choose **Run inference on this laptop** during creation to offer worker capacity. Install the selected runtime with `python3 scripts/install.py` first. Older catalogs still verify with their original signatures. Only the staged entries appear in the serving catalog.

Restart the portal with the same state directory to reopen the saved cluster and its configured ports. The earlier catalog walkthrough below also covers setting up the components explicitly.

## Try the catalog editor on one Mac

Run the certificate and binary build commands from the [QUIC setup](static-quic-route.md#try-it-on-one-mac) through the definition of `MESH_BUNDLE`. Use unused ports if you already have a demo running.

Create the cluster:

```sh
MESH_AUTHOR="$MESH_TLS/cluster-author"
MESH_ID=$("$MESH_BIN" cluster create -dir "$MESH_AUTHOR" -name "Local MLX Lab")
```

In a terminal, start stage A as the first bootstrap peer:

```sh
stage() {
  local rank=$1 port=$2 name=$3
  shift 3
  local state="$MESH_TLS/cluster-$name"
  "$MESH_BIN" cluster join -dir "$state" \
    -descriptor "$MESH_AUTHOR/cluster.json" -cluster-id "$MESH_ID" || return
  "$MESH_BIN" -cluster-state "$state" -model-id qwen3 -python .venv/bin/python \
    -stage-root "$MESH_BUNDLE" -stage-index "$rank" -peer-listen "127.0.0.1:$port" \
    -peer-ca "$MESH_TLS/ca.pem" -peer-cert "$MESH_TLS/$name.pem" -peer-key "$MESH_TLS/$name.key" "$@"
}

stage 0 34410 a -discovery-listen /ip4/127.0.0.1/tcp/34500 &
```

Copy the full address from A's `discovery address` log, including the `/p2p/…` suffix, into `MESH_SEED`:

```sh
MESH_SEED='<A discovery address>'
stage 1 34411 b -discovery-seeds "$MESH_SEED" &
stage 2 34412 c -discovery-seeds "$MESH_SEED" &

"$MESH_BIN" -cluster-state "$MESH_AUTHOR" -catalog-admin \
  -listen 127.0.0.1:8085 -discovery-seeds "$MESH_SEED" \
  -peer-ca "$MESH_TLS/ca.pem" -peer-cert "$MESH_TLS/requestor.pem" \
  -peer-key "$MESH_TLS/requestor.key"
```

Approve the local staged bundle on the cluster author:

```sh
"$MESH_BIN" cluster add-model -dir "$MESH_AUTHOR" -model-id qwen3 \
  -bundle "$MESH_BUNDLE/bundle-manifest.json"
```

The [catalog editor](http://127.0.0.1:8085/catalog) displays the signed revision and bundle hash. Check the requester and send a prompt:

```sh
curl http://127.0.0.1:8085/v1/models
curl -N http://127.0.0.1:8085/v1/chat/completions \
  -H 'Content-Type: application/json' \
  -d '{"model":"qwen3","messages":[{"role":"user","content":"Answer with only the city name. What is the capital of France?"}],"max_tokens":12,"stream":true}'
```

Adding a model approves its bundle for routing. To serve it, a worker for each stage must load the matching bundle and advertise the same model ID. The API returns `503 model_unavailable` until the complete route is available. For automatic stage downloads, use a [published artifact index](model-artifacts.md) as the bundle source.

In a cluster launched by the local setup portal, the **Local workers** panel lets you select an approved downloadable model and click **Serve model locally**. The launcher unloads its previous model and starts one local worker per stage. Click **Offload local model** to stop those workers and leave the requester and catalog online. The last selection is used when you start the saved cluster again.

## Check serving coverage

For heterogeneous clusters, see [llama.cpp middle stages](model-artifacts.md#qwen3-middle-stages-with-llamacpp).

Open [Cluster status](http://127.0.0.1:8085/catalog/status) from the catalog editor or on any joined requester. The page shows the last verified signed revision and checks providers on demand. Each slot shows the QUIC endpoints the requester found and whether they responded with the expected model, bundle, and stage identity. **Busy** means a compatible peer already held a reservation when checked. **Ready** means the requester could reach compatible peers for a complete route at the time of the check. Actual inference still reserves the route and exercises the links between stages.

Refresh the page after starting or stopping a worker. For a machine-readable snapshot, request `/catalog/status?format=json`. Use the same build on the requester and workers so the checks can report busy stages and speech experts.

Pass `-worker-host` to each worker with the same label for processes on one Mac and a different label for each other Mac in the cluster. The status page reports **Ready with backup** when the ready peers still form a compatible route after removing the peers from each reported Mac in turn. Providers with missing host labels appear as **Backup placement unknown** when their placement could affect the result. The check reflects workers with loaded stages and available capacity.

### Supported staged text checkpoints

The distributed text runtime supports built-in MLX Qwen3 checkpoints and Llama checkpoints with full attention in every layer. Llama checkpoints must declare `tie_word_embeddings` in `config.json` so the packager can assign the input embeddings to the output stage when needed. Both use the same stage adapter and Safetensors bundle format. The existing Qwen3 bundles can be reused.

For a small Llama-architecture model, open **Model Library → Add model → From Hugging Face** and enter `mlx-community/SmolLM-135M-Instruct-4bit`. Set three stages and prepare the model. Start a cluster from its library card, then use **Test chat**.

### Verify on separate Macs

1. Use the catalog workflow above with distinct stage workers on separate Apple Silicon Macs. Bind each worker’s `-peer-listen` and `-discovery-listen` to its reachable LAN address. Use QUIC certificates with those IP addresses or DNS names in their subject alternative names and pass the full libp2p multiaddresses in `-discovery-seeds`. Keep the requester's HTTP listener on loopback.
2. Serve Qwen3 and add a standby for the middle stage with the same model ID, bundle, and stage rank. Check that the requester sees two middle-stage peers and that a normal chat returns output. For a reproducible failure test, start a long streaming request with only the primary middle stage offering capacity, then let the standby advertise before stopping the primary.
3. Once the stream emits text, stop the primary. Check that the requester logs a checkpoint restore, the stream reaches `[DONE]`, and the text matches the uninterrupted greedy run. Refresh the status page to see which endpoint is still reachable. Then stop the standby and check that the middle stage shows missing coverage. Bring a worker back and check that a new request succeeds.
4. Stop the process publishing the signed catalog and open the status page from a separate joined requester. Verify that the requester still sees the signed revision and can run inference through the remaining serving peers. Keep a reachable copy of the signed catalog for later joins.

## Join from another requester

To enroll a laptop and start an automatic worker from the browser, use [browser enrollment](enrollment.md#join-through-the-browser). The manual setup below is also available for requesters and workers with existing credentials.

Share `cluster.json`, the cluster ID through a trusted channel, and one or more bootstrap addresses. Keep `catalog.key` on the author Mac. Each daemon uses its own state directory and libp2p identity. The existing QUIC CA and peer certificates authorize inference traffic separately.

```sh
"$MESH_BIN" cluster join -dir "$MESH_TLS/joined" \
  -descriptor "$MESH_AUTHOR/cluster.json" -cluster-id "$MESH_ID"

"$MESH_BIN" -cluster-state "$MESH_TLS/joined" \
  -listen 127.0.0.1:8086 -discovery-seeds "$MESH_SEED" \
  -peer-ca "$MESH_TLS/ca.pem" -peer-cert "$MESH_TLS/requestor.pem" \
  -peer-key "$MESH_TLS/requestor.key"
```

### Choose a node name during join

The node's display name defaults to the local OS login name. Give the node a cluster-specific name when multiple workers share the same login or you want a more descriptive label.

```sh
"$MESH_BIN" cluster join -dir "$MESH_TLS/joined" \
  -descriptor "$MESH_AUTHOR/cluster.json" -cluster-id "$MESH_ID" \
  -node-name "Office Mac"
```

For browser setup, start the portal on the Mac that is joining:

```sh
"$MESH_BIN" cluster join-portal -dir "$HOME/ai-inference-mesh-node/state"
```

Open [Join cluster](http://127.0.0.1:8086/join), upload the signed `cluster.json`, enter the trusted cluster ID, and set **Node name in this cluster**. The portal saves the trusted descriptor and the node profile. Start the requester or worker with the same `-cluster-state` and the normal certificates and seed information.

To save that joined cluster in the local **Clusters** portal, register the profile once on the joining Mac with its existing QUIC credentials and bootstrap address.

```sh
python3 scripts/cluster-portal/mesh_portal.py portal --register-only \
  --joined-state "$HOME/ai-inference-mesh-node/state" \
  --peer-ca "$MESH_TLS/ca.pem" \
  --peer-cert "$MESH_TLS/requestor.pem" \
  --peer-key "$MESH_TLS/requestor.key" \
  --discovery-seeds "$MESH_SEED"
```

Open [Clusters](http://127.0.0.1:8086/) and click **Connect**. This starts the local OpenAI-compatible requester with links to **Cluster status** and **Test chat**. Future portal launches remember the joined profile and certificate paths. The worker still starts through the LAN worker setup with its own resource limits and stage configuration.

The status page shows the reported name beside each reachable worker. The libp2p peer ID still identifies the peer when names are duplicated. Use an override at join time if you prefer to share a nickname with peers instead of the default login name.

The joined requester fetches the catalog from peers and exposes its models at `/v1/models`. Signed catalog data can also be published by a peer started with `-catalog-source /path/to/catalog.json`. That peer needs the signed file and the cluster descriptor. Catalog replication uses DHT retention, so keep a peer publishing the latest signed catalog if new requesters need to find it after the network has been offline or records have expired.

For scripts, use `mesh cluster add-model -dir "$MESH_AUTHOR" -model-id qwen3 -bundle "$MESH_BUNDLE/bundle-manifest.json"`. Saving the same alias and bundle preserves the revision. Saving a different bundle under that alias changes the route for future requests once they fetch the new revision.
