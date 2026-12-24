{{- define "julie.fullname" -}}
{{- printf "%s-%s" .Release.Name .Chart.Name | trunc 63 | trimSuffix "-" -}}
{{- end -}}

{{- define "julie.selectorLabels" -}}
app.kubernetes.io/name: {{ .Chart.Name }}
app.kubernetes.io/instance: {{ .Release.Name }}
{{- end -}}

{{- define "julie.labels" -}}
{{ include "julie.selectorLabels" . }}
helm.sh/chart: {{ printf "%s-%s" .Chart.Name .Chart.Version | quote }}
app.kubernetes.io/version: {{ .Chart.AppVersion | quote }}
app.kubernetes.io/managed-by: {{ .Release.Service }}
{{- end -}}
{{/*
OpenTelemetry environment for a container. Call with
(dict "root" . "service" "<service.name>"). Renders nothing unless telemetry.enabled.
*/}}
{{- define "julie.telemetryEnv" -}}
{{- $t := .root.Values.telemetry -}}
{{- if $t.enabled }}
- name: POD_NAME
  valueFrom:
    fieldRef:
      fieldPath: metadata.name
- name: POD_NAMESPACE
  valueFrom:
    fieldRef:
      fieldPath: metadata.namespace
- name: NODE_NAME
  valueFrom:
    fieldRef:
      fieldPath: spec.nodeName
- name: OTEL_SERVICE_NAME
  value: {{ .service | quote }}
- name: OTEL_RESOURCE_ATTRIBUTES
  value: "service.namespace=julie,deployment.environment.name={{ $t.environment }},k8s.namespace.name=$(POD_NAMESPACE),k8s.pod.name=$(POD_NAME),k8s.node.name=$(NODE_NAME)"
- name: OTEL_EXPORTER_OTLP_ENDPOINT
  value: {{ required "telemetry.endpoint is required when telemetry.enabled" $t.endpoint | quote }}
- name: OTEL_EXPORTER_OTLP_PROTOCOL
  value: http/protobuf
- name: OTEL_INSTRUMENTATION_GENAI_CAPTURE_MESSAGE_CONTENT
  value: {{ $t.captureContent | toString | quote }}
- name: JULIE_OTEL_CONTENT_MAX_BYTES
  value: {{ $t.contentMaxBytes | int | toString | quote }}
- name: JULIE_LOG_LEVEL
  value: {{ $t.logLevel | quote }}
{{- with $t.genaiProvider }}
- name: JULIE_GENAI_PROVIDER
  value: {{ . | quote }}
{{- end }}
{{- end }}
{{- end -}}

{{/* Pod label telling the log collector this pod already sends its logs over OTLP. */}}
{{- define "julie.telemetryLabels" -}}
{{- if .Values.telemetry.enabled }}
julie.ai/otlp-logs: "true"
{{- end }}
{{- end -}}
