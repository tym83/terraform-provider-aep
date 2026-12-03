# Acceptance tests

The acceptance tests in `internal/provider/acceptance_test.go` run the real Terraform CLI against a real AEP installation. They create objects, so they run only against a test stand, never against production, and never by default: Go skips them unless `TF_ACC=1` is set, and each test also skips itself until the environment variables it needs are present. Every fixture is named `tfacc-<random>` and is destroyed at the end of the test.

Russian version: [README.ru.md](README.ru.md).

## Tests and their settings

| Test | Enabled by | What it proves |
|---|---|---|
| `TestAccRateCard` | `AEP_ACC_RATE_CARD=1`, management connection | create, import, refresh without diff, replacement of an immutable rate version, refusal by deletion protection, destroy. The fixture is effective from 2099, so it never prices real usage. |
| `TestAccOpenChoreoDeclarations` | `AEP_ACC_ORGANIZATION`, OpenChoreo connection | project, component and non-production binding in an existing test organization; equivalent JSON parameters plan no change; import; a binding to the protected environment is refused. |
| `TestAccFluxOwnedOrganizationRefused` | `AEP_ACC_FLUX_ORGANIZATION`, management connection | importing an Organization managed by the platform repository fails with the GitOps refusal. |
| `TestAccDataSources` | `AEP_ACC_ORGANIZATION`, management connection; read API and token optional | `aep_organization` and `aep_environments`; with the read API also `aep_me`, `aep_services`, `aep_compliance`. |
| `TestAccChangeRequestReceipt` | `AEP_ACC_CHANGE_REQUESTS=1`, `AEP_ACC_CHANGE_PROJECT`, `AEP_ACC_CHANGE_COMPONENT`, Change API and a human token | a promote request to production is reported as pending, and two identical declarations resolve to one change. The change request stays in AEP as an audit record and asks approvers to reject it. |
| `TestAccOrganizationLifecycle` | `AEP_ACC_ORGANIZATION_LIFECYCLE=1`, management connection | a whole small Organization: create, in-place update, immutable profile refused by deletion protection, import, destroy. It provisions tenants and a cluster, so enable it only when the stand has room. |

Further settings with defaults: `AEP_ACC_NONPROD_ENV` (`dev`), `AEP_ACC_PROD_ENV` (`prod`), `AEP_ACC_COMPONENT_TYPE` (`deployment/aep-worker`), `AEP_ACC_CONTROL_PLANE` (`aepcp`), `AEP_ACC_K8S_VERSION` (`v1.35`), `AEP_ACC_INSTANCE_TYPE` (`u1.medium`).

Connections use the provider's own variables: `AEP_KUBE_CONFIG_PATH` and `AEP_KUBE_CONTEXT` for the management cluster, `AEP_OPENCHOREO_KUBE_CONFIG_PATH` for the OpenChoreo control plane, `AEP_CHANGE_API_URL`, `AEP_READ_API_URL`, and one of `AEP_OIDC_TOKEN`, `AEP_OIDC_TOKEN_FILE` or `AEP_OIDC_TOKEN_COMMAND` for the human token.

## Running inside the cluster

`acceptance/incluster/launch.sh` starts the tests as a Job on the stand, so nothing heavy runs on a laptop and no container image has to be built. The Job uses the public `golang:<version>` image, clones this repository at the requested ref, downloads the Terraform CLI and checks it against the published SHA256 sums, and runs `go test -run '^TestAcc'`. The launcher returns as soon as the Job is created; `status` and `logs` work from any later shell.

```sh
cat > /tmp/tfacc.env <<'ENV'
AEP_ACC_RATE_CARD=1
AEP_ACC_ORGANIZATION=acme
AEP_ACC_FLUX_ORGANIZATION=globex
AEP_OPENCHOREO_KUBE_CONFIG_PATH=/inputs/aepcp.kubeconfig
AEP_READ_API_URL=https://read.example.org
AEP_CHANGE_API_URL=https://change.example.org
AEP_OIDC_TOKEN_COMMAND=/inputs/oidc-token.sh alice
ENV

AEP_TFACC_ENV_FILE=/tmp/tfacc.env \
AEP_TFACC_INPUT_FILES=/path/to/aepcp.kubeconfig:/path/to/oidc-token.sh \
  acceptance/incluster/launch.sh codex/initial-provider

acceptance/incluster/launch.sh status
acceptance/incluster/launch.sh logs
```

The launcher talks to the management cluster with `AEP_TFACC_KUBECONFIG` (default `~/workshop.txt`) and `AEP_TFACC_CONTEXT` (default `admin@workshop`). It changes only the namespace `aep-tfacc` and the ClusterRole and ClusterRoleBinding `aep-tfacc-runner`; the role grants access to `aep.aenix.io` objects and nothing else, and the pod uses it as its management identity through the projected ServiceAccount token. The env file is stored in a ConfigMap and must not contain secrets. Files listed in `AEP_TFACC_INPUT_FILES` go into the Secret `aep-tfacc-inputs` and are mounted under `/inputs`; kubeconfigs with exec or auth-provider plugins are rejected because those plugins cannot run in the pod. The script never prints input contents. The namespace carries `cozystack.io/system: "true"`, which the tenant ingress policies of the stand require for access to the control plane API.

The log ends with the same summary lines as the AEP end-to-end runner (`pass=N fail=N skip=N` and `runner_exit=N`); a run in which no test executed is a failure.

## Using the AEP end-to-end runner

`cozystack-enterprise/stand/e2e-incluster.sh` runs the end-to-end suite of `tym83/aep` and clones only that repository, so it cannot run these tests unchanged. Its Job already has everything the provider tests need, and `acceptance/incluster/runner.sh` accepts the same layout. To run them from that Job, the runner would add one step after its preflight, with these settings:

| Provider setting | Value in the e2e Job |
|---|---|
| `AEP_KUBE_CONFIG_PATH` | `/work/management.kubeconfig` (written by its preflight from the projected ServiceAccount token) |
| `AEP_OPENCHOREO_KUBE_CONFIG_PATH` | `/inputs/state/tenant-aepdev-cp-aepcp.kubeconfig` (server rewritten to `https://kubernetes-aepcp.tenant-aepdev-cp.svc:6443`) |
| `AEP_OIDC_TOKEN_COMMAND` | `/inputs/state/oidc-token.sh <developer of the test organization>` |
| `AEP_CHANGE_API_URL`, `AEP_READ_API_URL` | the change and read endpoints of `state/e2e-config.yaml` |
| `AEP_ACC_*` | as in the table above |

The step itself is `PROVIDER_REF=<ref> RUN_PATTERN='^TestAcc' TF_VERSION=1.17.3 TFACC_LOGGING=1 bash runner.sh` from this directory. Because `AEP_KUBE_CONFIG_PATH` is set, `runner.sh` uses the given kubeconfig instead of writing its own, and since `TFACC_LOGGING=1` skips its log wrapper, the e2e runner's own log and summary apply. Until that step exists, `launch.sh` is the supported way.
