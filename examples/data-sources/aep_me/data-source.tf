data "aep_me" "current" {}

output "whoami" {
  value = data.aep_me.current.username
}
