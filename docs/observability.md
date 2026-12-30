# Observe requests across the mesh

Telemetry is owned by `internal/telemetry`. The API, coordinator, and peer adapters call its lifecycle hooks with a request context. The package owns metric definitions, trace propagation, outcome classification, and exporters.

Every inference endpoint returns an `X-Request-ID` header. The requester propagates that ID through authenticated QUIC reservations. A replacement route has a new reservation session ID and keeps the original request ID and trace. Structured records on stderr include the daemon instance, request ID, session or rank where applicable, and trace ID when available. Records contain counts, durations, and the approved model alias. Prompt text, generated text, audio data, tensors, and raw error messages are excluded from telemetry.

## Stage decision history

On the owner portal, open **Cluster status** and choose **Stage history** beside
a rank. This shows recent decisions for the selected model bundle, including
claim conflicts, resource and backend rejections, bytes transferred, verified
cache reuse, worker readiness and reasons for draining. Each device retains a
bounded in-memory history, separate from its ordinary log tail. History resets
when its portal restarts. Devices that do not respond are identified in the
view. Older workers can return ordinary logs while supplying no stage decisions.
The history request reads at most 24 enrolled workers in addition to the owner.

## Local metrics and optional tracing

Add a loopback metrics listener to the requester and each worker, using a different port for multiple daemons on one Mac:

```sh
# Add this flag to the existing mesh command.
-metrics-listen 127.0.0.1:9091

curl -fsS http://127.0.0.1:9091/metrics
```

For a device portal that owns or joins a cluster, use `bash scripts/start-portal.sh -metrics-listen 127.0.0.1:9091`. When the device is connected, the endpoint includes metrics for its chat requests and local worker. The port is local to each laptop. Use a local collector on each laptop for cross-device dashboards.

On the cluster owner, start Docker Desktop, then run `bash scripts/start-portal.sh --observability`. This uses the existing Grafana dashboard for the Go device portal. Open **Access → Grafana dashboard** on the cluster page. The launcher configures the owner's loopback metrics listener and starts Prometheus with `prometheus-mesh.yaml`. Prometheus scrapes the owner and discovers approved workers through `/mesh/targets`. Each worker scrape goes through the owner's authenticated Mesh connection, including over WireGuard for a WireGuard cluster. Workers export metrics over Mesh automatically. Grafana lists reachable scrapes as online and counts approved workers whose metrics could not be fetched separately.

Grafana defaults to `http://127.0.0.1:3000` and the metrics listener defaults to `127.0.0.1:9091`. Set `MESH_GRAFANA_PORT`, `MESH_PORTAL_METRICS_PORT`, or `MESH_OTLP_PORT` before startup when running alongside another local stack. Use `python3 scripts/cluster-portal/observability.py down` to stop the dashboard stack while preserving its stored data.

| Metric | Meaning |
|---|---|
| `mesh_node_info` | One identity series per daemon with the chosen node name, peer ID, and role. |
| `mesh_requests_total` | API requests by operation, HTTP status, and outcome. An interrupted stream can have HTTP 200 with an error outcome. |
| `mesh_operations_in_flight` | Active instrumented requests and worker sessions. |
| `mesh_operation_duration_seconds` | Histograms for discovery, reservations, prefill, checkpoint save and restore, and worker phase summaries. |
| `mesh_time_to_first_output_seconds` | Request ingress to the first visible chat text flushed by the API. |
| `mesh_decode_seconds_per_token` | Mean time between emitted decode tokens for one staged request, including time spent recovering. |
| `mesh_peer_streams_total` | Authenticated libp2p streams opened by purpose and direct or relay path. |
| `mesh_payload_bytes` | Checkpoint, activation, and speech payload sizes by operation. |
| `mesh_worker_kv_allocated_bytes`, `mesh_worker_kv_peak_allocated_bytes` | Current and peak observed allocated K/V tensor bytes on a staged worker. Live bytes return to zero when the reservation ends. |
| `mesh_host_utilization_ratio`, `mesh_host_sample_available` | Whole-Mac CPU and GPU samples. Use `-host-metrics` on one daemon per Mac. Availability is reported separately when a driver or build cannot provide a sample. |
| `mesh_quic_rtt_seconds`, `mesh_quic_packet_loss_ratio`, `mesh_quic_packets_total` | Final observations on outbound QUIC connections, grouped by reservation, activation, status, or speech. |
| `mesh_quic_connections_total`, `mesh_quic_pool_reuses_total` | Actual outbound handshake attempts and uses of an already authenticated connection. Compare them by purpose. |
| `mesh_placement_state`, `mesh_placement_artifact_bytes`, `mesh_artifact_download_bytes_total` | Automatic placement state, current transfer progress, and total downloaded bytes. |
| `mesh_telemetry_dropped_logs_total` | Local structured records dropped when the queue was full. |

Worker IPC timing covers the local worker round trip. Stage replies also record separate execution, tensor input setup, and tensor output serialization timings. Input setup measures the byte view and MLX array construction. Lazy evaluation of its dtype conversion can appear in execution. Output serialization is timed after MLX materializes the tensor. Downstream wait runs through the application acknowledgment and can include work on later workers.

