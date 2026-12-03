# Promotion to a non-production environment. Production and environments with
# change model "required" are refused; use aep_change_request there.
resource "aep_release_binding" "checkout_dev" {
  organization = "acme"
  name         = "checkout-dev"

  owner        = { project_name = "payments", component_name = aep_component.checkout.name }
  environment  = "dev"
  release_name = "checkout-7f9c2d1"

  component_type_environment_configs = jsonencode({
    replicas = 1
  })
}
