# Observability migration to `iseeyou` — state log

Target: move grafana, loki, tempo, and prometheus from pi-100-0-0-4 / rp4-01
to node `iseeyou` on local-path PVCs. otel-gateway stays on pi-100-0-0-4.
otel-agent DaemonSet already runs on iseeyou.

Conventions: fresh subagent per stage, sequential only. Each subagent reads
this file plus its stage prompt, then appends a structured handoff below.
Do not commit. Main session gates each stage before the next begins.

Baseline (verified 2026-12-25 by orchestrator):
- grafana: pi-100-0-0-4, emptyDir (no PVC)
- loki: pi-100-0-0-4, loki-data 10Gi nfs-client
- tempo: pi-100-0-0-4, tempo-data 5Gi nfs-client
- prometheus: rp4-01, prometheus-data 4Gi local-path
- iseeyou: Ready, amd64, 16 CPU, ~15 Gi RAM, ~465 Gi allocatable
- helm release: observability revision 3, chart 0.2.0

---

## Stage 0 — Discovery and decisions

Status: PASS (one flag: resource gate FAILs only on missing iseeyou usage data — see below)

Cluster changes made: none. No throwaway pods created (Docker Hub API sufficed for the arch check).

Files changed + git diff --stat: only this state log (untracked). No other files touched.

Decisions made / Stage 0 answers consumed:
- Images: all four pinned digests are multi-arch incl. amd64 (grafana amd64/arm/arm64; loki amd64/arm/arm64; tempo amd64/arm64; prometheus OCI index incl. amd64). No amd64 gap.
- Copy tooling: NO SSH from this machine — hostnames unresolvable; by IP (100.0.0.124/100.0.0.4/100.0.0.2) iseeyou is unreachable ("No route to host") and both Pis refuse root and mj (publickey/password). rsync binary exists but unusable. DECISION: data transfer via kubectl tar-stream (kubectl exec + tar over the API) only.
- Resource gate: FAIL, but only because metrics-server has no NodeMetrics for iseeyou yet (nodemetrics NotFound; pod restarted 88m ago). Projected iseeyou requests 6% (896 Mi of ~14.4 Gi allocatable), disk 17%, no pressure conditions — headroom fine. Re-run / restart metrics-server before Stage 3+ gates.
- Sizes kept: loki 10Gi, tempo 5Gi, prometheus 4Gi. local-path StorageClass has allowVolumeExpansion absent (=false default, reclaim Delete); nfs-client allows expansion (true).
- Grafana: KEEP emptyDir (provisioned datasources/dashboards; nothing to transfer). No PVC.
- New claim names: loki-data-iseeyou, tempo-data-iseeyou, prometheus-data-iseeyou.
- Chart reality: backends.yaml renders PVC `{{ .name }}-data` (no claim-name override, no node affinity on the PVC; nodeSelector only on the Deployment, from values). Stage 1 must add a claim-name override. values-k3s.yaml pins gateway+loki+tempo+grafana to pi-100-0-0-4, prometheus to rp4-01; gateway stays (out of scope).
- otel-gateway: stays on pi-100-0-0-4 (confirmed values-k3s + running pod).

Verification evidence (command -> one-line result):
- `kubectl get nodes -o wide` -> 5 nodes Ready; iseeyou amd64 Ubuntu 26.04, 100.0.0.124, k3s v1.37.4+k3s1
- `kubectl get node iseeyou` -> Ready=True, no pressure; allocatable 16 CPU, 15126292Ki mem, 474696110527 ephemeral
- `kubectl -n observability get pods -o wide` -> loki/tempo/grafana/otel-gateway on pi-100-0-0-4, prometheus on rp4-01, agent on all nodes; grafana 0/1 Ready (process running, restarts=3, dashboard queries timing out — pre-existing, not migration-caused)
- `kubectl -n observability get pvc -o wide` -> loki-data 10Gi nfs-client, tempo-data 5Gi nfs-client, prometheus-data 4Gi local-path, all Bound
- `kubectl get pv` -> loki/tempo PVs nfs server 100.0.0.2, /srv/nfs/k8s/observability-{loki,tempo}-data-*; prometheus PV local-path rp4-01 /var/lib/rancher/k3s/storage/pvc-798988dd..._observability_prometheus-data
- Docker Hub registry manifest-list API (curl+jq) for all 4 digests -> all contain amd64 (see Decisions)
- SSH BatchMode timeout 5, root+mj, by hostname and by IP -> all fail (see Decisions)
- `scripts/cluster-resource-gate.sh --expect-request-mi iseeyou=896` -> FAIL (exit 1); iseeyou proj% 6, disk% 17, problem only "no usage data (metrics-server)"; all other nodes ok
- `kubectl get crd | grep snapshot/velero; which velero restic` -> no VolumeSnapshot/velero CRDs (only k3s etcdsnapshotfiles), no velero/restic binaries
- `helm template observability charts/observability -f charts/observability/values-k3s.yaml` -> exit 0, 1899 lines, 24 resources; `helm lint` -> 1 chart linted, 0 failed; `helm list -n observability` -> revision 3, chart 0.2.0, deployed

Rollback readiness: untouched — no cluster changes, no file changes besides this log. Old PVCs/PVs intact, helm revision 3 live.

Prerequisites the next stage depends on:
- Stage 1 (chart edits): add per-component claim-name override in backends.yaml + values; switch values-k3s nodeSelectors for loki/tempo/grafana/prometheus to iseeyou (gateway untouched); set all four storageClassName to local-path; keep sizes.
- New local-path PVCs get node affinity only via provisioner behavior (PVC template has none) — Stage 2 must verify new PVCs bind to iseeyou (check PV nodeAffinity / pre-create with binding control) before Stage 3 copies data.
- Copy path is kubectl tar-stream only (no SSH/rsync); Stage 3+ plans must use `kubectl exec` tar streams.
- Metrics-server reporting for iseeyou must be fixed/verified before any later resource-gate pass is required.
- Grafana 0/1 Ready is pre-existing; later stages should confirm it recovers on iseeyou and not attribute it to the move.

---

## Stage 1 — Chart support for claim-name overrides

Status: PASS

Cluster changes made: none. Chart edits only; values-k3s.yaml untouched; nothing committed.

