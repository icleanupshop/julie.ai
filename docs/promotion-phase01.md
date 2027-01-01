# Promotion Phase 0 & 1 — Production Codification (2027-01-01)

This document records the Phase 0 backup and Phase 1 codification work done on
2027-01-01. No live objects were changed. No Helm upgrades were run. No data
backups were taken (see "Phase 0 — data backups: deferred").

Preservation rule (from the promotion plan): promoting staging → prod changes
**image tags and code-level chart changes only**. It never copies
`deploy/staging/*.yaml` into prod, and never touches prod's bot token, session
database, Telegram state, or `telegram_history` / `julie_knowledge*` Qdrant
collections.

## What was done

### Phase 0 — Helm-state archive

Archived to `backups/phase0-20270101T071834Z/` (see `backups/latest.txt`):

- For each prod release (`julie`, `julie-web-search`, `llm-gateway`,
  `searxng`, `telegram`): user-supplied values, computed values, history,
  and stored manifest.
- Full object dumps of the `julie` and `julie-staging` namespaces.
- Secret **key inventories only** (values were never read).
- `SHA256SUMS` for the archive.

Known defects in this archive:

- `telegram-manifest.yaml` is 1 byte (empty): the Helm release stores no
  manifest, because prod Telegram is **kubectl-applied from
  `config/telegram-healthcheck.yaml`**, not Helm-managed (no `meta.helm.sh`
  annotations on the live objects; Helm release rev 4 is stale).
- `telegram-values-computed.yaml` shows only user-supplied keys.

### Phase 0 — data backups: deferred (need explicit approval)

Helm rollback restores manifests only — it does **not** restore PVC or Qdrant
data. The following data backups were blocked and **not taken**:

1. Qdrant snapshots of the prod-only collections (`julie_knowledge`,
   `julie_knowledge_conversations`, `telegram_history`) via
   `kubectl port-forward -n julie svc/julie-julie-qdrant 16333:6333` and
   `POST /collections/<name>/snapshots`.
2. Read-only copies of the prod SQLite databases (sessions DB and Telegram
   state DB) via `kubectl exec`.

They will be run only after explicit approval, with the exact commands shown.

### Phase 1 — codified prod values

`deploy/prod/` now holds five value files that reproduce live prod state
when layered over the chart defaults:

| File | Layer after | Renders |
|---|---|---|
| `deploy/prod/julie.yaml` | `charts/julie/values-k3s.yaml` | 13 kinds |
| `deploy/prod/llm-gateway.yaml` | `charts/llm-gateway/values-ollama.yaml` | 3 kinds |
| `deploy/prod/web-search.yaml` | (chart defaults) | 2 kinds |
| `deploy/prod/searxng.yaml` | (chart defaults) | 4 kinds |
| `deploy/prod/telegram.yaml` | (chart defaults) | 4 kinds |

All five `helm template` runs exit 0 with empty stderr. Renders contain no
staging leakage: no `julie_staging`, no `julie-staging`, no `100.0.0.5`,
no `muse-glimmer`, no `environment: staging`. Telemetry is absent (except
`telemetry: false` in the gateway config) because the decision blocks in
`deploy/prod/*.yaml` are commented out.

#### Render vs. live verification (2027-01-01)

Field-by-field comparison of the renders against live objects:

- **MATCH** (all 7 non-Telegram Deployments): image, nodeSelector,
  resources, selector, args, env names.
- **MATCH**: `julie-julie-config` `model.json`; `llm-gateway-config`
  `config.yaml`; all 5 PVC specs (modulo `volumeMode`/`volumeName`, which
  are set by the API server); Telegram ConfigMap `config.json` (semantically
  identical — same fields/values, different key order); Telegram image,
  nodeSelector, resources, args, env names.
- **EXPECTED DIFFS — Telegram only** (chart cannot express live state):
  1. Deployment selector: chart renders `name+instance`, live is
     `component+instance`. Selectors are immutable, so `helm upgrade` of
     the Telegram release with this file **will fail** until the chart is
     fixed. Promote Telegram by bumping the image in
     `config/telegram-healthcheck.yaml` and `kubectl apply` until then.
  2. Service ports: chart renders port `8082` → targetPort `http` (single
     `service.port` drives both); live is port `80` → targetPort `8082`.

## Drift found and reconciled

Live state, not Helm's stored values, was used as the source of truth.

