resource "aep_project" "payments" {
  organization = "acme"
  name         = "payments"

  deployment_pipeline_ref = { name = "default" }
  type                    = { kind = "ClusterProjectType", name = "default" }
}