Stage-to-stage activation streams require the updated attach protocol. Upgrade all serving workers together. Tensors are packed as BF16 when the receiver can reconstruct the original Float32 bits. Tensors that use the low 16 bits keep their original Float32 payload. The `worker.phase` log includes the model, stage rank, and both byte counts for each session phase.

The Grafana overview puts **Decode speed** next to **Time to first text**. Decode speed uses the inverse of the mean request-level seconds per token in a five-minute window. The requester writes exact per-request timing to `decode.summary` in its structured log. Find the record using the API's `X-Request-ID`. Both measurements use the interval from the first emitted token to the last. **Where startup time goes** breaks out discovery, route reservation, prompt processing, and checkpoint saves. **Where decode time goes by worker** shows local worker time and downstream wait. Downstream waits overlap, so adding them across workers would double-count time.

**Worker activity and storage** shows one row per monitored target across the cluster. The model and stage filters apply to the Model stages table. The worker table always shows the whole cluster.

| Column | How to read it |
| --- | --- |
| Metrics | **Reporting** means Prometheus received a response. For **Missing**, check the device and its metrics endpoint before diagnosing a tunnel failure. |
| Active sessions | Current local stage and speech sessions. One distributed request can appear on several devices. Zero means idle. |
| CPU and GPU | Utilization across the device, including other apps. A dash means no measurement. |
| Cache used and Cache limit | Local stage files and temporary storage compared with the configured limit. Open **Model cache** on the device to inspect individual stages. |

**Model stages** distinguishes current worker advertisements from past route checks. **Serving on** names the device advertising a stage through `mesh_worker_stage_published`. A busy worker can still advertise a stage. When no worker report is available, **Checked by** identifies the device that most recently tested that stage in the last 24 hours. The result applies to the time shown. Open Cluster status for a new check. A worker can serve requests without checking the route itself.

For deeper investigation, query the metrics above in Grafana Explore with the Mesh Prometheus data source. For example, `sum by (path) (rate(mesh_peer_streams_total{purpose="activation"}[5m])) * 60` shows new direct and relayed activation streams per minute. A stream can carry many tokens, so a zero rate may mean a connection is being reused. The placement metric describes the assignment process. A worker waiting for another assignment can still serve an existing stage. Use **Cluster status** to check readiness.

To compare cold and warm routes, use the same ready model and prompt, then send a second request before the 30-second connection idle timeout. Compare first output latency with the `quic.handshake`, `route.lookup`, `route.reserve`, and `route.prefill` operation timings. Run against a fresh requester and freshly started serving peers for a staged route with cold requester and activation links.

## Where per-node metrics live

Each requester and serving daemon records its own metrics. `-metrics-listen` exposes them on that Mac. In the Grafana demo, the launcher's file discovery registers each endpoint with Prometheus. The demo labels targets with `node` and `role`, while `mesh_node_info` supplies the node name chosen during cluster join. The Grafana overview shows online node identities, request counts and outcomes, and first-response latency. Use **Cluster status** to check model coverage and standby stages. On a physical cluster, collect from each Mac's local endpoint using a local collector or an explicitly configured secure scrape path.

The host gauges are sampled every five seconds on the configured daemon. CPU utilization uses deltas from Mach CPU counters on cgo-enabled macOS builds. GPU utilization uses the accelerator driver's device utilization field when available. These are host totals and can include other applications. KV metrics count allocated tensor storage, including capacity padding. Prefix-cache hits and evictions belong to a future cache reuse or paging feature. Placement metrics observe the current startup assignment and its artifact download. Live rebalancing is a separate feature.

For a trace backend, set the following variables on each daemon before startup. Use a different service name where it helps identify a role on the dashboard. The exact endpoint must accept OTLP/HTTP traces.

```sh
export OTEL_SERVICE_NAME=ai-inference-mesh-stage-1
export OTEL_EXPORTER_OTLP_TRACES_ENDPOINT=http://127.0.0.1:4318/v1/traces
```

Structured logs and metrics work with the trace exporter disabled. The log and export queues are bounded. Inference continues when a collector is unavailable.

## Check recovery on a LAN

