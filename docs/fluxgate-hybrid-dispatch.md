# Fluxgate Hybrid Dispatch & Cutover Guide (`marketing-email-service`)

This document defines the hybrid dispatch architecture pairing the **Cloudflare Workers HTTP edge** (`worker/`, `marketing-email-edge`) with the **VPS/K3s Go standalone service** (`marketing-email-service`) behind **Fluxgate** (`hybrid_proxy`) and **Traefik v3** (`ingress-prod`).

## 1. Execution Split

| Route Group | Primary Executor | Fallback / Origin | Rationale |
| --- | --- | --- | --- |
| `GET/PUT /api/auth/email-preferences`, `POST /api/auth/email-unsubscribe` | CF Worker (`marketing-email-edge`) | Go `marketing-email-service` | Low CPU, short Hyperdrive transaction, edge availability |
| Lightweight admin CRUD (`email-campaigns*`, `email-deliveries*`, `email-onboarding*`, `email-suppressions`, `email-management*`) | CF Worker (`marketing-email-edge`) | Go `marketing-email-service` | Offline Ed25519 JWKS verification + bounded Hyperdrive queries |
| `POST /api/internal/marketing-email/onboarding/enroll` | CF Worker (`marketing-email-edge`) | Go `marketing-email-service` | Single-user signup enrollment (at most 3 delivery rows) |
| `POST /api/auth/admin/email-campaigns/:id/{preview,launch}` | Go `marketing-email-service` (origin-only) | — | Full-table audience scan (up to 10k users) + batch materialization exceeds Workers Free CPU/subrequest/Hyperdrive limits |
| `POST /api/auth/admin/email-onboarding-batch/{preview,send}` | Go `marketing-email-service` (origin-only) | — | Full-table window evaluation + optional immediate SMTP dispatch |
| `POST /api/auth/admin/email-dispatch`, `POST /api/internal/marketing-email/dispatch` | Go `marketing-email-service` (origin-only) | — | Outbound SMTP (`STARTTLS`) and future VPS-side HTTP mail API proxy adapters live strictly on the Go origin |
| Background worker (`EnrollEmailOnboarding` + `DispatchBatch`) | Go `marketing-email-service` | — | Avoids Hyperdrive free-tier daily query exhaustion; serialized via `email_recipient_leases` |

## 2. Health Probes & Fallback Triggers

- **`GET /healthz`** and **`GET /api/health`**:
  - CF Worker returns `200 {"status":"ok","service":"marketing-email-service","executor":"cf-worker","mode":"http-edge"}`.
  - Go origin returns `200 {"status":"ok","service":"marketing-email-service","senderReady":bool,"workerEnabled":bool}`.
- **`GET /readyz`**:
  - CF Worker verifies Hyperdrive PostgreSQL connectivity (`SELECT 1`). If `HYPERDRIVE` is missing or unreachable, it returns **`503`** with response header **`X-Marketing-Fallback: origin-go`**.
  - Go origin pings PostgreSQL (`Store.Ping(2s)`) and returns `503` when unavailable.
- **Defense-in-Depth Origin Fallback**:
  - Even if a heavy or dispatch route accidentally hits the Worker, `worker/` unconditionally returns `503` with `X-Marketing-Fallback: origin-go` without touching SMTP or performing table scans.

## 3. Fluxgate `hybrid_proxy` Routing Template (`accounts.svc.plus`)

### 3.1 Traefik v3 Entry (`IngressRoute` + `TraefikService`)

Route `Host(\`accounts.svc.plus\`)` for `/api/auth/email-preferences`, `/api/auth/email-unsubscribe`, and `PathPrefix(\`/api/auth/admin/email-\`)` at `priority: 250` (above the catch-all `/api/auth` route to `accounts`) through a `TraefikService` failover:

- **Primary**: `fluxgate:8080`
- **Fallback**: `web-saas-marketing-email.web-saas-prod.svc.cluster.local:80` (or VPS upstream)
- **Errors**: `["502-504"]`
- **Important Traefik v3 Constraint**: Do **not** configure `spec.healthCheck` or `spec.failover.service.healthCheck` on ClusterIP `TraefikService` objects; rely on Kubernetes `readinessProbe` (`/healthz`) and `errors.status: ["502-504"]`.

### 3.2 Fluxgate `Fluxgatefile` Site Snippet