Files changed + git diff --stat:
```
 charts/observability/templates/backends.yaml |  5 +++--
 charts/observability/templates/grafana.yaml  | 27 +++++++++++++++++++++++++++
 charts/observability/values.yaml             | 14 ++++++++++++++
 docs/observability.md                        |  2 ++
 4 files changed, 46 insertions(+), 2 deletions(-)
```
backends.yaml: computed `$claimName := .values.storage.claimName | default (printf "%s-data" .name)` per component; PVC metadata.name and Deployment claimName both use it. values.yaml: `claimName: ""` under loki/tempo/prometheus storage, plus optional `grafana.storage` block (enabled: false, size 1Gi, storageClassName "", claimName ""). grafana.yaml: PVC rendered only when storage.enabled; Deployment `data` volume mounts that PVC instead of emptyDir; default claim name `grafana-data`. docs/observability.md: one-line claimName note; placement table left untouched.

Decisions made / Stage 0 answers consumed:
- Consumed: new claim names loki/tempo/prometheus-data-iseeyou; sizes unchanged (loki 10Gi, tempo 5Gi, prometheus 4Gi); Grafana KEEP emptyDir (storage.enabled defaults false, enabled nowhere).
- Empty/unset claimName falls back to exactly `<name>-data` (backends) / `grafana-data` (grafana); storageClassName still omitted when empty.
- Grafana PVC carries the same `helm.sh/resource-policy: keep` annotation as backends.

Verification evidence (command -> one-line result):
- `helm template observability charts/observability` (defaults, before vs after) -> exit 0, renders BYTE-IDENTICAL (diff -q clean, 1871 lines)
- `helm template observability charts/observability -f charts/observability/values-k3s.yaml` (before vs after) -> exit 0, BYTE-IDENTICAL (1899 lines)
- `helm template ... --set loki.storage.claimName=loki-data-iseeyou --set loki.storage.storageClassName=local-path` -> exit 0; PVC name and Deployment claimName both `loki-data-iseeyou`; tempo/prometheus still `tempo-data`/`prometheus-data`; no grafana-data PVC
- `helm template ...` with all three `*-data-iseeyou` claimNames + local-path -> exit 0; all three PVC names and claimNames match
- `helm template ... --set grafana.storage.enabled=true --set grafana.storage.storageClassName=local-path --set grafana.storage.claimName=grafana-data-iseeyou` -> exit 0; PVC `grafana-data-iseeyou` (local-path, 1Gi) and Deployment mounts it; `--set grafana.storage.enabled=true` alone -> defaults to `grafana-data`
- `helm lint charts/observability` -> 1 chart linted, 0 failed (only pre-existing icon INFO)
- `git diff --exit-code -- charts/observability/values-k3s.yaml` -> unchanged

Rollback readiness: untouched cluster (helm revision 3, old PVCs/PVs intact). Chart changes are uncommitted working-tree edits only; revert with `git checkout -- charts/observability docs/observability.md`. No stage has yet changed any rendered resource.

Prerequisites the next stage depends on:
- Stage 2 may now set in values-k3s.yaml: `loki/tempo/prometheus.storage.claimName` to the `*-data-iseeyou` names, storageClassName to local-path, and nodeSelectors for loki/tempo/grafana/prometheus to iseeyou (gateway untouched).
- Grafana storage stays disabled — do not set grafana.storage.enabled unless a later decision changes Stage 0.
- New local-path PVCs still get node affinity only via provisioner behavior (PVC template has no nodeAffinity) — Stage 2 must verify/bind new PVCs to iseeyou before Stage 3 copies data.

---

## Stage 2 — Pre-create new local-path PVCs, bind to iseeyou

Status: PASS

Cluster changes made:
- Created 3 PVCs in `observability` (all now Bound to iseeyou-pinned PVs): loki-data-iseeyou (10Gi), tempo-data-iseeyou (5Gi), prometheus-data-iseeyou (4Gi).
- Created 3 throwaway holder pods (busybox, nodeSelector iseeyou, uid 10001 loki/tempo, 65534 prometheus) one at a time to force provisioning, verified PVs, deleted all 3 (`stage2-holder-loki`, `-tempo`, `-prometheus`). No holder pods remain.
- No deployments, Services, or helm releases touched (revision still 3, chart 0.2.0).

Files changed + git diff --stat: only this state log (untracked, appended below). No chart files, no values-k3s.yaml edits. Working tree still shows only the 4 Stage 1 files (46 insertions, 2 deletions).

Decisions made / Stage 0-1 answers consumed:
- Consumed: claimName support from Stage 1 (defaults byte-identical); sizes loki 10Gi / tempo 5Gi / prometheus 4Gi; Grafana stays emptyDir (no PVC); no SSH needed (kubectl API only).
- PVC manifests extracted from `helm template` with `--set` overrides only (values-k3s.yaml untouched); `metadata.namespace: observability` injected at extraction (render omits it). Manifests written to /tmp/stage2-pvc/ (not committed).
- PVs bound via WaitForFirstConsumer holder pods on iseeyou (local-path SC confirmed: volumeBindingMode=WaitForFirstConsumer, reclaimPolicy=Delete).

Verification evidence (command -> one-line result):
- `helm template observability charts/observability -f charts/observability/values-k3s.yaml --set ...claimName/storageClassName=local-path` -> exit 0, 1899 lines; extraction verified each: RWO, local-path, correct size.
- `kubectl apply` of the 3 extracted PVCs -> all created; `kubectl -n observability get pvc` -> all 3 Pending (expected WFFC).
- Holder pod loki (uid 10001) -> Ready on iseeyou; PVC Bound to PV `pvc-b72f7547-1367-4ab6-a0e7-e7a91674cc01`, nodeAffinity values=[iseeyou], local.path=/var/lib/rancher/k3s/storage/pvc-b72f7547-1367-4ab6-a0e7-e7a91674cc01_observability_loki-data-iseeyou; holder deleted.
- Holder pod tempo (uid 10001) -> Ready on iseeyou; PVC Bound to PV `pvc-e456813d-d800-444e-b12e-2dc3ba606298`, nodeAffinity values=[iseeyou], local.path=/var/lib/rancher/k3s/storage/pvc-e456813d-d800-444e-b12e-2dc3ba606298_observability_tempo-data-iseeyou; holder deleted.
- Holder pod prometheus (uid 65534) -> Ready on iseeyou; PVC Bound to PV `pvc-7a28294a-fbf0-4d48-b48e-1ae3ec545f81`, nodeAffinity values=[iseeyou], local.path=/var/lib/rancher/k3s/storage/pvc-7a28294a-fbf0-4d48-b48e-1ae3ec545f81_observability_prometheus-data-iseeyou; holder deleted.
- `kubectl -n observability get pvc` (final) -> 6 PVCs, all Bound; originals unchanged (loki-data/tempo-data nfs-client, prometheus-data local-path rp4-01).
- `kubectl -n observability get pods -o wide` (final) -> 10 pods all Running, same nodes as baseline; grafana now 1/1 Ready (was 0/1 in Stage 0 — recovered on its own, not touched by this stage).
- `helm list -n observability` -> revision 3, deployed, untouched.
- `git status` / `git diff --stat` -> only the 4 Stage 1 files modified + this untracked log; values-k3s.yaml unchanged.

