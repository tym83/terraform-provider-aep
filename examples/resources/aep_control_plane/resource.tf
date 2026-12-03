resource "aep_control_plane" "main" {
  name   = "aepcp"
  domain = "aep.example.org"

  ingress = {
    cluster_issuer = "letsencrypt-prod"
  }

  oidc = {
    issuer = "https://id.example.org/realms/aep"
    portal_client = {
      secret_ref = { name = "aep-portal-oidc" }
    }
  }

  cluster = {
    node_group = { min_replicas = 3, max_replicas = 5 }
  }

  wait_for_ready = true
  timeout        = "90m"

  lifecycle {
    prevent_destroy = true
  }
}
