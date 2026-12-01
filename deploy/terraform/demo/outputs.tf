# Read by the Makefile (demo-config, demo-deploy, demo-forward, ...).
output "project_id" { value = var.project_id }
output "zone" { value = var.zone }
output "cluster_name" { value = google_container_cluster.demo.name }
output "node_pool" { value = google_container_node_pool.spot.name }
output "kube_context" {
  description = "kubectl context name that `make demo-creds` creates."
  value       = "gke_${var.project_id}_${var.zone}_${google_container_cluster.demo.name}"
}
output "image_repo" {
  description = "Image name without tag."
  value       = "${var.region}-docker.pkg.dev/${var.project_id}/${google_artifact_registry_repository.images.repository_id}/server"
}
output "blocks_bucket" { value = google_storage_bucket.blocks.name }
output "backup_bucket" { value = google_storage_bucket.backups.name }
output "server_sa" { value = google_service_account.server.email }
output "backup_sa" { value = google_service_account.backup.email }
