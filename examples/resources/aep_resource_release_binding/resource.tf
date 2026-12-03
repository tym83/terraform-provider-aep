resource "aep_resource_release_binding" "orders_db_dev" {
  organization = "acme"
  name         = "orders-db-dev"

  owner         = { project_name = "payments", resource_name = aep_resource.orders_db.name }
  environment   = "dev"
  retain_policy = "Delete"

  resource_type_environment_configs = jsonencode({
    resourcesPreset = "t1.small"
    size            = "2Gi"
  })
}
