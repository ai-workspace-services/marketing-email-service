# marketing-email-service

Hybrid dual-form microservice for marketing campaigns, onboarding email sequences, sender management settings, suppression lists, and user email preference / one-click unsubscribe workflows, split from `ai-workspace-services/accounts`.

## Hybrid Dual-Form Architecture

- **Cloudflare Workers Primary HTTP Edge (`worker/`, `marketing-email-edge`)**:
  Compatible with **Workers Free**, handling low-latency public self-service endpoints (`/api/auth/email-preferences`, `/api/auth/email-unsubscribe`), lightweight root-only admin CRUD (`/api/auth/admin/email-campaigns*`, `/email-onboarding*`, `/email-suppressions`, `/email-management*`), and single-user onboarding enrollment (`/api/internal/marketing-email/onboarding/enroll`) via Cloudflare Hyperdrive (`marketing_email_edge` least-privilege PostgreSQL role) and offline Ed25519 JWKS verification.
  - The Worker path **never** holds SMTP credentials or external email API keys.
  - Heavy batch scans (`/preview`, `/launch`, `/email-onboarding-batch/*`) and all dispatch routes return `503` with `X-Marketing-Fallback: origin-go` as defense-in-depth and are routed directly to the Go origin by Fluxgate.
- **VPS / K3s Go Standalone Service (`cmd/marketing-email-service`, `internal/marketing/`)**:
  Runs as a standalone Go HTTP + bounded background worker binary in K3s / VPS deployments and serves as both the heavy-path origin and full-surface fallback via Fluxgate `hybrid_proxy`:
  - Owns outbound SMTP (`STARTTLS` / implicit TLS) and the decoupled `Sender` (`EmailSender`) interface for future VPS-side HTTP mail API proxy adapters (e.g., Resend or Gmail REST API).
  - Executes full-table audience targeting (`CollectEmailRecipients`), onboarding batch backfill (`/api/auth/admin/email-onboarding-batch/{preview,send}`), and background reconciliation + lease-serialized dispatch (`EnrollEmailOnboarding` + `DispatchBatch`).
  - Serves as deterministic fallback for all HTTP routes whenever the Cloudflare Worker returns `429`/`5xx`/`522`/`524`, `X-Marketing-Fallback: origin-go`, or hits its Fluxgate `daily_budget`.
- **Transactional Auth Mail Stays in `accounts`**:
  Registration verification, password recovery, MFA recovery, and account reactivation emails remain permanently in `ai-workspace-services/accounts`.

## Owned Domains & Contract

- **Marketing Announcement Campaigns**: `/api/auth/admin/email-campaigns*` (`preview` and `launch` locked to Go origin)
- **Delivery Tracking & Dispatch**: `/api/auth/admin/email-deliveries*`, `/api/auth/admin/email-dispatch`
- **Onboarding Sequences & Batch Backfill**:
  - `/api/auth/admin/email-onboarding` and `/api/auth/admin/email-onboarding/:stepId`
  - Supports bilingual templates (`subjectEn`, `bodyEn`, `actionLabelEn`), enrollment age windows (`maxAgeHours`), and paid/team subscriber skipping (`skipPaidSubscribers`)
  - `/api/auth/admin/email-onboarding-batch/preview` and `/api/auth/admin/email-onboarding-batch/send` (Go origin)
  - Send-time template variables: `{{name}}` (falls back to email local-part) and `{{slack_url}}` (sourced from `slackInviteUrl` when active and unexpired; lines containing `{{slack_url}}` are omitted when empty or expired)
- **Bounce/Complaint Suppressions**: `/api/auth/admin/email-suppressions`
- **Sender Identity, Footer Preview & Slack Invite Settings**: `/api/auth/admin/email-management*` (`slackInviteUrl`, `slackInviteExpiresAt`)
- **User Self-Service Consent & RFC 8058 One-Click Unsubscribe**: `/api/auth/email-preferences`, `/api/auth/email-unsubscribe`

## Environment Contract (Go Service)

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

## HTTP Endpoints & Routing

- **Probes & Compatibility**:
  - `GET /healthz` (liveness; Worker returns `executor: "cf-worker"`, Go returns `senderReady`/`workerEnabled`)
  - `GET /readyz` (readiness, verifies DB/Hyperdrive connectivity; Worker returns `503` + `X-Marketing-Fallback: origin-go` on failure)
  - `GET /api/health`
  - `GET /api/ping`
- **Public / Self-Service** (CF Worker primary, Go fallback):
  - `GET /api/auth/email-preferences`
  - `PUT /api/auth/email-preferences`
  - `POST /api/auth/email-unsubscribe`
- **Root-Only Admin**:
  - Lightweight CRUD (CF Worker primary, Go fallback): `/api/auth/admin/email-campaigns`, `PUT /api/auth/admin/email-campaigns/:campaignId`, `POST .../cancel`, `GET .../deliveries`, `POST /api/auth/admin/email-deliveries/:deliveryId/{retry,confirm-accepted}`, `/api/auth/admin/email-onboarding*`, `/api/auth/admin/email-suppressions`, `/api/auth/admin/email-management*`
  - Heavy scans & dispatch (Go origin only): `POST /api/auth/admin/email-campaigns/:campaignId/{preview,launch}`, `POST /api/auth/admin/email-onboarding-batch/{preview,send}`, `POST /api/auth/admin/email-dispatch`
- **Internal Service API** (`X-Internal-Service-Token`):
  - `POST /api/internal/marketing-email/onboarding/enroll` (CF Worker primary, Go fallback)
  - `POST /api/internal/marketing-email/dispatch` (Go origin only)

See [docs/fluxgate-hybrid-dispatch.md](docs/fluxgate-hybrid-dispatch.md) for the Fluxgate `hybrid_proxy` routing template, Hyperdrive least-privilege isolation, single-writer cutover from `accounts`, and rollback procedure.

## Development & Verification

### Go Service

```bash
gofmt -l cmd internal
go build ./...
go vet ./...
go test -v ./... -count=1
```

### Cloudflare Worker (`worker/`)

```bash
cd worker
npm install
npm run typecheck
npm test
```
