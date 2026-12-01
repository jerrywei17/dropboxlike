variable "project_id" {
  description = "An existing GCP project with billing enabled, used only for demo (design.md §12.7)."
  type        = string
}

variable "region" {
  description = "Region of the buckets and Artifact Registry."
  type        = string
  default     = "us-central1"
}

variable "zone" {
  description = "Zone of the (zonal) cluster; must be in region."
  type        = string
  default     = "us-central1-a"
}

variable "machine_type" {
  description = "Node machine type (Spot). e2-medium is the cheapest that fits; e2-standard-2 if it does not."
  type        = string
  default     = "e2-medium"
}

variable "web_origins" {
  description = "Web origins allowed to PUT / GET blocks in the bucket (CORS, design.md §7.9)."
  type        = list(string)
  default     = ["http://localhost:8080"]
}

variable "deletion_protection" {
  description = "Protect the cluster from terraform destroy."
  type        = bool
  default     = false
}
