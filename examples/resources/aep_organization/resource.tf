resource "aep_organization" "acme" {
  name              = "acme"
  display_name      = "Acme"
  profile           = "standard"
  cost_center       = "CC-1042"
  control_plane_ref = "aepcp"

  quotas = {
    cpu    = "64"
    memory = "256Gi"
  }

  # Order matters: it is the default promotion pipeline.
  environments = [
    { name = "dev", tier = "nonprod", change_model = "none" },
    { name = "stage", tier = "nonprod", change_model = "required" },
    { name = "prod", tier = "prod", change_model = "required" },
  ]

  tiers = {
    nonprod = {
      cluster = {
        version     = "v1.35"
        node_groups = { md0 = { min_replicas = 1, max_replicas = 3, instance_type = "u1.large" } }
      }
      services = { allowed_kinds = ["Postgres", "Redis", "Bucket"] }
    }
    prod = {
      cluster = {
        version     = "v1.35"
        node_groups = { md0 = { min_replicas = 3, max_replicas = 6, instance_type = "u1.xlarge" } }
      }
      services = { allowed_kinds = ["Postgres", "Redis", "Bucket"] }
    }
  }

  access = {
    developer = ["acme-developers"]
    approver  = ["acme-approvers"]
  }

  # Deleting an Organization decommissions its tenants and clusters.
  deletion_protection = true
  wait_for_ready      = true

  lifecycle {
    prevent_destroy = true
  }
}
