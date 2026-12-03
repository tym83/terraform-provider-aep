#!/usr/bin/env bash
# Runs `terraform validate` on every example against a locally built provider
# (dev_overrides; no registry access needed).
set -euo pipefail

root="$(cd "$(dirname "$0")/.." && pwd)"
work="$(mktemp -d)"
trap 'rm -rf "$work"' EXIT

go build -o "$work/bin/terraform-provider-aep" "$root"
cat > "$work/terraformrc" <<RC
provider_installation {
  dev_overrides {
    "tym83/aep" = "$work/bin"
  }
  direct {}
}
RC
export TF_CLI_CONFIG_FILE="$work/terraformrc"

status=0
for dir in "$root"/examples/provider "$root"/examples/resources/* "$root"/examples/data-sources/* "$root"/examples/workflows/*; do
  [ -d "$dir" ] || continue
  case_dir="$work/case/$(basename "$(dirname "$dir")")-$(basename "$dir")"
  mkdir -p "$case_dir"
  cp "$dir"/*.tf "$case_dir"/
  if ! grep -q required_providers "$case_dir"/*.tf; then
    cat > "$case_dir/versions.tf" <<TF
terraform {
  required_providers {
    aep = { source = "tym83/aep" }
  }
}
TF
  fi
  # Examples may reference resources from sibling examples (aep_project,
  # aep_component, ...); validate them together with their dependencies.
  added=1
  while [ "$added" = 1 ]; do
    added=0
    for dep in $(grep -ohE 'aep_(project|component|resource)\.[a-z_]+' "$case_dir"/*.tf | cut -d. -f1 | sort -u); do
      if ! grep -q "resource \"$dep\"" "$case_dir"/*.tf; then
        cp "$root/examples/resources/$dep/resource.tf" "$case_dir/dep_$dep.tf"
        added=1
      fi
    done
  done
  if out=$(cd "$case_dir" && terraform validate -no-color 2>&1); then
    echo "ok   ${dir#"$root"/}"
  else
    echo "FAIL ${dir#"$root"/}"
    echo "$out"
    status=1
  fi
done
exit $status
