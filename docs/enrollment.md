# Enroll a Mesh device

Install a runtime on devices that will run model stages.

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

Open [Join a cluster](http://127.0.0.1:8086/enroll), upload the invite, enter the cluster ID, and choose a node name and resource budgets. The form shows the logical CPUs available on the joining device and how many inference threads each option offers. **Light** defaults to 25% of logical CPUs and **More compute** uses 50%, both rounded down with a minimum of one thread. **Custom** accepts any whole number from one to the number of logical CPUs. These settings control llama.cpp inference threads.

The model cache defaults to **32 GiB**. Adjust the limit to the size of the models you expect to cache and the drive's free space. Mesh uses the space as it downloads models.

The memory selector shows detected RAM. **Light** offers 25% of RAM for model weights, **More compute** offers 50%, and **Custom** takes a model-weight limit in MiB. Every new member joins with worker and requester roles. The join form suggests **Light** when it detects RAM. Choose a budget that fits your device. Use **View enrollment → Save worker resources** to change the budgets on an approved device while keeping its membership. A CPU-only change updates a running MLX worker's stage limit and lets any excess stages finish their sessions before unloading. Changing memory or disk limits, or changing llama.cpp CPU threads, restarts the worker. The memory budget limits the model weight file size. The runtime and KV cache need additional RAM, and the disk budget must accommodate the downloaded model.

The owner’s **Members and invites** page shows one row per device. Its worker table refreshes while the page is open and shows reachability, the latest model-weight and cache limits, and the CPU budget. For a device that supplies no current offer, the table labels the original enrollment budgets separately.

The laptop generates and keeps its own private key. Once the issuer signs its certificate, the portal can start a staged worker using the installed runtime. Open [Cluster status and Test Chat](http://127.0.0.1:8086/catalog/status) or use the local OpenAI-compatible API at `http://127.0.0.1:8086/v1`. Keep the portal running to keep the worker online.

Portal-managed peers use the enrollment key for transport identity. Already-enrolled LAN peers refresh their multicast advertisements after a Wi-Fi address change, so devices on the same multicast-capable network can reconnect using their existing membership. Across networks, they need another reachable path, such as a WireGuard tunnel or a reachable bootstrap peer. For new enrollments after an owner address change, use **Cluster network settings** to update the issuer and download an invite with the current enrollment address.

An existing member can import an invite under **Refresh connection settings** if its configured bootstrap peers change. On a direct connection with a valid certificate and the same network mode, this updates the running worker's seeds and keeps its connections. Relay changes may restart the worker. If its certificate has expired or its network mode changed, the portal uses the same key to request a replacement and follows the cluster's approval policy. The issuer rotates expired invite downloads and its HTTPS certificate.

## Configure a WireGuard directory

In a WireGuard cluster, open **Settings → WireGuard directory**. Enter the primary HTTPS origin, the WireGuard authority’s public signing key, and an optional backup origin. Register the same authority at both origins. Several clusters can share a directory that supports multiple authorities, or a tenant can deploy a dedicated directory and use its URL for its clusters.

Saving these fields updates the next signed invite download from **Members and invites**. Existing members can import that invite using **Refresh connection settings** and keep a valid certificate and running worker. Update Mesh before importing an invite containing directory settings.

The owner and enrolled devices can download `mesh-wireguard-directory.json` from **Settings** and **View enrollment**, respectively. Start the WireGuard companion with `mesh-vpn watch -directory-config /path/to/mesh-wireguard-directory.json` and the device's usual grant, key and peer options. The companion reads the file at startup. The JSON carries the URLs and public key. The tunnel, device grant and any cloud access credentials are configured separately. For an initial join across the internet, provision the WireGuard tunnel first so the joining device can reach the enrollment address in the invite.
