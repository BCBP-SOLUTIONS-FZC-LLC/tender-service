{{/*
Chart label and the labels every resource carries.
*/}}
{{- define "tender.chart" -}}
{{- printf "%s-%s" .Chart.Name .Chart.Version | replace "+" "_" | trunc 63 | trimSuffix "-" }}
{{- end }}

{{- define "tender.commonLabels" -}}
helm.sh/chart: {{ include "tender.chart" . }}
app.kubernetes.io/instance: {{ .Release.Name }}
app.kubernetes.io/part-of: tender-service
app.kubernetes.io/managed-by: {{ .Release.Service }}
{{- if .Chart.AppVersion }}
app.kubernetes.io/version: {{ .Chart.AppVersion | quote }}
{{- end }}
{{- end }}

{{/*
Selector labels per workload (LLD §17.6). The API and the CronJobs share
app.kubernetes.io/name tender-service, so peers that admit the Tender Service
admit both; app.kubernetes.io/component tells them apart.
*/}}
{{- define "tender.apiSelector" -}}
app.kubernetes.io/name: tender-service
app.kubernetes.io/component: api
{{- end }}

{{- define "tender.workerSelector" -}}
app.kubernetes.io/name: tender-worker
app.kubernetes.io/component: worker
{{- end }}

{{/*
Image reference, pinned by digest (LLD §17.1 rule 2, §17.9).
*/}}
{{- define "tender.image" -}}
{{- $digest := required "image.digest is required: the chart deploys the signed image by digest" .Values.image.digest -}}
{{- printf "%s@%s" .Values.image.repository $digest -}}
{{- end }}

{{/*
terminationGracePeriodSeconds = SHUTDOWN_GRACE + 5 s (LLD §17.2 rule 8).
SHUTDOWN_GRACE is written in seconds, e.g. "25s".
*/}}
{{- define "tender.terminationGrace" -}}
{{- $grace := .Values.env.SHUTDOWN_GRACE | default "25s" | toString -}}
{{- if not (regexMatch "^[0-9]+s$" $grace) -}}
{{- fail "env.SHUTDOWN_GRACE must be written in whole seconds, e.g. 25s" -}}
{{- end -}}
{{- add (trimSuffix "s" $grace | atoi) 5 -}}
{{- end }}

{{/*
Kebab form of a job name: deadline_daily -> deadline-daily (LLD §17.6 rule 5).
*/}}
{{- define "tender.jobKebab" -}}
{{- . | replace "_" "-" -}}
{{- end }}

{{/*
Per-job facts that are design, not configuration (LLD §15.2, §17.3, §17.6):
the item role's credential, the ServiceAccount and the resource class.
Returned as YAML; read with fromYaml.
*/}}
{{- define "tender.jobFacts" -}}
{{- $name := . -}}
{{- $purge := list "erasure" "document_purge" "retention_purge" "departure" "pruning" -}}
{{- $departureSA := list "departure" "destruction_reconciler" -}}
{{- $medium := list "archive_expansion" "subject_access" "departure" "retention_purge" -}}
{{- $credentials := list "loopDatabase" -}}
{{- if has $name $purge -}}
{{- $credentials = list "purgeDatabase" -}}
{{- end -}}
{{- if eq $name "pruning" -}}
{{- /* pruning deletes processed_events through the inbox connection (tender_loop) */ -}}
{{- $credentials = list "purgeDatabase" "loopDatabase" -}}
{{- end -}}
{{- if eq $name "destruction_reconciler" -}}
{{- $credentials = list "systemDatabase" -}}
{{- end -}}
{{- $sa := "api" -}}
{{- if has $name $departureSA -}}
{{- $sa = "departure" -}}
{{- else if eq $name "restore_reconciliation" -}}
{{- /* the Audit Log admits only the worker to its tenant entry read (§16.8) */ -}}
{{- $sa = "worker" -}}
{{- end -}}
{{- $class := "cronjobOrdinary" -}}
{{- if has $name $medium -}}
{{- $class = "cronjobMedium" -}}
{{- end -}}
{{- if eq $name "packaging" -}}
{{- $class = "cronjobLarge" -}}
{{- end -}}
credentials: {{ toJson $credentials }}
serviceAccount: {{ $sa }}
resourceClass: {{ $class }}
{{- end }}

{{/*
Pod label app.kubernetes.io/name of a job: tender-departure for jobs under
the departure ServiceAccount, tender-worker for the restore job under the
worker's, tender-service otherwise.
*/}}
{{- define "tender.jobAppName" -}}
{{- $facts := include "tender.jobFacts" . | fromYaml -}}
{{- if eq $facts.serviceAccount "departure" -}}tender-departure{{- else if eq $facts.serviceAccount "worker" -}}tender-worker{{- else -}}tender-service{{- end -}}
{{- end }}

