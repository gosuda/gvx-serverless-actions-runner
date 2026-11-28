{{- define "gvxr.fullname" -}}
{{- if contains .Chart.Name .Release.Name -}}
{{- .Release.Name | trunc 63 | trimSuffix "-" -}}
{{- else -}}
{{- printf "%s-%s" .Release.Name .Chart.Name | trunc 63 | trimSuffix "-" -}}
{{- end -}}
{{- end -}}

{{- define "gvxr.scaleSetName" -}}
{{- default .Release.Name .Values.scaleSetName -}}
{{- end -}}

{{- define "gvxr.labels" -}}
app.kubernetes.io/name: gvx-actions-runner
app.kubernetes.io/instance: {{ .Release.Name }}
app.kubernetes.io/version: {{ .Chart.AppVersion | quote }}
app.kubernetes.io/managed-by: {{ .Release.Service }}
helm.sh/chart: {{ printf "%s-%s" .Chart.Name .Chart.Version | replace "+" "_" }}
{{- end -}}

{{- define "gvxr.selectorLabels" -}}
app.kubernetes.io/name: gvx-actions-runner
app.kubernetes.io/instance: {{ .Release.Name }}
app.kubernetes.io/component: controller
{{- end -}}

{{- define "gvxr.serviceAccountName" -}}
{{- if .Values.serviceAccount.create -}}
{{- default (include "gvxr.fullname" .) .Values.serviceAccount.name -}}
{{- else -}}
{{- default "default" .Values.serviceAccount.name -}}
{{- end -}}
{{- end -}}

{{- define "gvxr.secretName" -}}
{{- default (printf "%s-auth" (include "gvxr.fullname" .)) .Values.auth.existingSecret -}}
{{- end -}}

{{- define "gvxr.image" -}}
{{- printf "%s:%s" .Values.image.repository (default .Chart.AppVersion .Values.image.tag) -}}
{{- end -}}