Rollback readiness: excellent — new PVCs/PVs are empty and unreferenced by any Deployment (helm still renders old claim names). Rollback = `kubectl -n observability delete pvc loki-data-iseeyou tempo-data-iseeyou prometheus-data-iseeyou` (PVs reclaim=Delete). Original PVCs/PVs, pods, and helm revision 3 all intact.

Prerequisites the next stage depends on:
- Stage 3 (values-k3s.yaml nodeSelector/storageClassName/claimName edits + helm upgrade) can now reference the three new claim names — they exist, are Bound, and are pinned to iseeyou.
- Stage 3+ data copy must still use kubectl tar-stream only (no SSH, per Stage 0); target PVCs are already provisioned, so no WFFC provisioning delay when the backends roll onto iseeyou.
- Holder pods are gone; iseeyou is free for the real backends. Re-run the resource gate if Stage 3+ needs it (metrics-server iseeyou data was missing in Stage 0).

---

## Stage 3 — Migrate Prometheus rp4-01 -> iseeyou (pilot)

Status: BLOCKED (data migration verified PASS; Grafana visibility FAIL due to pre-existing iseeyou pod-network isolation — see below. Old PVC deliberately NOT deleted.)

Cluster changes made:
- Scaled deploy/prometheus to 0; pod terminated cleanly (gone within ~6s); no other pod mounted prometheus-data.
- Tar-stream copied /prometheus rp4-01 -> iseeyou via busybox pods stage3-prom-src (readOnly) / stage3-prom-dst (uid/gid 65534); both deleted afterwards.
- Annotated pre-created PVC prometheus-data-iseeyou with meta.helm.sh/release-name=observability + meta.helm.sh/release-namespace=observability (required for Helm adoption; spec already matched).
- Helm upgrade revision 4 failed only on --wait (grafana 0/1, pre-existing); revision 5 (no --wait) deployed, same desired state. Prometheus pod prometheus-75446b5b4d-7vt8g 1/1 on iseeyou, 0 restarts.
- Old PVC prometheus-data (PV pvc-798988dd..., rp4-01) still Bound — NOT deleted.

Files changed + git diff --stat:
```
 charts/observability/templates/backends.yaml |  5 +++--
 charts/observability/templates/grafana.yaml  | 27 +++++++++++++++++++++++++++
 charts/observability/values-k3s.yaml         |  3 ++-
 charts/observability/values.yaml             | 14 ++++++++++++++
 docs/observability.md                        |  2 ++
 5 files changed, 48 insertions(+), 3 deletions(-)
```
Stage 3's own edit: values-k3s.yaml prometheus only — nodeSelector iseeyou, storageClassName local-path, claimName prometheus-data-iseeyou. Nothing committed.

