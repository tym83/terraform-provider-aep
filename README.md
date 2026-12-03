# terraform-provider-aep

Terraform provider for [Aenix Enterprise Platform](https://github.com/tym83/aep) (AEP). It lets platform teams keep their AEP organizations, control planes, rate cards and external clusters in Terraform, and lets application teams declare OpenChoreo projects, components, managed resources and non-production releases next to the rest of their infrastructure code. Production changes stay governed: Terraform submits them as change requests under the caller's own identity, and people approve them in AEP.

Documentation for every resource and data source is in [docs/](docs/) and on the Terraform Registry once published. Russian version: [README.ru.md](README.ru.md).

## What it manages

| Resource | Object | Where |
|---|---|---|
| `aep_organization` | `Organization` (`aep.aenix.io/v1alpha1`) | management cluster |
| `aep_control_plane` | `ControlPlane` | management cluster |
| `aep_rate_card` | `RateCard` | management cluster |
| `aep_external_cluster` | `ExternalCluster` | management cluster, `tenant-<organization>` |
| `aep_project` | `Project` (`openchoreo.dev/v1alpha1`) | OpenChoreo control plane, namespace = organization |
| `aep_component` | `Component` | OpenChoreo control plane |
| `aep_resource` | `Resource` | OpenChoreo control plane |
| `aep_release_binding` | `ReleaseBinding`, non-production environments only | OpenChoreo control plane |
| `aep_resource_release_binding` | `ResourceReleaseBinding`, non-production environments only | OpenChoreo control plane |
| `aep_change_request` | governed change, submitted to the Change API | AEP Change API |

Data sources: `aep_organization`, `aep_environments`, `aep_services`, `aep_compliance`, `aep_change_request`, `aep_me`.

Every resource can be imported. Cluster-scoped objects use their name (`acme`), namespaced objects use `<namespace>/<name>` (`acme/payments`, `tenant-acme/edge-1`), and change requests use `<organization>/<name>`.

## How it behaves

Kubernetes objects are written with server-side apply under the field manager `terraform-provider-aep`. Terraform owns only the fields that the configuration sets, so server defaults and fields of other writers never show up as drift, and removing a field from the configuration removes it from the object. Free-form OpenChoreo parameters are kept as JSON strings (use `jsonencode`) and compared by meaning, so formatting or keys added by the server do not cause a permanent diff.

The schemas are generated from the CRDs the provider is built against (AEP `00a9da1`, OpenChoreo `v1.4.0-m.3`; see `internal/crdschema/crds/VERSIONS`). Enumerations, lengths and patterns are checked at plan time. A field that the CRD declares immutable forces replacement, and for the platform resources this is stopped at plan time by deletion protection, together with an explanation of what to do instead.

Objects reconciled by Flux from the platform or organization repository, and objects the AEP operator owns, are refused. Terraform and GitOps must not reconcile the same object, because each would undo the other's changes. To move an object from GitOps to Terraform, delete its file from the repository (Flux does not prune Organizations and ControlPlanes), then import it.

`aep_organization`, `aep_control_plane` and `aep_rate_card` have `deletion_protection = true` by default. Deleting an Organization decommissions its tenants and clusters, and deleting a ControlPlane removes the control plane of every organization on it, so both actions require an explicit `deletion_protection = false` in a separate apply. The examples also use `lifecycle { prevent_destroy = true }`.

## Production changes

The binding resources accept only environments that are not protected. An environment is protected when its tier is `prod` or its change model is `required`; the plan then fails and shows the `aep_change_request` to use instead. This mirrors the AEP rule that production goes through approved changes and never through direct writes.

`aep_change_request` sends `POST /v1/changes` with the caller's OIDC token and an `Idempotency-Key` derived from the request. The Change API refuses service accounts, and the provider refuses recognisable service account tokens before sending anything, so a CI robot cannot request production changes on its own. Use a human login (for example kubelogin as `oidc.token_command`), or let automation write ProductionRelease documents into the organization repository, where the merge request author and approvals become the change.

The resource is a receipt. `wait_for` chooses whether apply returns after submission, after the decision, or after execution; a change that still waits for approval is reported as a warning with `pending_approval = true`, never as success. Because the key is derived from the request, repeating an apply after a timeout returns the same change instead of creating a second one. Destroying the resource only forgets the receipt: AEP keeps every change request, and there is no cancel.

## Configuration

```hcl
provider "aep" {
  kubernetes = {
    config_path    = "~/.kube/aep-management"
    config_context = "admin@management"
  }
  openchoreo = {
    config_path = "~/.kube/aep-control-plane"
  }
  change_api_url = "https://change.aep.example.org"
  read_api_url   = "https://read.aep.example.org"
  oidc = {
    token_command = ["kubectl", "oidc-login", "get-token", "--oidc-issuer-url=https://id.example.org/realms/aep", "--oidc-client-id=openchoreo-cli"]
  }
}
```

Each resource needs only its own connection. The same settings can come from the environment: `AEP_KUBE_CONFIG_PATH`, `AEP_KUBE_CONTEXT`, `AEP_OPENCHOREO_KUBE_CONFIG_PATH`, `AEP_CHANGE_API_URL`, `AEP_READ_API_URL`, `AEP_OIDC_TOKEN`, `AEP_OIDC_TOKEN_FILE`, `AEP_OIDC_TOKEN_COMMAND` and `AEP_CA_CERT_FILE`. Tokens are marked sensitive and are never written to state.

## Development

```sh
make test               # unit tests, no cluster needed
make validate-examples  # terraform validate on every example (needs terraform)
make docs               # regenerate docs/ with tfplugindocs
scripts/sync-crds.sh ../aep   # refresh vendored CRDs, then make test docs
```

Unit tests drive the provider over the plugin protocol against an in-memory API server and a fake Change API: create, refresh without diff, import, immutable fields, deletion protection, refusal of Flux-owned objects and protected environments, and change request receipts.

Acceptance tests create objects and therefore run only against a test stand. They are described in [acceptance/README.md](acceptance/README.md), including a runner that executes them as a Job inside the cluster.

## Releases

Pushing a tag `v*` runs GoReleaser, which builds the binaries, writes `SHA256SUMS` with the registry manifest and signs the checksums with GPG. The repository needs two Actions secrets: `GPG_PRIVATE_KEY` (the ASCII-armored private key, `gpg --armor --export-secret-keys <id>`) and `PASSPHRASE`. The public half of the key is added to the namespace on registry.terraform.io before the first release is published.

## License

Apache License 2.0, see [LICENSE](LICENSE). The vendored OpenChoreo CRDs in `internal/crdschema/crds/openchoreo` are part of [OpenChoreo](https://github.com/openchoreo/openchoreo), also licensed under Apache 2.0.
