resource "aep_resource" "orders_db" {
  organization = "acme"
  name         = "orders-db"

  owner = { project_name = aep_project.payments.name }
  type  = { kind = "ClusterResourceType", name = "cozystack-postgres" }

  parameters = jsonencode({
    version  = "v17"
    database = "orders"
    username = "orders"
  })
}
