# Public discovery for a tenant

This Terraform configuration creates a named Firestore database, Artifact Registry repository, runtime service account, and Cloud Run service for each tenant. Firestore creates the `public_mesh_listings_v1` collection on its first write. Terraform configures the listing expiration policy and search index before Cloud Run comes up. It also configures expiry policies for directory join requests and signed owner join policies.

Use a separate Terraform state and a unique tenant label for each deployment. The runtime identity can access only that tenant's database. The Cloud Run URL is public so Mesh devices can browse it before joining. Listing updates require a valid cluster signature. The signing key remains on the Mesh owner device.

## Deploy

Run these commands from the repository root. You need Terraform, Docker with Buildx, and a Google Cloud project with billing enabled. Set up Application Default Credentials for Terraform and Docker authentication for the Artifact Registry region.

```sh
gcloud auth application-default login
gcloud auth configure-docker asia-south1-docker.pkg.dev
```

Create a tenant variables file outside the checkout or in the ignored Terraform directory. Use the same file and state for both applies.

```hcl
project_id = "your-gcp-project"
tenant     = "example"
region     = "asia-south1"
```

For the public release directory, use a separate state with `tenant = "public"` and
`resource_name = "mesh-discovery"`. This gives the service and Firestore database
the same public deployment name. The versioned collection names stay the same
inside each database. Create a new stack for this name so the test deployment
continues serving its own database.

Create the database, service account, and repository first. Use an absolute path for the variables file.

```sh
terraform -chdir=deploy/public-discovery init
terraform -chdir=deploy/public-discovery plan -var-file=/path/to/tenant.tfvars
terraform -chdir=deploy/public-discovery apply -var-file=/path/to/tenant.tfvars
```

Build and publish the directory image for Cloud Run. Use a unique tag for each build.

```sh
mesh_discovery_repo=$(terraform -chdir=deploy/public-discovery output -raw image_repository)
mesh_discovery_image="$mesh_discovery_repo/directory:$(git rev-parse --short HEAD)"
docker buildx build --platform linux/amd64 --push \
  --tag "$mesh_discovery_image" -f docker/mesh-directory/Dockerfile .
```

Add `image = "<image URI>"` to the same variables file and run the plan and apply again. Keeping the image in that file also preserves it on subsequent applies.

```sh
terraform -chdir=deploy/public-discovery plan -var-file=/path/to/tenant.tfvars
terraform -chdir=deploy/public-discovery apply -var-file=/path/to/tenant.tfvars
terraform -chdir=deploy/public-discovery output -raw public_directory_url
```

Use the `public_directory_url` output as `MESH_BUILD_PUBLIC_DIRECTORY_URL` when building the public cask, or save it in a portal’s [public discovery deployment setting](../../docs/public-discovery.md#run-the-directory). Open **Discover meshes** on a second device and check an owner-published listing and a purpose search. The WireGuard directory has its own configuration.

The Firestore database has deletion protection and stays in Google Cloud if this Terraform stack is destroyed. To reuse it after removing it from Terraform state, import the existing database into the tenant's state before applying again.
