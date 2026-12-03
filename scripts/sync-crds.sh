#!/usr/bin/env bash
# Refreshes the vendored CRD schemas the provider is generated from.
#   scripts/sync-crds.sh <path-to-aep-checkout> [openchoreo-tag]
# AEP CRDs come from the checkout's config/crd; OpenChoreo CRDs from the
# pinned tag that AEP installs (internal/operator/controlplane_values.go).
set -euo pipefail
aep="${1:?path to a tym83/aep checkout}"
tag="${2:-v1.4.0-m.3}"
root="$(cd "$(dirname "$0")/.." && pwd)"
dst="$root/internal/crdschema/crds"
for k in organizations controlplanes ratecards externalclusters changerequests; do
  cp "$aep/config/crd/aep.aenix.io_$k.yaml" "$dst/aep/"
done
for k in projects components resources releasebindings resourcereleasebindings environments; do
  curl -fsSL "https://raw.githubusercontent.com/openchoreo/openchoreo/$tag/config/crd/bases/openchoreo.dev_$k.yaml" -o "$dst/openchoreo/openchoreo.dev_$k.yaml"
done
printf 'AEP: %s\nOpenChoreo: %s\n' "$(git -C "$aep" rev-parse --short HEAD)" "$tag" > "$dst/VERSIONS"
echo "Synced. Run: go test ./... && go generate ./..."
