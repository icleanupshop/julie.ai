# Observability

Julie's services emit OpenTelemetry traces, metrics, and logs. An OpenTelemetry
Collector routes them to Tempo (traces), Loki (logs), and Prometheus (metrics), with
Grafana on top. All three backends have query APIs (TraceQL, LogQL, PromQL), so a
custom UI can read them directly.

```
 julie, julie-mcp, julie-web-search, julie-telegram ──OTLP──┐
 llm-gateway (LiteLLM otel callback) ───────────────OTLP──┤
 container logs + kubelet stats ── otel-agent (DaemonSet) ─┼─▶ otel-gateway ──▶ Tempo / Loki / Prometheus
 Qdrant /metrics ─────────────────────── scrape ───────────┘                        ▲
                                                                                 Grafana
```

## What is recorded

**Traces.** One trace per request, across every hop. A Julie turn looks like:

```
POST /sessions/{sessionID}/messages                      julie
├─ session.history
├─ invoke_agent julie                 conversation id, model calls, outcome
│  ├─ retrieve knowledge / retrieve memory  → embeddings + Qdrant HTTP spans
│  ├─ chat julie-default              input/output tokens, tokens/s, finish reason
│  │  └─ llm-gateway: Received Proxy Server Request → litellm_request
│  ├─ execute_tool web_search
│  │  └─ julie-mcp: tools/call web_search → julie-web-search: tools/call → searxng
│  └─ chat julie-default ...
├─ session.append
└─ memory.remember
```

Telegram messages start their own trace (`telegram.update`) and pass
`julie.channel=telegram` as W3C baggage, so Julie's metrics can tell channels apart.

**Metrics** (Prometheus names):

| Metric | Labels |
|---|---|
| `gen_ai_client_token_usage` (histogram) | `gen_ai_token_type`, `gen_ai_request_model`, `gen_ai_provider_name` |
| `gen_ai_client_operation_duration_seconds` | model, provider, `error_type` |
| `julie_llm_output_token_rate_per_second` | model |
| `julie_turns_total`, `julie_turn_duration_seconds` | `julie_channel`, `julie_turn_outcome` |
| `julie_agent_model_calls` | `julie_turn_outcome` |
| `julie_tool_calls_total`, `julie_tool_duration_seconds` | `gen_ai_tool_name`, `julie_tool_outcome` |
| `julie_mcp_tool_duration_seconds` | per MCP server |
| `julie_web_search_outcome_total` | `julie_web_search_outcome` |
| `julie_retrieval_results`, `julie_retrieval_unavailable_total` | `julie_retrieval_store` |
| `julie_http_rejected_total`, `julie_memory_write_failures_total` | — |
| `telegram_updates_total`, `telegram_messages_sent_total`, `telegram_poll_errors_total` | — |
| `http_server_request_duration_seconds`, `http_client_request_duration_seconds` | route, status |
| `k8s_pod_*`, `container_*` (kubelet stats), Qdrant's own metrics | pod, namespace, node |

Every series also carries `service_name`, `deployment_environment_name`,
`k8s_namespace_name`, `k8s_pod_name`, and `k8s_node_name`.

**Logs.** The Go services write structured JSON to stderr (with `trace_id`/`span_id`)
and the same records over OTLP. Pods labelled `julie.ai/otlp-logs=true` have their
stderr copy dropped by the agent so each record is stored once. Other pods' container
logs are collected from `/var/log/pods`.

**Content** (opt-in, `telemetry.captureContent`). Prompts, system instructions,
retrieved context, each model output, tool arguments and results, and search
queries are recorded as OTLP log records under scope `julie.ai/content`:
`gen_ai.user.message`, `gen_ai.choice`, `gen_ai.tool.message`,
`gen_ai.assistant.message`, `julie.web_search.query`. They are:

- never written to stderr, so they don't appear in `kubectl logs`;
- limited to `telemetry.contentMaxBytes` per field (default 16 KiB), with the
  original size kept in a `.size` field;
- redacted for bot tokens, bearer tokens, and API keys, in the services and again
  in the collector;
- kept for the Loki retention period (7 days by default).

Span attributes never contain content. URLs of search and Telegram requests are
recorded without query strings or tokens, and Telegram user IDs appear only as
`enduser.pseudo.id`, a hash.

## Using it

```
kubectl -n observability port-forward svc/grafana 3000:3000
kubectl -n observability get secret grafana-admin -o jsonpath='{.data.admin-password}' | base64 -d
```

Open http://localhost:3000 (user `admin`) → Dashboards → Julie → **Julie overview**.
From a trace, *Logs for this span* opens the matching Loki records; from a log line,
*View trace* opens Tempo.

Useful queries:

```
# Tempo (TraceQL): slow turns, failed tool calls, one conversation
{ name = "invoke_agent julie" && duration > 30s }
{ name =~ "execute_tool.*" && status = error }
{ span.gen_ai.conversation.id = "<session id>" }

# Loki (LogQL): everything said in one trace; warnings and errors
{service_namespace="julie"} | trace_id="<trace id>" | scope_name="julie.ai/content"
{k8s_namespace_name=~"julie.*"} | detected_level=~"warn|error"

# Prometheus (PromQL): tokens per minute by type
sum by (gen_ai_token_type) (rate(gen_ai_client_token_usage_sum{service_name="julie"}[5m])) * 60
```

