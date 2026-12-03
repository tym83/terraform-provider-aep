data "aep_change_request" "release" {
  organization = "acme"
  name         = "chg-0f3a9c1d2e4b5a6978c0d1e2"
}

output "release_phase" {
  value = data.aep_change_request.release.phase
}
