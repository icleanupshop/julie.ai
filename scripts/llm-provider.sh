#!/usr/bin/env bash
# Switch the model behind Julie's llm-gateway between Bedrock and a LAN Ollama host.
# Julie always requests "julie-default"; only the gateway's backend changes.
set -euo pipefail

usage() {
	cat <<'EOF'
Usage: scripts/llm-provider.sh <command> [options]

Commands:
  status             Show which backend and model the gateway is serving
  bedrock            Serve julie-default from Amazon Bedrock (Claude)
  ollama             Serve julie-default from the Ollama host on the LAN
  test               Send a chat and a tool-call request through the gateway

Options:
  --ollama-url URL   Ollama base URL (default: value in values-ollama.yaml)
  --model TAG        Ollama model tag (default: value in values-ollama.yaml)
  --no-test          Skip the smoke test after switching
  -h, --help         Show this help

Environment:
  JULIE_NAMESPACE    Kubernetes namespace (default: julie)
  GATEWAY_RELEASE    Helm release name (default: llm-gateway)
EOF
}

NAMESPACE=${JULIE_NAMESPACE:-julie}
RELEASE=${GATEWAY_RELEASE:-llm-gateway}
REPO_ROOT=$(cd "$(dirname "${BASH_SOURCE[0]}")/.." && pwd)
CHART="$REPO_ROOT/charts/llm-gateway"
OLLAMA_URL=
OLLAMA_MODEL=
RUN_TEST=true

die() {
	printf 'Error: %s\n' "$*" >&2
	exit 1
}

for dependency in helm kubectl; do
	command -v "$dependency" >/dev/null 2>&1 || die "required command not found: $dependency"
done

[[ $# -gt 0 ]] || {
	usage >&2
	exit 1
}
COMMAND=$1
shift
while [[ $# -gt 0 ]]; do
	case $1 in
	--ollama-url)
		[[ $# -ge 2 ]] || die "--ollama-url needs a value"
		OLLAMA_URL=${2%/}
		shift 2
		;;
	--model)
		[[ $# -ge 2 ]] || die "--model needs a value"
		OLLAMA_MODEL=$2
		shift 2
		;;
	--no-test)
		RUN_TEST=false
		shift
		;;
	-h | --help)
		usage
		exit 0
		;;
	*) die "unknown option: $1" ;;
	esac
done

# Run Python inside the gateway pod, so checks see the network the way the gateway does.
gateway_python() {
	kubectl -n "$NAMESPACE" exec -i "deploy/$RELEASE" -c litellm -- python3 - "$@"
}

show_status() {
	local config
	config=$(kubectl -n "$NAMESPACE" get configmap "$RELEASE-config" -o jsonpath='{.data.config\.yaml}') ||
		die "cannot read configmap $RELEASE-config in namespace $NAMESPACE"
	local backend
	backend=$(sed -n 's/^ *model: "\{0,1\}\([^"]*\)"\{0,1\}$/\1/p' <<<"$config" | head -1)
	case $backend in
	bedrock/*) printf 'Provider: bedrock\nModel:    %s\n' "${backend#bedrock/converse/}" ;;
	ollama*) printf 'Provider: ollama\nModel:    %s\nURL:      %s\n' "${backend#*/}" \
		"$(sed -n 's/^ *api_base: "\{0,1\}\([^"]*\)"\{0,1\}$/\1/p' <<<"$config" | head -1)" ;;
	*) printf 'Provider: unknown (%s)\n' "${backend:-no model found}" ;;
	esac
	kubectl -n "$NAMESPACE" get deploy "$RELEASE" \
		-o jsonpath='Gateway:  {.status.readyReplicas}/{.spec.replicas} ready{"\n"}'
}

