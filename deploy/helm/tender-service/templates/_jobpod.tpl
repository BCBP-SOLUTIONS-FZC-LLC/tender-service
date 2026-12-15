{{/*
Pod template of one reconciler job (LLD §15.1, §17.6): `reconciler --job
<name>`, the item role's credential only, its resource class and
ServiceAccount, and no listener. Takes (dict "root" $ "name" <job> "cj" <values>).
*/}}
{{- define "tender.jobPodTemplate" -}}
{{- $root := .root -}}
{{- $name := .name -}}
{{- $cj := .cj -}}
{{- $facts := include "tender.jobFacts" $name | fromYaml -}}
{{- $credentials := concat $facts.credentials (list "valkeyPassword" "tsaTrustBundle" "sealingTrustBundle" "openbaoCa") -}}
{{- $sa := index $root.Values.serviceAccounts $facts.serviceAccount -}}
metadata:
  labels:
    {{- include "tender.commonLabels" $root | nindent 4 }}
    app.kubernetes.io/name: {{ include "tender.jobAppName" $name }}
    app.kubernetes.io/component: job
    tender.bcbp-solutions.com/job: {{ include "tender.jobKebab" $name }}
spec:
  restartPolicy: Never
  serviceAccountName: {{ $sa.name }}
  {{- with $root.Values.imagePullSecrets }}
  imagePullSecrets:
    {{- toYaml . | nindent 4 }}
  {{- end }}
  securityContext:
    {{- include "tender.podSecurityContext" $root | nindent 4 }}
  containers:
    - name: reconciler
      image: {{ include "tender.image" $root | quote }}
      imagePullPolicy: {{ $root.Values.image.pullPolicy }}
      command: ["/reconciler"]
      args: ["--job", {{ $name | quote }}]
      securityContext:
        {{- include "tender.containerSecurityContext" $root | nindent 8 }}
      env:
        {{- include "tender.env" $root | nindent 8 }}
        {{- include "tender.secretEnv" (dict "root" $root "credentials" $credentials) | nindent 8 }}
        {{- if gt (int $cj.batchLimit) 0 }}
        - name: RECONCILER_BATCH_LIMIT
          value: {{ $cj.batchLimit | toString | quote }}
        {{- end }}
        {{- if gt (int $cj.intervalSeconds) 0 }}
        - name: JOB_INTERVAL_SECONDS
          value: {{ $cj.intervalSeconds | toString | quote }}
        {{- end }}
        {{- if gt (int $cj.staleAfterSeconds) 0 }}
        - name: JOB_STALE_AFTER_SECONDS
          value: {{ $cj.staleAfterSeconds | toString | quote }}
        {{- end }}
      resources:
        {{- toYaml (index $root.Values.resources $facts.resourceClass) | nindent 8 }}
      volumeMounts:
        - name: tmp
          mountPath: /tmp
        {{- include "tender.secretVolumeMounts" (dict "root" $root "credentials" $credentials) | nindent 8 }}
  volumes:
    - name: tmp
      emptyDir: {}
    {{- include "tender.secretVolumes" (dict "root" $root "credentials" $credentials) | nindent 4 }}
  {{- with $root.Values.nodeSelector }}
  nodeSelector:
    {{- toYaml . | nindent 4 }}
  {{- end }}
  {{- with $root.Values.tolerations }}
  tolerations:
    {{- toYaml . | nindent 4 }}
  {{- end }}
{{- end }}