{{/*
Environment variables of LLD §17.7 shared by every workload: env.* (empty
values are left unset, so the binary's default or its required-variable check
applies) and the mesh caller principals (§17.7 "Mesh callers"), which equal
the principals the AuthorizationPolicy admits.
*/}}
{{- define "tender.env" -}}
{{- range $key, $val := .Values.env }}
{{- if ne (toString $val) "" }}
- name: {{ $key }}
  value: {{ $val | toString | quote }}
{{- end }}
{{- end }}
{{- if not .Values.env.CONVERTER_BASE_URL }}
- name: CONVERTER_BASE_URL
  value: {{ printf "http://tender-converter:%v" .Values.converter.port | quote }}
{{- end }}
{{- if not .Values.env.RENDERER_BASE_URL }}
- name: RENDERER_BASE_URL
  value: {{ printf "http://tender-renderer:%v" .Values.renderer.port | quote }}
{{- end }}
{{- $callers := dict "CALLER_GATEWAY" .Values.mesh.callers.gateway "CALLER_DELEGATION" .Values.mesh.callers.delegation "CALLER_NOTIFICATION_ROUTER" .Values.mesh.callers.notificationRouter "CALLER_NOTIFICATION_DISPATCHER" .Values.mesh.callers.notificationDispatcher "CALLER_MAIL_INTAKE" .Values.mesh.callers.mailIntake "CALLER_OPERATOR" .Values.mesh.callers.operator "CALLER_COMPANY_RECORDS" .Values.mesh.callers.companyRecords "CALLER_TENDER_REPORTING" .Values.mesh.callers.tenderReporting }}
{{- range $key := keys $callers | sortAlpha }}
{{- $val := get $callers $key }}
{{- if $val }}
- name: {{ $key }}
  value: {{ $val | quote }}
{{- end }}
{{- end }}
{{- end }}

{{/*
Secret files (LLD §17.8). Each credential is one Kubernetes Secret, synced
from the platform secret store path secrets.<credential>.storePath, mounted
read-only under secrets.mountPath/<credential>/. A workload mounts only the
credentials it holds (§12.13 rule 3).

tender.secretEnv / tender.secretVolumeMounts / tender.secretVolumes take
(dict "root" $ "credentials" (list ...)).
*/}}
{{- define "tender.secretEnv" -}}
{{- $root := .root -}}
{{- range .credentials }}
{{- $s := index $root.Values.secrets . | default dict }}
{{- if not $s.envVar }}{{ fail (printf "secrets.%s.envVar is required" .) }}{{ end }}
- name: {{ $s.envVar }}
  value: {{ printf "%s/%s/%s" $root.Values.secrets.mountPath . ($s.key | default "value") | quote }}
{{- end }}
{{- end }}

{{- define "tender.secretVolumeMounts" -}}
{{- $root := .root -}}
{{- range .credentials }}
- name: secret-{{ . | kebabcase }}
  mountPath: {{ printf "%s/%s" $root.Values.secrets.mountPath . }}
  readOnly: true
{{- end }}
{{- end }}

{{- define "tender.secretVolumes" -}}
{{- $root := .root -}}
{{- range .credentials }}
{{- $s := index $root.Values.secrets . | default dict }}
- name: secret-{{ . | kebabcase }}
  secret:
    secretName: {{ required (printf "secrets.%s.secretName is required" .) $s.secretName }}
    defaultMode: 0440
    items:
      - key: {{ $s.key | default "value" }}
        path: {{ $s.key | default "value" }}
{{- end }}
{{- end }}

{{/*
Pod and container security contexts shared by every workload.
*/}}
{{- define "tender.podSecurityContext" -}}
runAsNonRoot: true
runAsUser: 65532
runAsGroup: 65532
fsGroup: 65532
seccompProfile:
  type: RuntimeDefault
{{- end }}

{{- define "tender.containerSecurityContext" -}}
allowPrivilegeEscalation: false
readOnlyRootFilesystem: true
capabilities:
  drop:
    - ALL
{{- end }}

{{/*
Zone topology spread (LLD §17.3 rule 1). Takes (dict "root" $ "selector" "<yaml>").
*/}}
{{- define "tender.topologySpread" -}}
{{- if .root.Values.topologySpread.zone }}
topologySpreadConstraints:
  - maxSkew: 1
    topologyKey: topology.kubernetes.io/zone
    whenUnsatisfiable: DoNotSchedule
    labelSelector:
      matchLabels:
        {{- .selector | nindent 8 }}
{{- end }}
{{- end }}

{{/*
Mesh principal "<namespace>/<service account>" -> SPIFFE-style principal.
*/}}
{{- define "tender.principal" -}}
{{- $parts := splitList "/" .principal -}}
{{- if ne (len $parts) 2 -}}
{{- fail (printf "mesh caller %q must be <namespace>/<service account>" .principal) -}}
{{- end -}}
{{- printf "%s/ns/%s/sa/%s" .trustDomain (index $parts 0) (index $parts 1) -}}
{{- end }}

{{/*
Whether a mesh peer serves a workload: its workloads list names the workload
("api", "worker", a job name), or "cronjobs" for every job.
Takes (dict "peer" $peer "workload" "api" "isJob" false).
*/}}
{{- define "tender.peerServes" -}}
{{- $w := .peer.workloads | default list -}}
{{- if or (has .workload $w) (and .isJob (has "cronjobs" $w)) -}}true{{- end -}}
{{- end }}
