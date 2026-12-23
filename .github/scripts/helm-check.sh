#!/usr/bin/env bash
# Helm check (LLD §17.5 rule 6): helm lint, then helm template and kubeconform
# validation of the rendered chart for every environment's values:
#   base | base+dev | base+staging | base+prod | base+prod+phase2
#
# Invoked by validate-quality.yml and by `make helm-check`; both use this
# script, so a local run is what CI runs.
#
# ── Schema coverage ──────────────────────────────────────────────────────
# kubeconform runs with -ignore-missing-schemas:
#   VALIDATED  Deployment, Service, ServiceAccount, CronJob, Job,
#              NetworkPolicy, HorizontalPodAutoscaler, PodDisruptionBudget
#   SKIPPED    ServiceMonitor, PrometheusRule (prometheus-operator),
#              AuthorizationPolicy, VirtualService, DestinationRule (Istio)
# No org-wide CRD schema catalog is adopted for this pipeline yet.
set -euo pipefail

CHART_DIR="deploy/helm/tender-service"
BASE_VALUES="${CHART_DIR}/values.yaml"
HELM_VERSION="v3.16.3"
KUBECONFORM_VERSION="v0.6.7"
K8S_VERSION="1.31.0"
RELEASE_NAME="tender-service"
NAMESPACE="tender-app"

# The chart requires a digest-pinned image; CI renders with a fixed one.
SHARED_SETS=(
  "--set" "image.digest=sha256:0000000000000000000000000000000000000000000000000000000000000000"
)

FAILED=0

# ── Tools ─────────────────────────────────────────────────────────────────
echo "::group::Tool setup"
if ! command -v helm >/dev/null 2>&1; then
  echo "helm not found — installing ${HELM_VERSION} via go install..."
  go install "helm.sh/helm/v3/cmd/helm@${HELM_VERSION}"
fi
echo "helm: $(helm version --short 2>/dev/null)"
if ! command -v kubeconform >/dev/null 2>&1; then
  echo "kubeconform not found — installing ${KUBECONFORM_VERSION} via go install..."
  go install "github.com/yannh/kubeconform/cmd/kubeconform@${KUBECONFORM_VERSION}"
fi
KC_VER=$(kubeconform -v 2>/dev/null || echo "installed (version flag unsupported)")
echo "kubeconform: ${KC_VER}"
echo "::endgroup::"

# ── helm lint per environment ─────────────────────────────────────────────
for env in dev staging prod; do
  echo "::group::helm lint [${env}]"
  if ! helm lint "${CHART_DIR}" "${SHARED_SETS[@]}" -f "${BASE_VALUES}" -f "${CHART_DIR}/values-${env}.yaml"; then
    echo "::error file=${CHART_DIR},title=helm lint [${env}]::helm lint failed for [${env}]"
    FAILED=1
  fi
  echo "::endgroup::"
done

# ── helm template + kubeconform ───────────────────────────────────────────
run_combo() {
  local label="$1"; shift
  echo "::group::helm template + kubeconform [${label}]"
  local rendered
  if ! rendered=$(helm template "${RELEASE_NAME}" "${CHART_DIR}" \
      "${SHARED_SETS[@]}" \
      --namespace "${NAMESPACE}" \
      -f "${BASE_VALUES}" \
      "$@" 2>&1); then
    echo "::error file=${CHART_DIR},title=helm template [${label}]::helm template failed for [${label}] — output below"
    printf '%s\n' "${rendered}"
    FAILED=1
    echo "::endgroup::"
    return
  fi
  if ! printf '%s\n' "${rendered}" \
      | kubeconform -strict -summary -ignore-missing-schemas \
          -kubernetes-version "${K8S_VERSION}" -output pretty; then
    echo "::error file=${CHART_DIR},title=kubeconform [${label}]::Manifest validation failed for [${label}] — see output above"
    FAILED=1
  fi
  echo "::endgroup::"
}

