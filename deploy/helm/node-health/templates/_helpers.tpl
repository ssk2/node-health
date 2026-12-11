{{- define "node-health.labels" -}}
app.kubernetes.io/part-of: node-health
app.kubernetes.io/managed-by: {{ .Release.Service }}
app.kubernetes.io/instance: {{ .Release.Name }}
helm.sh/chart: {{ .Chart.Name }}-{{ .Chart.Version }}
{{- end }}

{{/* Selector labels for one component. Call with (dict "ctx" . "name" "node-monitor"). */}}
{{- define "node-health.selector" -}}
app.kubernetes.io/name: {{ .name }}
app.kubernetes.io/instance: {{ .ctx.Release.Name }}
{{- end }}

{{/* The one image that holds every binary. Each container picks its binary with `command`. */}}
{{- define "node-health.image" -}}
{{ .Values.image.registry }}/{{ .Values.image.name }}:{{ .Values.image.tag | default .Chart.AppVersion }}
{{- end }}

{{- define "node-health.spannerEmulatorHost" -}}
{{- if .Values.spanner.emulatorHost -}}
{{ .Values.spanner.emulatorHost }}
{{- else if .Values.spannerEmulator.enabled -}}
spanner-emulator.{{ .Release.Namespace }}.svc:9010
{{- end -}}
{{- end }}

{{/* Spanner connection env, shared by every component that talks to the database. */}}
{{- define "node-health.spannerEnv" -}}
- name: SPANNER_DATABASE
  value: projects/{{ .Values.spanner.project }}/instances/{{ .Values.spanner.instance }}/databases/{{ .Values.spanner.database }}
{{- with (include "node-health.spannerEmulatorHost" .) }}
- name: SPANNER_EMULATOR_HOST
  value: {{ . | quote }}
{{- end }}
{{- if .Values.spanner.disableClientMetrics }}
- name: SPANNER_DISABLE_BUILTIN_METRICS
  value: "true"
{{- end }}
{{- end }}

{{/* Keep the control plane off the GPU pool. */}}
{{- define "node-health.controlPlaneAffinity" -}}
nodeAffinity:
  requiredDuringSchedulingIgnoredDuringExecution:
    nodeSelectorTerms:
      - matchExpressions:
          - key: node-health.io/profile
            operator: DoesNotExist
{{- end }}

{{- define "node-health.probes" -}}
livenessProbe:
  httpGet: { path: /healthz, port: http }
readinessProbe:
  httpGet: { path: /readyz, port: http }
{{- end }}
