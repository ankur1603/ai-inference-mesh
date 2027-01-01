# Enroll a Mesh device

Install a runtime on devices that will run model stages.

For planned changes to multi-mesh enrollment, see the [federated connectivity proposal](federated-connectivity.md).

## Join another cluster from the device portal

The desktop portal remembers multiple meshes and selects one at a time. Existing profiles keep their files. On restart, the portal opens the last selected mesh. With no previous selection, it opens the original profile.

1. Use **Clusters → Join cluster** and import the next signed invitation. Choose **Save mesh**. This step keeps the current connection open.
2. Before the invitation expires, choose **Switch mesh** beside the saved name and confirm. Enrollment begins when you switch. Check approval under **View enrollment**.
3. Switch back from **Clusters** to reuse the previous identity, settings and cached layers. Each profile has its own disk budget. Inactive caches still occupy disk space.

Switching waits for open portal requests and gives the worker up to 90 seconds to drain. If it stays busy, try again later. The local API address stays the same during a switch. New requests after the switch go to the selected mesh, so pause any automated clients first. The selected mesh can still be pending approval, stopped or waiting for its tunnel.

The top-level **Approvals** bell shows pending requests across saved owner meshes. Approve or decline a request from the inbox, or verify the listed devices and approve all shown. The selected inference mesh stays active while you review requests. The owner polls configured WireGuard gateways for credential renewal on saved meshes while Mesh is open. On macOS, approving a request for an inactive managed WireGuard mesh asks for local administrator approval. The updated companion saves the verified peer in the stopped owner service without starting it. Mesh then publishes the signed grant through Cloud Run. If the installed owner service is older, upgrade it and use **Finish grant delivery** in Approvals. The joining device can install its grant while the owner keeps serving another mesh. Completing enrollment still requires a reachable enrollment listener, and LAN devices need that listener to submit a new request. Switching can prompt for administrator permission to stop or resume Mesh-managed VPN services. Manage external VPN clients separately. The optional development launcher and standalone daemons run independently of the desktop selection.

## Check local runtimes before enrollment

Run `mesh runtimes` for a local JSON report. Use `mesh runtimes -cache PATH` to measure free space on the intended cache volume. This runs local dependency checks without joining a cluster, installing software or fetching model weights.

The report includes OS, architecture, CPU count, memory and disk space. Available RAM appears when the OS supplies it. Windows and Linux also report NVIDIA devices and total VRAM when `nvidia-smi` is available. Missing measurements are unknown. GPU detection alone cannot confirm runtime acceleration.

Each managed runtime has a `ready` value and a reason when unavailable. The `automatic` field is omitted when no local runtime passes. A successful probe checks local prerequisites only. The cluster still has to evaluate the model, quantization, stage and resource budgets. The llama.cpp adapter serves compatible Qwen3 middle stages and currently converts assigned weights locally.

Both `mesh portal` and `mesh worker auto` accept `-runtime auto`, `-runtime mlx` or `-runtime llama.cpp`. The preference applies to that process. Automatic mode tries the configured default first, then the other configured adapter if the first fails its local probe. Without a runtime configuration, Mesh tries MLX on Apple Silicon and expects a configured llama.cpp library elsewhere. Explicit choices and portal worker path overrides disable fallback. A worker with zero weight budget skips stage activation.

### Choose a runtime in the portal

Open **Resource limits → Inference runtime** while creating a cluster, joining one or editing this device’s resources. The portal checks local adapters at startup. Restart the portal after changing installed runtimes. Disabled choices show the reason. Saving a different runtime restarts the local worker and preserves enrollment. The choice stays on this device. An owner’s choice applies to the owner’s own worker.

**Automatic** uses the local default when possible. On a managed peer with both adapters ready and llama.cpp configured as the default, Mesh can run compatible Hub Qwen3 middle stages using llama.cpp and other supported stages using MLX. Mesh checks the layer range, tensor layout, quantization and temporary resource costs before selecting the native adapter. With MLX as the default, Mesh keeps MLX for supported stages. Selecting an individual runtime restricts assignments to that adapter. The standalone worker command uses one adapter at a time.

### Opt in to installing missing runtimes

Installation is off by default. From a trusted Mesh source checkout, start the portal with `mesh portal -install-missing-from "$PWD"`. The same flag works with `mesh worker auto`. On Windows pass the absolute checkout path. Only use a checkout you control. This authorizes its Python installer to fetch dependencies and, for llama.cpp, build native code. It requires Python and the usual build tools. It does not update the packaged runtime.

