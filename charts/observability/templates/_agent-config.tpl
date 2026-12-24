{{- define "observability.agentConfig" -}}
extensions:
  health_check:
    endpoint: 0.0.0.0:13133
  # Remembers file offsets across restarts so logs aren't re-sent or skipped.
  file_storage:
    directory: /var/lib/otelcol-agent
receivers:
  filelog:
    include: [/var/log/pods/*/*/*.log]
    exclude:
      - /var/log/pods/{{ .Release.Namespace }}_*/*/*.log
      {{- range .Values.agent.excludeNamespaces }}
      - /var/log/pods/{{ . }}_*/*/*.log
      {{- end }}
    start_at: end
    include_file_path: true
    storage: file_storage
    operators:
      # Parses the CRI log format and sets k8s.namespace.name, k8s.pod.name,
      # k8s.pod.uid, and k8s.container.name from the file path.
      - type: container
        id: container-parser
  kubeletstats:
    collection_interval: {{ .Values.agent.kubeletStatsInterval }}
    auth_type: serviceAccount
    endpoint: https://${env:K8S_NODE_IP}:10250
    insecure_skip_verify: true
    metric_groups: [node, pod, container]
processors:
  memory_limiter:
    check_interval: 5s
    limit_percentage: 80
    spike_limit_percentage: 25
  k8sattributes:
    auth_type: serviceAccount
    filter:
      node_from_env_var: K8S_NODE_NAME
    pod_association:
      - sources:
          - from: resource_attribute
            name: k8s.pod.uid
      - sources:
          - from: resource_attribute
            name: k8s.pod.name
          - from: resource_attribute
            name: k8s.namespace.name
    extract:
      metadata: [k8s.namespace.name, k8s.pod.name, k8s.pod.uid, k8s.node.name, k8s.deployment.name, k8s.daemonset.name, k8s.statefulset.name]
      labels:
        - tag_name: julie.otlp_logs
          key: julie.ai/otlp-logs
          from: pod
        - tag_name: app.kubernetes.io/component
          key: app.kubernetes.io/component
          from: pod
  # Pods labelled julie.ai/otlp-logs=true send their logs over OTLP already;
  # drop the stdout copy so each record is stored once.
  filter/otlp-pods:
    error_mode: ignore
    logs:
      log_record:
        - resource.attributes["julie.otlp_logs"] == "true"
  resource/service:
    attributes:
      # Name container logs after the workload so they line up with OTLP services.
      - key: service.name
        from_attribute: k8s.deployment.name
        action: insert
      - key: service.name
        from_attribute: k8s.daemonset.name
        action: insert
      - key: service.name
        from_attribute: k8s.container.name
        action: insert
      - key: julie.otlp_logs
        action: delete
  batch:
    send_batch_size: 512
    timeout: 5s
exporters:
  otlp/gateway:
    endpoint: otel-gateway:4317
    tls:
      insecure: true
service:
  extensions: [health_check, file_storage]
  telemetry:
    logs:
      level: warn
  pipelines:
    logs:
      receivers: [filelog]
      processors: [memory_limiter, k8sattributes, filter/otlp-pods, resource/service, batch]
      exporters: [otlp/gateway]
    metrics:
      receivers: [kubeletstats]
      processors: [memory_limiter, k8sattributes, resource/service, batch]
      exporters: [otlp/gateway]
{{- end -}}
