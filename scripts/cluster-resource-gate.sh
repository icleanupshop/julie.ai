#!/usr/bin/env bash
# Check that every schedulable node has headroom for Julie staging and observability.
# Exits non-zero when any threshold is exceeded, so callers can refuse or roll back.
#
# Thresholds (per Ready, schedulable node):
#   memory requests <= MAX_MEM_REQUEST_PCT of allocatable
#   memory in use   <= MAX_MEM_USED_PCT    of allocatable
#   root disk used  <= MAX_DISK_USED_PCT   (kubelet starts evicting around 85%)
#   no DiskPressure / MemoryPressure condition
# With --expect-request-mi NODE=MI (repeatable), the projected requests after adding
# MI mebibytes to NODE are checked too, before anything is deployed.
set -euo pipefail

MAX_MEM_REQUEST_PCT=${MAX_MEM_REQUEST_PCT:-80}
MAX_MEM_USED_PCT=${MAX_MEM_USED_PCT:-75}
MAX_DISK_USED_PCT=${MAX_DISK_USED_PCT:-75}

declare -A EXTRA=()
while [[ $# -gt 0 ]]; do
	case $1 in
	--expect-request-mi)
		[[ $# -ge 2 && $2 == *=* ]] || { echo "usage: --expect-request-mi NODE=MI" >&2; exit 2; }
		EXTRA[${2%%=*}]=${2#*=}
		shift 2
		;;
	*) echo "unknown option: $1" >&2; exit 2 ;;
	esac
done

extra_json=$(for node in "${!EXTRA[@]}"; do printf '%s=%s\n' "$node" "${EXTRA[$node]}"; done)

nodes=$(kubectl get nodes -o json)
pods=$(kubectl get pods -A -o json)
usage=$(kubectl top nodes --no-headers 2>/dev/null || true)
stats=""
for node in $(jq -r '.items[] | select(.spec.unschedulable != true) | .metadata.name' <<<"$nodes"); do
	if summary=$(kubectl get --raw "/api/v1/nodes/$node/proxy/stats/summary" 2>/dev/null); then
		stats+="$node $(jq -r '.node.fs | "\(.usedBytes) \(.capacityBytes)"' <<<"$summary")"$'\n'
	fi
done

python3 - "$MAX_MEM_REQUEST_PCT" "$MAX_MEM_USED_PCT" "$MAX_DISK_USED_PCT" \
	<(echo "$nodes") <(echo "$pods") <(echo "$usage") <(echo "$stats") <(echo "$extra_json") <<'EOF'
import json, re, sys
max_req, max_used, max_disk = map(float, sys.argv[1:4])
nodes = json.load(open(sys.argv[4]))["items"]
pods = json.load(open(sys.argv[5]))["items"]
usage_lines = open(sys.argv[6]).read().split("\n")
stats_lines = open(sys.argv[7]).read().split("\n")
extra = dict(l.split("=", 1) for l in open(sys.argv[8]).read().split("\n") if "=" in l)

def mib(value):
    if not value:
        return 0.0
    m = re.fullmatch(r"([0-9.]+)([A-Za-z]*)", value)
    units = {"": 1 / 2**20, "Ki": 1 / 1024, "Mi": 1, "Gi": 1024, "k": 1e3 / 2**20, "M": 1e6 / 2**20, "G": 1e9 / 2**20}
    return float(m.group(1)) * units[m.group(2)]

requests = {}
for pod in pods:
    if pod["status"].get("phase") not in ("Running", "Pending"):
        continue
    node = pod["spec"].get("nodeName")
    for container in pod["spec"]["containers"]:
        requests[node] = requests.get(node, 0) + mib(container.get("resources", {}).get("requests", {}).get("memory"))
used = {}
for line in usage_lines:
    fields = line.split()
    if len(fields) >= 4 and fields[3].endswith("Mi"):
        used[fields[0]] = float(fields[3][:-2])
disk = {}
for line in stats_lines:
    fields = line.split()
    if len(fields) == 3:
        disk[fields[0]] = 100 * int(fields[1]) / int(fields[2])

failed = False
print(f"{'node':14} {'req%':>6} {'proj%':>6} {'used%':>6} {'disk%':>6}  status")
for node in nodes:
    name = node["metadata"]["name"]
    conditions = {c["type"]: c["status"] for c in node["status"]["conditions"]}
    if node["spec"].get("unschedulable") or conditions.get("Ready") != "True":
        print(f"{name:14} {'-':>6} {'-':>6} {'-':>6} {'-':>6}  skipped (not schedulable)")
        continue
    alloc = mib(node["status"]["allocatable"]["memory"])
    req = 100 * requests.get(name, 0) / alloc
    proj = 100 * (requests.get(name, 0) + float(extra.get(name, 0))) / alloc
    use = 100 * used[name] / alloc if name in used else None
    dsk = disk.get(name)
    problems = []
    if proj > max_req:
        problems.append(f"memory requests {proj:.0f}% > {max_req:.0f}%")
    if use is None:
        problems.append("no usage data (metrics-server)")
    elif use > max_used:
        problems.append(f"memory in use {use:.0f}% > {max_used:.0f}%")
    if dsk is None:
        problems.append("no disk stats")
    elif dsk > max_disk:
        problems.append(f"disk {dsk:.0f}% > {max_disk:.0f}%")
    for pressure in ("DiskPressure", "MemoryPressure", "PIDPressure"):
        if conditions.get(pressure) == "True":
            problems.append(pressure)
    failed |= bool(problems)
    fmt = lambda v: "-" if v is None else f"{v:.0f}"
    print(f"{name:14} {req:6.0f} {proj:6.0f} {fmt(use):>6} {fmt(dsk):>6}  {'; '.join(problems) or 'ok'}")
print("RESULT:", "FAIL" if failed else "PASS")
sys.exit(1 if failed else 0)
EOF
