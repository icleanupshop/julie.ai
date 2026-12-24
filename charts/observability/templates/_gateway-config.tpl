{{- define "observability.gatewayConfig" -}}
extensions:
  health_check:
    endpoint: 0.0.0.0:13133
receivers:
  otlp:
    protocols:
      grpc:
        endpoint: 0.0.0.0:4317
      http:
        endpoint: 0.0.0.0:4318
  {{- if .Values.gateway.scrapeTargets }}
  prometheus:
    config:
      scrape_configs:
        - job_name: scrape
          scrape_interval: 60s
          static_configs:
            - targets: {{ toJson .Values.gateway.scrapeTargets }}
  {{- end }}
processors:
  memory_limiter:
    check_interval: 5s
    limit_percentage: 80
    spike_limit_percentage: 25
  # Backstop for secrets that slipped past the services' own redaction.
  transform/redact:
    error_mode: ignore
    log_statements:
      - context: log
        statements:
          - replace_pattern(body, "bot[0-9]+:[A-Za-z0-9_-]+", "bot<redacted>")
          - replace_pattern(body, "(?i)bearer\\s+[A-Za-z0-9._~+/=-]{8,}", "Bearer <redacted>")
          - replace_all_patterns(attributes, "value", "bot[0-9]+:[A-Za-z0-9_-]+", "bot<redacted>")
          - replace_all_patterns(attributes, "value", "(?i)bearer\\s+[A-Za-z0-9._~+/=-]{8,}", "Bearer <redacted>")
    trace_statements:
      - context: span
        statements:
          - replace_all_patterns(attributes, "value", "bot[0-9]+:[A-Za-z0-9_-]+", "bot<redacted>")
          - replace_all_patterns(attributes, "value", "(?i)bearer\\s+[A-Za-z0-9._~+/=-]{8,}", "Bearer <redacted>")
  # LiteLLM attaches per-request metadata (trace IDs, headers, IPs, key hashes) to
  # its metric data points; each request would create a new series. Drop them.
  transform/metric-cardinality:
    error_mode: ignore
    metric_statements:
      - context: datapoint
        statements:
          - delete_matching_keys(attributes, "^(hidden_params|metadata[._].*)$")
  resource/cluster:
    attributes:
      - key: k8s.cluster.name
        value: {{ .Values.clusterName | quote }}
        action: upsert
  batch:
    send_batch_size: 1024
    timeout: 5s
exporters:
  otlp/tempo:
    endpoint: tempo:4317
    tls:
      insecure: true
  otlphttp/loki:
    endpoint: http://loki:3100/otlp
  otlphttp/prometheus:
    metrics_endpoint: http://prometheus:9090/api/v1/otlp/v1/metrics
    tls:
      insecure: true
service:
  extensions: [health_check]
  telemetry:
    logs:
      level: warn
  pipelines:
    traces:
      receivers: [otlp]
      processors: [memory_limiter, transform/redact, resource/cluster, batch]
      exporters: [otlp/tempo]
    metrics:
      receivers: [otlp{{ if .Values.gateway.scrapeTargets }}, prometheus{{ end }}]
      processors: [memory_limiter, transform/metric-cardinality, resource/cluster, batch]
      exporters: [otlphttp/prometheus]
    logs:
      receivers: [otlp]
      processors: [memory_limiter, transform/redact, resource/cluster, batch]
      exporters: [otlphttp/loki]
{{- end -}}
