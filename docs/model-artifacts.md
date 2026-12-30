# Let workers download model stages

The catalog can point workers to a prepared Safetensors bundle. The cluster signs the artifact index digest and the bundle manifest digest. The index lists the size and SHA-256 of every file needed by each stage. A worker fetches the index, the shared manifest, and the files for the stage it selects. It installs the stage in its cache only after verification, loads it with MLX, then announces it through Kademlia.

## Find a published variant for the current mesh

In **Model catalog → Add model → Find published variants**, enter a base repository such as `Qwen/Qwen3-0.6B` to search for publisher-declared quantizations. Enter a name without the owner to search more broadly. Name matches can include unrelated fine-tunes. The search checks up to 100 public results per query and prioritizes MLX-tagged Safetensors. Missing or inaccurate publisher metadata can hide a variant or misstate its ancestry.

Select up to four revisions and choose **Check against this mesh**. Each comparison uses one snapshot of capacity offers. You can also paste an exact repository into the original form and choose **Preview automatic placement**. Inspection reads metadata without installing weights or changing the signed catalog. Review the publisher and pinned revision before choosing **Approve this revision**. Approval checks capacity again. The catalog signs layer boundaries and workers claim their own stages, so the displayed device assignment is a proposed route. Check serving status for the actual assignment.

To list candidate revisions without a cluster, run either command.

```sh
mesh cluster find-variants -query Qwen/Qwen3-0.6B
mesh cluster find-variants -query Qwen3-0.6B-4bit
```

### Qwen3 mixture-of-experts stages

