# marketing-email-service

Standalone Go microservice for marketing campaigns, onboarding email sequences, sender management settings, suppression lists, and user email preference / one-click unsubscribe workflows, split from `ai-workspace-services/accounts`.

## Architecture & Scope

- **Go-only VPS / K3s standalone microservice (NO Cloudflare Worker)**:
  Cloudflare Workers Free lacks native outbound TCP SMTP (`587`/`465`) and Cloudflare Queues, so `marketing-email-service` runs strictly as a standalone Go HTTP + bounded background worker binary in K3s / VPS deployments.
- **Transactional Auth Mail Stays in `accounts`**:
  Registration verification, password recovery, MFA recovery, and account reactivation emails remain permanently in `ai-workspace-services/accounts`.
- **Owned Domains**:
  - Marketing announcement campaigns (`/api/auth/admin/email-campaigns*`)
  - Delivery tracking, retry, acceptance confirmation, and manual dispatch (`/api/auth/admin/email-deliveries*`, `/api/auth/admin/email-dispatch`)
  - Post-registration onboarding sequences (`/api/auth/admin/email-onboarding*`)
  - Bounce/complaint suppressions (`/api/auth/admin/email-suppressions`)
  - Sender identity & footer preview (`/api/auth/admin/email-management*`)
  - User self-service consent & RFC 8058 one-click unsubscribe (`/api/auth/email-preferences`, `/api/auth/email-unsubscribe`)
- **Offline Auth & Shared PostgreSQL**:
  - Verifies access tokens offline via `ACCOUNTS_JWKS_URL` (Ed25519 JWKS) with `JWT_ACCESS_SECRET` (HS256) transition fallback.
  - Enforces root-only authorization on `/api/auth/admin/email-*` and constant-time `INTERNAL_SERVICE_TOKEN` auth on `/api/internal/marketing-email/*`.
  - Reads `users`, `subscriptions`, `network_teams`, `network_team_members`, and `email_blacklist` from the shared PostgreSQL database.
  - Background worker polls every `MARKETING_EMAIL_POLL_INTERVAL` (default `60s`), initializes onboarding step defaults only when missing (querying existing rows first — never blind repeated writes), and serializes per-recipient sends with durable leases.

## Environment Contract

| Variable | Required | Default | Description |
| --- | --- | --- | --- |
| `PORT` / `LISTEN_ADDR` | No | `8080` / `:8080` | HTTP listen address |
| `DATABASE_URL` | Yes (prod) | SQLite local fallback | PostgreSQL DSN (shared `account` DB) |
| `DB_HOST`, `DB_PORT`, `DB_NAME`, `POSTGRES_USER`, `POSTGRES_PASSWORD`, `DB_SSLMODE` | Alt to `DATABASE_URL` | `5432`, `account`, `disable` | Component DB connection settings |
| `MARKETING_EMAIL_SCHEMA_MANAGED` | No | `false` | Skip GORM `AutoMigrate` when schema is externally managed |
| `ACCOUNTS_JWKS_URL` | Yes (prod) | — | JWKS endpoint on `accounts` (`/.well-known/jwks.json`) |
| `JWT_ACCESS_SECRET` | Transition | — | Optional HS256 fallback secret during key migration |
| `INTERNAL_SERVICE_TOKEN` | Yes (internal API) | — | Shared secret for `/api/internal/marketing-email/*` |
| `SMTP_HOST` | Yes (to send) | — | Outbound SMTP relay host |
| `SMTP_PORT` | No | `587` | SMTP port (`465` auto-selects implicit TLS) |
| `SMTP_USERNAME` | Optional | — | SMTP SASL PLAIN username |
| `SMTP_PASSWORD` | Optional | — | SMTP SASL PLAIN password |
| `SMTP_FROM` | Yes (to send) | — | Sender `From` address |
| `SMTP_REPLY_TO` | Optional | — | Optional `Reply-To` address |
| `SMTP_TLS_MODE` | No | `auto` | `auto`, `starttls`, `implicit`, or `none` |
| `SMTP_TIMEOUT` | No | `10s` | Per-connection SMTP timeout |
| `SMTP_INSECURE_SKIP_VERIFY` | No | `false` | Skip TLS certificate verification (dev only) |
| `MARKETING_EMAIL_WORKER_ENABLED` | No | `true` | Enable/disable background campaign & onboarding worker |
| `MARKETING_EMAIL_POLL_INTERVAL` | No | `60s` | Worker poll interval |

## HTTP & Cutover Contract (Traefik / Helm)

`marketing-email-service` preserves the exact external URL paths previously served by `accounts`, allowing zero-downtime Traefik `IngressRoute` path-based cutover:

- **Public / Self-Service**:
  - `GET /api/auth/email-preferences`
  - `PUT /api/auth/email-preferences`
  - `POST /api/auth/email-unsubscribe`
- **Root-Only Admin**:
  - `/api/auth/admin/email-campaigns` and `/api/auth/admin/email-campaigns/*`
  - `/api/auth/admin/email-deliveries/*`
  - `/api/auth/admin/email-dispatch`
  - `/api/auth/admin/email-onboarding` and `/api/auth/admin/email-onboarding/*`
  - `/api/auth/admin/email-suppressions`
  - `/api/auth/admin/email-management` and `/api/auth/admin/email-management/*`
- **Probes & Compatibility**:
  - `GET /healthz` (liveness)
  - `GET /readyz` (readiness, verifies DB connectivity)
  - `GET /api/health`
  - `GET /api/ping`
- **Internal Service API** (`X-Internal-Service-Token`):
  - `POST /api/internal/marketing-email/onboarding/enroll`
  - `POST /api/internal/marketing-email/dispatch`

### Cutover Sequence
1. Deploy `marketing-email-service` Helm release in K3s with `MARKETING_EMAIL_WORKER_ENABLED=false` while `accounts` still runs its legacy worker, verify `/healthz` and `/readyz`.
2. Route `/api/auth/email-preferences`, `/api/auth/email-unsubscribe`, and `/api/auth/admin/email-*` in Traefik to `marketing-email-service` (priority higher than the catch-all `/api/auth` route to `accounts`).
3. Flip `MARKETING_EMAIL_WORKER_ENABLED=true` on `marketing-email-service` and disable the legacy routes/worker on `accounts` (`--disable-legacy-marketing-email-routes`).

## Development & Verification

```bash
go vet ./...
go test -race ./...
CGO_ENABLED=0 go build ./cmd/marketing-email-service
```
