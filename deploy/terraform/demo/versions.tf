terraform {
  required_version = ">= 1.9"
  required_providers {
    google = {
      source  = "hashicorp/google"
      version = "~> 7.0"
    }
    random = {
      source  = "hashicorp/random"
      version = "~> 3.6"
    }
  }
  # State stays on the operator's machine (it holds the generated secrets):
  # terraform.tfstate is not committed. design.md §12.8.
}

provider "google" {
  project = var.project_id
  region  = var.region
}
