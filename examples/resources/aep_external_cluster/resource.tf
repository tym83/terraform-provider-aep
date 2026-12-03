# Attaching a cluster is a governed change: submit it, let an approver decide,
# then declare the assignment that references the approved change.
resource "aep_change_request" "attach_edge" {
  organization  = "acme"
  operation     = "cluster-attach"
  model         = "normal"
  target        = { kind = "Cluster", name = "edge-1", environment = "edge" }
  justification = "Attach the Frankfurt edge cluster to acme/edge"
  wait_for      = "decided"
}

resource "aep_external_cluster" "edge" {
  name               = "edge-1"
  organization       = "acme"
  tier               = "nonprod"
  environment        = "edge"
  trust_level        = "standard"
  cluster_provider   = "hetzner"
  distro             = "talos"
  gateway_host       = "cluster-gateway.aep.example.org"
  change_request_ref = aep_change_request.attach_edge.name

  cluster_profile_ref = {
    api_version = "multicluster.x-k8s.io/v1alpha1"
    namespace   = "fleet-system"
    name        = "edge-1"
  }
}
