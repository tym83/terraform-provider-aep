data "aep_services" "acme" {
  organization = "acme"
}

output "not_ready_services" {
  value = [for s in data.aep_services.acme.services : s.name if !s.ready]
}
