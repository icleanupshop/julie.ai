#!/usr/bin/env bash
# Deploy or remove the observability stack and an instrumented staging Julie,
# without touching the main Julie in the "julie" namespace.
#
#   scripts/julie-staging.sh up <image-tag>   check resources, deploy, verify (rolls back on failure);
#                                             needs TELEGRAM_STAGING_BOT_TOKEN on first deploy
#   scripts/julie-staging.sh down             remove staging and observability (rollback)
#   scripts/julie-staging.sh status           show pods and the resource check
#   scripts/julie-staging.sh plan <image-tag>  projected resource check only; changes nothing
#
# Resource limits are enforced by scripts/cluster-resource-gate.sh, before deploying
# (projected from the rendered manifests) and after (actual usage).
set -Eeuo pipefail

REPO_ROOT=$(cd "$(dirname "${BASH_SOURCE[0]}")/.." && pwd)
cd "$REPO_ROOT"
MAIN_NS=julie
STAGING_NS=julie-staging
OBS_NS=observability
STATE_DIR=${STATE_DIR:-${TMPDIR:-/tmp}/julie-staging}
STAGING_COLLECTIONS=(julie_staging_knowledge julie_staging_knowledge_conversations julie_staging_telegram_history)
GATE=scripts/cluster-resource-gate.sh
mkdir -p "$STATE_DIR"

log() { printf '\n== %s\n' "$*"; }
die() {
	printf 'Error: %s\n' "$*" >&2
	exit 1
}

for dependency in helm kubectl jq python3 openssl curl; do
	command -v "$dependency" >/dev/null 2>&1 || die "required command not found: $dependency"
done

# Releases as "name|namespace|chart|values flags".
releases() {
	local tag=$1
	cat <<EOF
observability|$OBS_NS|charts/observability|-f charts/observability/values-k3s.yaml
llm-gateway|$STAGING_NS|charts/llm-gateway|-f charts/llm-gateway/values-ollama.yaml -f deploy/staging/llm-gateway.yaml
searxng|$STAGING_NS|charts/searxng|-f deploy/staging/searxng.yaml
julie-web-search|$STAGING_NS|charts/web-search|-f deploy/staging/web-search.yaml --set-string image.tag=$tag
telegram|$STAGING_NS|charts/telegram|-f deploy/staging/telegram.yaml --set-string image.tag=$tag
julie|$STAGING_NS|charts/julie|-f deploy/staging/julie.yaml --set-string image.tag=$tag
EOF
}

snapshot_main() {
	kubectl -n "$MAIN_NS" get pods -o json |
		jq -r '.items[] | "\(.metadata.name) \(.metadata.uid) \([.status.containerStatuses[]?.restartCount] | add // 0)"' | sort
}

# Sum memory requests from the rendered manifests per node. Pods pinned with a
# hostname nodeSelector count on that node; DaemonSets count on every eligible node.
projected_requests() {
	local tag=$1 rendered="$STATE_DIR/rendered.yaml"
	: >"$rendered"
	while IFS='|' read -r name namespace chart flags; do
		# shellcheck disable=SC2086
		helm template "$name" "$chart" -n "$namespace" $flags >>"$rendered"
		echo "---" >>"$rendered"
	done < <(releases "$tag")
	local nodes=()
	mapfile -t nodes < <(kubectl get nodes -o json | jq -r '.items[] | select(.spec.unschedulable != true) | .metadata.name')
	python3 - "$rendered" "${nodes[@]}" <<'PY'
import re, sys, yaml
rendered, nodes = sys.argv[1], sys.argv[2:]
def mib(value):
    m = re.fullmatch(r"([0-9.]+)([A-Za-z]*)", str(value or "0"))
    return float(m.group(1)) * {"": 1 / 2**20, "Ki": 1 / 1024, "Mi": 1, "Gi": 1024}[m.group(2)]
totals = {}
for doc in yaml.safe_load_all(open(rendered)):
    if not doc or doc.get("kind") not in ("Deployment", "DaemonSet", "StatefulSet"):
        continue
    spec = doc["spec"]["template"]["spec"]
    request = sum(mib(c.get("resources", {}).get("requests", {}).get("memory")) for c in spec["containers"])
    replicas = doc["spec"].get("replicas", 1)
    if doc["kind"] == "DaemonSet":
        excluded = set()
        for term in spec.get("affinity", {}).get("nodeAffinity", {}).get(
                "requiredDuringSchedulingIgnoredDuringExecution", {}).get("nodeSelectorTerms", []):
            for expr in term.get("matchExpressions", []):
                if expr["key"] == "kubernetes.io/hostname" and expr["operator"] == "NotIn":
                    excluded |= set(expr["values"])
        for node in nodes:
            if node not in excluded:
                totals[node] = totals.get(node, 0) + request
        continue
    node = spec.get("nodeSelector", {}).get("kubernetes.io/hostname")
    if not node:
        sys.exit(f"{doc['kind']} {doc['metadata']['name']} has no hostname nodeSelector; cannot project its node")
    totals[node] = totals.get(node, 0) + request * replicas
for node, total in sorted(totals.items()):
    print(f"--expect-request-mi {node}={total:.0f}")
PY
}

