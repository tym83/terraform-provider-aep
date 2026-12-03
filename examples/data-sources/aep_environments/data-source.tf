data "aep_environments" "acme" {
  organization = "acme"
}

# Environments Terraform may bind directly.
locals {
  direct_environments = [for e in data.aep_environments.acme.environments : e.name if !e.protected]
}
