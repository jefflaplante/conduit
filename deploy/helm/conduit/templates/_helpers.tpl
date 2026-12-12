{{- define "conduit.name" -}}
{{- default .Release.Name .Values.nameOverride | trunc 52 | trimSuffix "-" -}}
{{- end -}}

{{- define "conduit.image" -}}
{{ .Values.image.repository }}:{{ default .Chart.AppVersion .Values.image.tag }}
{{- end -}}

{{- define "conduit.labels" -}}
app.kubernetes.io/name: conduit
app.kubernetes.io/instance: {{ .Release.Name }}
app.kubernetes.io/part-of: conduit
app.kubernetes.io/managed-by: {{ .Release.Service }}
helm.sh/chart: {{ .Chart.Name }}-{{ .Chart.Version }}
{{- end -}}

{{- define "conduit.selector" -}}
app.kubernetes.io/name: conduit
app.kubernetes.io/instance: {{ .Release.Name }}
app.kubernetes.io/component: gateway
{{- end -}}

{{- define "conduit.configMap" -}}
{{- default (printf "%s-config" (include "conduit.name" .)) .Values.existingConfigMap -}}
{{- end -}}

{{- define "conduit.envSecret" -}}
{{- if .Values.env.create -}}
{{ include "conduit.name" . }}-env
{{- else -}}
{{ required "env.existingSecret is required unless env.create is true" .Values.env.existingSecret }}
{{- end -}}
{{- end -}}

{{- define "conduit.podSecurityContext" -}}
runAsNonRoot: true
runAsUser: 1000
runAsGroup: 1000
fsGroup: 1000
fsGroupChangePolicy: OnRootMismatch
seccompProfile:
  type: RuntimeDefault
{{- end -}}

{{- define "conduit.containerSecurityContext" -}}
allowPrivilegeEscalation: false
readOnlyRootFilesystem: true
capabilities:
  drop: ["ALL"]
{{- end -}}