# Fail before switching if the gateway pod can't reach Ollama or the model is missing.
check_ollama() {
	local url=$1 model=$2
	printf 'Checking %s has %s (from the gateway pod)...\n' "$url" "$model"
	gateway_python "$url" "$model" <<'EOF' || die "Ollama check failed; gateway left unchanged"
import json, sys, urllib.request
url, model = sys.argv[1], sys.argv[2]
try:
    tags = json.load(urllib.request.urlopen(url + "/api/tags", timeout=5))
except Exception as e:
    sys.exit(f"  cannot reach {url}: {e}")
names = [m["name"] for m in tags.get("models", [])]
want = model if ":" in model else model + ":latest"
if want not in names:
    sys.exit(f"  model {model} not found; available: {', '.join(names) or 'none'}")
req = urllib.request.Request(url + "/api/show", data=json.dumps({"model": want}).encode(),
                             headers={"Content-Type": "application/json"})
caps = json.load(urllib.request.urlopen(req, timeout=10)).get("capabilities", [])
if caps and "tools" not in caps:
    sys.exit(f"  model {model} has no tool-calling support (capabilities: {', '.join(caps)})")
print("  ok")
EOF
}

smoke_test() {
	printf 'Smoke test through the gateway (the first Ollama call may take a while to load)...\n'
	gateway_python <<'EOF' || die "smoke test failed; check: kubectl -n $NAMESPACE logs deploy/$RELEASE"
import json, os, sys, time, urllib.request
def call(body):
    req = urllib.request.Request("http://localhost:4000/v1/chat/completions",
        data=json.dumps(body).encode(),
        headers={"Content-Type": "application/json",
                 "Authorization": "Bearer " + os.environ["LITELLM_MASTER_KEY"]})
    start = time.time()
    return json.load(urllib.request.urlopen(req, timeout=300)), time.time() - start
try:
    r, s = call({"model": "julie-default", "messages": [{"role": "user", "content": "Reply with just: ok"}]})
    print(f"  chat:  {r['choices'][0]['message']['content'].strip()[:60]!r} ({s:.1f}s)")
    tools = [{"type": "function", "function": {"name": "get_weather", "description": "Get weather for a city",
              "parameters": {"type": "object", "properties": {"city": {"type": "string"}}, "required": ["city"]}}}]
    r, s = call({"model": "julie-default", "tools": tools,
                 "messages": [{"role": "user", "content": "What is the weather in Leeds?"}]})
    calls = r["choices"][0]["message"].get("tool_calls") or []
    if not calls:
        sys.exit("  tools: no tool call returned; this model may not work with Julie's tools")
    print(f"  tools: {calls[0]['function']['name']}({calls[0]['function']['arguments']}) ({s:.1f}s)")
except Exception as e:
    sys.exit(f"  request failed: {e}")
EOF
}

switch_provider() {
	local provider=$1
	local values=(-f "$CHART/values-k3s.yaml")
	if [[ $provider == ollama ]]; then
		values+=(-f "$CHART/values-ollama.yaml")
		if [[ -n $OLLAMA_URL ]]; then values+=(--set-string "ollama.baseURL=$OLLAMA_URL"); fi
		if [[ -n $OLLAMA_MODEL ]]; then
			values+=(--set-string "ollama.models[0].name=julie-default"
				--set-string "ollama.models[0].model=$OLLAMA_MODEL")
		fi
		local rendered url model
		rendered=$(helm template "$RELEASE" "$CHART" "${values[@]}" --show-only templates/configmap.yaml)
		url=$(sed -n 's/^ *api_base: "\([^"]*\)"$/\1/p' <<<"$rendered" | head -1)
		model=$(sed -n 's/^ *model: "ollama_chat\/\([^"]*\)"$/\1/p' <<<"$rendered" | head -1)
		[[ $url == http*://* && $url != *'<'* ]] || die "invalid Ollama URL '$url'; pass --ollama-url"
		check_ollama "$url" "$model"
	else
		values+=(--set-string provider=bedrock)
	fi
	printf 'Switching %s to %s...\n' "$RELEASE" "$provider"
	helm -n "$NAMESPACE" upgrade "$RELEASE" "$CHART" "${values[@]}" --wait --timeout 6m >/dev/null
	kubectl -n "$NAMESPACE" rollout status "deploy/$RELEASE" --timeout=5m >/dev/null
	show_status
	if $RUN_TEST; then smoke_test; fi
}

case $COMMAND in
status) show_status ;;
bedrock | ollama) switch_provider "$COMMAND" ;;
test) smoke_test ;;
-h | --help) usage ;;
*)
	usage >&2
	exit 1
	;;
esac
