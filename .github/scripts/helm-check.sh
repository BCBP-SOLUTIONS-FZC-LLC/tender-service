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

# ── Job egress (LLD §17.11) ───────────────────────────────────────────────
# These two jobs start Stages, so they read the workflow, the profile and the
# automation principal; the default deny drops a peer their policy does not name.
echo "::group::job egress"
policies=$(helm template "${RELEASE_NAME}" "${CHART_DIR}" "${SHARED_SETS[@]}" \
  --namespace "${NAMESPACE}" -f "${BASE_VALUES}" -f "${CHART_DIR}/values-prod.yaml" \
  -s templates/networkpolicy.yaml)
for job in deadline approval-reconciler; do
  policy=$(awk -v name="  name: tender-job-${job}" \
    '/^---/ { on = 0 } $0 == name { on = 1 } on' <<<"${policies}")
  for peer in workflow-definition-service iam-token-service domain-profile; do
    if ! grep -q "app.kubernetes.io/name: ${peer}$" <<<"${policy}"; then
      echo "::error file=${BASE_VALUES},title=job egress::the ${job} job cannot reach ${peer}"
      FAILED=1
    fi
  done
done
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
