variable "project_id" {
  description = "Google Cloud project with billing enabled."
  type        = string
}

variable "tenant" {
  description = "Short label used for this tenant's database, repository, service account, and Cloud Run service."
  type        = string

  validation {
    condition     = can(regex("^[a-z][a-z0-9-]{0,13}[a-z0-9]$", var.tenant))
    error_message = "Use 2–15 lowercase letters, digits, or hyphens, starting with a letter and ending with a letter or digit."
  }
}

variable "resource_name" {
  description = "Optional explicit name for a new deployment's database, service, repository, and runtime account."
  type        = string
  default     = null

  validation {
    condition     = var.resource_name == null || can(regex("^[a-z][a-z0-9-]{4,28}[a-z0-9]$", var.resource_name))
    error_message = "Use 6–30 lowercase letters, digits, or hyphens, starting with a letter and ending with a letter or digit."
  }
}

variable "region" {
  description = "Google Cloud region for Cloud Run and Artifact Registry."
  type        = string
}

variable "firestore_location" {
  description = "Firestore location. Defaults to the Cloud Run region."
  type        = string
  default     = null
}

variable "image" {
  description = "Directory container image. Leave unset to provision storage and Artifact Registry before publishing the first image."
  type        = string
  default     = null
}

variable "max_instances" {
  description = "Maximum Cloud Run instances for this tenant's public directory."
  type        = number
  default     = 3

  validation {
    condition     = var.max_instances >= 1 && floor(var.max_instances) == var.max_instances
    error_message = "Use a positive integer."
  }
}
