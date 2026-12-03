# Promote checkout to production. Terraform submits the request with your own
# OIDC identity; an approver of the organization decides in AEP.
resource "aep_change_request" "checkout_prod" {
  organization = "acme"
  operation    = "promote"
  model        = "normal"

  target = {
    kind        = "Component"
    project     = "payments"
    name        = "checkout"
    environment = "prod"
  }

  desired       = jsonencode({ releaseName = "checkout-7f9c2d1" })
  justification = "Release 1.4.0, CAB-2291"
  external_ref  = "CHG0031337"

  window = {
    start = "2027-01-12T20:00:00Z"
    end   = "2027-01-12T22:00:00Z"
  }

  # Wait for the approval decision; a change still pending is reported as a
  # warning, never as success.
  wait_for     = "decided"
  wait_timeout = "4h"
}

output "checkout_prod_phase" {
  value = aep_change_request.checkout_prod.phase
}