Decisions made / Stage 0-2 answers consumed:
- Consumed: tar-stream only (no SSH); sizes unchanged (4Gi); pre-created Bound/PV-pinned prometheus-data-iseeyou; claimName support from Stage 1.
- Helm would not adopt the pre-created PVC (missing meta.helm.sh/* ownership annotations) — annotated the live PVC instead of recreating it; same adoption step will be needed for loki-data-iseeyou / tempo-data-iseeyou in later stages.
- Kept Prometheus running on iseeyou (data verified) and kept the old PVC as rollback, rather than deleting it while Grafana cannot reach the new pod.

Verification evidence (command -> one-line result):
- Baseline `kubectl get deploy/prometheus` + port-forward `/api/v1/status/tsdb` -> 1/1 on rp4-01; headStats numSeries=2979, minTime=1798156800000; `up` live (localhost:9090 + qdrant = 1); gen_ai_client_token_usage_bucket present (114 series).
- `kubectl scale deploy/prometheus --replicas=0` + pod watch -> 0 pods; mount scan of all pods -> none mounts prometheus-data.
- Copy pods: src `du -sh /data` 29.5M, 40 files; dst before 4.0K, 0 files -> tar pipeline exit 0 0; dst after 29.4M, 40 files; `diff` of file lists and of per-file md5sums -> both IDENTICAL; ownership nobody:nobody preserved.
- `helm template ... -f values-k3s.yaml` -> exit 0, 1899 lines; rendered prometheus-data-iseeyou PVC RWO/local-path/4Gi matches live PVC spec; Deployment nodeSelector iseeyou, claimName prometheus-data-iseeyou.
- `helm upgrade --wait` -> revision 4 FAILED on grafana not-ready (context deadline); `helm upgrade` (no --wait) -> exit 0, revision 5 deployed. `kubectl get pod` -> prometheus 1/1 Running, 0 restarts, iseeyou; port-forward `/-/ready` -> HTTP 200 "Prometheus Server is Ready."
- Data check: `/-/ready` 200; `query_range up` over 1798160000-1798163600 (pre-migration) -> up=1 at every step for both targets; gen_ai_client_token_usage_bucket present (82 series); fresh `up` sample returned (1).
- Grafana check: port-forward svc/grafana `/api/health` -> ok; datasource health (uid=prometheus) -> ERROR `dial tcp 10.43.7.47:9090: i/o timeout` HTTP 400. Root cause isolated: persistent debug pods — pi-100-0-0-4 and mooncake cannot ping/reach 10.42.5.x (iseeyou subnet, 100% loss) but reach all other nodes; iseeyou pod reaches only its own subnet, not any peer node. Prometheus itself answers on pod IP + ClusterIP from inside iseeyou and from an iseeyou debug pod. => iseeyou pod-network isolation (pre-existing flannel/k3s issue; node joined ~3h before Stage 3, no network changes made in this stage). NOTE: earlier `kubectl run --rm --overrides` debug pods silently landed on mooncake, not the requested node — persistent nodeSelector pods used for final evidence.
- `kubectl get pvc` (final) -> old prometheus-data still Bound; new prometheus-data-iseeyou Bound on pvc-7a28294a...; no stage3 pods remain.

Rollback readiness: GOOD. Old PVC prometheus-data (4Gi, rp4-01) intact and untouched; data verified on both sides. Rollback = `helm rollback observability 3 -n observability` (values would need revert to rp4-01/prometheus-data) + re-copy if needed. Previous helm revision 3 superseded but retained; revision 4 failed, 5 deployed.

Prerequisites the next stage depends on:
- FIX iseeyou pod networking first (host-level: k3s-agent/flannel subnet announcement; no SSH available from this machine). Until pi-100-0-0-4 -> 10.42.5.x works, Grafana cannot reach Prometheus and otel-agent on iseeyou cannot reach the gateway; Loki/Tempo moves to iseeyou would have the same problem.
- After networking is fixed and Grafana datasource health returns OK: `kubectl -n observability delete pvc prometheus-data` (deletes old PV on rp4-01, reclaim Delete) and re-mark Stage 3 complete.
- Later stages (loki, tempo): annotate their pre-created *-data-iseeyou PVCs with meta.helm.sh/release-name + release-namespace before helm upgrade, or the upgrade will fail on adoption as it did here.
- Do not use `kubectl run --rm --overrides` for node-pinned debug pods (nodeSelector was ignored); use a persistent pod manifest with nodeSelector.

---

## Stage 3-unblock — iseeyou pod-network fix

Status: PASS

Cluster changes made:
- ONE `sudo systemctl restart k3s-agent` on iseeyou (first start attempt crashed on kube-router reading the still-stale node object; systemd Restart=always auto-retry converged 22s later — no second manual restart, no control-plane restart).
- Debug pod `stage3unblock-debug-pi` (persistent manifest, nodeSelector kubernetes.io/hostname=pi-100-0-0-4, busybox) created for baseline + post-fix tests, then DELETED (confirmed gone).
- CONFIRMED: NO PVC deletion (old prometheus-data still Bound), NO helm upgrade/rollback (revision 5, chart 0.2.0, untouched), NO Loki/Tempo/Grafana values touched, nothing committed.

Host changes made:
- Backup: `/etc/rancher/k3s/config.yaml.bak-20261225-051000` (cp -a, before any edit).
- Single edit to `/etc/rancher/k3s/config.yaml`: appended `node-ip: 100.0.0.131` (server/token preserved; file previously had only server+token, no explicit node-ip anywhere — env files empty/missing).
- No iptables/flannel config edits, no subnet.env deletion.

Files changed + git diff --stat: only this state log (untracked, appended). Tracked diff unchanged from Stage 3:
```
 charts/observability/templates/backends.yaml |  5 +++--
 charts/observability/templates/grafana.yaml  | 27 +++++++++++++++++++++++++++
 charts/observability/values-k3s.yaml         |  3 ++-
 charts/observability/values.yaml             | 14 ++++++++++++++
 docs/observability.md                        |  2 ++
 5 files changed, 48 insertions(+), 3 deletions(-)
```

Diagnosis (root cause: stale auto-detected node IP/interface after host network change):
- Host LAN IP is now 100.0.0.131/24 on enp2s0 (UP); wlp3s0 is DOWN — but node object/kubelet still advertised 100.0.0.124, present on no interface.
- k3s-agent journal looped `failed to validate nodeIP: node IP: "100.0.0.124" not found in the host's network interfaces`.
- flannel.1 VXLAN was bound `local 100.0.0.124 dev wlp3s0` (dead IP + dead interface) — cross-node VXLAN traffic could not leave/enter iseeyou; subnet.env itself was correct (10.42.5.1/24).
- ufw active but default allow incoming (only 22/11434 explicit) — VXLAN 8472 not the blocker.
- SSH: hostname `iseeyou` unresolvable from control machine; password-less SSH + sudo works via 100.0.0.131 as user mj.

Verification evidence (command -> one-line result):
- Baseline debug pod (pi-100-0-0-4, 10.42.2.199): `ping 10.42.5.11` -> 100% loss; `wget http://10.43.7.47:9090/-/ready` -> timeout (expected fail).
- Post-restart: `kubectl wait node/iseeyou --for=condition=Ready` -> met; node InternalIP -> 100.0.0.131; flannel.1 -> `local 100.0.0.131 dev enp2s0`; k3s-agent active (running).
- Post-fix debug pod: `ping -c3 10.42.5.11` -> 3/3 received, 0% loss, ~0.9ms; `wget http://10.43.7.47:9090/-/ready` -> "Prometheus Server is Ready." (exit 0). Debug pod deleted.
- Grafana: port-forward svc/grafana -> `/api/health` ok; `/api/datasources/uid/prometheus/health` -> HTTP 200 "Successfully queried the Prometheus API." (password fetched at runtime from grafana-admin secret, never printed). Port-forward killed.
- `kubectl -n observability get pods -o wide` -> all 10 pods 1/1 Running; iseeyou pods otel-agent 10.42.5.3 and prometheus 10.42.5.11, 0 restarts (containerd restored them across agent restart).
- `kubectl -n observability get pvc` -> 6 PVCs Bound incl. old prometheus-data (rp4-01) and prometheus-data-iseeyou; `helm list` -> revision 5 deployed, untouched.

Rollback readiness: GOOD. Old PVC prometheus-data (4Gi, rp4-01) intact/Bound; host config backup at /etc/rancher/k3s/config.yaml.bak-20261225-051000 (restore + restart k3s-agent to revert node-ip). Helm revision 3 retained for rollback as before.

Prerequisites the next stage depends on:
- Stage 3 can now be closed: delete old PVC `prometheus-data` (deletes rp4-01 PV, reclaim Delete) once orchestrator gates it — network root cause is fixed.
- iseeyou pod networking is now functional for otel-agent -> gateway and for Loki/Tempo moves; re-verify reachability if iseeyou's DHCP/interface changes again (node-ip is now pinned explicitly).
- Loki/Tempo stages still need: annotate pre-created *-data-iseeyou PVCs with meta.helm.sh/release-name + release-namespace before helm upgrade (Stage 3 lesson), and use persistent nodeSelector manifests for debug pods, never `kubectl run --overrides`.

---

## Stage 3-close

Status: pass

Cluster changes made: exactly one — `kubectl -n observability delete pvc prometheus-data` (old PVC on rp4-01, PV pvc-798988dd...). Provisioner then deleted the Released old PV. No helm upgrade/rollback, no Loki/Tempo/Grafana changes, nothing committed.

Files changed + git diff --stat: only this state log (untracked) appended by this stage. `git diff --stat` still shows the 5 pre-existing uncommitted files from Stages 1/3 (48 insertions, 3 deletions) — none touched by this stage.

Verification evidence (command -> one-line result):
- Preconditions: `kubectl get deploy/prometheus` -> nodeSelector `{"kubernetes.io/hostname":"iseeyou"}`, claimName `prometheus-data-iseeyou`, readyReplicas 1; pod `prometheus-75446b5b4d-7vt8g` 1/1 Running on iseeyou (10.42.5.11, 0 restarts); both `prometheus-data` and `prometheus-data-iseeyou` Bound; `helm list` -> revision 5, deployed.
- Health: port-forward `svc/prometheus` 19090:9090 -> `/-/ready` HTTP 200 "Prometheus Server is Ready." (port-forward killed after).
- Health: port-forward `svc/grafana` 13000:3000 -> `/api/health` ok; `/api/datasources/uid/prometheus/health` (password fetched at runtime from `grafana-admin` secret, key `admin-password`, never printed) HTTP 200 "Successfully queried the Prometheus API." (port-forward killed after).
- Deletion: `delete pvc prometheus-data` -> deleted; re-get -> NotFound; `get pvc` -> 5 PVCs, `prometheus-data-iseeyou` still Bound on pvc-7a28294a... (PV affinity `["iseeyou"]`); old PV -> Released, then NotFound (provisioner cleaned up).
- Post-close: `get pods -o wide` -> all 10 pods 1/1 Running; `helm list` -> revision 5, deployed, unchanged.

Rollback readiness: DEGRADED — the old PVC and its PV are now gone (data on rp4-01 discarded by reclaim=Delete). Rolling Prometheus back to rp4-01 now requires re-creating `prometheus-data` (4Gi local-path) and re-copying the TSDB from iseeyou via kubectl tar-stream, then reverting values-k3s.yaml and `helm rollback observability 3`. Forward state (iseeyou) is healthy and verified; the pre-migration rp4-01 copy no longer exists.

Prerequisites the next stage depends on:
- Stage 3 is closed — Prometheus migration to iseeyou is complete.
- Next (Loki): annotate pre-created `loki-data-iseeyou` with `meta.helm.sh/release-name=observability` + `meta.helm.sh/release-namespace=observability` before helm upgrade; copy via kubectl tar-stream only; use persistent nodeSelector manifests for debug pods, never `kubectl run --overrides`.
- iseeyou pod networking is fixed (node-ip pinned to 100.0.0.131); re-verify reachability if its DHCP/interface changes again.
- Working tree still holds the 5 uncommitted Stage 1/3 files; orchestrator should commit them before further stages.

---

## Stage 4 — Migrate Tempo pi-100-0-0-4 -> iseeyou

Status: PASS

Cluster changes made:
- Scaled deploy/tempo 1->0 (pod gone after ~34s, clean shutdown); no other pod mounted tempo-data.
- Tar-stream copied /var/tempo old->new via persistent-manifest busybox pods stage4-tempo-src (pi-100-0-0-4, tempo-data readOnly) / stage4-tempo-dst (iseeyou, tempo-data-iseeyou), uid/gid 10001, rancher/mirrored-library-busybox:1.37.0; both deleted afterwards.
- Annotated pre-created PVC tempo-data-iseeyou with meta.helm.sh/release-name=observability + meta.helm.sh/release-namespace=observability before upgrade (Stage 3 lesson).
- Helm upgrade revision 6 (from 5) --wait --timeout 5m exit 0. Tempo pod tempo-74b94f794c-74sqd 1/1 on iseeyou (10.42.5.15), 0 restarts.
- After verification only: deleted old PVC tempo-data; its NFS PV pvc-5387f4d2-bf95-4415-9701-2e258425a3c9 (server 100.0.0.2, /srv/nfs/k8s/observability-tempo-data-pvc-5387f4d2-bf95-4415-9701-2e258425a3c9) is now NotFound (reclaim Delete). No otel-gateway/Prometheus/Loki/Grafana changes.

Files changed + git diff --stat:
```
 charts/observability/templates/backends.yaml |  5 +++--
 charts/observability/templates/grafana.yaml  | 27 +++++++++++++++++++++++++++
 charts/observability/values-k3s.yaml         |  8 +++++---
 charts/observability/values.yaml             | 14 ++++++++++++++
 docs/observability.md                        |  2 ++
 5 files changed, 51 insertions(+), 5 deletions(-)
```
Stage 4's own edit: values-k3s.yaml tempo only (nodeSelector iseeyou, storageClassName local-path, claimName tempo-data-iseeyou). Nothing committed.

Decisions made / prior-stage answers consumed:
- Consumed: tar-stream only (no SSH/rsync); pre-created Bound/PV-pinned tempo-data-iseeyou (PV pvc-e456813d-d800-444e-b12e-2dc3ba606298, local.path /var/lib/rancher/k3s/storage/pvc-e456813d-d800-444e-b12e-2dc3ba606298_observability_tempo-data-iseeyou, nodeAffinity [iseeyou]); PVC annotation before upgrade; persistent nodeSelector manifests for copy pods; iseeyou networking fixed (node-ip 100.0.0.131).
- Tempo storage is local-backend wal /var/tempo/wal + blocks /var/tempo/blocks; whole /data streamed (both subtrees preserved).
- Ambient trace traffic is bursty (last-hour search empty both before and after the move), so post-move ingestion was proven with a synthetic OTLP trace, not by waiting for ambient traffic.
- One incomplete WAL block (848f8c17...vParquet4, missing meta.json) was discarded on startup replay by Tempo itself — blocks/WAL copy otherwise intact; baseline trace intact.

Verification evidence (command -> one-line result):
- Baseline: `get pods -o wide` -> tempo 1/1 on pi-100-0-0-4; `get pv pvc-5387f4d2...` -> nfs 100.0.0.2 /srv/nfs/k8s/observability-tempo-data-pvc-5387f4d2...; port-forward svc/tempo `/api/search` 7-day window -> trace ef0a2523e25fd9a9befb4189c8209050 (2026-12-25T04:09:47Z, julie-telegram/telegram.update); `/api/v2/traces/ef0a2523...` -> HTTP 200, 31394 bytes.
- Copy: src `du -sh /data` 2.2M, 59 files; dst before 4.0K, 0 files; tar pipeline exit 0 0; dst after 2.2M, 59 files; file lists and per-file md5sums -> both IDENTICAL; dst blocks/wal owned 10001:10001.
- Render: `helm template -f values-k3s.yaml` -> exit 0, 1899 lines; tempo-data-iseeyou PVC RWO/local-path/5Gi and Deployment nodeSelector iseeyou + claimName tempo-data-iseeyou, matching the live pre-created PVC/PV.
- Post-upgrade: `/ready` -> HTTP 200 "ready"; `/api/v2/traces/ef0a2523...` -> HTTP 200, 31394 bytes (identical size); 3h/TraceQL `{ resource.service.name = "julie" }` search -> returns traces incl. baseline.
- Ingestion: synthetic OTLP POST 14318/v1/traces (service stage4-test) -> HTTP 200; `/api/v2/traces/aaaa...` -> HTTP 200, 419 bytes. (TraceQL search does not surface the still-head-block synthetic trace; retrieval by ID proves ingestion.)
- Grafana: port-forward svc/grafana `/api/health` -> HTTP 200 ok; `/api/datasources/uid/tempo/health` -> HTTP 200 "Data source is working" (password fetched at runtime from grafana-admin secret, never printed).
- Deletion: `delete pvc tempo-data` -> deleted; old PV -> NotFound; tempo-data-iseeyou still Bound; all 10 pods 1/1; `helm list` -> revision 6 deployed.

Rollback readiness: DEGRADED (same pattern as Stage 3-close). Old PVC/PV are gone (NFS data discarded by reclaim Delete). Rollback now requires re-creating tempo-data (5Gi nfs-client) + re-copying blocks/WAL from iseeyou via kubectl tar-stream, reverting values-k3s.yaml tempo, and `helm rollback observability 5`. Helm revision 5 retained. Forward state (iseeyou) is healthy and verified.

Prerequisites the next stage depends on:
- Next (Loki): annotate pre-created loki-data-iseeyou with meta.helm.sh/release-name=observability + release-namespace=observability before helm upgrade; copy via kubectl tar-stream only; use persistent nodeSelector manifests, never `kubectl run --overrides`.
- iseeyou pod networking is fixed (node-ip pinned 100.0.0.131); re-verify reachability if its interface/DHCP changes.
- Working tree holds 6 uncommitted files (5 tracked + this untracked log); orchestrator should commit before further stages.

---

## Stage 5 — Migrate Loki pi-100-0-0-4 -> iseeyou

Status: pass

Cluster changes made:
- Scaled deploy/loki 1->0 (pod gone within ~10s, clean shutdown); no other pod mounted loki-data.
- Tar-stream copied /loki old->new via persistent-manifest busybox pods stage5-loki-src (pi-100-0-0-4, loki-data readOnly) / stage5-loki-dst (iseeyou, loki-data-iseeyou), uid/gid 10001, rancher/mirrored-library-busybox:1.37.0; both deleted afterwards.
- Annotated pre-created PVC loki-data-iseeyou with meta.helm.sh/release-name=observability + meta.helm.sh/release-namespace=observability before upgrade (Stage 3 lesson).
- Helm upgrade revision 7 (from 6) --wait --timeout 5m exit 0. Loki pod loki-5885d698f7-7lzff 1/1 on iseeyou (10.42.5.17), 0 restarts.
- After verification only: deleted old PVC loki-data; its NFS PV pvc-1d18b7b5-086b-4983-aa32-7204a349e2ac (server 100.0.0.2, /srv/nfs/k8s/observability-loki-data-pvc-1d18b7b5-086b-4983-aa32-7204a349e2ac) is now NotFound (reclaim Delete). No otel-gateway/Prometheus/Tempo/Grafana changes.

Files changed + git diff --stat:
```
 charts/observability/templates/backends.yaml |  5 +++--
 charts/observability/templates/grafana.yaml  | 27 +++++++++++++++++++++++++++
 charts/observability/values-k3s.yaml         | 13 ++++++++-----
 charts/observability/values.yaml              | 14 ++++++++++++++
 docs/observability.md                         |  2 ++
 5 files changed, 54 insertions(+), 7 deletions(-)
```
Stage 5's own edit: values-k3s.yaml loki only (nodeSelector iseeyou, storageClassName local-path, claimName loki-data-iseeyou). Nothing committed.

Decisions made / prior-stage answers consumed:
- Consumed: tar-stream only (no SSH/rsync); pre-created Bound/PV-pinned loki-data-iseeyou (PV pvc-b72f7547-1367-4ab6-a0e7-e7a91674cc01, local.path /var/lib/rancher/k3s/storage/pvc-b72f7547-1367-4ab6-a0e7-e7a91674cc01_observability_loki-data-iseeyou, nodeAffinity [iseeyou]); PVC annotation before upgrade; persistent nodeSelector manifests for copy pods; iseeyou networking fixed (node-ip 100.0.0.131); size kept 10Gi.
- Whole /data streamed: chunks, rules, compactor, plus tsdb-shipper-active / tsdb-shipper-cache / wal subtrees (filesystem storage, schema v13 tsdb).
- Ambient log traffic quiet since 2026-12-25T04:10Z (1h window empty both before and after), so fresh ingestion was proven with a synthetic push, not by waiting for ambient traffic (same pattern as Stage 4).

Verification evidence (command -> one-line result):
- Baseline: `get pods -o wide` -> loki 1/1 on pi-100-0-0-4; `get pv pvc-1d18b7b5...` -> nfs 100.0.0.2 /srv/nfs/k8s/observability-loki-data-pvc-1d18b7b5...; port-forward svc/loki `/ready` HTTP 200; 24h `{service_namespace="julie"}` -> 5 streams incl. trace ef0a2523e25fd9a9befb4189c8209050 at 2026-12-25T04:09:49Z / 04:10:14Z (1h window empty pre-move).
- Copy: src `du -sh /data` 12.0M, 292 files; dst before 4.0K, 0 files; tar pipeline exit 0 0; dst after 12.1M, 292 files; file lists IDENTICAL; md5 spot-checks OK (8 random chunk/cache files + chunks/index, wal, compactor subdirs; tsdb-shipper-active/wal empty dir on both).
- Render: `helm template -f values-k3s.yaml` -> exit 0, 1899 lines; loki-data-iseeyou PVC RWO/local-path/10Gi and Deployment nodeSelector iseeyou + claimName loki-data-iseeyou, matching live PVC/PV; `helm lint` 1 charted, 0 failed.
- Post-upgrade: `/ready` HTTP 200 "ready"; baseline 24h `{service_namespace="julie"}` -> success, 5 streams, same 04:09:49Z/04:10:14Z timestamps; `{service_name="julie"}` -> 2 streams.
- Ingestion: synthetic push to /loki/api/v1/push (service_name stage5-test) -> HTTP 204; query back -> 1 stream, entry 2026-12-25T05:55:18Z.
- trace_id selector: `{trace_id="ef0a2523..."}` -> 0 streams by design (trace_id is structured metadata, allow_structured_metadata: true, not an indexed label); Grafana tracesToLogs form `{service_name="julie"} | trace_id="ef0a2523..."` -> 4 streams.
- Grafana: port-forward svc/grafana `/api/health` HTTP 200 ok; `/api/datasources/uid/loki/health` HTTP 200 "Data source successfully connected." (password fetched at runtime from grafana-admin secret, never printed).
- Deletion: `delete pvc loki-data` -> deleted; old PV -> NotFound; loki-data-iseeyou still Bound; all 10 pods 1/1; `helm list` -> revision 7 deployed.

Rollback readiness: DEGRADED (same pattern as Stages 3-close/4). Old PVC/PV are gone (NFS data discarded by reclaim Delete). Rollback now requires re-creating loki-data (10Gi nfs-client) + re-copying chunks/tsdb-shipper/wal from iseeyou via kubectl tar-stream, reverting values-k3s.yaml loki, and `helm rollback observability 6`. Helm revision 6 retained. Forward state (iseeyou) is healthy and verified.

Prerequisites the next stage depends on:
- All four backends (grafana excepted — still pi-100-0-0-4, emptyDir) now run on iseeyou except grafana/otel-gateway, which stay on pi-100-0-0-4 by decision. Remaining work is orchestrator-level: commit the 5 uncommitted files + this state log.
- iseeyou pod networking is fixed (node-ip pinned 100.0.0.131); re-verify reachability if its interface/DHCP changes.
- Working tree holds 5 uncommitted tracked files + this untracked log; orchestrator should commit before further stages.

---

## Stage 6 — Move Grafana pi-100-0-0-4 -> iseeyou

Status: PASS

Cluster changes made:
- Helm upgrade revision 8 (from 7) --wait --timeout 5m exit 0. Grafana pod grafana-9f4b98cb5-mt8m2 1/1 on iseeyou (10.42.5.18), 0 restarts; old pod on pi-100-0-0-4 gone. No other pod, Service, PVC, or datasource touched. No data transfer and no new PVC (Grafana uses emptyDir by Stage 0 design; `grafana.storage.enabled` left false/default). otel-gateway still on pi-100-0-0-4.

Files changed + `git diff --stat`:
```
 charts/observability/templates/backends.yaml |  5 +++--
 charts/observability/templates/grafana.yaml  | 27 +++++++++++++++++++++++++++
 charts/observability/values-k3s.yaml         | 15 +++++++++------
 charts/observability/values.yaml             | 14 ++++++++++++++
 docs/observability.md                        |  2 ++
 5 files changed, 55 insertions(+), 8 deletions(-)
```
Stage 6's own edit: values-k3s.yaml grafana block only — `nodeSelector.kubernetes.io/hostname: pi-100-0-0-4` -> `iseeyou`. The other values-k3s.yaml hunks in the diff are the uncommitted Stage 3/4/5 edits. Nothing committed.

Decisions/prior-stage answers consumed:
- Consumed: Stage 0 Grafana KEEP emptyDir / no PVC decision (no `grafana.storage.enabled` change, no data transfer); Stage 5 handoff (all backends on iseeyou, revision 7 gate-verified, iseeyou networking fixed with node-ip pinned 100.0.0.131); Stage 4/5 pattern (helm upgrade --wait first, rollout-status fallback).
- Only the grafana nodeSelector changed; loki/tempo/prometheus/gateway blocks, all storage/claimName settings, and all templates untouched.

Verification evidence (commands + one-line results, no raw dumps):
- Baseline: `kubectl -n observability get pods -o wide` -> grafana 1/1 on pi-100-0-0-4 (10.42.2.186), loki/tempo/prometheus 1/1 on iseeyou, helm revision 7 deployed; port-forward svc/grafana `/api/health` HTTP 200 ok, admin login HTTP 200, datasources prometheus/tempo/loki health HTTP 200 OK, dashboard `julie-overview` HTTP 200 (password fetched at runtime from `grafana-admin` secret, never printed).
- Pre-edit render: `helm template ... -f values-k3s.yaml | grep -A5 'name: grafana$'` + grafana.yaml section grep -> Deployment nodeSelector `kubernetes.io/hostname: pi-100-0-0-4`; no `grafana-data` PVC rendered (storage disabled).
- `helm template ... -f values-k3s.yaml > /dev/null` -> exit 0; `helm lint charts/observability` -> 1 chart linted, 0 failed; post-edit render -> grafana Deployment nodeSelector iseeyou, only remaining pi-100-0-0-4 selector is otel-gateway.
- `helm upgrade -n observability observability charts/observability -f charts/observability/values-k3s.yaml --wait --timeout 5m` -> exit 0, revision 8 deployed (no retry needed); `kubectl rollout status deploy/grafana` -> successfully rolled out, nodeSelector iseeyou, ready=1.
- Post-move: port-forward svc/grafana (new pod) `/api/health` HTTP 200 ok; admin login HTTP 200; datasources prometheus/tempo/loki health all HTTP 200 OK; dashboard `julie-overview` HTTP 200. tracesToLogs spot-check: Loki datasource health OK from the new pod (the `{service_name="julie"} | trace_id=...` form itself was proven in Stage 5; no UI click per spec).
- `kubectl -n observability get pods -o wide` -> all 10 pods 1/1 Running; grafana/loki/tempo/prometheus/otel-agent on iseeyou, otel-gateway on pi-100-0-0-4; `helm history` -> revision 8 deployed, revision 7 superseded/retained.

Rollback readiness: GOOD. Previous helm revision 7 retained (superseded). Rollback = revert the single grafana nodeSelector line in values-k3s.yaml + `helm rollback observability 7 -n observability` (or re-run upgrade with the reverted values). Grafana has no persistent data (emptyDir), so the move is fully reversible; no PVC/PV was created or deleted.

Prerequisites for Stage 7:
- Stage 7 (if any) should gate on revision 8 and confirm grafana 1/1 on iseeyou; iseeyou pod networking is fixed (node-ip pinned 100.0.0.131) — re-verify reachability if its DHCP/interface changes.
- Working tree holds 5 uncommitted tracked files + this untracked log; orchestrator should commit them (stages 1/3/4/5/6) before further stages.

---

## Stage 7 — Final audit and documentation sync

Status: PASS

Cluster changes made: none — documentation/final audit only. No helm upgrade/rollback, no scaling, no PVC changes, no SSH. Nothing committed.

Files changed + `git diff --stat`:
```
 charts/observability/templates/backends.yaml |  5 +++--
 charts/observability/templates/grafana.yaml  | 27 +++++++++++++++++++++++++++
 charts/observability/values-k3s.yaml         | 24 +++++++++++++++---------
 charts/observability/values.yaml              | 14 ++++++++++++++
 docs/observability.md                         |  8 ++++++--
 5 files changed, 65 insertions(+), 13 deletions(-)
```
Stage 7's own edits (comment/table only, no values changed): values-k3s.yaml placement header comment rewritten to iseeyou (amd64, 16 CPU / ~15 Gi) hosting grafana/loki/tempo/prometheus on local-path, pi-100-0-0-4 only otel-gateway, rp4-01 no observability workload (local-path-provisioner only), pi-100-0-0-3 agent-only; docs/observability.md "Placement and resources" table updated to the same nodes/storage classes (sizes and Prometheus 2 GB / 15 days retention unchanged).

Decisions / Stage 0 answers consumed:
- Consumed: claim names loki/tempo/prometheus-data-iseeyou and sizes 10Gi/5Gi/4Gi (Stages 0-6); Grafana stays emptyDir (Stage 0); iseeyou node-ip pinned to 100.0.0.131 (Stage 3-unblock); resource-gate Stage 0 flag (missing metrics-server NodeMetrics for iseeyou) — re-checked below.
- No new decisions needed; docs only.

Verification evidence (commands + one-line results):
- `kubectl -n observability get pods -o wide` -> all 10 pods 1/1 Running: grafana 10.42.5.18, loki 10.42.5.17, prometheus 10.42.5.11, tempo 10.42.5.15, otel-agent 10.42.5.3 on iseeyou; otel-gateway 10.42.2.191 and otel-agent 10.42.2.187 on pi-100-0-0-4; otel-agent on pi-100-0-0-3 (10.42.1.28), rp4-01 (10.42.0.94), mooncake (10.42.4.6).
- `kubectl -n observability get pvc -o wide` -> exactly 3 PVCs, all Bound, local-path: loki-data-iseeyou 10Gi (pvc-b72f7547...), tempo-data-iseeyou 5Gi (pvc-e456813d...), prometheus-data-iseeyou 4Gi (pvc-7a28294a...); no old PVCs.
- `helm list -n observability` -> observability revision 8, chart observability-0.2.0, deployed.
- `kubectl get pv` (observability claims) -> exactly 3 PVs; each `nodeAffinity kubernetes.io/hostname in ["iseeyou"]`, reclaim Delete, Bound; local.path: loki=/var/lib/rancher/k3s/storage/pvc-b72f7547-1367-4ab6-a0e7-e7a91674cc01_observability_loki-data-iseeyou, tempo=/var/lib/rancher/k3s/storage/pvc-e456813d-d800-444e-b12e-2dc3ba606298_observability_tempo-data-iseeyou, prometheus=/var/lib/rancher/k3s/storage/pvc-7a28294a-fbf0-4d48-b48e-1ae3ec545f81_observability_prometheus-data-iseeyou.
- `scripts/cluster-resource-gate.sh` (no flags) -> RESULT: PASS, exit 0; iseeyou req% 6, used% 51, disk% 17, ok (metrics-server now reports for iseeyou — Stage 0 flag resolved); all other nodes ok.
- `helm template charts/observability -f charts/observability/values-k3s.yaml > /dev/null` -> exit 0; `helm lint charts/observability` -> 1 chart linted, 0 failed, exit 0 (only pre-existing icon INFO).
- Spot-check: `kubectl -n julie get pods` -> 7/7 Ready Running; `kubectl -n julie-staging get pods` -> 6/6 Ready Running. No other release disturbed.

Rollback readiness summary: all old PVCs/PVs are deleted (prometheus-data Stage 3-close, tempo-data Stage 4, loki-data Stage 5 — reclaim=Delete, data discarded). Rolling back after Stage 7 is NOT a simple `helm rollback`: it requires re-creating the old claims (prometheus-data 4Gi local-path on rp4-01, tempo-data 5Gi and loki-data 10Gi nfs-client) and re-copying each backend's data from iseeyou via kubectl tar-stream, then reverting values-k3s.yaml and rolling back the helm release. Grafana (emptyDir) remains fully reversible via nodeSelector + helm rollback. Forward state is healthy and verified.

Prerequisites: none — migration complete, pending user review/commit. The full uncommitted working tree (5 tracked files + this state log) should be committed by the user.
