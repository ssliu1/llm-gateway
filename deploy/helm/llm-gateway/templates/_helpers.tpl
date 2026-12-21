{{/* Common labels for every object of this release. */}}
{{- define "llmgw.labels" -}}
app.kubernetes.io/part-of: llm-gateway
app.kubernetes.io/instance: {{ .Release.Name }}
app.kubernetes.io/managed-by: {{ .Release.Service }}
helm.sh/chart: {{ .Chart.Name }}-{{ .Chart.Version }}
{{- end }}

{{/* Selector labels of one component; call with (dict "ctx" $ "name" "gateway"). */}}
{{- define "llmgw.selector" -}}
app.kubernetes.io/instance: {{ .ctx.Release.Name }}
app.kubernetes.io/name: {{ .name }}
{{- end }}

{{/* Name of the Secret holding MASTER_KEY, the admin credentials and the MySQL password. */}}
{{- define "llmgw.secretName" -}}
{{- if .Values.secrets.existingSecret }}{{ .Values.secrets.existingSecret }}{{ else }}llm-gateway-secrets{{ end }}
{{- end }}

{{/* Pod securityContext of every pod: no container may run as root. Pods whose image does not have a numeric
     user add runAsUser. */}}
{{- define "llmgw.podSecurity" -}}
runAsNonRoot: true
seccompProfile: { type: RuntimeDefault }
{{- end }}

{{/* Container securityContext; MySQL is the only container that does not use it (it needs a writable root). */}}
{{- define "llmgw.containerSecurity" -}}
allowPrivilegeEscalation: false
readOnlyRootFilesystem: true
capabilities: { drop: [ALL] }
{{- end }}
