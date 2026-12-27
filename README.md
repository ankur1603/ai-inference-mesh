# AI Inference Mesh

Peer-to-peer text inference over Safetensors stages. Workers serve contiguous ranges of transformer layers, and a local requester coordinates each session.

## Architecture

An app sends a request to the Mesh API on its own device. The requester finds workers for the selected model and reserves one worker for each stage. The owner controls membership and signs the model catalog. A single device can fill all three roles.

![One mesh with N devices. Peers coordinate membership and stages, workers fetch weights from a model origin, and inference runs between enrolled devices.](docs/diagrams/architecture.svg)

A LAN mesh can run without cloud services. For remote devices, the [mesh-wireguard companion](https://github.com/ankur1603/mesh-wireguard) can join the owner's network. The optional Google Cloud deployment uses separate Cloud Run services for public discovery and WireGuard coordination. Firestore holds listings and short-lived coordination records. Prompts, activations and generated tokens travel over the mesh.

[Explore Cloud Run, Firestore and WireGuard](docs/journeys/networking.md) · [Browse all 33 sequence diagrams](docs/journeys/README.md)

### One request across three laptops

Suppose OpenCode runs on laptop A. For this illustrative 24-layer model, each laptop has eight layers. A reserves the route from C back to A, then sends the prompt through the stages in the opposite direction.

![Laptop A runs ingress, B processes the middle layers and C samples a token. A streams the text to OpenCode and feeds the token into the next step.](docs/diagrams/inference.svg)

Each laptop keeps its own attention cache. If B disconnects, recovery requires a compatible replacement and a usable checkpoint. [Follow the request step by step](docs/user-journey.md).

| I want to… | Sequence diagrams |
| --- | --- |
| Start a cluster or join from another device | [Enrollment, public discovery and invitations](docs/journeys/enrollment.md) |
| Understand which weights a worker downloads | [Model selection, placement and stage caching](docs/journeys/provisioning.md) |
| Connect an app or coding agent | [Route selection, generation, batching and tools](docs/journeys/inference.md) |
| Recover after a failure | [Worker loss, network changes and grant renewal](docs/journeys/recovery.md) |
| Operate a cluster | [Grafana, resource limits and local cleanup](docs/journeys/administration.md) |

For an editable view of cluster trust and routing, open the [four-frame architecture sketch](docs/cluster-overview.excalidraw) in [Excalidraw](https://excalidraw.com/).

Review the [Mesh personal-use license](internal/meshterms/personal-use-license.md) and [acceptable use policy](internal/meshterms/acceptable-use.md) before creating or joining a cluster. It covers cluster participation. Check each model's own license before using it.

## macOS source installation

[Install Mesh with the Homebrew formula](macos/formula.md) on Apple silicon with macOS 14 or later.

## Earlier macOS Homebrew preview

[Install Mesh and configure daily Homebrew updates](macos/preview-notes.md). This preview requires Apple silicon and macOS 26 or later.

## Install a stage runtime

On Apple Silicon, run the setup script from the repository root:

```sh
bash scripts/setup-macos.sh --start
```

The script finds compatible native Python and Go, installs missing tools with [Homebrew](https://docs.brew.sh/Installation), and installs MLX. Pass `--start` to open the portal on [localhost:8086](http://127.0.0.1:8086/) after installation. Homebrew may prompt during its initial setup.

The loopback portal opens without a password. Anyone with local access can administer it. Set `MESH_LOCAL_UI_NO_AUTH=0` before launch to require the local admin password. Docker worker portals still require credentials. The owner of a private cluster still approves the join request through **Members and invites**.

For manual setup, use Go 1.26.12 or later and Python 3.11 or 3.12. From the repository root, run:

```sh
python3 scripts/install.py
```

On Windows, run `py -3.12 scripts/install.py` from a Visual Studio developer shell. The llama.cpp build requires Git and a C++ compiler. The installer uses the system CMake or installs CMake into the llama.cpp environment when needed.

The installer selects MLX on Apple Silicon and llama.cpp on Windows or Linux. On Apple Silicon, use `--runtime both` to test a mixed route. Preview the selection with `--plan`. Mesh reads `.mesh-runtime/runtime.json` from the repository when launching a worker. For a custom installation directory, set `MESH_RUNTIME_CONFIG` to that directory's receipt.

For MLX, use native arm64 Python on macOS 14 or later. If pip reports that the pinned MLX version is unavailable, check the interpreter with `python3 -c 'import platform, sys; print(platform.machine(), sys.version.split()[0])'`. If your Python is native and the configured package mirror is missing the wheel, pass `--index-url https://pypi.org/simple` where direct PyPI access is permitted.

MLX serves Qwen3 and full-attention Llama stages. The llama.cpp adapter serves Qwen3 middle stages. A mixed route still needs MLX ingress and egress workers.

The [vLLM stage experiment](docs/vllm-stage-experiment.md) uses one Linux CUDA middle worker in a static Qwen3 route alongside MLX. It includes an end-to-end benchmark for comparing the two routes.

### Run a prebuilt worker package

Windows x64 previews are available under [GitHub Releases](https://github.com/ankur1603/ai-inference-mesh/releases). The ZIP needs no installer or administrator prompt. The device must allow portable desktop executables.

For a newer preview with `Open Mesh.cmd`, extract the entire ZIP and double-click
that file. Keep the launcher window open while participating in the mesh. On
upgrade, close the previous portal and open the launcher from the new folder.
Mesh automatically reads an existing enrollment from the default per-user data
directory. If there is no enrollment, open **Join cluster** and import the invite.
An installation that used a custom `MESH_DATA_DIR` or `-dir` must keep using it.


Extract the package for your platform and run `./mesh portal` from the extracted directory. On Windows, use `.\mesh.exe portal`. Open [Mesh home](http://127.0.0.1:8086/) and click **Join cluster**. Packages include the Mesh executable, portable Python, and the platform’s stage runtime. They use the regular [Mesh data directory](#local-data-directory) for enrollment and model data.

To replace a preview manually, stop its portal, extract the newer version to a separate directory, and run its Mesh executable with the same data directory. Keep the earlier version available if you need to switch back. Preview ZIP files have a SHA-256 checksum for integrity checks.

To build a preview from the checkout, run the following on the target platform with Go and `uv` installed. Windows x64 builds also need Git, CMake, and a Visual Studio developer shell.

```sh
python3 scripts/package_worker.py --version 0.1.0-preview.1 --output-dir /path/to/releases
```

### Join a LAN cluster from Docker on Windows

Use an existing Docker Desktop installation in Linux containers mode on Windows x64. Download `compose.yaml` and the `.tar.gz` image from the Docker preview under [GitHub Releases](https://github.com/ankur1603/ai-inference-mesh/releases) into the same folder. Open PowerShell there and run the following, using the laptop's Wi-Fi or Ethernet LAN IPv4 address shown by `ipconfig`.

```powershell
docker load -i .\ai-inference-mesh-0.1.0-docker.1-linux-amd64.tar.gz
$env:MESH_WINDOWS_IP = "192.168.1.25"
docker compose up -d
docker compose exec -T worker cat /var/lib/mesh/device/admin.token
```

Open [Mesh home](http://127.0.0.1:8086/), choose **Join cluster**, and open your invite. For a portal sign-in, use `mesh` and the token from the last command. Private clusters still require the cluster owner's approval. Use the resource form to choose the capacity to share within the Docker Desktop VM's limits.

The container joins as a worker and requester. It can serve llama.cpp middle stages in an eligible mixed Qwen3 route. Other devices on the LAN use the Windows laptop's UDP port `41003` for peer transport. The portal stays on host loopback. If the laptop's LAN IP changes, update `MESH_WINDOWS_IP` and run `docker compose up -d` again. The named volume keeps the device identity, enrollment, and model stages. Run `docker compose down` to stop the worker and keep that state.

### Leave a cluster or uninstall Mesh

Stop the local Mesh portal, launcher, and any standalone workers before cleanup. The uninstaller previews its changes unless you pass `--yes`.

```sh
python3 scripts/uninstall.py                         # Preview full local cleanup
python3 scripts/uninstall.py --yes                   # Remove the local installation and state
python3 scripts/uninstall.py --leave /path/to/device --yes  # Remove one local cluster profile
```

On Windows, use `py -3.12` in place of `python3`. Full cleanup removes the Mesh runtime, legacy `.venv`, local identities and cluster state, downloaded models, and Mesh's Grafana, Prometheus, and Tempo containers and volumes. If you used observability, keep Docker running so cleanup can remove those resources. It preserves the source checkout and shared system dependencies. Include any custom Mesh state directories with `--state PATH` and a custom runtime destination with `--runtime-dir PATH`. Run a preview before deleting a state directory that contains imported or prepared models you want to keep.

`--leave` keeps the runtime, model library, and other cluster profiles. Pass the directory containing the local profile and its credentials. External model libraries and manually stored certificates are outside that directory. Leaving is local. Other peers retain their own membership records and any admin-side revocation is separate. Rejoin with a new enrollment if you want to participate again.

## Run the local API on Apple Silicon

### Run three MLX stages

Use the existing three-stage Safetensors bundle from the sibling checkout:

```sh
go run ./cmd/mesh \
  -stage-root ../distributed-mlx-poc/models/qwen3-0.6b-3stage-v2 \
  -model-id qwen3 -listen 127.0.0.1:8081
```

The daemon reads the number of stages from `bundle-manifest.json`. It starts one process per contiguous layer range and verifies each worker's runtime shards before opening the API. The staged daemon serves chat requests at `http://127.0.0.1:8081/v1`.

The workers exchange activations over the local MLX ring, which uses consecutive loopback ports starting at 32323. Use `-stage-port` to choose another starting port for a second staged daemon. After prefill, each stage saves its own KV cache in the requesting daemon's private temporary directory. If a stage fails after all snapshots are saved, the daemon rebuilds the local ring once, reloads the checkpoint, and replays emitted token IDs without sending them twice. The same API stream stays open during the attempt. If there is no complete checkpoint or recovery fails, the stream ends with an error.

Checkpoint files are isolated per request. The daemon removes them after completion or cancellation, and expires idle files after five minutes by default (`-checkpoint-ttl 5m`). Workers still keep their active KV cache in memory. Reducing live cache memory requires a separate cache paging design. Use the peer mode below to discover workers over the network.

### Run independent stage peers

See the [static QUIC route guide](docs/static-quic-route.md) for starting three independent stage peers and one local API requester, including the certificate setup and an optional standby stage. The [Kademlia guide](docs/kademlia-discovery.md) shows how to find those peers from a bootstrap address and a pinned model bundle.

### Create a cluster and edit its model catalog

On macOS or Linux, run `bash scripts/start-portal.sh`. On Windows, build with `go build -o mesh.exe ./cmd/mesh` and start it with `.\mesh.exe portal`. Open [Mesh home](http://127.0.0.1:8086/) after the portal starts. Press **Ctrl+C** in the terminal running the portal to stop it. Choose **Create cluster** to start a cluster or **Join cluster** on a worker device to import an invite. Saved local clusters and their Grafana links are also accessible from the main portal on macOS. The [signed catalog guide](docs/model-catalog.md) covers model approval, membership, and staged model setup. Joined requesters fetch the catalog through Kademlia, list approved aliases at `/v1/models`, and can check serving coverage at `/catalog/status`.

The portal uses the installed runtime. A compute-enabled peer can [claim, download, and verify its own stage](docs/model-artifacts.md) from the signed catalog. Devices that only need the requester can join without installing an inference runtime.

### Use a WireGuard tunnel with the Mesh portal

Set up and start the WireGuard tunnel on both devices with your WireGuard client or the separate `mesh-vpn` tool. In the Mesh portal's **Create cluster** form or **Cluster network settings**, select **WireGuard** and enter the owner's private tunnel IPv4 address, such as `10.77.0.10`. Then download the signed invite from **Members and invites** and import it on each joined device while its tunnel is active.

The Go portal listens for enrollment and peer traffic on the tunnel address. Joining devices use the tunnel address seen during enrollment for their peer connection. Existing members can use **Refresh connection settings** with the updated invite when switching the cluster between network modes. A private cluster owner approves the new certificate request. Tunnel creation, WireGuard grants, and seed setup are handled by the separate WireGuard tool.

### Local data directory

Models, downloaded stages, and cluster state live outside the checkout. The defaults are `~/Library/Application Support/AI Inference Mesh` on macOS, `%LOCALAPPDATA%\AI Inference Mesh` on Windows, and `$XDG_DATA_HOME/ai-inference-mesh` on Linux (`~/.local/share/ai-inference-mesh` if unset). Set `MESH_DATA_DIR` to an absolute directory before starting the portal or launcher, for example `export MESH_DATA_DIR=/Volumes/Models/mesh-data`.

The data directory contains `device` for the Go portal, `portal` for the cluster launcher and its saved clusters, `cluster` for the default scripted cluster, and `models` for the prepared model library. Run the uninstaller with the same `MESH_DATA_DIR` to target that installation. Use `-dir` for an individual Go portal profile or `--library` for a separate model library.

### Observe requests and recovery

See the [observability guide](docs/observability.md) for request IDs, structured logs, local metrics, optional OTLP traces, and a LAN failover check. The [cluster portal](docs/observability.md#start-the-cluster-portal-with-observability) opens a local workspace for saved clusters, prepared models, Test chat, and the Grafana dashboard.

## How a request moves

The [user journey and request diagram](docs/user-journey.md) follow enrollment, live stage placement, chat, and worker recovery on two or more laptops.

- **Membership.** Public or private enrollment issues a certificate for the peer's own key. Portal-managed LAN peers use multicast DNS and bootstrap addresses to find each other. The enrollment key stays with the peer when its network address changes.
- **Discovery.** Cluster-scoped Kademlia returns provider candidates and locates short-lived placement claims. Candidates resolve through the advertising peer. Claims remain separate from ready stage advertisements. The requester checks compatibility and reserves live capacity.
- **Execution.** Workers pass activations directly to the next stage. The last stage samples a token and returns it to the requester. The requester feeds the token back to the first stage and streams the output to the client.
- **Recovery.** The requester can replace a busy or unreachable provider before prefill. A distributed decode can restore a requestor-side post-prefill checkpoint and replay the emitted tokens once after losing a stage.

Peers outside the LAN can use reachable bootstrap peers and relays. Model downloads still need an origin or cache peer that can carry the artifact's full size.

If two enrolled devices can reach the cluster owner but cannot connect to each other, start the owner portal with `mesh portal -serve-relay`. Restart both joined portals with `mesh portal -wan` to reserve a path through the bootstrap peer in their saved invite. The relay accepts enrolled peers for that cluster and does not require a new invite when the bootstrap address is unchanged.

When an inference stream uses a relay, Mesh can retry the peer's advertised direct addresses in the background. Existing streams finish on their current connection. New streams prefer a direct connection once it is available. The node logs report the direct dial result and whether each inference stream used a direct path or a relay.

Open **Logs** for a device in the owner's **Members & Invites** page. `GET /debug/logs` returns the local portal's recent JSON log entries. `GET /debug/nodes/<peer-id>/logs` on the owner portal requests another enrolled node's entries. Both endpoints use the portal's local access controls, and the peer verifies a proof signed by the cluster owner. The buffer holds the last 100 lines in memory and starts fresh when the portal restarts. Update both portals to use remote node logs.

See the [build breakdown](docs/build-breakdown.md) for component contracts, reuse points, and milestone acceptance checks.

## Implementation principles

- **Give each component one job.** Cluster policy controls admission and approves models. Discovery returns candidate peer IDs. The session coordinator reserves and releases a route. The MLX worker owns capacity and execution. Keep these as modules in one peer daemon with a local MLX worker.
- **Keep interfaces small and owned by their callers.** The coordinator needs provider lookup, worker reservation, execution, and release. Keep Kademlia records, QUIC messages, and MLX objects inside their adapters. Add interfaces at these boundaries when they support testing or a real alternative.
- **Preserve behavior across interchangeable implementations.** MLX and llama.cpp stage workers share reservation, cancellation, and cleanup semantics. Cluster policies share an admission contract. Test those contracts with real adapters as well as test doubles.
- **Reuse where the behavior matches.** Use the existing model partitioner and MLX stage loader. Keep the scheduler independent of the transport and runtime so it can be tested without a network or GPU.
