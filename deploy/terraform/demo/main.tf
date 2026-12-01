# Low-cost demo environment (design.md §12.7, §12.8): a zonal GKE Standard
# cluster on Spot nodes, GCS for blocks and PostgreSQL backups, secrets in
# Secret Manager. PostgreSQL and Redis run in the cluster (deploy/k8s).

locals {
  name      = "dbx-demo"
  namespace = "dbx" # Kubernetes namespace of deploy/k8s/overlays/demo
  wi_pool   = "${var.project_id}.svc.id.goog"
}

resource "google_project_service" "apis" {
  for_each = toset([
    "artifactregistry.googleapis.com",
    "compute.googleapis.com",
    "container.googleapis.com",
    "iamcredentials.googleapis.com", # signBlob for GCS upload signatures
    "secretmanager.googleapis.com",
    "storage.googleapis.com",
  ])
  service            = each.value
  disable_on_destroy = false
}

# --- Images -----------------------------------------------------------------

resource "google_artifact_registry_repository" "images" {
  repository_id = local.name
  location      = var.region
  format        = "DOCKER"
  cleanup_policies {
    id     = "keep-recent"
    action = "KEEP"
    most_recent_versions { keep_count = 10 }
  }
  cleanup_policies {
    id     = "delete-old"
    action = "DELETE"
    condition { older_than = "2592000s" } # 30 days
  }
  depends_on = [google_project_service.apis]
}

# --- Cluster ----------------------------------------------------------------

# Nodes get their own account instead of the Compute Engine default one.
resource "google_service_account" "nodes" {
  account_id   = "${local.name}-nodes"
  display_name = "dbx demo GKE nodes"
}

resource "google_project_iam_member" "nodes" {
  for_each = toset([
    "roles/logging.logWriter",
    "roles/monitoring.metricWriter",
    "roles/monitoring.viewer",
    "roles/stackdriver.resourceMetadata.writer",
    "roles/artifactregistry.reader",
  ])
  project = var.project_id
  role    = each.value
  member  = google_service_account.nodes.member
}

resource "google_container_cluster" "demo" {
  name     = local.name
  location = var.zone # zonal: the management fee is covered by the free tier

  remove_default_node_pool = true
  initial_node_count       = 1
  deletion_protection      = var.deletion_protection

  release_channel { channel = "REGULAR" }
  workload_identity_config { workload_pool = local.wi_pool }

  # Cloud Logging for system and workload logs; no Managed Prometheus or
  # extra metrics (design.md §12.7).
  logging_config { enable_components = ["SYSTEM_COMPONENTS", "WORKLOADS"] }
  monitoring_config {
    enable_components = ["SYSTEM_COMPONENTS"]
    managed_prometheus { enabled = false }
  }

  depends_on = [google_project_service.apis]
}

resource "google_container_node_pool" "spot" {
  name     = "spot"
  cluster  = google_container_cluster.demo.id
  location = var.zone

  # `make demo-start` / `demo-stop` resize the pool between 0 and 1;
  # Terraform does not fight it.
  node_count = 1
  lifecycle { ignore_changes = [node_count] }

  management {
    auto_repair  = true
    auto_upgrade = true
  }

  node_config {
    machine_type    = var.machine_type
    spot            = true
    disk_type       = "pd-standard"
    disk_size_gb    = 30
    service_account = google_service_account.nodes.email
    oauth_scopes    = ["https://www.googleapis.com/auth/cloud-platform"]
    workload_metadata_config { mode = "GKE_METADATA" }
    shielded_instance_config { enable_secure_boot = true }
  }
}

# --- Blocks -----------------------------------------------------------------

resource "google_storage_bucket" "blocks" {
  name                        = "${var.project_id}-${local.name}-blocks"
  location                    = var.region
  uniform_bucket_level_access = true
  public_access_prevention    = "enforced"
  # Protection against mistaken deletes; GC is the only thing that deletes
  # blocks, so there is no lifecycle rule (design.md §12.5).
  soft_delete_policy { retention_duration_seconds = 604800 }

  # Browsers PUT blocks with the server-signed headers and GET them directly
  # (design.md §7.9, §12.2): every signed header must be allowed.
  cors {
    origin          = var.web_origins
    method          = ["GET", "PUT"]
    response_header = ["Content-Type", "Content-Length", "Authorization", "x-goog-date", "x-goog-content-sha256", "ETag"]
    max_age_seconds = 3600
  }
  depends_on = [google_project_service.apis]
}

# The server roles' Google account: reads and writes blocks, and signs upload
# requests for itself through IAM signBlob (no keys).
resource "google_service_account" "server" {
  account_id   = "dbx-server"
  display_name = "dbx server roles (api, notify, worker)"
}

resource "google_storage_bucket_iam_member" "server_blocks" {
  bucket = google_storage_bucket.blocks.name
  role   = "roles/storage.objectAdmin"
  member = google_service_account.server.member
}

resource "google_service_account_iam_member" "server_signs_for_itself" {
  service_account_id = google_service_account.server.name
  role               = "roles/iam.serviceAccountTokenCreator"
  member             = google_service_account.server.member
}

resource "google_service_account_iam_member" "server_workload_identity" {
  service_account_id = google_service_account.server.name
  role               = "roles/iam.workloadIdentityUser"
  member             = "serviceAccount:${local.wi_pool}[${local.namespace}/dbx-server]"
  depends_on         = [google_container_cluster.demo] # creates the pool
}

# --- PostgreSQL backups -----------------------------------------------------

resource "google_storage_bucket" "backups" {
  name                        = "${var.project_id}-${local.name}-backups"
  location                    = var.region
  uniform_bucket_level_access = true
  public_access_prevention    = "enforced"
  soft_delete_policy { retention_duration_seconds = 0 }
  lifecycle_rule {
    condition { age = 7 }
    action { type = "Delete" }
  }
  depends_on = [google_project_service.apis]
}

resource "google_service_account" "backup" {
  account_id   = "dbx-backup"
  display_name = "dbx demo pg_dump uploader"
}

resource "google_storage_bucket_iam_member" "backup_writes" {
  bucket = google_storage_bucket.backups.name
  role   = "roles/storage.objectCreator"
  member = google_service_account.backup.member
}

resource "google_service_account_iam_member" "backup_workload_identity" {
  service_account_id = google_service_account.backup.name
  role               = "roles/iam.workloadIdentityUser"
  member             = "serviceAccount:${local.wi_pool}[${local.namespace}/dbx-backup]"
  depends_on         = [google_container_cluster.demo]
}

# --- Secrets ----------------------------------------------------------------

# Alphanumeric, so deploy.sh can put the password into DBX_DATABASE_URL as is.
resource "random_password" "postgres" {
  length  = 32
  special = false
}

resource "random_password" "jwt" {
  length  = 48
  special = false
}

resource "google_secret_manager_secret" "postgres" {
  secret_id = "dbx-postgres-password"
  replication {
    auto {}
  }
  depends_on = [google_project_service.apis]
}

resource "google_secret_manager_secret_version" "postgres" {
  secret      = google_secret_manager_secret.postgres.id
  secret_data = random_password.postgres.result
}

resource "google_secret_manager_secret" "jwt" {
  secret_id = "dbx-jwt-signing-key"
  replication {
    auto {}
  }
  depends_on = [google_project_service.apis]
}

resource "google_secret_manager_secret_version" "jwt" {
  secret      = google_secret_manager_secret.jwt.id
  secret_data = random_password.jwt.result
}
