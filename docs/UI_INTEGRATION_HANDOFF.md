# Kamui Cloud — Frontend Integration Handoff (Phase 16)

**Audience:** the UI agent. Backend remediation on
`feat/mobile-workspace-mvp`. This document maps every implemented service to
its endpoints, permissions and lifecycle states. Contracts live in
`shared/core-openapi.yaml` and `shared/services-openapi.yaml`; use those as
the schema source of truth — this file covers discovery, states and gaps.

## Discovery: what is available

- `GET /healthz` — coordinator reachability.
- `GET /v1/auth/me` — session, user, projects, active project.
- `GET /v1/workers` (admin) or `GET /v1/projects/{id}/workers` (member) —
  real workers with `state` (pending/online/offline/draining/disabled/revoked),
  capabilities and telemetry. Never fabricate GPU fields; `capabilities.gpus`
  carries exactly what the worker reported.
- `GET /v1/scheduler/status` (admin) — queue depth, per-project queue, worker
  states, live assignments and the last 20 placement decisions.

## Services and endpoints

| Service | Endpoints | Permissions | Notes |
|---|---|---|---|
| Workloads (Run) | `/v1/workloads`, `/v1/workloads/{id}` (+cancel, logs, explanation) | workload:read / workload:write per project | Submission supports placement, priority, volumes, artifacts, network profile, health checks |
| Workers | `node join/list/inspect/approve/revoke/drain/enable/share` CLI; REST under `/v1/workers` | admin | Enrollment token shown once |
| Deploy | `/v1/projects/{id}/deployments` + builds, revisions, release, rollback, logs, webhooks | workload:read/write | `GET {dep}` returns `{deployment, revisions, builds, runtime}` — runtime is the live workload snapshot |
| Store | `/v1/projects/{id}/buckets`, `.../objects/{key}` (PUT raw bytes, GET raw bytes, `?metadata=true`) | workload:read/write | Downloads are raw bytes with `X-Checksum-Sha256`; use streaming fetch, not JSON |
| Backup | `/v1/backups*`, `/v1/backup-restores/{restore}`, project backup creation | Admin for metadata and project read or write permissions otherwise | Send `project_id` for project records. Project restore publishes fresh buckets or a new volume and returns a durable operation. Metadata restore and object `mode=export` return `restored_to` relative to coordinator storage. |
| Train | `/v1/projects/{id}/training`, `/collect`, `/metrics`; `/models` | workload:read/write | Metrics come only from the training process; empty until `POST /collect` |
| Infer | `/v1/projects/{id}/inference`, `/stop`, `/restart`, `/proxy/*` | workload:read/write | Coordinator CPU `linear-json` supports GET `/proxy/health`, POST `/proxy/predict`, stop and restart |
| Quotas/SRE | `/v1/projects/{id}/quotas` (PUT needs project:update), `/usage`, `/alerts`, `/v1/alerts/{alr}/events` | project:update for writes | Usage distinguishes allocated vs measured; measured may be null |
| Databases | `/v1/projects/{id}/databases` (create/list/inspect/start/stop/delete) | workload:read/write | PostgreSQL 17. Require project secret `db-{name}-password`. Native recovery targets a different healthy managed instance and returns the new database name. |
| Drop | `/v1/drop/transfers` (+ approve/reject/cancel/content) | any authenticated user | Uploads/downloads are raw bytes; approval gates download |

## Lifecycle states

- Workload: PENDING → QUEUED → ASSIGNED → STARTING → RUNNING → (STOPPING) →
  SUCCEEDED / FAILED / CANCELLED / STOPPED. `queue_reason` explains waiting.
- Deployment candidates start while the current revision keeps serving. Only a ready candidate becomes active. A failed candidate retains its own failed revision state.
- Training: queued → starting → running → succeeded / failed / cancelled.
- Database: starting → running / unhealthy / failed / stopped.
- Transfer: pending → approved → completed / rejected / cancelled / expired.
- Project restore goes from `in_progress` to `succeeded` or `failed`. Inspection and list require project read access. If the restore call returns an error with `X-Kamui-Restore-ID`, use that ID to inspect the result. The list endpoint can recover the ID after a connection loss.

## Error handling

All errors are `{"error": {"code", "message"}}`. Codes used across services:
`invalid_request`, `invalid_workload`, `invalid_placement`, `invalid_policy`,
`conflict`, `quota_exceeded` (HTTP 507), `too_large` (413), `forbidden`,
`not_found`, `unauthorized`, `worker_unauthorized`, `worker_forbidden`,
`enrollment_rejected`, `stale_assignment`, `service_unavailable`,
`scheduler_unavailable`, `proxy_unavailable`, `report_unavailable`,
`artifacts_unavailable`, `deploy_unavailable`, `collect_unavailable`,
`runtime_unavailable`, `routes_unavailable`, `not_implemented` (exit-code 4 in
the CLI).

## Phase 16 integration boundary

Show only capabilities covered by the current acceptance matrix. Train checkpoint resume requires a digest-pinned image that opted into the checkpoint contract. The CPU inference model accepts numeric features and returns a numeric prediction. Display `service_unhealthy` alert records with their actual firing and resolution timestamps. PostgreSQL recovery consumes a verified project archive and creates a new database on an independent destination instance.

Keep remote workspace provisioning, distributed volume and database recovery, destructive restore, one-call database restart, Redis and MySQL management, public domains, additional inference runtimes and GPU execution out of the UI. Unknown utilization remains unknown. Phase 16 remains deferred. See [backend acceptance](BACKEND_ACCEPTANCE.md).

## Examples (illustrative values, not live data)

Deploy inspect: `{"deployment":{"id":"dep-…","state":"running","current_revision":2,"healthy_revision":2},"builds":[…],"revisions":[…],"runtime":{"state":"RUNNING","attempt":1}}`

Scheduler status: `{"queue":{"depth":0,"by_project":{}},"workers":[{"id":"local","state":"online","active_assignments":1}]}`

Quota view: `{"quota":{"max_active_workloads":3},"usage":{"active_workloads":1,"reserved_cpu_millis":500,"reserved_memory_bytes":536870912}}`