An enrolled compute worker with no usable configured adapter waits for a candidate in the signed Hub catalog. Mesh checks the intended backend, stage layout, memory, disk and download limits before installation. The installed adapter must pass its local probe. The worker then repeats placement and claim checks before fetching any stage weights. A candidate is not a guaranteed assignment.

When setting up the first workers, automatic model planning may itself need live capacity. Run `mesh runtimes -install-missing-from "$PWD"` to prepare a missing default immediately. Add `-runtime llama.cpp` to prepare that backend explicitly. The installer writes a separate environment and receipt under `.mesh-runtime/on-demand/<backend>/`. Continue passing the same checkout flag on startup to discover that receipt, or set `MESH_RUNTIME_CONFIG` to its absolute `runtime.json` path to reuse it without granting installation permission. Restart the portal to refresh its list after installation.

## Invite an iPhone requester on a private LAN

In **Members and invites**, choose **Create iPhone join link** under **Invite a requester**. Share the link privately with the intended recipient. The link can enroll one device and expires in ten minutes. Use **Revoke invite** to cancel an unused link.

On an iPhone with Mesh Worker installed, open the link or copy it and use **Paste** in the app. Confirm the cluster name and tap **Join mesh**. Allow local network access when prompted. The owner preapproves this requester when creating the link. After joining, use **Find available models** and select a model to send a prompt.

The phone sends requests to the LAN mesh using its own requester certificate. It downloads no stage weights and cannot advertise or serve compute. Use the existing worker enrollment flow for a device that will contribute stages.

## Join through the browser

On the cluster owner's machine, the requester can serve **Join**, **Members**, **Cluster status**, **Test Chat**, and the OpenAI-compatible API from one local address. Use the running cluster's peer CA and choose an enrollment address reachable by the joining laptops.

```sh
mesh -cluster-state "$MESH_REQUESTER" -listen 127.0.0.1:8085 \
  -discovery-seeds "$MESH_SEED" \
  -peer-ca "$MESH_TLS/ca.pem" -peer-cert "$MESH_TLS/requestor.pem" \
  -peer-key "$MESH_TLS/requestor.key" -peer-ca-key "$MESH_TLS/ca.key" \
  -enrollment-author "$MESH_AUTHOR" -enroll-mode private \
  -enroll-listen 192.168.1.20:8093 -enroll-url https://192.168.1.20:8093 \
  -join-state ./local-worker-state
```

