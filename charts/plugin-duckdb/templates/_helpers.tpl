{{- define "plugin-duckdb.name" -}}
{{- default .Chart.Name .Values.nameOverride | trunc 63 | trimSuffix "-" }}
{{- end }}

{{- define "plugin-duckdb.fullname" -}}
{{- if .Values.fullnameOverride }}
{{- .Values.fullnameOverride | trunc 63 | trimSuffix "-" }}
{{- else }}
{{- printf "%s-%s" .Release.Name (include "plugin-duckdb.name" .) | trunc 63 | trimSuffix "-" }}
{{- end }}
{{- end }}

{{- define "plugin-duckdb.labels" -}}
app.kubernetes.io/name: {{ include "plugin-duckdb.name" . }}
app.kubernetes.io/instance: {{ .Release.Name }}
app.kubernetes.io/version: {{ .Chart.AppVersion | quote }}
app.kubernetes.io/managed-by: {{ .Release.Service }}
{{- end }}

{{- define "plugin-duckdb.selectorLabels" -}}
app.kubernetes.io/name: {{ include "plugin-duckdb.name" . }}
app.kubernetes.io/instance: {{ .Release.Name }}
{{- end }}
