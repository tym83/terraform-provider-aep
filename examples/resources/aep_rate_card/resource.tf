# Rate versions are immutable. Publish a new price as a new resource with a
# later effective_from and keep the old one for historical cost reports.
resource "aep_rate_card" "y2027" {
  name              = "rates-2027-01"
  effective_from    = "2027-01-01T00:00:00Z"
  currency          = "EUR"
  vcpu_hour         = 0.021
  memory_gib_hour   = 0.003
  external_ip_month = 3
  bucket_gib_month  = 0.02
  storage_gib_month = {
    replicated = 0.08
  }
  gpu_hour = {
    "nvidia.com/gpu" = 1.9
  }
  shared = {
    management = { monthly = 1200, allocation_key = "resourceShare" }
  }
}