```caddyfile
# 1) Heavy audience scans, onboarding batch backfill, and SMTP/mail dispatch:
#    Route directly to the VPS/K3s Go origin.
@marketing_origin_only path /api/auth/admin/email-campaigns/*/preview /api/auth/admin/email-campaigns/*/launch /api/auth/admin/email-onboarding-batch/preview /api/auth/admin/email-onboarding-batch/send /api/auth/admin/email-dispatch /api/internal/marketing-email/dispatch
handle @marketing_origin_only {
    reverse_proxy http://web-saas-marketing-email.web-saas-prod.svc.cluster.local:80
}

# 2) Edge-primary HTTP routes with Fluxgate hybrid_proxy failover to Go origin.
@marketing_dual path /api/auth/email-preferences /api/auth/email-unsubscribe /api/auth/admin/email-campaigns* /api/auth/admin/email-deliveries* /api/auth/admin/email-onboarding* /api/auth/admin/email-suppressions /api/auth/admin/email-management* /api/internal/marketing-email/onboarding/enroll
handle @marketing_dual {
    hybrid_proxy {
        mode weighted_failover
        sticky_key header(Authorization)
        retry_safe_methods GET HEAD OPTIONS

        upstream cf_worker https://marketing-email-edge.<account-subdomain>.workers.dev {
            weight 100
            rewrite_host marketing-email-edge.<account-subdomain>.workers.dev
            header_up X-Forwarded-By fluxgate-hybrid
            connect_timeout 1500ms
            read_timeout 5000ms
            daily_budget 85000
            fallback_on_status 429 500 501 502 503 504 522 524
            fallback_on_header X-Marketing-Fallback=origin-go
        }

        upstream go_origin http://web-saas-marketing-email.web-saas-prod.svc.cluster.local:80 {
            weight 0
            role fallback
            connect_timeout 2000ms
            read_timeout 15000ms
        }
    }
}
```

### 3.3 Safety Rules for Non-Idempotent Methods & Quotas

- Keep `retry_safe_methods GET HEAD OPTIONS`. Non-idempotent `POST`/`PUT` writes are never replayed mid-request across upstreams; passive circuit breaking routes subsequent requests to `go_origin`.
- Set `daily_budget 85000` to keep a `15,000 req/day` safety margin below Workers Free (`100,000 req/day`) for probes and adjacent Workers.

## 4. Least-Privilege Database Isolation

- Create separate PostgreSQL roles for the two execution planes:
  - `marketing_email_edge` (Hyperdrive / Worker): `NOSUPERUSER NOCREATEDB NOCREATEROLE`, `CONNECTION LIMIT 20`, `statement_timeout = '15s'`, zero DDL privileges, read-only column-scoped access to `users` (`uuid, username, email, email_verified_at, role, groups, active, created_at, subscription_valid_from, subscription_valid_until`), `account_quota_states` (`account_uuid, suspend_state`), `network_team_members`, `network_teams`, `subscriptions`, and DML on `email_*` tables only (`email_preference_events` restricted to `SELECT, INSERT`).
  - `marketing_email_go` (VPS/K3s Go service): dedicated runtime role with `MARKETING_EMAIL_SCHEMA_MANAGED=true` in production (migrations applied out-of-band by database `operator`/`postgres`).

## 5. Single-Writer Cutover from `accounts`

Follow strict single-writer ordering to prevent dual background table scans and preserve `accounts` transactional auth mail (`register`, `password reset`, `MFA`):

1. **Schema & Roles**: Verify all `email_*` tables and new onboarding/management columns (`subject_en`, `body_en`, `action_label_en`, `max_age_hours`, `skip_paid_subscribers`, `slack_invite_url`, `slack_invite_expires_at`) are migrated; provision `marketing_email_go` and `marketing_email_edge`.
2. **Deploy Go Service (Worker Dormant)**: Start Go `marketing-email-service` with `MARKETING_EMAIL_SCHEMA_MANAGED=true` and `MARKETING_EMAIL_WORKER_ENABLED=false`. Verify `/healthz` (`senderReady: true`) and `/readyz` (`database: ok`).
3. **Deploy CF Worker & Wire Fluxgate at `0%` Edge Weight**: Deploy `marketing-email-edge` (`worker/`), verify `/healthz` and `/readyz`, and route `@marketing_origin_only` to Go and `@marketing_dual` with `cf_worker` weight `0` / `go_origin` weight `100`.
4. **Cut Over Background Worker (Single-Writer Switch)**:
   - Set `ACCOUNTS_ENABLE_MARKETING_EMAIL_WORKER=false` on `accounts` and wait for rollout completion.
   - Wait at least one lease window (`>= 2 minutes`) so any in-flight `email_recipient_leases` expire cleanly.
   - Enable `MARKETING_EMAIL_WORKER_ENABLED=true` on Go `marketing-email-service`.
5. **Canary CF Worker Edge Traffic**: Ramp Fluxgate `@marketing_dual` weight for `cf_worker` from `0 -> 10 -> 50 -> 100` (`go_origin` weight `0` fallback).
6. **Disable Legacy Routes on `accounts`**: After `48-72 hours` of clean operation, set `ACCOUNTS_ENABLE_LEGACY_MARKETING_EMAIL_ROUTES=false` on `accounts`.

## 6. Rollback Sequence

1. **Edge Rollback (Seconds)**:
   - Set `cf_worker` weight to `0` (`go_origin` weight `100`) in Fluxgate config (hot-reloaded) or scale down Fluxgate so Traefik `TraefikService` falls back on `502-504` directly to Go `marketing-email-service`.
2. **Origin Rollback to `accounts` (Minutes, Single-Writer Preserved)**:
   - Set `MARKETING_EMAIL_WORKER_ENABLED=false` on Go `marketing-email-service` first.
   - Remove the `priority: 250` Traefik `IngressRoute` so `/api/auth/email-*` returns to `accounts` (provided `ACCOUNTS_ENABLE_LEGACY_MARKETING_EMAIL_ROUTES=true` is still active).
   - Re-enable `ACCOUNTS_ENABLE_MARKETING_EMAIL_WORKER=true` on `accounts`.
