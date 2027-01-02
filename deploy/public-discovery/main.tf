terraform {
  required_version = ">= 1.6, < 2.0"

  required_providers {
    google = {
      source  = "hashicorp/google"
      version = "~> 7.27"
    }
  }
}

provider "google" {
  project = var.project_id
  region  = var.region
}

locals {
  name       = coalesce(var.resource_name, "mesh-discovery-${var.tenant}")
  collection = "public_mesh_listings_v1"
}

resource "google_project_service" "discovery" {
  for_each = toset([
    "artifactregistry.googleapis.com",
    "firestore.googleapis.com",
    "iam.googleapis.com",
    "run.googleapis.com",
  ])

  service            = each.value
  disable_on_destroy = false
}

resource "google_firestore_database" "discovery" {
  name                    = local.name
  location_id             = coalesce(var.firestore_location, var.region)
  type                    = "FIRESTORE_NATIVE"
  deletion_policy         = "ABANDON"
  delete_protection_state = "DELETE_PROTECTION_ENABLED"

  depends_on = [google_project_service.discovery["firestore.googleapis.com"]]
}

resource "google_firestore_field" "expiry" {
  database   = google_firestore_database.discovery.name
  collection = local.collection
  field      = "expires_at"

  ttl_config {}
}

resource "google_firestore_field" "join_expiry" {
  for_each = toset(["mesh_public_join_requests_v1", "mesh_public_join_policy_v1"])

  database   = google_firestore_database.discovery.name
  collection = each.value
  field      = "expires_at"

  ttl_config {}
}

resource "google_firestore_index" "purpose" {
  database    = google_firestore_database.discovery.name
  collection  = local.collection
  query_scope = "COLLECTION"

  fields {
    field_path   = "purpose_tags"
    array_config = "CONTAINS"
  }

  fields {
    field_path = "visible_until"
    order      = "DESCENDING"
  }
}

resource "google_service_account" "discovery" {
  account_id   = local.name
  display_name = "Mesh discovery runtime for ${var.tenant}"

  depends_on = [google_project_service.discovery["iam.googleapis.com"]]
}

resource "google_project_iam_member" "database" {
  project = var.project_id
  role    = "roles/datastore.user"
  member  = "serviceAccount:${google_service_account.discovery.email}"

  condition {
    title      = local.name
    expression = "resource.name == \"projects/${var.project_id}/databases/${google_firestore_database.discovery.name}\""
  }
}

resource "google_artifact_registry_repository" "discovery" {
  location      = var.region
  repository_id = local.name
  format        = "DOCKER"
  description   = "Public mesh discovery images for ${var.tenant}"

  depends_on = [google_project_service.discovery["artifactregistry.googleapis.com"]]
}

resource "google_cloud_run_v2_service" "discovery" {
  count = var.image == null ? 0 : 1

  name                 = local.name
  location             = var.region
  ingress              = "INGRESS_TRAFFIC_ALL"
  invoker_iam_disabled = true
  deletion_protection  = false

  scaling {
    min_instance_count = 0
    max_instance_count = var.max_instances
  }

  template {
    service_account                  = google_service_account.discovery.email
    timeout                          = "30s"
    max_instance_request_concurrency = 40

    containers {
      image = var.image

      resources {
        limits = {
          cpu    = "1"
          memory = "512Mi"
        }
      }

      env {
        name  = "MESH_DIRECTORY_PROJECT"
        value = var.project_id
      }

      env {
        name  = "MESH_DIRECTORY_DATABASE"
        value = google_firestore_database.discovery.name
      }
    }
  }

  depends_on = [
    google_firestore_field.expiry,
    google_firestore_field.join_expiry,
    google_firestore_index.purpose,
    google_project_iam_member.database,
    google_project_service.discovery["run.googleapis.com"],
  ]
}
