data "aep_organization" "acme" {
  name = "acme"
}

output "acme_ready" {
  value = data.aep_organization.acme.ready
}