ensure_namespace() {
	kubectl get namespace "$1" >/dev/null 2>&1 || kubectl create namespace "$1" >/dev/null
	kubectl label namespace "$1" julie.ai/purpose="$2" --overwrite >/dev/null
}

# Create a secret with random values unless it exists. Args: ns name key=prefix...
ensure_secret() {
	local namespace=$1 name=$2
	shift 2
	kubectl -n "$namespace" get secret "$name" >/dev/null 2>&1 && return
	local args=()
	for pair in "$@"; do
		args+=("--from-literal=${pair%%=*}=${pair#*=}$(openssl rand -hex 24)")
	done
	kubectl -n "$namespace" create secret generic "$name" "${args[@]}" >/dev/null
}

create_secrets() {
	ensure_secret "$OBS_NS" grafana-admin admin-password=
	ensure_secret "$STAGING_NS" llm-gateway-credentials master-key=sk-
	if ! kubectl -n "$STAGING_NS" get secret julie-credentials >/dev/null 2>&1; then
		local key
		key=$(kubectl -n "$STAGING_NS" get secret llm-gateway-credentials -o jsonpath='{.data.master-key}' | base64 -d)
		kubectl -n "$STAGING_NS" create secret generic julie-credentials --from-literal=gateway-api-key="$key" >/dev/null
	fi
	ensure_secret "$STAGING_NS" julie-mcp-auth token=
	ensure_secret "$STAGING_NS" web-search-mcp-auth token=
	ensure_secret "$STAGING_NS" searxng-auth secret=
	ensure_secret "$STAGING_NS" telegram-mcp-auth token=
	# The staging bot's token comes from @BotFather and must differ from the main bot's.
	if ! kubectl -n "$STAGING_NS" get secret telegram-credentials >/dev/null 2>&1; then
		[[ -n ${TELEGRAM_STAGING_BOT_TOKEN:-} ]] ||
			die "set TELEGRAM_STAGING_BOT_TOKEN to the staging bot's token (or create secret telegram-credentials in $STAGING_NS)"
		local main_token
		main_token=$(kubectl -n "$MAIN_NS" get secret telegram-credentials -o jsonpath='{.data.bot-token}' 2>/dev/null | base64 -d || true)
		[[ $TELEGRAM_STAGING_BOT_TOKEN != "$main_token" ]] ||
			die "TELEGRAM_STAGING_BOT_TOKEN is the main bot's token; two pollers would split its messages"
		kubectl -n "$STAGING_NS" create secret generic telegram-credentials \
			--from-literal=bot-token="$TELEGRAM_STAGING_BOT_TOKEN" >/dev/null
	fi
	# Same persona as the main Julie.
	if kubectl -n "$MAIN_NS" get configmap julie-soul >/dev/null 2>&1; then
		kubectl -n "$MAIN_NS" get configmap julie-soul -o json |
			jq '{apiVersion, kind, data, metadata: {name: .metadata.name, labels: {"julie.ai/copied-from": "julie"}}}' |
			kubectl -n "$STAGING_NS" apply -f - >/dev/null
	fi
}

