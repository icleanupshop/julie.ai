{{- define "observability.lokiConfig" -}}
auth_enabled: false
server:
  http_listen_port: 3100
  grpc_listen_port: 9095
  log_level: warn
common:
  path_prefix: /loki
  replication_factor: 1
  ring:
    kvstore:
      store: inmemory
  storage:
    filesystem:
      chunks_directory: /loki/chunks
      rules_directory: /loki/rules
schema_config:
  configs:
    - from: "2026-01-01"
      store: tsdb
      object_store: filesystem
      schema: v13
      index:
        prefix: index_
        period: 24h
limits_config:
  retention_period: {{ .Values.loki.retention }}
  # OTLP log attributes (trace_id, gen_ai.*, julie.*) are kept as structured metadata.
  allow_structured_metadata: true
  volume_enabled: true
  max_structured_metadata_size: 256KB
  max_structured_metadata_entries_count: 256
  max_line_size: 256KB
compactor:
  working_directory: /loki/compactor
  retention_enabled: true
  delete_request_store: filesystem
analytics:
  reporting_enabled: false
{{- end -}}

{{- define "observability.tempoConfig" -}}
stream_over_http_enabled: true
server:
  http_listen_port: 3200
  grpc_listen_port: 9096
  log_level: warn
distributor:
  receivers:
    otlp:
      protocols:
        grpc:
          endpoint: 0.0.0.0:4317
        http:
          endpoint: 0.0.0.0:4318
ingester:
  max_block_duration: 5m
compactor:
  compaction:
    block_retention: {{ .Values.tempo.retention }}
storage:
  trace:
    backend: local
    wal:
      path: /var/tempo/wal
    local:
      path: /var/tempo/blocks
usage_report:
  reporting_enabled: false
{{- end -}}

{{- define "observability.prometheusConfig" -}}
global:
  scrape_interval: 60s
  evaluation_interval: 60s
# Metrics arrive over OTLP from the collector gateway. These resource attributes
# become labels so series can be filtered by service, namespace, and pod.
otlp:
  promote_resource_attributes:
    - service.name
    - service.namespace
    - service.instance.id
    - deployment.environment.name
    - k8s.cluster.name
    - k8s.namespace.name
    - k8s.pod.name
    - k8s.node.name
    - k8s.container.name
    - k8s.deployment.name
storage:
  tsdb:
    out_of_order_time_window: 30m
scrape_configs:
  - job_name: prometheus
    static_configs:
      - targets: [localhost:9090]
{{- end -}}