Open [Mesh home](http://127.0.0.1:8085/) and choose **Members and invites**. The same requester can use **Join a cluster** to enroll its local worker into the configured cluster. Set `-enroll-mode public` for automatic issuance. Shut down a standalone issuer before launching a requester that takes over its peer enrollment address and author state.

For standalone membership administration, use `mesh cluster enrollment-portal` with the existing CA and bootstrap address.

```sh
mesh cluster enrollment-portal -dir "$MESH_AUTHOR" \
  -listen 127.0.0.1:8092 -enroll-listen 192.168.1.20:8093 \
  -enroll-url https://192.168.1.20:8093 -mode private \
  -discovery-seeds "$MESH_SEED" \
  -peer-ca "$MESH_TLS/ca.pem" -peer-ca-key "$MESH_TLS/ca.key"
```

Open [Enrollment admin](http://127.0.0.1:8092/members), download the invite, and share it with the joining laptop. Send the worker join link through a trusted channel so the worker can select the invite without entering the ID. The trusted cluster ID is also available for manual entry. With `-mode private`, approve the request on that page. With `-mode public`, the enrollment endpoint automatically issues a certificate to a laptop presenting a valid invite. Public enrollment requires a reachable endpoint and distribution of the public invite.

Run the join portal on the joining laptop.

```sh
mesh cluster join-portal -dir ./node-state
```

```powershell
.\mesh.exe cluster join-portal -dir .\node-state
```

Open [Join a cluster](http://127.0.0.1:8086/enroll), upload the invite, enter the cluster ID, and choose a node name and resource budgets. The form shows the logical CPUs available on the joining device and how many inference threads each option offers. **More compute** defaults to 50% of logical CPUs and **Light** uses 25%, both rounded down with a minimum of one thread. **Custom** accepts any whole number from one to the number of logical CPUs. These settings control llama.cpp inference threads.

The model cache defaults to **32 GiB**. Adjust the limit to the size of the models you expect to cache and the drive's free space. Mesh uses the space as it downloads models.

The memory selector shows detected RAM. **Light** offers 25% of RAM for model weights, **More compute** offers 50%, and **Custom** takes a model-weight limit in MiB. Every new member joins with worker and requester roles. The join form defaults to **More compute** when it detects RAM. Choose a budget that fits your device. Use **View enrollment → Save worker resources** to change the budgets on an approved device while keeping its membership. A CPU-only change updates a running MLX worker's stage limit and lets any excess stages finish their sessions before unloading. Changing memory or disk limits, or changing llama.cpp CPU threads, restarts the worker. The memory budget limits the model weight file size. The runtime and KV cache need additional RAM, and the disk budget must accommodate the downloaded model.

The owner’s **Members and invites** page shows one row per device. Its worker table refreshes while the page is open and shows reachability, the latest model-weight and cache limits, and the CPU budget. For a device that supplies no current offer, the table labels the original enrollment budgets separately.

The laptop generates and keeps its own private key. Once the issuer signs its certificate, the portal can start a staged worker using the installed runtime. Open [Cluster status and Test Chat](http://127.0.0.1:8086/catalog/status) or use the local OpenAI-compatible API at `http://127.0.0.1:8086/v1`. Keep the portal running to keep the worker online.

Portal-managed peers use the enrollment key for transport identity. Already-enrolled LAN peers refresh their multicast advertisements after a Wi-Fi address change, so devices on the same multicast-capable network can reconnect using their existing membership. Across networks, they need another reachable path, such as a WireGuard tunnel or a reachable bootstrap peer. For new enrollments after an owner address change, use **Cluster network settings** to update the issuer and download an invite with the current enrollment address.

An existing member can import an invite under **Refresh connection settings** if its configured bootstrap peers change. On a direct connection with a valid certificate and the same network mode, this updates the running worker's seeds and keeps its connections. Relay changes may restart the worker. If its certificate has expired or its network mode changed, the portal uses the same key to request a replacement and follows the cluster's approval policy. The issuer rotates expired invite downloads and its HTTPS certificate.

## Set up the owner tunnel automatically on macOS

On **Create cluster**, or in **Settings → Network address** for a LAN
cluster, select **WireGuard · Set up automatically**. Enter the HTTPS gateway origin for this cluster in **WireGuard directory URL**. Mesh reuses an existing saved directory. Approve the Keychain
and local administrator prompts. The first available local address starting
at `10.77.0.10` is used. The owner can start with no enrolled peers.
Choose **Members and invites** after the tunnel is up. Reserve a different
private IP for each worker. The directory can discover endpoints but does
not relay traffic through a firewall.

The owner requires the matching macOS app and managed companion. Mesh stores
the authority private key in the login Keychain. The device identity and
lease metadata live in the private `device/managed-wireguard` directory.
A retry uses the same key and device. To import an existing registered owner,
set `MESH_WIREGUARD_AUTHORITY_KEY` to its private 0600 key file before the
first managed setup or use the existing owner enrollment key file. When
converting a saved directory, the authority must match. Do not share this
file or paste it into a form.

Keep the owner portal running for renewal. It checks every 15 minutes and
requests renewal four hours before expiry. In **Cluster settings → WireGuard
grant policy**, choose 1–30 days. The default is one day. The saved policy
applies to new grants and existing devices at their next renewal without a
new invite. Mesh membership has a separate expiry. A worker needs valid
membership to request a new grant. Applying a renewal may require administrator
approval.
Approving a new peer uses a live update. A factory reset removes the local
managed identity and service, including the Keychain item. It preserves any
external import file and does not revoke remote trust. Directory operators
should retire obsolete public keys after a permanent reset.

### Registration for new authorities

A signed directory lookup tests access first. A working registration skips
all cloud administration. The gateway does not accept arbitrary self-registration.
An operator can set `MESH_WIREGUARD_REGISTER` to an absolute executable path
in the owner portal environment. Mesh passes the HTTPS origin and base64
public key as two arguments when the initial signed lookup returns 403.
The executable must authenticate the operator, allow only approved origins,
and return success once both services accept the key. Mesh repeats the lookup
before requesting tunnel installation. If verification fails, retry setup
without resetting the cluster.

The supplied `scripts/register_wireguard.py` adapter is for administrators of
the paired Cloud Run services named `mesh-wireguard-directory` and
`mesh-wireguard-grants`. It uses the operator's authenticated Google Cloud CLI,
checks both origins, and updates the authority allowlists on both services.
This deploys new revisions. Use it only on an authorized administrator Mac.
Set the following in the environment of the process that starts Mesh.

```sh
export MESH_WIREGUARD_REGISTER="$PWD/scripts/register_wireguard.py"
export MESH_WIREGUARD_GCP_PROJECT="your-project-id"
export MESH_WIREGUARD_GCP_REGION="asia-south1"
export MESH_GCLOUD="$(command -v gcloud)"
```

Keep the infrastructure configuration's authority list in sync before a
subsequent Terraform apply. Joining laptops need no cloud credentials.
For an external directory use the advanced fields and an existing tunnel.

## Configure a WireGuard directory

In a WireGuard cluster, open **Settings → Advanced settings · WireGuard directory**. Enter the primary HTTPS origin, the WireGuard authority’s public signing key, and an optional backup origin. Register the same authority at both origins. Several clusters can share a directory that supports multiple authorities, or a tenant can deploy a dedicated directory and use its URL for its clusters.

Saving these fields updates the next signed invite download from **Members and invites**. Existing members can import that invite using **Refresh connection settings** and keep a valid certificate and running worker. Update Mesh before importing an invite containing directory settings.

The owner and enrolled devices can download `mesh-wireguard-directory.json` from **Settings** and **View enrollment**, respectively. Start the managed tunnel with `mesh-vpn up -config /path/to/tunnel.conf -directory-config /path/to/mesh-wireguard-directory.json` and the device's grant, key and peer options. The companion reads the directory file at startup. For an initial join across the internet, provision the WireGuard tunnel first so the joining device can reach the enrollment address in the invite.

### Install a background tunnel from the portal

On an eligible desktop, use a Mesh worker package that includes `mesh-vpn` or install the Mesh WireGuard companion separately. A release builder can include the matching binary with `scripts/package_worker.py --wireguard-companion /path/to/mesh-vpn` alongside the normal packaging flags. For a separate installation at a custom location, start the local app with `mesh portal -wireguard-companion /absolute/path/to/mesh-vpn`.

1. Import the signed Mesh invite. A WireGuard invite containing directory settings exposes **Prepare this device** on the enrollment page, even while the Mesh issuer is unreachable.
2. Share the generated public signing key with the cluster owner. Import the signed WireGuard device grant the owner issues. The private key stays on the device.
3. Choose **Install and start background tunnel** and approve the operating system prompt. Mesh continues enrollment after the network path becomes available. Use the same panel to start or stop the service and install a renewed grant.

The OS service keeps WireGuard running after the terminal and portal close. The Mesh worker has its own lifecycle. The grant gateway works without a Google login on the laptop. Windows requires the native WireGuard client and permission to install a service. Linux uses systemd and a local polkit approval prompt. Devices joining a LAN-only cluster can continue to enroll without this setup.

On macOS, an enabled background service recreates its tunnel if the local Mesh
address disappears. The portal reports a missing tunnel address even if launchd
still shows the service process running. When only the network path changes,
the companion retries peer endpoint discovery. Grant renewal is applied to the
running service without restarting its tunnel.

The macOS service uses an administrator-owned copy of the companion. After
updating Mesh, upgrade an existing service from the new companion once. Use the
service name in its existing
`/Library/LaunchDaemons/org.ai-inference-mesh.wireguard.tunnel.<name>.plist` file.

```sh
sudo /path/to/new/mesh-vpn service upgrade -name YOUR_SERVICE_NAME
```

This keeps the installed grant, peers, and enrollment. A running service
restarts once through launchd to load the updated companion. A stopped service
stays stopped.

New workers use the signed invite's CA and enrollment address to check whether
the owner is reachable inside the tunnel. If this authenticated probe fails,
the service checks for a newer signed WireGuard endpoint. For an existing
worker, enable the probe during the service upgrade using the invite's
enrollment port and the worker's saved `enrolled-ca.pem`.

```sh
sudo /path/to/new/mesh-vpn service upgrade -name YOUR_WORKER_SERVICE_NAME \
  -peer-probe-port YOUR_OWNER_ENROLLMENT_PORT -peer-probe-ca /path/to/enrolled-ca.pem
```

New managed workers automatically publish a public IPv6 endpoint when their
network routes public IPv6 directly. For an already installed worker, pass
`-publish-direct-endpoint` during the companion upgrade. The authenticated
directory shares the signed address and UDP port with enrolled peers in the
same cluster. The advertised address must accept UDP from its peer.

When a tunnel loses its peer, the companion can try a changed signed endpoint
during the retry delay. It limits these extra directory checks to the first
two minutes of the outage and backs off repeat probes of the same endpoint.
The worker's enrollment page distinguishes a missing local address from a
running tunnel whose authenticated owner connection is unavailable.

When peers use IPv4 across networks, pass
`-direct-ipv4-endpoint PUBLIC_IPV4:UDP_PORT` on the service with a reachable
address. If it sits behind a router, forward that UDP port to the device's
WireGuard listen port. The directory publishes this as a signed alternate
alongside any automatic candidates. For an owner that changes networks, a
reachable endpoint on a stationary worker gives the owner a direct route
back to that worker.

## Join with a WireGuard bootstrap invite

This flow needs a bootstrap-capable seed and grant gateway, a running WireGuard
cluster owner, and a bootstrap-capable companion beside the Mesh binary. For
a Mac app build, set `MESH_WIREGUARD_COMPANION` to the companion's absolute
path when running `macos/build.sh`. For a Windows worker package, pass
`--wireguard-companion` to the packager.

### Create and approve an invite in Members

For manual owner setups, set `MESH_WIREGUARD_AUTHORITY_KEY` to the absolute path of
the matching 64-byte directory authority private key, or place it beside
`authority.json` as `wireguard-authority.key` with permissions 0600. Keep
this key on the owner. For a managed owner service, set
`MESH_WIREGUARD_OWNER_SERVICE` to its local name (for example, `home`)
and use a companion with `service bind-peer`. Otherwise manage peer pins
separately. Start the owner with these settings and a valid owner grant.

1. In **Members**, enter the device label and an unused private tunnel address.
   Choose **Download WireGuard invite** and share the file privately within one hour.
2. Import it on the worker. A worker waiting on an unsubmitted manual invitation
   can replace that invitation without another factory reset.
3. Compare the signing key shown under **WireGuard requests** with the one
   displayed on the worker over a trusted channel. Approve tunnel and membership
   together. A managed owner asks for administrator permission to update the
   peer on the running macOS tunnel. The service updates only that peer's
   key, host route and endpoint watcher. An older service must be upgraded
   once in a maintenance window. Approval will wait for a retry instead of
   restarting the service. Replacing a key disconnects the previous holder
   of that specific address.
4. Approve installation on the worker. Keep the portal running and the owner
   reachable. The worker requests renewal within four hours of grant expiry
   while its membership certificate is valid. The updated macOS companion
   applies the grant in place while the tunnel is running. After expiry it
   starts the tunnel if it was set to run. An explicit **Stop tunnel** is
   preserved until you start the tunnel. If the tunnel is down and its grant
   has expired, use **Refresh grant and start tunnel**. Mesh requests the new
   grant over HTTPS before it attempts to start the service.

   Use **Refresh grant** to request a fresh grant immediately. If WireGuard
   is down, automatic renewal and **Refresh grant** can reach the existing
   HTTPS gateway over the worker's internet connection. The owner checks
   that the device is still approved and signs a grant for its existing key
   and tunnel address. Keep the owner's Mesh app running so it can pick up
   the request. The owner checks at startup and about every five minutes
   when there is no backlog. Approve any local administrator prompt to
   apply the grant.
   If gateway recovery is unavailable, use **Advanced recovery → Apply
   renewed grant file** to import a signed grant supplied by the owner.

Existing generic invitations still use manual grants. Owner grant renewal
is separate from worker enrollment.

### Renew Mesh membership credentials

An approved desktop worker tries to renew its Mesh membership certificate
starting one day before expiry. It signs the request with its existing Mesh
key. The owner checks the saved approval and returns a replacement for the
same device identity. Mesh restarts the worker to use the new certificate
and reuses its cached stages.

Workers enrolled through a managed WireGuard bootstrap invite can also
request recovery through the HTTPS gateway when the direct renewal fails.
The gateway queues the signed request and the active owner signs the
response. Recovery requires the original tunnel binding and a retained,
approved membership. If the owner is offline, the worker keeps retrying.
For an expired membership without gateway recovery, use an updated invite
through the existing enrollment page.

Gateway recovery requires support in both the public gateway and private
directory as well as the owner and worker builds. It uses the existing
renewal collection in Firestore.

### Monitor a joined device’s WireGuard connection

Keep the joined device’s portal running. About every 30 seconds it checks the
service, grant deadline, local tunnel address and the owner’s TLS listener.
Open **View enrollment** and look under **WireGuard connection** for the
latest background check. A failed owner probe can mean the owner is asleep. The companion
retries endpoint discovery with backoff while the tunnel stays available
to other peers. A connection change during the renewal window triggers a
fresh renewal attempt. **Stop tunnel** suspends automatic checks and renewal.

On macOS the installed service can accept signed renewals for the authorized
local account, even while waiting for a replacement grant after expiry.
If an older installation needs authorization, choose **Automatic recovery on
macOS → Enable automatic recovery** and approve the service upgrade once.
A running tunnel can briefly disconnect. If the service is stopped, use
**Start tunnel**. An explicit start, stop or service upgrade can still require
administrator approval. Mesh stores no macOS password.

### Create a ticket from the command line

On the owner machine, reserve an unused private tunnel IP and create a
single-device invite.

```sh
mesh-vpn bootstrap ticket -authority-key /path/to/authority.key \
  -ip 10.77.40.11 -out ticket.json
mesh cluster wireguard-invite -author /path/to/owner \
  -invite cluster.mesh-invite -ticket ticket.json -out worker.mesh-invite
```

Send only `worker.mesh-invite` to its intended recipient. The ticket is
short-lived and can bind to one device identity. On the new laptop, import the
invite. Mesh generates the identity on the device and requests a grant through
the HTTPS seed gateway before the tunnel starts.

After the device requests its grant, the owner can approve it using the
original ticket or the single-device invite.

```sh
mesh-vpn bootstrap approve -authority-key /path/to/authority.key \
  -directory https://gateway.example.com -ticket worker.mesh-invite
```

Approval prints the assigned tunnel address and public WireGuard key for the
owner's peer configuration. Configure the owner's tunnel to accept that peer
and publish its own endpoint through the same seed. The laptop retrieves the
grant automatically and prompts for the local permission needed to install
the tunnel. Mesh then continues its normal enrollment over that tunnel.

The seed stores the request and approval. The authority's private signing key
stays with the owner. Private-cluster enrollment approval and WireGuard grant
approval are separate. This flow automates first-grant delivery. It uses the
existing explicit peer configuration and grant renewal procedure.

## Start Mesh at login

Install the Mesh executable, runtime, and model files in persistent storage. Run `mesh startup install -name portal -- portal` once to start the saved device portal at login. Use `-- portal -dir /path/to/device` to select a specific saved profile and `-workdir` before `--` if the job needs its checkout or runtime directory. An owner cluster that was stopped stays stopped. A saved WireGuard owner or worker waits for its tunnel address before resuming.

Use `mesh startup status -name portal` to check the native job, and `mesh startup remove -name portal` to stop it and remove its login registration. The launcher uses a macOS LaunchAgent, a Linux systemd user service, or a Windows user task. A native WireGuard service can start before login on supported systems. Mesh’s user jobs start after the user logs in.

Static stages and requesters can use the same `mesh startup install -name NAME -- …` command with their existing Mesh arguments. Give each process its own name and use persistent model and certificate paths. A requester with explicit `-peers` serves **Cluster status** and **Test chat** at its HTTP address. The status page probes the configured stages and enables chat once a compatible route is ready.

## Verify inference across devices

With both stages running, send one chat request and check its requester log for the expected stage reservations. Use the requester's OpenAI-compatible URL, model ID, and observed peer addresses.

```sh
python3 scripts/check-staged-inference.py \
  --api http://127.0.0.1:18092/v1 --model qwen3-wireguard-lan \
  --requester-log /path/to/requester.log \
  --expect-stage 0=127.0.0.1:34460 --expect-stage 1=10.77.0.11:34461
```

The script exits nonzero if the request fails or the trace uses a different stage route. Pass `--api-key-env` with the name of the environment variable holding the key if the requester requires authentication.