The automatic Hub placement path accepts published MLX Qwen3 MoE checkpoints with a full-attention layer layout and stacked expert weights. Add [Qwen3-Coder-30B-A3B-Instruct-4bit](https://huggingface.co/mlx-community/Qwen3-Coder-30B-A3B-Instruct-4bit/tree/6e302ea604ad9ab206367e2c501d1571023e7b6d) with **Check model fit**. Each layer's router and every expert stay in the same stage. Model fit includes all of those weights and the attention cache per worker.

Upgrade all serving workers to a build that advertises Qwen3 MoE support. These stages require MLX and verified ranged downloads. The Windows llama.cpp middle-stage runtime cannot serve them. This path uses the checkpoint's native positions. YaRN and hybrid Qwen MoE architectures require separate qualification.

### Mixed Mac and Windows routes

MLX workers can serve the first and last stages. Upgraded llama.cpp workers on Windows or Linux can also serve those endpoints for supported standard Qwen3 checkpoints. Older llama.cpp workers can still serve middle layers from the same published Safetensors revision. It accepts supported floating-point tensors or MLX affine 2-, 4- or 8-bit matrices. The existing native adapter expands selected matrices locally for its temporary stage. The preview includes conservative expansion and scratch space. A published GGUF file cannot be substituted for one stage. No new conversion pipeline is required.

The planner considers compatible native and mixed routes when they fit the offered capacity. A managed MLX worker with two free slots can offer both endpoints around a native middle stage. Each endpoint can use at most half that host’s offered resources during planning. A Windows-only route needs two endpoint-capable workers and enough capacity across the full route. For Qwen3.5 hybrid models the planner excludes all native middle workers.

Automatic placement uses stable capacity ordering and favors fewer stages, then MLX-only layouts at the same stage count. This bounded search can miss a feasible split. A preview neither reserves capacity nor checks actual generation or tool calling.

### Compare placements across a catalog

On the owner portal, open **Model catalog → Placement plan** to see serving and
proposed assignments for every catalog model. The plan uses current worker
offers and cache advertisements, including returning workers that have cached
stages. It budgets all models together and estimates downloads for each
proposed route. New assignments currently use upgraded managed MLX workers
and the catalog's existing signed stage boundaries. The view refreshes from
the owner's background inventory, which runs every 45 seconds.

Set `MESH_AUTO_REBALANCE=1` in the owner portal process environment to allow
automatic prewarming from local cache. Mesh verifies the cached files on the
destination first. The source checks that the exact replacement is ready
before it leaves discovery and lets sessions it has already admitted finish.
Recommendations that require downloads stay advisory. Models configured
to scale to zero are excluded from automatic prewarming.

#### Compare an offline snapshot

Use `mesh cluster plan-placement -dir /path/to/owner -snapshot placement.json` to compare
candidate assignments of the current signed stage layouts. The command reads the catalog,
checks the snapshot revision, and prints a JSON recommendation without changing any routes.
A snapshot must include every catalog model, even when a model has no candidate.

- Set `cluster_id` and `catalog_revision` from the signed catalog.
- List each physical worker once in `workers`, keyed by `host`. Its `spare` object gives
  `memory_bytes`, `cache_bytes`, and `sessions` still available after existing workloads.
- For each entry in `models`, give its `alias` and signed `bundle` digest. List healthy,
  resident stages in `current.stages` as `rank` and `host` pairs. Each entry in `candidates`
  needs a complete assignment of those ranks, including a per-stage `additional` capacity
  object and `download_bytes` estimate for replacements. A rank reused on its current host
  has zero additional cost. Count a verified local cache hit as zero download bytes, and
  include the full additional session and resident memory cost when loading a cold stage.
- Optionally set `estimated_millis` on the current and proposed routes to compare measured
  latency. The planner first maximizes model coverage, then minimizes downloads. It uses
  measured improvement to break ties and otherwise prefers fewer changes.

A `prewarm` recommendation fits alongside the current stages using the shared worker budget.
`keep` retains the current serving assignment, and `waiting` means no route was allocated
from the supplied snapshot. If the search limit is reached, `search_limited` is set and the
reported assignments still fit. The command consumes an explicit snapshot and does not
collect live cache data or perform handoffs.


## Inspect a Hugging Face model before enrollment

Run this from the repository root, even on a fresh machine without a cluster profile.

```sh
go run ./cmd/mesh cluster inspect-hub-model -repo mlx-community/Qwen3-0.6B-4bit -stages 3
```

The JSON report includes the pinned revision, format, architecture, declared quantization bits when available, and `staged_compatible`. An incompatible model returns a successful inspection with a `reason`. Invalid requests, network failures and malformed metadata return an error. The command reads repository metadata and, as needed, config, tokenizer assets, the weight index and Safetensors headers. It never installs weights, joins a cluster or edits the catalog.

For a supported layout the report gives strict download, disk and selected weight bytes per stage. Layer intervals exclude the end index. The admission estimate includes one sequence of KV and recurrent state, selected weights, a 12.5% allowance and 256 MiB of overhead. The report checks the model layout independently of live device availability. Chat template sources identify metadata carried with the stage. They do not establish tool-call compatibility.

### Experimental Qwen3.5 text stages

Use automatic placement in the catalog. Leave **Number of stages** blank. Manual catalog entries remain disabled for hybrid models. Mesh requires two or more distinct automatic MLX hosts that advertise `hybrid_text_v1` after probing their installed worker. Older MLX workers, llama.cpp and vLLM workers cannot claim these stages. The planner uses the nested text configuration and the `language_model.` tensor namespace. It skips vision tensors and always uses strict range downloads, even on workers with adaptive downloads enabled. Whole-file GGUF provisioning is separate.

Inspect a proposed three-stage layout at a larger coding context with the following command. Automatic placement may choose different boundaries.

```sh
go run ./cmd/mesh cluster inspect-hub-model \
  -repo blackfan23/Qwen3.8-27B-TURBO-Heretic-NM-DAU-MLX-4bit \
  -revision b37225b589745ba642a3f7d8c21455b93fe066e3 -stages 3 -context-tokens 16384
```

Updated MLX workers use the model’s declared context window. After tokenization, each stage reserves enough KV-cache memory for the rendered prompt and requested output. If a stage lacks memory, Mesh can try another replica. The 4,096-token estimate used for automatic placement is a planning baseline. Older peers and runtimes with fixed-size context pools can still limit the selected route.

## Provision directly from Hugging Face

In **Model catalog**, paste a public MLX Qwen3 or full-attention Llama Hugging Face URL or repository ID. Mesh uses the repository name as the model ID when you leave it blank. With **Number of stages** blank, Mesh chooses layer ranges using live offers from eligible automatic workers. The local demo can also plan two workers within its own available budget. Expand **Revision and stages** to enter a manual stage count. The catalog pins the revision to a commit and signs the selected layer boundaries. Creating the plan downloads the config, tokenizer metadata, weight index when available, and Safetensors headers.

Start compatible workers before submitting an automatic plan. If their available capacity cannot support a complete route, the catalog keeps the form data and reports **Waiting for capacity**. Submit again after more capacity is available. Workers and requesters need a Mesh build that understands signed layer boundaries to use the new catalog. Existing manual entries keep their existing layout and digest.

```sh
mesh cluster add-hub-model -dir "$MESH_AUTHOR" \
  -model-id qwen3 -repo mlx-community/Qwen3-0.6B-4bit -revision main -stages 3
```

Start each MLX worker with the same artifact-cache command in **Start a worker with a budget** below. Workers claim an eligible stage before fetching its weights. The **disk budget** covers the files the worker installs, and the **weight budget** covers the tensors selected for its layer range.

**Strict downloads are the default.** Workers request only the assigned tensor bytes, combining adjacent offsets and processing fragmented ranges sequentially. They build a local Safetensors file even when the stage uses most of a shard. Completed chunks are saved with checksums tied to the pinned revision and the stage's range plan. A retry rechecks those bytes and downloads the missing suffix. An interrupted chunk can be retried once within budget, and the stage stays unavailable until installation completes. Partial stages count toward the disk budget and can be evicted to make room for another stage. Reapprove older Hub entries that lack signed offsets.

Native middle workers use strict downloads for Hub stages. On dense MLX workers use `-adaptive-downloads` on `mesh worker auto` or the dedicated `-artifact-cache` command to permit extra bytes. Adaptive mode merges nearby ranges and slices when it saves at least 25% and 1 MiB in at most 64 requests. Otherwise it downloads whole files. It can fall back to a whole shard after a range failure if both budgets permit. Whole shards are checked against the source SHA-256.

Both commands accept `-download-mib` for a per-install payload budget. Zero or omitted uses the configured disk budget. This covers stage assets, weights, prepared bundle files and retries. It excludes catalog planning, index discovery, HTTP overhead and bytes sent unsolicited by a server. A new placement attempt starts a new budget. Cache hits and verified bytes reused from strict checkpoints require no payload allowance. Portal-managed workers use strict mode and the disk budget. Prepared bundles continue to use the published stage file list.

On portal-managed workers, idle stages stay cached for reuse. Mesh checks the projected size when a new download needs space. It reclaims interrupted transfers first, preserving the transfer being resumed, then removes the least recently used eligible stages one at a time. Loaded and draining stages remain protected. Each session that uses a stage updates its last-use time. Lowering the limit takes effect at the next download. If the download cannot fit even after eviction, Mesh keeps the existing stages and waits for capacity.

A separate [coverage check](observability.md#model-cache-on-this-device) prevents a new download from completing a model within one managed cache. Eviction leaves the signed catalog entry in place. An evicted stage shows **Download required** and stays dormant until requested.

The Hub must serve header ranges for metadata planning. Sliced weights are retrieved directly from the pinned revision over HTTPS. Mesh checks the returned byte offsets and sizes and records a local checksum for future cache checks. That checksum does not independently authenticate the slice against the original full-shard hash, so these slices are not shared over the mesh. Use **Download on workers** with a prepared index to keep using published stage bundles.

## Publish a downloadable bundle

Approve the origin locally on the author and on each worker before starting Mesh. Set `MESH_ARTIFACT_ORIGINS` to a comma-separated list of exact origins such as `https://models.example.com`. Use `MESH_ARTIFACT_PRIVATE_ORIGINS` for an explicitly trusted private HTTPS origin. The local Grafana demo supplies its own loopback origin. Direct Hugging Face provisioning uses the pinned Hub origin and public HTTPS download endpoints.

Use a Qwen3 Safetensors bundle produced by the model partitioner. From the repository root, build the binary and generate the downloadable index:

```sh
MESH_BIN="$(mktemp -d)/mesh"
go build -o "$MESH_BIN" ./cmd/mesh
MESH_BUNDLE=../distributed-mlx-poc/models/qwen3-0.6b-3stage-v2
"$MESH_BIN" cluster index-bundle -dir "$MESH_BUNDLE"
```

Host the bundle directory with its structure intact. For a LAN or internet deployment, use an HTTPS file server or a pinned Hugging Face repository revision. For a one-Mac demo, run this in another terminal:

```sh
python3 -m http.server 8087 --bind 127.0.0.1 --directory "$MESH_BUNDLE"
```

Register the published bundle from the CLI:

```sh
"$MESH_BIN" cluster add-model -dir "$MESH_AUTHOR" -model-id qwen3 \
  -artifact-url http://127.0.0.1:8087/mesh-artifacts.json
```

## Start a worker with a budget

For automatic portal enrollment, [install the stage runtime](../README.md#install-a-stage-runtime), start `mesh portal` on each laptop, and offer a compute budget when you join. The portal starts stage placement from the signed catalog after enrollment. Use the CLI below when you want a dedicated worker or explicit rank.

Follow the [catalog setup](model-catalog.md) for cluster creation, certificates, and the admin requester. Use the command below in place of a manually provisioned stage. Join each daemon with its own state directory. Set `MESH_SEED` to a reachable peer's discovery address. With no existing seed, start the first worker without `-discovery-seeds` and use its logged address when starting the admin requester and the other workers.

```sh
WORKER_STATE="$MESH_TLS/worker-a"
"$MESH_BIN" cluster join -dir "$WORKER_STATE" \
  -descriptor "$MESH_AUTHOR/cluster.json" -cluster-id "$MESH_ID"

"$MESH_BIN" -cluster-state "$WORKER_STATE" -discovery-seeds "$MESH_SEED" \
  -python .venv/bin/python -peer-listen 127.0.0.1:34410 \
  -artifact-cache "$WORKER_STATE/artifacts" \
  -worker-disk-mib 512 -worker-weights-mib 384 \
  -peer-ca "$MESH_TLS/ca.pem" -peer-cert "$MESH_TLS/a.pem" -peer-key "$MESH_TLS/a.key"
```

Repeat with separate state directories, ports, and certificates for two more workers. You can start them together. Look for `claimed catalog model` before the download and `discovery published stage` once the stage is serving. The requester can run inference once all stage ranks are served. To provision an exact rank and bypass automatic claims, add `-model-id qwen3 -stage-index 0` with the appropriate rank per worker.

- **Disk budget** is the total allowed downloaded file size in the artifact cache. A verified installed stage can be reused after a restart, including while the artifact origin is offline. Use a dedicated cache directory for the worker.
- **Weight budget** is the maximum sum of stage weight file sizes used during placement. MLX runtime memory also includes KV caches, temporary tensors, and model metadata.
- **Host admission** shares one reservation ledger among staged Mesh workers running under the same OS account. It reserves up to half of physical memory across those processes, with per-stage estimates for weights, scratch space, and KV memory. MLX and llama.cpp stage peers target two concurrent requests by default and reserve memory for the chosen ceiling when they load a stage. Stage peers reduce the ceiling if the budget cannot fit it. `MESH_MAX_STAGE_SESSIONS` sets the requested ceiling from 1 to 8. Each request has its own KV cache and can use up to 4,096 context tokens. The worker interleaves requests one compute operation at a time. The catalog status page shows active sessions and the admitted ceiling for each peer. Downloads also check available disk and other ongoing installs.
- **Placement** gives first copies priority across the stages that fit the worker's selection and budgets. Once those stages are serving, workers prefer stages with fewer visible replicas. A device portal can serve multiple approved stages with one peer identity. The device's offered memory covers the resident weights, runtime overhead, and the reserved KV budget for every active stage. Each concurrent session occupies a slot whose KV budget is reserved at the supported context ceiling. CLI workers with a fixed stage keep their existing assignment behavior.
- **Owner resources** are selected when creating a device cluster. The owner can select CPU threads, inference memory, and disk, or leave compute off and set a disk budget. Edit these limits from **Resource sharing** on the cluster page. Saving new limits restarts the owner's local cluster service when it is running. A stopped cluster keeps the limits for its next start.
- **Pause serving** on the cluster page or in the owner's **Members and invites** page withdraws the selected device's stages and drains current sessions. The device remains enrolled, retains cached files, and can still send requests. Other eligible devices can claim the missing stages. If no eligible device fits, coverage stays missing until a worker resumes or more capacity becomes available.
- **Idle stages** can unload their weights after five minutes by default (`MESH_STAGE_IDLE_TIMEOUT` overrides the interval). The worker checks for a ready replica before automatically retiring the last local copy. **Idle behavior** in the model catalog can opt a model into scale-to-zero. Update the cluster peers before enabling that signed policy. Cached workers are advertised separately from ready providers, and the first request can trigger a reload. Mixed-version clusters can still use legacy single-stage addresses. Routes spanning additional stages on a shared identity require peers that understand the scoped stage addresses.
- **Claims** are advertised separately from ready stages, using the cluster's Kademlia overlay. A confirmed claimant takes precedence over a tentative claim. Simultaneous contenders that see each other use the libp2p peer ID to break the tie. Workers renew claims while downloading and loading, release them after advertising readiness or a failed install, and ignore an expired claim or a claimant they can no longer reach. Peers with different discovery views can still duplicate work during a network partition. Workers with older binaries participate through their ready advertisements.

To exercise cluster creation, invite import, provisioning, status, and chat on one Mac with a prepared Qwen bundle, run:

```sh
.venv/bin/python scripts/test_portal_mlx.py --bundle /path/to/qwen-stage-bundle
```

## Qwen3 stages with llama.cpp

A llama.cpp stage can join the same approved route as MLX stages. Use the exact same staged Safetensors bundle. The native worker converts its assigned Qwen3 blocks to a temporary GGUF and accepts the same float32 activations over Mesh's stage protocol. It supports standard full-attention Qwen3 and converts MLX affine weights to FP16. A compatible native ingress uses the approved tokenizer and chat template. A native egress samples and streams text over the same stage protocol. Automatic native endpoint placement uses supported pinned Hugging Face revisions with a JSON tokenizer.

Run `python3 scripts/install.py --runtime llama.cpp` to install the native library and its Python environment. On Apple Silicon, use `--runtime both` to keep MLX available alongside it. For a manually managed environment, build against a matching llama.cpp and ggml installation (tested with llama.cpp 0.6.0 and ggml 0.26.0):

```sh
cmake -S worker/llama_stage -B build/llama-stage
cmake --build build/llama-stage --config Release
python3 -m pip install -r worker/requirements-llama-stage.txt
```

Use the normal peer worker credentials and discovery seed. `-runtime llama.cpp` selects the installed native worker. For a manual installation, also pass `-llama-stage-library` and `-python` with the paths to the library and interpreter.

```sh
mesh -cluster-state "$WORKER_STATE" -model-id qwen3 \
  -stage-root "$LOCAL_STAGE_BUNDLE" -stage-index 3 -peer-listen 127.0.0.1:0 \
  -discovery-seeds "$MESH_SEED" -runtime llama.cpp \
  -peer-ca "$MESH_TLS/ca.pem" -peer-cert "$MESH_TLS/worker.pem" -peer-key "$MESH_TLS/worker.key"
```

For stages downloaded by a worker, use the artifact cache and budgets above in place of `-stage-root`. Choose a rank that the installed runtime supports. Legacy native workers require a middle rank. On another machine, use the reachable peer listener and discovery addresses for that cluster. The built-in llama.cpp RPC server is separate from this stage worker.

### Test cached Q8 conversion on a managed llama.cpp worker

Set `MESH_NATIVE_Q8=1` in the managed worker's process environment before
launching Mesh. The worker must have the current native stage runtime. Other
workers choose their own runtime and can participate in the same route.

The worker verifies its approved Safetensors stage, then encodes
block-aligned matrices as Q8_0 in small batches. Small vectors and unaligned
matrices retain floating-point storage. The worker writes the Q8 GGUF directly
without creating a full FP16 intermediate. Mesh stores it beside the source
stage in the worker's cache and verifies its checksum before reuse. Evicting
the source stage also evicts the converted file.

A cache miss reserves conversion memory and disk before conversion. Serving
uses a separate memory reservation based on the verified GGUF size and the
number of fixed-size KV contexts that fit. These are Mesh admission estimates.
The worker logs conversion time and reports when it reuses the cached file.
