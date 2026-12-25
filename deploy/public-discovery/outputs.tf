output "image_repository" {
  description = "Artifact Registry path for the directory image."
  value       = "${var.region}-docker.pkg.dev/${var.project_id}/${google_artifact_registry_repository.discovery.repository_id}"
}

output "database_id" {
  description = "Firestore database dedicated to this tenant."
  value       = google_firestore_database.discovery.name
}

output "public_directory_url" {
  description = "Set MESH_PUBLIC_DIRECTORY_URL to this HTTPS URL on tenant devices."
  value       = one(google_cloud_run_v2_service.discovery[*].uri)
}
