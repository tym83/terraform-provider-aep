resource "aep_component" "checkout" {
  organization = "acme"
  name         = "checkout"

  owner          = { project_name = aep_project.payments.name }
  component_type = { kind = "ClusterComponentType", name = "deployment/aep-worker" }
  auto_deploy    = true

  # Free-form parameters of the component type, compared semantically.
  parameters = jsonencode({
    replicas = 2
  })
}