| Area | Helm stored values | Live state | Codified as |
|---|---|---|---|
| `llm-gateway` Ollama `baseURL` | `http://100.0.0.124:11434` | `http://100.0.0.6:11434` (iseeyou) | live (`deploy/prod/llm-gateway.yaml`) |
| Telegram `allow_all_users` | not shown | `true` in live `config.json` | live (`deploy/prod/telegram.yaml`) |
| `julie-julie-sessions` PVC | `storageClassName: ""` (computed) | `local-path`, RWO, on `pi-100-0-0-4` | live (`sessions.storageClassName: local-path`) |
| Telegram Service port | chart `service.port` (8082) | `80` → `8082` | documented as chart limitation |
| Telegram Deployment selector | chart `name+instance` | `component+instance` | documented as Phase 3 blocker |
| Telegram Helm release | rev 4 "deployed" | kubectl-applied, no `meta.helm.sh` annotations | treated as stale; use `config/telegram-healthcheck.yaml` |

## Decisions — locked 2027-01-01

1. **Telemetry in prod: ON, with content capture.** `environment=production`,
   `captureContent: true` in `deploy/prod/{julie,web-search,telegram}.yaml`
   and gateway telemetry in `deploy/prod/llm-gateway.yaml`. This logs
   prompts, responses, and tool payloads to OTel — accepted.
2. **Telegram MCP tool in prod: ON.** `mcp.telegram.enabled: true` with
   endpoint `http://telegram-telegram:8082/mcp` (as in staging).
3. **Model/backend: move prod to Muse.** Gateway now serves
   `muse-glimmer-1.5:30b-128k` from mooncake (`http://100.0.0.5:11434`),
   replacing `qwen3.5:9b` @ iseeyou (`100.0.0.6`). This is the only place
   that change is made.
4. **Prod MCP resources/affinity: staging's.** Requests 25m/32Mi, limits
   500m/256Mi, `nodeSelector: pi-100-0-0-4`; the previous arm64 preference
   is removed.
5. **Prod `allowAllUsers`: ON** (confirmed intended; private chats only).

All five were applied to `deploy/prod/*.yaml` and re-rendered: all exit 0,
no staging leakage (`julie_staging`, `julie-staging`, `environment: staging`,
`100.0.0.6`, `qwen3` all absent), `deployment.environment.name=production`
present in renders, gateway `callbacks: ["otel"]` present. Note: the
Telegram telemetry setting takes effect only when
`config/telegram-healthcheck.yaml` is updated and applied, or when the
chart is fixed and Helm-managed.

### Phase 0 data backups — completed 2027-01-01 (after approval)

- **Qdrant snapshots** (port-forward to `julie-julie-qdrant`): all three
  prod-only collections snapshotted and downloaded; local SHA256 matches
  Qdrant's reported checksums: `julie_knowledge` (140800 bytes,
  `08a3a787…`), `julie_knowledge_conversations` (2244608 bytes,
  `c316d9d4…`), `telegram_history` (69035008 bytes, `d0fd2364…`).
  Staging collections were not touched.
- **SQLite databases**: the agent and Telegram images are fully static
  (no `cp`/`cat` binaries), so copies were taken with a temporary
  read-only alpine pod mounting the same PVCs, then deleted.
  `julie-sessions.db` (208896 bytes) and `telegram-state.db` (16384 bytes)
  both have valid `SQLite format 3` headers. All five files are hashed
  in `backups/phase0-20270101T071834Z/SHA256SUMS`.

## Phase 3 blockers / notes

- Telegram: fix the chart selector (and ideally split Service port vs
  targetPort) before any `helm upgrade` of the Telegram release.
- `julie` agent: sessions PVC is RWO. A rolling update may stall on the
  mount; if so, scale to 0, upgrade, scale to 1. Never use `--force`.
- Staging and prod share one prod Qdrant (`rp4-01`); isolation is by
  collection-name prefix only. Do not copy staging collections into prod
  collection names, and never use `scripts/reset-julie-memory.sh` on prod.
- Promotion order: `julie-web-search` → `llm-gateway` (only if the model
  decision changes it) → `julie` → `telegram` (last, via `kubectl apply`
  until the chart is fixed).

## Phase 2 — dry-runs (2027-01-01, `--dry-run --wait`)

| Release | Result | Would-be revision | Notes |
|---|---|---|---|
| `julie-web-search` | ✅ exit 0 | 3 | Telemetry `production` + capture confirmed in manifest |
| `llm-gateway` | ✅ exit 0 | 9 | `ollama_chat/muse-glimmer-1.5:30b-128k` @ `100.0.0.5:11434`, `callbacks: ["otel"]` |
| `julie` | ✅ exit 0 | 26 | 13 kinds; Telegram MCP env present; `deployment.environment.name=production` on agent + MCP; no staging leakage |
| `searxng` | ✅ exit 0 | 5 | Node unchanged (`pi-100-0-0-3`) |
| `telegram` | ❌ exit 1 (expected) | — | Helm refuses to import kubectl-applied `telegram-telegram-config`: missing `app.kubernetes.io/managed-by` / `meta.helm.sh/*` ownership metadata. (Selector immutability would be next.) Promote Telegram via `kubectl apply` on `config/telegram-healthcheck.yaml` until the chart is fixed and ownership taken over. |

