#!/usr/bin/env bash
# Runs the provider acceptance tests inside a pod (image golang:<version>).
# Inputs (environment):
#   PROVIDER_REF   git ref of github.com/tym83/terraform-provider-aep
#   RUN_PATTERN    go test -run pattern (default ^TestAcc)
#   JOB_NAME       used for the log file name
#   TF_VERSION     Terraform CLI version to download and verify
#   AEP_*          provider and fixture settings, see acceptance/README.md
# Without AEP_KUBE_CONFIG_PATH the pod's ServiceAccount is the management
# identity (projected token file, so rotation works).
set -euo pipefail
mkdir -p /work /cache/logs
LOG="/cache/logs/${JOB_NAME:-tfacc}.log"
if [[ "${TFACC_LOGGING:-}" != 1 ]]; then
  set +e
  TFACC_LOGGING=1 bash "$0" 2>&1 | tee "$LOG"
  statuses=("${PIPESTATUS[@]}")
  rc=${statuses[0]}
  if [[ "$rc" == 0 && "${statuses[1]}" != 0 ]]; then rc=${statuses[1]}; fi
  if [[ "$rc" == 0 ]] && ! grep -qE '^[[:space:]]*--- (PASS|FAIL|SKIP):' "$LOG"; then
    echo 'No matching tests executed' | tee -a "$LOG"
    rc=3
  fi
  awk '
    /^[[:space:]]*--- PASS:/ {pass++}
    /^[[:space:]]*--- FAIL:/ {fail++; failures=failures $0 "\n"}
    /^[[:space:]]*--- SKIP:/ {skip++}
    END {printf "pass=%d fail=%d skip=%d\n", pass, fail, skip; printf "%s", failures}
  ' "$LOG" | tee -a "$LOG"
  printf 'runner_exit=%s\n' "$rc" | tee -a "$LOG"
  exit "$rc"
fi

export DEBIAN_FRONTEND=noninteractive
apt-get update -qq
apt-get install -y -qq --no-install-recommends unzip ca-certificates python3 >/dev/null

# Terraform CLI, verified against the published SHA256SUMS.
arch="$(dpkg --print-architecture)"
tf="terraform_${TF_VERSION}_linux_${arch}.zip"
base="https://releases.hashicorp.com/terraform/${TF_VERSION}"
curl -fsSL --retry 3 -o "/work/$tf" "$base/$tf"
curl -fsSL --retry 3 -o /work/SHA256SUMS "$base/terraform_${TF_VERSION}_SHA256SUMS"
(cd /work && grep " $tf\$" SHA256SUMS | sha256sum --check --status)
unzip -oq "/work/$tf" -d /usr/local/bin terraform
terraform version | head -1

if [[ -z "${AEP_KUBE_CONFIG_PATH:-}" ]]; then
  sa=/var/run/secrets/kubernetes.io/serviceaccount
  ca="$(base64 -w0 < "$sa/ca.crt")"
  cat > /work/management.kubeconfig <<KC
{"apiVersion":"v1","kind":"Config",
 "clusters":[{"name":"management","cluster":{"server":"https://kubernetes.default.svc","certificate-authority-data":"$ca"}}],
 "users":[{"name":"runner","user":{"tokenFile":"$sa/token"}}],
 "contexts":[{"name":"management","context":{"cluster":"management","user":"runner"}}],
 "current-context":"management"}
KC
  export AEP_KUBE_CONFIG_PATH=/work/management.kubeconfig
fi

cd /work
git init -q provider
cd provider
git remote add origin https://github.com/tym83/terraform-provider-aep
git -c http.version=HTTP/1.1 fetch -q --depth=1 origin "$PROVIDER_REF"
git checkout -q --detach FETCH_HEAD
printf 'commit=%s\n' "$(git rev-parse HEAD)"

export TF_ACC=1 TF_ACC_TERRAFORM_PATH=/usr/local/bin/terraform TF_IN_AUTOMATION=1
export GOMODCACHE=/cache/mod GOCACHE=/cache/build GOTOOLCHAIN=auto GOMAXPROCS=2 GOFLAGS=-p=2
go test -v -count=1 -timeout=150m -run "${RUN_PATTERN:-^TestAcc}" ./internal/provider