delete_staging_collections() {
	local port=16333 pid
	kubectl -n "$MAIN_NS" port-forward svc/julie-julie-qdrant "$port:6333" >/dev/null 2>&1 &
	pid=$!
	sleep 3
	for collection in "${STAGING_COLLECTIONS[@]}"; do
		case $collection in julie_staging_*) ;; *) die "refusing to delete non-staging collection $collection" ;; esac
		curl -s -m 10 -X DELETE "http://127.0.0.1:$port/collections/$collection" >/dev/null || true
	done
	kill "$pid" 2>/dev/null || true
	wait "$pid" 2>/dev/null || true
}

down() {
	log "Removing staging Julie ($STAGING_NS)"
	for name in julie telegram julie-web-search searxng llm-gateway; do
		helm -n "$STAGING_NS" uninstall "$name" --wait --timeout 3m >/dev/null 2>&1 || true
	done
	kubectl delete namespace "$STAGING_NS" --wait=true --timeout=3m >/dev/null 2>&1 || true
	log "Removing observability ($OBS_NS)"
	helm -n "$OBS_NS" uninstall observability --wait --timeout 3m >/dev/null 2>&1 || true
	# PVCs are kept by helm (resource-policy: keep); a rollback removes them too.
	kubectl -n "$OBS_NS" delete pvc --all --wait=false >/dev/null 2>&1 || true
	kubectl delete namespace "$OBS_NS" --wait=true --timeout=3m >/dev/null 2>&1 || true
	log "Deleting staging collections from the main Qdrant"
	delete_staging_collections
	log "Main Julie pods"
	kubectl -n "$MAIN_NS" get pods
}

up() {
	local tag=${1:-}
	[[ -n $tag ]] || die "usage: $0 up <image-tag>"
	snapshot_main >"$STATE_DIR/main-before.txt"

	log "Resource check before deploying (projected from rendered manifests)"
	local projection
	projection=$(projected_requests "$tag")
	echo "${projection//--expect-request-mi /  adds requests: }"
	# shellcheck disable=SC2086
	if ! "$GATE" $projection; then
		die "not enough cluster resources for staging; nothing was deployed"
	fi

	trap 'echo; echo "Deployment failed; rolling back." >&2; down; exit 1' ERR
	log "Namespaces and secrets"
	ensure_namespace "$OBS_NS" observability
	ensure_namespace "$STAGING_NS" staging
	create_secrets

	while IFS='|' read -r name namespace chart flags; do
		log "Deploying $name in $namespace"
		# shellcheck disable=SC2086
		helm -n "$namespace" upgrade --install "$name" "$chart" $flags --wait --timeout 10m >/dev/null
	done < <(releases "$tag")
	trap - ERR

	log "Waiting 90s for usage metrics to settle"
	sleep 90
	log "Resource check after deploying (actual usage)"
	local failed=false
	"$GATE" || failed=true
	snapshot_main >"$STATE_DIR/main-after.txt"
	if ! diff -u "$STATE_DIR/main-before.txt" "$STATE_DIR/main-after.txt"; then
		echo "Main Julie pods changed (restart or replacement) during deployment." >&2
		failed=true
	else
		echo "Main Julie pods unchanged: same pods, no restarts."
	fi
	if $failed; then
		echo "Rolling back." >&2
		down
		exit 1
	fi
	log "Staging is up"
	kubectl -n "$STAGING_NS" get pods -o wide
	kubectl -n "$OBS_NS" get pods -o wide
}

plan() {
	local tag=${1:-}
	[[ -n $tag ]] || die "usage: $0 plan <image-tag>"
	local projection
	projection=$(projected_requests "$tag")
	echo "${projection//--expect-request-mi /  adds requests: }"
	# shellcheck disable=SC2086
	"$GATE" $projection
}

status() {
	kubectl -n "$STAGING_NS" get pods -o wide 2>/dev/null || true
	kubectl -n "$OBS_NS" get pods -o wide 2>/dev/null || true
	"$GATE" || true
}

case ${1:-} in
up) up "${2:-}" ;;
plan) plan "${2:-}" ;;
down) down ;;
status) status ;;
*)
	sed -n '2,11p' "$0"
	exit 1
	;;
esac