run_combo "base"         --set env.APP_ENV=dev
run_combo "base+dev"     -f "${CHART_DIR}/values-dev.yaml"
run_combo "base+staging" -f "${CHART_DIR}/values-staging.yaml"
run_combo "base+prod"    -f "${CHART_DIR}/values-prod.yaml"
# The phase-2 CronJobs, the phase-2 callers and the restore Job render only here.
run_combo "base+prod+phase2" -f "${CHART_DIR}/values-prod.yaml" \
  --set cronjobs.company_copy_resync.enabled=true \
  --set cronjobs.erasure.enabled=true \
  --set cronjobs.subject_access.enabled=true \
  --set cronjobs.departure.enabled=true \
  --set cronjobs.destruction_reconciler.enabled=true \
  --set cronjobs.packaging.enabled=true \
  --set cronjobs.restore_reconciliation.enabled=true \
  --set mesh.callers.companyRecords=tender-app/company-records \
  --set mesh.callers.tenderReporting=tender-app/tender-reporting \
  --set mesh.callers.mailIntake=mail-intake/mail-intake

# ── Job egress and identity (LLD §17.6, §17.11) ───────────────────────────
# The default deny drops a peer a job's policy does not name. The deadline and
# approval jobs start Stages, so they read the workflow, the profile and the
# automation principal; the deadline job also reads a restricted Tender's grants.
echo "::group::job egress and identity"
rendered=$(helm template "${RELEASE_NAME}" "${CHART_DIR}" "${SHARED_SETS[@]}" \
  --namespace "${NAMESPACE}" -f "${BASE_VALUES}" -f "${CHART_DIR}/values-prod.yaml" \
  --set cronjobs.restore_reconciliation.enabled=true)
# document prints the rendered document of one kind and name.
document() {
  awk -v kind="kind: $1" -v name="  name: $2" '
    function flush() { if (k && n) printf "%s", doc; doc = ""; k = 0; n = 0 }
    /^---/ { flush(); next }
    { doc = doc $0 "\n" } $0 == kind { k = 1 } $0 == name { n = 1 }
    END { flush() }' <<<"${rendered}"
}
require_egress() {
  local job="$1" policy peer; shift
  policy=$(document NetworkPolicy "tender-job-${job}")
  for peer in "$@"; do
    if ! grep -q "app.kubernetes.io/name: ${peer}$" <<<"${policy}"; then
      echo "::error file=${BASE_VALUES},title=job egress::the ${job} job cannot reach ${peer}"
      FAILED=1
    fi
  done
}
require_egress deadline workflow-definition-service iam-token-service domain-profile iam-tender-acl
require_egress approval-reconciler workflow-definition-service iam-token-service domain-profile iam-tender-acl
# The decision step job seals connector Submission records: the automation principal, the key service and the workflow.
require_egress decision-step iam-token-service openbao workflow-execution-service
require_egress restore-reconciliation iam-audit-log
# The Audit Log admits only the worker's ServiceAccount and pod label to its tenant entry read (LLD §16.8).
restore=$(document Job tender-service-restore-reconciliation)
for line in "serviceAccountName: tender-worker" "app.kubernetes.io/name: tender-worker"; do
  if ! grep -q "${line}$" <<<"${restore}"; then
    echo "::error file=${CHART_DIR},title=job identity::the restore-reconciliation pod lacks ${line}"
    FAILED=1
  fi
done
# The migration Job is a pre-install hook, so Helm runs it before it creates any object of the release: its
# ServiceAccount must be a hook of the same events with a lower weight.
migrate=$(document Job tender-service-migrate)
account=$(sed -n 's/^ *serviceAccountName: //p' <<<"${migrate}")
identity=$(document ServiceAccount "${account}")
hook_weight() { sed -n 's/^ *"helm.sh\/hook-weight": "\(-\{0,1\}[0-9]*\)"$/\1/p' <<<"$1"; }
job_weight=$(hook_weight "${migrate}")
identity_weight=$(hook_weight "${identity}")
if ! grep -q '"helm.sh/hook": pre-install,pre-upgrade$' <<<"${identity}" || [ "${identity_weight:-0}" -ge "${job_weight:-0}" ]; then
  echo "::error file=${CHART_DIR},title=job identity::the migration Job runs before its ServiceAccount ${account} exists"
  FAILED=1
fi
echo "::endgroup::"

if [ "${FAILED}" -ne 0 ]; then
  echo ""
  echo "::error::Helm check failed — see grouped output above for details."
  exit 1
fi

echo ""
echo "  ✔  helm check passed: lint dev, staging, prod | base | base+dev | base+staging | base+prod | base+prod+phase2"
echo "  ⚠  CRD schema coverage: ServiceMonitor, PrometheusRule, AuthorizationPolicy,"
echo "     VirtualService, DestinationRule were SKIPPED (-ignore-missing-schemas)."