Use the [LAN walkthrough](model-catalog.md#verify-on-separate-macs) with a standby middle stage. Save the request header before stopping the active stage:

```sh
curl -N -D /tmp/mesh-response-headers http://127.0.0.1:8085/v1/chat/completions \
  -H 'Content-Type: application/json' \
  -d '{"model":"qwen3","messages":[{"role":"user","content":"Count from 1 to 500, one number per line."}],"max_completion_tokens":1024,"stream":true}'
```

Follow the response's `X-Request-ID` in both daemons' logs. Expect to see the interruption on the requester, a successful checkpoint restore, and a second session ID on the standby. Compare the text with an uninterrupted greedy run and check that the stream ends with `[DONE]`. The successful `checkpoint.restore` histogram count and the trace should increase by one for this test.

When an active connection closes or a stage reports a downstream transport failure, `route.peer_skipped` records the excluded peer for that request. The requester prefers the previous route's healthy peers if they still appear in discovery. An ambiguous failure uses the usual candidate order. On successful recovery, `route.resumed` reports the gap from the last output before failure to the first output after recovery. The same duration appears in `mesh_operation_duration_seconds{operation="route.recovery_gap"}`.

## Start the cluster portal with observability

From the repository root, start the main Mesh portal.

```sh
bash scripts/start-portal.sh
```

Open [Clusters](http://127.0.0.1:8086/). The list shows the device cluster and saved local clusters, with their current status and lifecycle controls. To create a local cluster with observability, start Docker Desktop, click **Create cluster**, and choose **Create a local cluster with Grafana** if the device setup form opens. Choose a prepared model and save the cluster, then click **Start**. Workers joining an existing cluster use **Join cluster** on their own device.

Open the cluster’s page for **Test chat**, **Cluster status**, **Model catalog**, and **Grafana dashboard**. **Access** lists the cluster's OpenAI-compatible API and local state directory. The requester and Grafana get their own loopback ports. The dashboard allows anonymous viewing. If Mesh portal authentication is enabled, use `mesh` and the password in `device/admin.token` under the [Mesh data directory](../README.md#local-data-directory).

To prepare a bundle, open **Model library → Add model** and enter a Hugging Face model repository. The form defaults to three stages. Qwen3 and full-attention Llama Safetensors checkpoints are supported. Prepared bundles appear under `models/`. The default partitioner path is `../model-partitioner/.venv/bin/model-partition`.

Copy the cluster state path from the setup page to send a prompt or add a replica from another terminal.

```sh
python3 scripts/cluster-portal/mesh_portal.py --state /path/from/setup request "Tell me about Bangalore in two sentences."
python3 scripts/cluster-portal/mesh_portal.py --state /path/from/setup add-node 1 --name "Standby Mac"
```

The second command joins another worker for stage 1 and registers it as a Prometheus target. Keep its terminal running to serve that stage. The status page groups backup coverage by physical host, so this extra worker on the same Mac appears as another provider without adding protection from losing that Mac. For a staged join demo, start with `up --ranks 0,2 --no-sample`, then add stage 1 from another terminal and check the route from **Cluster status**.

Portal-created local clusters store state and logs under `portal/` in the data directory. For scripted runs, the explicit `up` command creates a cluster immediately, uses `cluster/` in the data directory by default, and sends a sample request unless you pass `--no-sample`. `up --api-port 0 --grafana-port 0` picks available ports, and `up --bundle /path/to/bundle` selects a supported staged bundle. Ctrl+C stops the foreground launcher's workers and Compose services. The launcher binds its HTTP services to loopback and uses Docker Desktop's host address to scrape the native MLX daemons. For physical workers across Macs, use the [LAN setup](model-catalog.md#verify-on-separate-macs).

## Model cache on this device

Open **Clusters → Model cache** or visit `/model-cache` on the local portal.
Owner and joined worker caches appear separately. Each row shows the Hub
repository or bundle identifier, stage number, inclusive layer range when
available, logical file size and usage. The page checks local file leases.
An in-use stage can be loading, serving or finishing a request. A busy cache
can be inspected after the install or cleanup finishes.

Idle stages remain available for reuse. When a download would exceed the
cache budget, Mesh reclaims interrupted transfers first, except the one
being resumed. It then selects the least recently used inactive stages
across models until the download fits. An active stage protects its own
files. Other stages of the same model remain eligible. **Clear unused
cache** provides a manual override with confirmation and a fresh lease
check.

If a new download would complete a model, Mesh must free a rank of that
model even if disk space is plentiful. It selects the least recently used
eligible sibling rank. For a different partition of the same Hub repository,
the old layout must first leave the cache. Mesh checks eligibility and
capacity before deleting selected stages. If either check fails, the
download is blocked and the cached stages remain available. Cache hits
never trigger stage eviction. Existing complete sets are flagged and
blocked on reuse until the conflict is cleared.

This check applies independently to each managed stage cache. It cannot
prevent a device operator from copying files, retaining backups, using
another cache or downloading published weights separately. Deletion does
not securely erase disk blocks. A directory for every stage indicates
possible full coverage, without verifying that all tensors are present.

## Network health on the WireGuard owner

Open **Cluster → Network health** or **Members and invites → Network health**.
The owner checks the devices on the visible page every 30 seconds while the
tab is active. Search by device name, peer ID or tunnel IP.

- **Mesh reachability** comes from a live peer check. A device can answer a WireGuard handshake while its Mesh app is closed.
- **Last handshake** comes from the owner’s local WireGuard service. **None yet** means the service has observed no handshake. **Unavailable** means it has no current report.
- **Grant expires** shows the latest grant the owner issued. The worker can still be waiting to apply it.
- **Endpoint recovery** shows when the owner’s companion is retrying the peer’s network endpoint. A report older than one minute is marked stale.

Handshake and recovery details require an updated managed macOS owner service
with the local renewal socket enabled. Older services continue to show
membership, Mesh reachability and recorded grant deadlines.