Cluster verified untouched afterwards: revisions still 25/2/8/4/4, all 8
prod pods Running.

## Phase 3 — upgrades (2027-01-01)

| Release | Final state | Incidents / notes |
|---|---|---|
| `julie-web-search` | rev 3 deployed | Clean upgrade; new pod Running on `pi-100-0-0-3`. |
| `llm-gateway` | rev 10 deployed | Rev 9 failed: `kubectl-edit` field-manager conflict on `llm-gateway-config`. Fixed by server-side applying the rendered ConfigMap with `--field-manager=helm --force-conflicts`, then re-upgrading; pod rolled once more so it loaded the Muse config (`100.0.0.5:11434`, `muse-glimmer-1.5:30b-128k`, `callbacks: ["otel"]`). Liveliness HTTP 200. |
| `telegram` | kubectl-applied | Only image bump (`telegram-allowall-20261221235036` → `otel-20261224020805`) + telemetry env added to `config/telegram-healthcheck.yaml`. Selector, Service (80 → 8082), state PVC, `config.json`, secrets untouched. New pod `1/1` on `pi-100-0-0-3`. |
| `julie` | rev 28 deployed | Rev 26/27 failed on startup races: new MCP connected to Telegram before the new Telegram pod was up, then MCP timed out on `http://telegram-telegram:8082/mcp` because the prod Service only exposes port 80. Fixed `mcp.telegram.endpoint` in `deploy/prod/julie.yaml` to `http://telegram-telegram/mcp`. Agent recovered on its own once MCP was Running; final no-op re-upgrade marked rev 28 `deployed`. No data loss; old agent kept serving throughout. |

All 8 prod pods `1/1 Running` at end of Phase 3. No PVC, Secret, or
Qdrant collection was touched; staging was never modified.

## Phase 4 — verification (2027-01-01)

- ✅ End-to-end agent: `POST /ask {"prompt":"Reply with exactly: PING-OK"}`
  → `{"answer":"PING-OK"}` (~10.9s); repeated with `PING-OK-2` → exact
  answer. Confirms prod gateway → Muse @ mooncake path.
- ✅ Qdrant (shared, prod namespace): `julie_knowledge` 0 pts green,
  `julie_knowledge_conversations` 233 pts green, `telegram_history`
  426 pts green — prod memory intact. Staging collections also green.
- ✅ Telemetry flows: Tempo shows `llm-gateway` traces with
  `deployment.environment=production` and `julie-telegram` traces
  (`POST /mcp`, `telegram.update`) with
  `deployment.environment.name=production`. Agent pod carries the
  telemetry env correctly, but the deployed agent image
  (`search-guard-20261118-02`, 2026-11-18) predates the telemetry
  instrumentation (commit `f1a872e`, 2026-12-24) — agent spans are
  currently inert until the agent image is bumped to
  `otel-20261224020805` (or newer). Config is correct; the binary is
  the gap.
- ✅ Staging untouched: 6/6 pods Running, original pod names/ages;
  Helm revisions unchanged (julie 3, web-search 2, llm-gateway 2,
  searxng 1, telegram 3).
- ⚠️ Resource gate: `scripts/cluster-resource-gate.sh` FAILs only on
  `mooncake` — memory in use 77% vs 75% threshold. mooncake hosts the
  Ollama workstation now serving both prod and staging gateways
  (decision 3). Julie's Pi nodes are comfortable (`pi-100-0-0-4`:
  26% requests / 39% used; `pi-100-0-0-3`: 35% / 53%; `rp4-01`:
  26% / 55%). Re-check if Ollama memory climbs.

Telegram bot responsiveness was not tested by sending a message
(unattended); `telegram.update` traces in Tempo show the new pod
polling normally.

## Status

- [x] Phase 0: Helm-state archive captured
- [x] Phase 0: data backups (Qdrant snapshots + SQLite copies)
- [x] Phase 1: `deploy/prod/*.yaml` codified and render-verified
- [x] Phase 1: staging-leakage grep clean
- [x] Phase 2: `helm upgrade --dry-run` — 4/5 pass; Telegram blocked as documented
- [x] Phase 3: real upgrades (web-search → llm-gateway → julie → telegram via kubectl apply)
- [x] Phase 4: verification (smoke test, Qdrant, telemetry, staging, resource gate)
- [ ] Phase 5: rollback — only if needed (not needed)
- [ ] Phase 6: commit `deploy/prod/`, `docs/promotion-phase01.md`, `config/telegram-healthcheck.yaml`
- [ ] Follow-up: bump prod agent image to `otel-20261224020805`+ so telemetry actually emits; migrate Telegram to Helm ownership (fix chart selector + Service port split).
