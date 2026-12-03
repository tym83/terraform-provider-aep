data "aep_compliance" "acme" {
  organization = "acme"
}

output "stale_compliance_tiers" {
  value = [for t in data.aep_compliance.acme.tiers : t.tier if t.stale]
}
