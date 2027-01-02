# Public mesh discovery

The public mesh directory lists opt-in public clusters. It is a separate Cloud Run service and Firestore collection from the WireGuard directory. Listings contain the cluster name, cluster ID, catalog signing public key, model aliases, optional public description and purpose tags, owner-declared new member status and worker requirements, and an expiry. Catalog aliases show what the owner has configured. Availability is checked separately when using the cluster.

## Run the directory

Use the [tenant Terraform configuration](../deploy/public-discovery/README.md) to deploy Cloud Run, Firestore, and Artifact Registry together.

Build the service from the repository root using `docker/mesh-directory/Dockerfile`. Run it on Cloud Run with public invocation and a service account that can read and write the Firestore database. Set `MESH_DIRECTORY_PROJECT` to the Firestore project. Set `MESH_DIRECTORY_DATABASE` if the database is named. The service uses the Cloud Run service identity and the `public_mesh_listings_v1` collection. Configure a Firestore TTL policy on `expires_at` to reclaim expired records. The service filters out expired entries before TTL deletion. To enable purpose searches, create a collection-scoped Firestore composite index on `public_mesh_listings_v1` with `purpose_tags` in Array contains mode and `visible_until` in Descending mode. Filtering happens before the 100-result limit.

Save the tenant’s directory URL as a single line in `public-directory-url` inside the portal’s device directory. On macOS the default is `~/Library/Application Support/AI Inference Mesh/device/public-directory-url`. With `MESH_DATA_DIR` set, use `$MESH_DATA_DIR/device/public-directory-url`. With `mesh portal -dir`, use that directory directly. Homebrew upgrades keep this setting with the existing device data.

The owner configures the mesh’s discovery directory in **Create mesh** or **Mesh settings → Invite settings**. The same settings page shows the WireGuard gateway for that mesh. A new invite carries the discovery URL and, for a WireGuard cluster with a configured gateway, the gateway settings and authority. Members import the invite to receive both. Existing invites without a discovery directory still work for enrollment. To move a published mesh to a different directory, withdraw the listing before saving the new URL.

The public macOS cask can ship with a discovery directory so people can browse before enrolling. Set `MESH_BUILD_PUBLIC_DIRECTORY_URL` to the public HTTPS directory origin when running `macos/formula-build.sh`. Verify Discover meshes from an empty state directory before releasing the cask.

The `-public-directory` flag takes precedence over `MESH_PUBLIC_DIRECTORY_URL`, followed by the saved device URL and then the shipped directory. A signed invite can provide a separate directory users can browse without changing their device setting. Builds without a shipped or configured directory can still use the active invite’s directory. Pass `-public-directory=""` or save a blank URL to disable discovery. Choose **Use default directory** to remove a saved override. Reopen Mesh after changing device-wide settings. Older owned meshes inherit the device-wide URL until the owner saves a mesh-specific choice.

## Publish and discover

1. On the owner device, open the details for a cluster created in **Public** mode and choose **Public directory**. Write a short description, choose mesh purposes, and optionally set a primary purpose for each model. Set whether you are accepting new members by invite and publish any minimum worker resources. Choose **Publish listing** when ready. This enables automatic renewal. Choose **Update listing** to edit the details or **Withdraw listing** to turn discovery off.
2. On another device, open **Meshes → Discover meshes**. Filter by a purpose such as Coding or Document Q&A. Meshes match if the owner tagged the mesh or one of its models with that purpose. Expand an entry to see its catalog aliases, model tags, worker requirements, and cluster ID. A search shows up to 100 recent matches.
3. Choose **Check how to join** to check whether the mesh allows a join request. Meshes that use invite-only enrollment continue to accept invites through **Import an invite**.

## Join from discovery

The desktop owner must run a public cluster with managed WireGuard and deploy a directory that supports public joins. In **Public directory**, mark the mesh as accepting new members, set a private WireGuard subnet that contains the owner address, and choose the maximum number of approved public devices. The default limit is eight. Leave the subnet empty to use invitations only. Choose **New member requests paused** to stop accepting or approving new requests.

1. On a desktop with the Mesh WireGuard companion, choose **Join mesh** on a listing. Confirm the device name, runtime, and memory, disk, and CPU contribution. The directory checks the listed minimums before queuing the request.
2. In **Public directory → Review public join requests**, the owner approves or declines. Approval rechecks the current requirements and atomically reserves an available tunnel IP. Existing member and invitation addresses are skipped. If the pool or device limit is full, the request stays pending.
3. The applicant's portal receives an encrypted single-device invitation and continues the normal WireGuard and membership setup. An operating-system administrator prompt can still be required. The owner service automatically delivers the WireGuard grant for the previously approved request.

The directory holds pending requests for 30 minutes. Its database stores an encrypted invitation that only the requesting installation can open. The owner signs changes to the join policy separately from the listing, allowing older discovery clients to continue browsing. A joined worker can also request inference through its local Mesh proxy.

## Renewal and expiry

Publishing saves the owner's opt-in on the device. While the owner service is running a public cluster, Mesh renews the signed listing every 12 hours. Each successful renewal extends its expiry to 24 hours. Mesh checks when the owner service starts and retries failed updates with backoff. A model's readiness does not affect renewal.

If the owner is offline or asleep for more than 24 hours after the latest publication, the entry expires. Mesh publishes it again when the owner service and directory are reachable, provided discovery is still enabled. Expiry only removes the directory entry. Existing memberships and model serving are independent.

Withdrawing or changing the cluster to private disables renewal. Mesh retries the withdrawal when it can reach the directory. The previous listing expires on its own if the directory remains unreachable. An owner's locally saved description and tags remain available for a later publish.

Public listings never contain invites, enrollment tokens, device credentials, seed addresses, or WireGuard settings. Approved joins carry those details only inside the encrypted invitation. The owner signs the listing and its withdrawal. The directory and browsing client check the signature and expiry. The directory checks the resources a device declares. Mesh still uses worker runtime capabilities and stage readiness when routing inference. Public enrollment on mobile clients and private onboarding are tracked separately in [issue #19](https://github.com/ankur1603/ai-inference-mesh/issues/19).
