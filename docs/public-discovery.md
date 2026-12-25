# Public mesh discovery

The public mesh directory lists opt-in public clusters. It is a separate Cloud Run service and Firestore collection from the WireGuard directory. Listings contain the cluster name, cluster ID, catalog signing public key, model aliases, optional public description and purpose tags, and an expiry. Catalog aliases show what the owner has configured. Availability is checked separately when using the cluster.

## Run the directory

Build the service from the repository root using `docker/mesh-directory/Dockerfile`. Run it on Cloud Run with public invocation and a service account that can read and write the Firestore database. Set `MESH_DIRECTORY_PROJECT` to the Firestore project. Set `MESH_DIRECTORY_DATABASE` if the database is named. The service uses the Cloud Run service identity and the `public_mesh_listings_v1` collection. Configure a Firestore TTL policy on `expires_at` to reclaim expired records. The service filters out expired entries before TTL deletion. To enable purpose searches, create a collection-scoped Firestore composite index on `public_mesh_listings_v1` with `purpose_tags` in Array contains mode and `visible_until` in Descending mode. Filtering happens before the 100-result limit.

Set `MESH_PUBLIC_DIRECTORY_URL` in the Mesh portal process environment, or launch `mesh portal -public-directory https://your-directory.example`. Use the same directory URL on the owner and browsing devices.

## Publish and discover

1. On the owner device, open the details for a cluster created in **Public** mode and choose **Public directory**. Write a short description, choose mesh purposes, and optionally set a primary purpose for each model. Choose **Publish listing** when ready. The listing stays visible for 24 hours after the last publish or refresh. Choose **Refresh listing** to update its public details and start another 24-hour period, or **Withdraw listing** to remove it immediately. Expiry removes the directory entry. It does not change the cluster, existing memberships, or model serving. The owner’s saved description and tags are available at the next publish.
2. On another device, open **Clusters → Discover meshes**. Filter by a purpose such as Coding or Document Q&A. Meshes match if the owner tagged the mesh or one of its models with that purpose. Expand an entry to see its catalog aliases, model tags, and cluster ID. A search shows up to 100 recent matches.
3. Get an invite from the owner, then import it and verify the cluster ID using the existing enrollment flow.

Invites, enrollment tokens, device credentials, seed addresses and WireGuard settings stay out of the directory. The owner signs the listing and its withdrawal. The directory and browsing client check the signature and expiry. The first version uses invite-based joining. Public admission rules, resource-based join checks and enrollment from a directory entry are tracked in #19.