APIs for a custom UI (all ClusterIP services in `observability`): Tempo
`http://tempo:3200/api/search`, `/api/v2/traces/<id>`; Loki
`http://loki:3100/loki/api/v1/query_range`; Prometheus `http://prometheus:9090/api/v1/query`.

## External senders

Off-cluster hosts (on the trusted LAN) can send OTLP to the gateway over
NodePort when `gateway.external.enabled: true` (set in `values-k3s.yaml`):
HTTP on any node IP `:30418`, gRPC on `:30417`. This is a second, separate
receiver — the internal `4317`/`4318` ClusterIP receiver used by in-cluster
services stays unauthenticated and unchanged.

The external receiver requires HTTP Basic auth (`basic_auth/server`
extension, no TLS — LAN only). Credentials come from an out-of-band Secret
with key `htpasswd`, one `username:password` per line:

```
printf 'external-user:%s\n' "$(openssl rand -hex 24)" > /tmp/htpasswd
kubectl -n observability create secret generic otel-gateway-external-auth \
  --from-file=htpasswd=/tmp/htpasswd
rm /tmp/htpasswd
helm upgrade observability charts/observability -n observability \
  -f charts/observability/values-k3s.yaml --wait --timeout 5m
```

Send with `curl -u <user>:<password> -X POST http://<node-ip>:30418/v1/traces
-H 'Content-Type: application/json' -d '<otlp/json>'` (no credentials → `401`).
The password is retrievable as
`kubectl -n observability get secret otel-gateway-external-auth -o jsonpath='{.data.htpasswd}' | base64 -d`.
Rotating credentials requires restarting the `otel-gateway` pod (the htpasswd
file is read at startup). The Service becomes `type: NodePort` only while
`gateway.external.enabled` is true.

## Placement and resources

| Component | Node | Requests | Storage |
|---|---|---|---|
| otel-agent (DaemonSet) | every Pi (not laptop-1) | 64 Mi each | hostPath offsets |
| Grafana, Loki, Tempo, Prometheus, otel-gateway | iseeyou | 128 + 256 + 256 + 256 + 128 Mi | Loki 10 Gi, Tempo 5 Gi, Prometheus 4 Gi on `local-path` (Grafana `emptyDir`); Prometheus capped at 2 GB / 15 days |
| (agent only) | pi-100-0-0-4 | 64 Mi | — |
| (none; local-path-provisioner only) | rp4-01 | — | — |
| (agent only) | pi-100-0-0-3 | 64 Mi | — |

Each backend's PVC name defaults to `<name>-data` and can be overridden with `<component>.storage.claimName`.

`scripts/cluster-resource-gate.sh` checks every schedulable node against fixed
limits: memory requests ≤ 80%, memory in use ≤ 75%, disk ≤ 75%, and no pressure
conditions. `--expect-request-mi NODE=MI` adds projected requests before deploying.

## Staging Julie

`scripts/julie-staging.sh` runs an instrumented copy of Julie in `julie-staging`
without touching the `julie` namespace:

```
scripts/julie-staging.sh plan <image-tag>   # projected resource check; changes nothing
scripts/julie-staging.sh up <image-tag>     # check, deploy, re-check; rolls back on failure
scripts/julie-staging.sh status
scripts/julie-staging.sh down               # remove staging and observability (and their data)
```

`up` refuses to deploy if the projected requests fail the resource check. After
deploying it waits 90 s, checks actual usage, and confirms the main Julie's pods are
the same pods with no new restarts. If any check fails it runs `down`.

Staging shares the main embeddings service and Qdrant but uses its own collections
(`julie_staging_knowledge`, `julie_staging_knowledge_conversations`), so test chats
never reach the main Julie's memory; `down` deletes those collections. It has its own
llm-gateway (on the workstation Ollama, with OpenTelemetry on), searxng, web-search,
and Telegram bot. The staging bot (@julieStaging_bot) has its own token, because two
pollers on one token split the messages between them; it accepts only the user IDs
in `deploy/staging/telegram.yaml` and writes history to
`julie_staging_telegram_history`. On the first `up`, set `TELEGRAM_STAGING_BOT_TOKEN`
to the token from @BotFather; the script refuses the main bot's token. Other secrets
are generated at deploy time.

To try it: `kubectl -n julie-staging port-forward svc/julie-julie 18080:8080`, then
`JULIE_API_URL=http://localhost:18080 scripts/julie-chat.sh`.

## Turning it on for the main Julie

Every chart's `telemetry` block is off by default and renders exactly as before when
off. To enable it for production, upgrade each release with an image built from this
branch and:

```
--set telemetry.enabled=true \
--set telemetry.endpoint=http://otel-gateway.observability.svc.cluster.local:4318 \
--set telemetry.environment=production \
--set telemetry.captureContent=true      # julie and web-search charts, if wanted
```

This restarts the pods, so do it when a short interruption is acceptable.
