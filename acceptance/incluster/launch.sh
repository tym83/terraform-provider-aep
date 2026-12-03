#!/usr/bin/env bash
# Launches the provider acceptance tests as a Job on the stand and returns.
#
#   acceptance/incluster/launch.sh <ref> [run-pattern]   start a run
#   acceptance/incluster/launch.sh status [job]           phase and summary
#   acceptance/incluster/launch.sh logs [job]             follow the log
#
# Environment:
#   AEP_TFACC_KUBECONFIG   kubeconfig of the management cluster (default ~/workshop.txt)
#   AEP_TFACC_CONTEXT      its context (default admin@workshop)
#   AEP_TFACC_ENV_FILE     KEY=VALUE settings for the tests (no secrets), see README
#   AEP_TFACC_INPUT_FILES  colon-separated files copied into Secret aep-tfacc-inputs
#                          and mounted at /inputs/<basename> (kubeconfigs, token helpers)
#   AEP_TFACC_IMAGE        runner image (default golang:<go version of the ref>)
#   AEP_TFACC_TF_VERSION   Terraform CLI version (default 1.17.3)
#
# The script changes only namespace aep-tfacc and ClusterRole/ClusterRoleBinding
# aep-tfacc-runner (aep.aenix.io objects only). It never prints input contents.
set -euo pipefail

NS=aep-tfacc
LABEL=app.kubernetes.io/name=aep-tfacc
KCFG="${AEP_TFACC_KUBECONFIG:-$HOME/workshop.txt}"
CTX="${AEP_TFACC_CONTEXT:-admin@workshop}"
HERE="$(cd -- "$(dirname -- "$0")" && pwd)"
k() { kubectl --kubeconfig "$KCFG" --context "$CTX" --request-timeout=30s "$@"; }
die() { echo "launch: $*" >&2; exit 1; }

latest_job() {
  k -n "$NS" get jobs -l "$LABEL" --sort-by=.metadata.creationTimestamp -o jsonpath='{.items[-1:].metadata.name}'
}

case "${1:-}" in
  ""|-h|--help)
    sed -n '2,20p' "$0"; exit 2 ;;
  status)
    job="${2:-$(latest_job)}"; [[ -n "$job" ]] || die "no runs"
    k -n "$NS" get job "$job" -o jsonpath='{.metadata.name}{": "}{range .status.conditions[?(@.status=="True")]}{.type}{" "}{end}{"\n"}'
    k -n "$NS" logs "job/$job" -c runner 2>/dev/null | grep -E '^pass=[0-9]+ fail=[0-9]+ skip=[0-9]+$|^runner_exit=|^\s*--- FAIL:' || echo "no summary yet"
    exit 0 ;;
  logs)
    job="${2:-$(latest_job)}"; [[ -n "$job" ]] || die "no runs"
    exec kubectl --kubeconfig "$KCFG" --context "$CTX" -n "$NS" logs -f "job/$job" -c runner ;;
esac

ref="$1"; pattern="${2:-^TestAcc}"
tfv="${AEP_TFACC_TF_VERSION:-1.17.3}"
[[ "$ref" =~ ^[A-Za-z0-9._/-]+$ ]] || die "invalid ref"

# Validate inputs before touching the cluster.
inputs=()
if [[ -n "${AEP_TFACC_INPUT_FILES:-}" ]]; then
  IFS=: read -r -a files <<<"$AEP_TFACC_INPUT_FILES"
  for f in "${files[@]}"; do
    [[ -f "$f" ]] || die "input file not found: $f"
    if [[ "$f" == *kubeconfig* ]] && grep -qE '^\s*(exec|auth-provider):|"(exec|auth-provider)"' "$f"; then
      die "kubeconfig with an exec or auth-provider plugin cannot run in a pod: $(basename "$f")"
    fi
    inputs+=("--from-file=$(basename "$f")=$f")
  done
fi
envfile="${AEP_TFACC_ENV_FILE:-}"
[[ -z "$envfile" || -f "$envfile" ]] || die "env file not found"

gomod="$(curl -fsS --max-time 30 "https://raw.githubusercontent.com/tym83/terraform-provider-aep/${ref}/go.mod")" || die "cannot fetch go.mod at $ref"
gover="$(sed -nE 's/^go ([0-9]+\.[0-9]+(\.[0-9]+)?)$/\1/p' <<<"$gomod")"
[[ -n "$gover" ]] || die "no go version in go.mod"
image="${AEP_TFACC_IMAGE:-golang:$gover}"

