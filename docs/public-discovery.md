# Public mesh discovery

The public mesh directory lists opt-in public clusters. It is a separate Cloud Run service and Firestore collection from the WireGuard directory. Listings contain the cluster name, cluster ID, catalog signing public key, model aliases and an expiry. Catalog aliases show what the owner has configured. Availability is checked separately when using the cluster.

## Run the directory

Build the service from the repository root using `docker/mesh-directory/Dockerfile`. Run it on Cloud Run with public invocation and a service account that can read and write the Firestore database. Set `MESH_DIRECTORY_PROJECT` to the Firestore project. Set `MESH_DIRECTORY_DATABASE` if the database is named. The service uses the Cloud Run service identity and the `public_mesh_listings_v1` collection. Configure a Firestore TTL policy on `expires_at` to reclaim expired records. The service filters out expired entries before TTL deletion.

Set `MESH_PUBLIC_DIRECTORY_URL` in the Mesh portal process environment, or launch `mesh portal -public-directory https://your-directory.example`. Use the same directory URL on the owner and browsing devices.

## Publish and discover

1. On the owner device, open the details for a cluster created in **Public** mode and choose **Public directory**, then **Publish listing**. Publication requires this explicit step. The listing expires after 24 hours. Choose **Refresh listing** to update its catalog aliases and expiry, or **Withdraw listing** to remove it immediately.
2. On another device, open **Clusters → Discover meshes**. Expand the mesh to see its catalog aliases and cluster ID. The page shows up to 100 recent listings.
3. Get an invite from the owner, then import it and verify the cluster ID using the existing enrollment flow.

Invites, enrollment tokens, device credentials, seed addresses and WireGuard settings stay out of the directory. The owner signs the listing and its withdrawal. The directory and browsing client check the signature and expiry. The first version uses invite-based joining. Public admission rules, resource-based join checks and enrollment from a directory entry are tracked in #19.