active="$(k -n "$NS" get jobs -l "$LABEL" -o jsonpath='{range .items[?(@.status.active)]}{.metadata.name}{"\n"}{end}' 2>/dev/null || true)"
[[ -z "$active" ]] || die "a run is still active: $active"

suffix="$(printf '%s\0%s' "$ref" "$pattern" | shasum -a 256 | cut -c1-8)"
slug="$(tr 'A-Z' 'a-z' <<<"$ref" | sed -E 's/[^a-z0-9-]+/-/g; s/^-+|-+$//g' | cut -c1-40)"
job="aep-tfacc-${slug:-run}-$suffix"

k apply --server-side --field-manager=aep-tfacc-launch -f - >/dev/null <<YAML
apiVersion: v1
kind: Namespace
metadata:
  name: $NS
  labels: {app.kubernetes.io/name: aep-tfacc, cozystack.io/system: "true"}
---
apiVersion: v1
kind: ServiceAccount
metadata: {name: aep-tfacc-runner, namespace: $NS}
---
apiVersion: rbac.authorization.k8s.io/v1
kind: ClusterRole
metadata: {name: aep-tfacc-runner}
rules:
- apiGroups: [aep.aenix.io]
  resources: ["*"]
  verbs: [get, list, watch, create, update, patch, delete]
---
apiVersion: rbac.authorization.k8s.io/v1
kind: ClusterRoleBinding
metadata: {name: aep-tfacc-runner}
roleRef: {apiGroup: rbac.authorization.k8s.io, kind: ClusterRole, name: aep-tfacc-runner}
subjects: [{kind: ServiceAccount, name: aep-tfacc-runner, namespace: $NS}]
YAML
k -n "$NS" create secret generic aep-tfacc-inputs "${inputs[@]}" --dry-run=client -o yaml | k apply --server-side --force-conflicts --field-manager=aep-tfacc-launch -f - >/dev/null
if [[ -n "$envfile" ]]; then
  k -n "$NS" create configmap aep-tfacc-env --from-env-file="$envfile" --dry-run=client -o yaml | k apply --server-side --force-conflicts --field-manager=aep-tfacc-launch -f - >/dev/null
else
  k -n "$NS" create configmap aep-tfacc-env --dry-run=client -o yaml | k apply --server-side --force-conflicts --field-manager=aep-tfacc-launch -f - >/dev/null
fi
k -n "$NS" create configmap aep-tfacc-runner --from-file=runner.sh="$HERE/runner.sh" --dry-run=client -o yaml | k apply --server-side --force-conflicts --field-manager=aep-tfacc-launch -f - >/dev/null
k -n "$NS" delete job "$job" --ignore-not-found --wait=true --timeout=60s >/dev/null

k create -f - >/dev/null <<YAML
apiVersion: batch/v1
kind: Job
metadata:
  name: $job
  namespace: $NS
  labels: {app.kubernetes.io/name: aep-tfacc}
spec:
  backoffLimit: 0
  ttlSecondsAfterFinished: 604800
  activeDeadlineSeconds: 10800
  template:
    metadata:
      labels: {app.kubernetes.io/name: aep-tfacc}
    spec:
      serviceAccountName: aep-tfacc-runner
      restartPolicy: Never
      containers:
      - name: runner
        image: $image
        command: [bash, /runner/runner.sh]
        env:
        - {name: PROVIDER_REF, value: "$ref"}
        - {name: RUN_PATTERN, value: "$pattern"}
        - {name: JOB_NAME, value: "$job"}
        - {name: TF_VERSION, value: "$tfv"}
        envFrom:
        - configMapRef: {name: aep-tfacc-env}
        resources:
          requests: {cpu: "1", memory: 2Gi}
          limits: {memory: 4Gi}
        volumeMounts:
        - {name: inputs, mountPath: /inputs, readOnly: true}
        - {name: runner, mountPath: /runner, readOnly: true}
        - {name: cache, mountPath: /cache}
        - {name: work, mountPath: /work}
      volumes:
      - name: inputs
        secret: {secretName: aep-tfacc-inputs, defaultMode: 0500}
      - name: runner
        configMap: {name: aep-tfacc-runner}
      - name: cache
        emptyDir: {}
      - name: work
        emptyDir: {}
YAML
echo "Job created: $job"
echo "Follow: $0 logs $job"
echo "Status: $0 status $job"
