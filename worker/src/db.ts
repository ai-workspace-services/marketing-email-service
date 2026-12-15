import { Client } from "pg";
import { generateOpaqueToken, sha256Hex } from "./auth.ts";
import type {
  AccountUser,
  EmailCampaign,
  EmailDelivery,
  EmailManagementSettings,
  EmailOnboardingStep,
  EmailPreferenceTokenRecord,
  EmailPreferences,
  EmailSuppression,
  NetworkTeam,
  SubscriptionRecord,
  WorkerEnv,
} from "./types.ts";
import {
  EMAIL_CONSENT_POLICY_VERSION,
  HttpError,
  defaultOnboardingSteps,
  isReadOnlyAccount,
  validateEmailCampaign,
  validateEmailManagementSettings,
  validateOnboardingStep,
} from "./validation.ts";

export interface MarketingStore {
  ping(): Promise<void>;
  lookupUserById(userId: string): Promise<AccountUser | null>;
  getNetworkMembership(userId: string): Promise<{ userId: string; teamId: string }>;
  listNetworkTeams(): Promise<NetworkTeam[]>;
  listSubscriptionsByUser(userId: string): Promise<SubscriptionRecord[]>;
  referralExtensionEnd(subscriptionId: string): Promise<string | null>;

  getEmailPreferences(userId: string): Promise<EmailPreferences>;
  saveEmailPreferences(userId: string, prefs: EmailPreferences, source: string): Promise<EmailPreferences>;
  unsubscribeEmail(userId: string, source: string): Promise<void>;
  issueEmailPreferenceToken(userId: string, email: string, purpose: string): Promise<string>;
  resolveEmailPreferenceToken(token: string, purpose: string): Promise<EmailPreferenceTokenRecord | null>;

  getEmailManagementSettings(): Promise<EmailManagementSettings>;
  saveEmailManagementSettings(
    settings: EmailManagementSettings,
    actor: string,
  ): Promise<EmailManagementSettings>;

  listEmailCampaigns(): Promise<EmailCampaign[]>;
  getEmailCampaign(id: string): Promise<EmailCampaign | null>;
  createEmailCampaign(
    campaign: Pick<EmailCampaign, "kind" | "subject" | "body" | "actionLabel" | "actionUrl" | "audience" | "deliveryMode">,
    actor: string,
  ): Promise<EmailCampaign>;
  saveEmailCampaign(
    campaign: Pick<EmailCampaign, "id" | "version" | "kind" | "subject" | "body" | "actionLabel" | "actionUrl" | "audience" | "deliveryMode">,
  ): Promise<EmailCampaign>;
  cancelEmailCampaign(id: string): Promise<void>;
  emailDeliveryStats(campaignId: string): Promise<Record<string, number>>;
  listEmailDeliveries(campaignId: string): Promise<EmailDelivery[]>;
  retryEmailDelivery(id: string, acknowledgeUnknown: boolean): Promise<void>;
  confirmEmailAcceptance(id: string): Promise<void>;

  listOnboardingSteps(): Promise<EmailOnboardingStep[]>;
  saveOnboardingStep(step: EmailOnboardingStep, actor: string): Promise<void>;

  listEmailSuppressions(): Promise<EmailSuppression[]>;
  putEmailSuppression(email: string, reason: string, actor: string): Promise<void>;

  insertEmailDeliveries(rows: EmailDelivery[]): Promise<number>;
}

export type StoreFactory = (env: WorkerEnv) => MarketingStore;

function toISO(val: Date | string | null | undefined): string {
  if (!val) return new Date(0).toISOString();
  if (val instanceof Date) return val.toISOString();
  const d = new Date(val);
  return Number.isNaN(d.getTime()) ? new Date(0).toISOString() : d.toISOString();
}

function toNullableISO(val: Date | string | null | undefined): string | null {
  if (!val) return null;
  if (val instanceof Date) return val.toISOString();
  const d = new Date(val);
  return Number.isNaN(d.getTime()) ? null : d.toISOString();
}

function toNumber(val: number | string | null | undefined): number {
  if (typeof val === "number") return val;
  if (typeof val === "string") {
    const n = Number.parseInt(val, 10);
    return Number.isFinite(n) ? n : 0;
  }
  return 0;
}

export async function withPgClient<T>(
  env: WorkerEnv,
  fn: (client: Client) => Promise<T>,
): Promise<T> {
  const conn = env.HYPERDRIVE?.connectionString?.trim();
  if (!conn) {
    throw new HttpError(503, "database_not_configured", "Hyperdrive database binding not configured", true);
  }
  for (let attempt = 0; attempt < 2; attempt++) {
    const client = new Client({ connectionString: conn });
    try {
      await client.connect();
    } catch {
      await client.end().catch(() => {});
      if (attempt === 0) continue;
      throw new HttpError(503, "database_unavailable", "Database unavailable", true);
    }
    try {
      return await fn(client);
    } catch (err) {
      if (err instanceof HttpError) throw err;
      throw new HttpError(503, "database_unavailable", "Database query failed", true);
    } finally {
      await client.end().catch(() => {});
    }
  }
  throw new HttpError(503, "database_unavailable", "Database unavailable", true);
}

async function withPgTx<T>(env: WorkerEnv, fn: (client: Client) => Promise<T>): Promise<T> {
  return withPgClient(env, async (client) => {
    await client.query("BEGIN");
    try {
      const result = await fn(client);
      await client.query("COMMIT");
      return result;
    } catch (err) {
      await client.query("ROLLBACK").catch(() => {});
      throw err;
    }
  });
}

export class PgMarketingStore implements MarketingStore {
  private readonly env: WorkerEnv;

  constructor(env: WorkerEnv) {
    this.env = env;
  }

  async ping(): Promise<void> {
    await withPgClient(this.env, async (client) => {
      await client.query("SELECT 1");
    });
  }

  async lookupUserById(userId: string): Promise<AccountUser | null> {
    const id = userId.trim();
    if (!id) return null;
    return withPgClient(this.env, async (client) => {
      const res = await client.query<{
        id: string;
        name: string;
        email: string;
        email_verified: boolean;
        role: string;
        groups_raw: string;
        active: boolean;
        created_at: Date | string;
        subscription_valid_from: Date | string | null;
        subscription_valid_until: Date | string | null;
      }>(
        `SELECT uuid::text AS id,
                coalesce(username, '') AS name,
                coalesce(email, '') AS email,
                (email_verified_at IS NOT NULL) AS email_verified,
                coalesce(role, 'user') AS role,
                coalesce(groups::text, '[]') AS groups_raw,
                coalesce(active, true) AS active,
                created_at,
                subscription_valid_from,
                subscription_valid_until
         FROM users
         WHERE uuid::text = $1
         LIMIT 1`,
        [id],
      );
      const row = res.rows[0];
      if (!row) return null;

      let groups: string[] = [];
      try {
        const parsed = JSON.parse(row.groups_raw);
        if (Array.isArray(parsed)) {
          groups = parsed.map((v) => String(v));
        }
      } catch {
        groups = [];
      }

      let suspended = false;
      try {
        const qRes = await client.query<{ suspend_state: string | null }>(
          `SELECT suspend_state FROM account_quota_states WHERE account_uuid::text = $1 LIMIT 1`,
          [row.id],
        );
        suspended = (qRes.rows[0]?.suspend_state ?? "").trim().toLowerCase() === "suspended";
      } catch {
        suspended = false;
      }

      const role = row.role.trim() || "user";
      return {
        id: row.id.trim(),
        name: row.name.trim(),
        email: row.email.trim().toLowerCase(),
        role,
        groups,
        active: Boolean(row.active),
        suspended,
        emailVerified: Boolean(row.email_verified),
        readOnly: isReadOnlyAccount(role, groups),
        createdAt: toISO(row.created_at),
        subscriptionValidFrom: toNullableISO(row.subscription_valid_from),
        subscriptionValidUntil: toNullableISO(row.subscription_valid_until),
      };
    });
  }

  async getNetworkMembership(userId: string): Promise<{ userId: string; teamId: string }> {
    return withPgClient(this.env, async (client) => {
      const res = await client.query<{ team_id: string | null }>(
        `SELECT coalesce(team_id, '') AS team_id FROM network_team_members WHERE user_uuid::text = $1 LIMIT 1`,
        [userId.trim()],
      );
      return {
        userId: userId.trim(),
        teamId: (res.rows[0]?.team_id ?? "").trim(),
      };
    });
  }

  async listNetworkTeams(): Promise<NetworkTeam[]> {
    return withPgClient(this.env, async (client) => {
      const res = await client.query<{
        id: string;
        name: string;
        valid_from: Date | string;
        valid_until: Date | string;
        active: boolean;
      }>(`SELECT id, name, valid_from, valid_until, active FROM network_teams ORDER BY id`);
      return res.rows.map((r) => ({
        id: r.id,
        name: r.name,
        validFrom: toISO(r.valid_from),
        validUntil: toISO(r.valid_until),
        active: Boolean(r.active),
      }));
    });
  }

  async listSubscriptionsByUser(userId: string): Promise<SubscriptionRecord[]> {
    return withPgClient(this.env, async (client) => {
      const res = await client.query<{
        id: string;
        kind: string;
        status: string;
        meta: Record<string, unknown> | string | null;
      }>(
        `SELECT uuid::text AS id, kind, status, meta FROM subscriptions WHERE user_uuid::text = $1 ORDER BY created_at DESC`,
        [userId.trim()],
      );
      return res.rows.map((r) => {
        let meta: Record<string, unknown> = {};
        if (r.meta && typeof r.meta === "object") {
          meta = r.meta;
        } else if (typeof r.meta === "string" && r.meta.trim()) {
          try {
            meta = JSON.parse(r.meta) as Record<string, unknown>;
          } catch {
            meta = {};
          }
        }
        return {
          id: r.id,
          userId: userId.trim(),
          kind: r.kind,
          status: r.status,
          meta,
        };
      });
    });
  }

  async referralExtensionEnd(subscriptionId: string): Promise<string | null> {
    return withPgClient(this.env, async (client) => {
      try {
        const res = await client.query<{ end_at: Date | string | null }>(
          `SELECT (p.base_end + COALESCE(e.days,0) * interval '1 day') AS end_at
           FROM public.subscriptions s
           CROSS JOIN LATERAL (
             SELECT MAX(fi.service_period_end) AS base_end
             FROM public.finance_invoices fi JOIN public.finance_payments fp ON fp.invoice_id=fi.id
             WHERE fi.subscription_uuid=s.uuid AND fi.provider='stripe' AND fp.provider='stripe'
               AND (fi.description IN ('Verified XConnect subscription invoice','Verified XConnect inviter subscription invoice')
                    OR EXISTS(SELECT 1 FROM public.referral_verified_invoices proof WHERE proof.invoice_id=fi.id))
               AND fi.service_period_start IS NOT NULL AND fi.service_period_end > fi.service_period_start
               AND NOT EXISTS(SELECT 1 FROM public.finance_refunds fr WHERE fr.payment_id=fp.id)
               AND NOT EXISTS(SELECT 1 FROM public.referral_payment_risks rk WHERE rk.provider_invoice_id=fi.provider_invoice_id)
           ) p
           CROSS JOIN LATERAL (
             SELECT COALESCE(SUM(days),0) AS days FROM public.subscription_extension_ledger
             WHERE subscription_uuid=s.uuid AND status='applied'
           ) e
           WHERE s.uuid::text=$1`,
          [subscriptionId.trim()],
        );
        return toNullableISO(res.rows[0]?.end_at);
      } catch {
        // marketing_email_edge role intentionally omits finance_* privileges; fall back to subscription meta.expiresAt.
        return null;
      }
    });
  }

  async getEmailPreferences(userId: string): Promise<EmailPreferences> {
    return withPgClient(this.env, async (client) => {
      const res = await client.query<{
        product_updates: boolean;
        tutorials: boolean;
        offers: boolean;
        frequency: string;
        version: number | string;
      }>(
        `SELECT product_updates, tutorials, offers, frequency, version
         FROM email_preferences
         WHERE user_id = $1
         LIMIT 1`,
        [userId],
      );
      const row = res.rows[0];
      if (!row) {
        return {
          productUpdates: false,
          tutorials: false,
          offers: false,
          frequency: "monthly",
          version: 0,
        };
      }
      return {
        productUpdates: Boolean(row.product_updates),
        tutorials: Boolean(row.tutorials),
        offers: Boolean(row.offers),
        frequency: row.frequency,
        version: toNumber(row.version),
      };
    });
  }

  async saveEmailPreferences(
    userId: string,
    prefs: EmailPreferences,
    source: string,
  ): Promise<EmailPreferences> {
    if (prefs.frequency !== "monthly" && prefs.frequency !== "important") {
      throw new HttpError(400, "invalid_request", "invalid email frequency");
    }
    const now = new Date().toISOString();
    const nextVersion = prefs.version + 1;
    return withPgTx(this.env, async (client) => {
      let rowCount = 0;
      if (prefs.version === 0) {
        const res = await client.query(
          `INSERT INTO email_preferences (user_id, product_updates, tutorials, offers, frequency, version, updated_at)
           VALUES ($1, $2, $3, $4, $5, $6, $7)
           ON CONFLICT (user_id) DO NOTHING`,
          [userId, prefs.productUpdates, prefs.tutorials, prefs.offers, prefs.frequency, nextVersion, now],
        );
        rowCount = res.rowCount ?? 0;
      } else {
        const res = await client.query(
          `UPDATE email_preferences
           SET product_updates = $1, tutorials = $2, offers = $3, frequency = $4, version = $5, updated_at = $6
           WHERE user_id = $7 AND version = $8`,
          [prefs.productUpdates, prefs.tutorials, prefs.offers, prefs.frequency, nextVersion, now, userId, prefs.version],
        );
        rowCount = res.rowCount ?? 0;
      }
      if (rowCount !== 1) {
        throw new HttpError(409, "email_preference_conflict", "email preferences changed; reload and try again");
      }
      const saved: EmailPreferences = {
        productUpdates: prefs.productUpdates,
        tutorials: prefs.tutorials,
        offers: prefs.offers,
        frequency: prefs.frequency,
        version: nextVersion,
      };
      await client.query(
        `INSERT INTO email_preference_events (id, user_id, source, policy_version, preferences, created_at)
         VALUES ($1, $2, $3, $4, $5, $6)`,
        [crypto.randomUUID(), userId, source, EMAIL_CONSENT_POLICY_VERSION, JSON.stringify(saved), now],
      );
      return saved;
    });
  }

  async unsubscribeEmail(userId: string, source: string): Promise<void> {
    const now = new Date().toISOString();
    await withPgTx(this.env, async (client) => {
      await client.query(
        `INSERT INTO email_preferences (user_id, product_updates, tutorials, offers, frequency, version, updated_at)
         VALUES ($1, false, false, false, 'monthly', 1, $2)
         ON CONFLICT (user_id) DO UPDATE SET
           product_updates = false,
           tutorials = false,
           offers = false,
           version = email_preferences.version + 1,
           updated_at = EXCLUDED.updated_at`,
        [userId, now],
      );
      await client.query(
        `INSERT INTO email_preference_events (id, user_id, source, policy_version, preferences, created_at)
         VALUES ($1, $2, $3, $4, $5, $6)`,
        [
          crypto.randomUUID(),
          userId,
          source,
          EMAIL_CONSENT_POLICY_VERSION,
          '{"productUpdates":false,"tutorials":false,"offers":false}',
          now,
        ],
      );
    });
  }

  async issueEmailPreferenceToken(userId: string, email: string, purpose: string): Promise<string> {
    if (purpose !== "preferences" && purpose !== "unsubscribe") {
      throw new HttpError(401, "invalid_token", "invalid or expired email preference link");
    }
    const token = generateOpaqueToken();
    const hash = await sha256Hex(token);
    const ttlMs = (purpose === "unsubscribe" ? 180 : 30) * 24 * 3600 * 1000;
    const expiresAt = new Date(Date.now() + ttlMs).toISOString();
    await withPgClient(this.env, async (client) => {
      await client.query(
        `INSERT INTO email_preference_tokens (hash, user_id, email, purpose, expires_at)
         VALUES ($1, $2, $3, $4, $5)`,
        [hash, userId, email.trim().toLowerCase(), purpose, expiresAt],
      );
    });
    return token;
  }

  async resolveEmailPreferenceToken(
    token: string,
    purpose: string,
  ): Promise<EmailPreferenceTokenRecord | null> {
    if (token.length !== 43) return null;
    const hash = await sha256Hex(token);
    const now = new Date().toISOString();
    return withPgClient(this.env, async (client) => {
      const res = await client.query<{
        hash: string;
        user_id: string;
        email: string;
        purpose: string;
        expires_at: Date | string;
      }>(
        `SELECT hash, user_id, email, purpose, expires_at
         FROM email_preference_tokens
         WHERE hash = $1 AND purpose = $2 AND expires_at > $3
         LIMIT 1`,
        [hash, purpose, now],
      );
      const row = res.rows[0];
      if (!row) return null;
      return {
        hash: row.hash,
        userId: row.user_id,
        email: row.email,
        purpose: row.purpose,
        expiresAt: toISO(row.expires_at),
      };
    });
  }

  async getEmailManagementSettings(): Promise<EmailManagementSettings> {
    return withPgClient(this.env, async (client) => {
      const res = await client.query<{
        version: number | string;
        company_name: string;
        postal_address: string;
        contact_email: string;
        console_url: string;
        slack_invite_url: string;
        slack_invite_expires_at: Date | string | null;
      }>(
        `SELECT version, company_name, postal_address, contact_email, console_url, slack_invite_url, slack_invite_expires_at
         FROM email_management_settings
         WHERE id = 'default'
         LIMIT 1`,
      );
      const row = res.rows[0];
      if (!row) {
        return {
          version: 0,
          companyName: "",
          postalAddress: "",
          contactEmail: "",
          consoleUrl: "",
          slackInviteUrl: "",
          slackInviteExpiresAt: null,
        };
      }
      return {
        version: toNumber(row.version),
        companyName: row.company_name,
        postalAddress: row.postal_address,
        contactEmail: row.contact_email,
        consoleUrl: row.console_url,
        slackInviteUrl: row.slack_invite_url ?? "",
        slackInviteExpiresAt: toNullableISO(row.slack_invite_expires_at),
      };
    });
  }

  async saveEmailManagementSettings(
    settings: EmailManagementSettings,
    actor: string,
  ): Promise<EmailManagementSettings> {
    const validated = validateEmailManagementSettings(settings);
    if (validated.error || !validated.value) {
      throw new HttpError(400, "invalid_settings", validated.error ?? "invalid settings");
    }
    const clean = validated.value;
    const now = new Date().toISOString();
    const nextVersion = clean.version + 1;
    await withPgTx(this.env, async (client) => {
      let rowCount = 0;
      if (clean.version === 0) {
        const res = await client.query(
          `INSERT INTO email_management_settings
           (id, version, company_name, postal_address, contact_email, console_url, slack_invite_url, slack_invite_expires_at, updated_by, updated_at)
           VALUES ('default', $1, $2, $3, $4, $5, $6, $7, $8, $9)
           ON CONFLICT (id) DO NOTHING`,
          [
            nextVersion,
            clean.companyName,
            clean.postalAddress,
            clean.contactEmail,
            clean.consoleUrl,
            clean.slackInviteUrl,
            clean.slackInviteExpiresAt,
            actor,
            now,
          ],
        );
        rowCount = res.rowCount ?? 0;
      } else {
        const res = await client.query(
          `UPDATE email_management_settings
           SET version = $1, company_name = $2, postal_address = $3, contact_email = $4,
               console_url = $5, slack_invite_url = $6, slack_invite_expires_at = $7,
               updated_by = $8, updated_at = $9
           WHERE id = 'default' AND version = $10`,
          [
            nextVersion,
            clean.companyName,
            clean.postalAddress,
            clean.contactEmail,
            clean.consoleUrl,
            clean.slackInviteUrl,
            clean.slackInviteExpiresAt,
            actor,
            now,
            clean.version,
          ],
        );
        rowCount = res.rowCount ?? 0;
      }
      if (rowCount !== 1) {
        throw new HttpError(409, "email_preference_conflict", "email preferences changed; reload and try again");
      }
    });
    return { ...clean, version: nextVersion };
  }

  private mapCampaignRow(r: {
    id: string;
    version: number | string;
    kind: string;
    subject: string;
    body: string;
    action_label: string;
    action_url: string;
    audience: string;
    delivery_mode: string;
    status: string;
    created_by: string;
    created_at: Date | string;
    updated_at: Date | string;
  }): EmailCampaign {
    return {
      id: r.id,
      version: toNumber(r.version),
      kind: r.kind,
      subject: r.subject,
      body: r.body,
      actionLabel: r.action_label,
      actionUrl: r.action_url,
      audience: r.audience,
      deliveryMode: r.delivery_mode,
      status: r.status,
      createdBy: r.created_by,
      createdAt: toISO(r.created_at),
      updatedAt: toISO(r.updated_at),
    };
  }

  async listEmailCampaigns(): Promise<EmailCampaign[]> {
    return withPgClient(this.env, async (client) => {
      const res = await client.query<{
        id: string;
        version: number | string;
        kind: string;
        subject: string;
        body: string;
        action_label: string;
        action_url: string;
        audience: string;
        delivery_mode: string;
        status: string;
        created_by: string;
        created_at: Date | string;
        updated_at: Date | string;
        pending_count: number | string;
      }>(
        `SELECT c.*,
                CASE WHEN c.status = 'queued' THEN (
                  SELECT count(*) FROM email_deliveries d
                  WHERE d.campaign_id = c.id AND d.status IN ('queued', 'retry', 'processing', 'sending')
                ) ELSE 0 END AS pending_count
         FROM email_campaigns c
         ORDER BY c.created_at DESC, c.id DESC
         LIMIT 100`,
      );
      return res.rows.map((r) => {
        const mapped = this.mapCampaignRow(r);
        if (mapped.status === "queued" && toNumber(r.pending_count) === 0) {
          mapped.status = "completed";
        }
        return mapped;
      });
    });
  }

  async getEmailCampaign(id: string): Promise<EmailCampaign | null> {
    return withPgClient(this.env, async (client) => {
      const res = await client.query<Parameters<PgMarketingStore["mapCampaignRow"]>[0]>(
        `SELECT * FROM email_campaigns WHERE id = $1 LIMIT 1`,
        [id],
      );
      return res.rows[0] ? this.mapCampaignRow(res.rows[0]) : null;
    });
  }

  async createEmailCampaign(
    campaign: Pick<EmailCampaign, "kind" | "subject" | "body" | "actionLabel" | "actionUrl" | "audience" | "deliveryMode">,
    actor: string,
  ): Promise<EmailCampaign> {
    const err = validateEmailCampaign(campaign);
    if (err) {
      throw new HttpError(400, "invalid_campaign", err);
    }
    const now = new Date().toISOString();
    const row: EmailCampaign = {
      id: crypto.randomUUID(),
      version: 1,
      kind: campaign.kind,
      subject: campaign.subject,
      body: campaign.body,
      actionLabel: campaign.actionLabel,
      actionUrl: campaign.actionUrl,
      audience: campaign.audience,
      deliveryMode: campaign.deliveryMode,
      status: "draft",
      createdBy: actor,
      createdAt: now,
      updatedAt: now,
    };
    await withPgClient(this.env, async (client) => {
      await client.query(
        `INSERT INTO email_campaigns
         (id, version, kind, subject, body, action_label, action_url, audience, delivery_mode, status, created_by, created_at, updated_at)
         VALUES ($1, $2, $3, $4, $5, $6, $7, $8, $9, $10, $11, $12, $13)`,
        [
          row.id,
          row.version,
          row.kind,
          row.subject,
          row.body,
          row.actionLabel,
          row.actionUrl,
          row.audience,
          row.deliveryMode,
          row.status,
          row.createdBy,
          row.createdAt,
          row.updatedAt,
        ],
      );
    });
    return row;
  }

  async saveEmailCampaign(
    campaign: Pick<EmailCampaign, "id" | "version" | "kind" | "subject" | "body" | "actionLabel" | "actionUrl" | "audience" | "deliveryMode">,
  ): Promise<EmailCampaign> {
    const err = validateEmailCampaign(campaign);
    if (err) {
      throw new HttpError(400, "invalid_campaign", err);
    }
    const now = new Date().toISOString();
    return withPgClient(this.env, async (client) => {
      const res = await client.query<Parameters<PgMarketingStore["mapCampaignRow"]>[0]>(
        `UPDATE email_campaigns
         SET kind = $1, subject = $2, body = $3, action_label = $4, action_url = $5,
             audience = $6, delivery_mode = $7, version = $8, updated_at = $9
         WHERE id = $10 AND version = $11 AND status = 'draft'
         RETURNING *`,
        [
          campaign.kind,
          campaign.subject,
          campaign.body,
          campaign.actionLabel,
          campaign.actionUrl,
          campaign.audience,
          campaign.deliveryMode,
          campaign.version + 1,
          now,
          campaign.id,
          campaign.version,
        ],
      );
      if (!res.rows[0]) {
        throw new HttpError(409, "email_queue_conflict", "email campaign or delivery changed; reload before continuing");
      }
      return this.mapCampaignRow(res.rows[0]);
    });
  }

  async cancelEmailCampaign(id: string): Promise<void> {
    const now = new Date().toISOString();
    await withPgTx(this.env, async (client) => {
      const res = await client.query(
        `UPDATE email_campaigns
         SET status = 'cancelled', version = version + 1, updated_at = $1
         WHERE id = $2 AND status IN ('draft', 'queued')`,
        [now, id],
      );
      if ((res.rowCount ?? 0) !== 1) {
        throw new HttpError(409, "email_queue_conflict", "email campaign or delivery changed; reload before continuing");
      }
      await client.query(
        `UPDATE email_deliveries
         SET status = 'cancelled', updated_at = $1
         WHERE campaign_id = $2 AND status IN ('queued', 'retry', 'processing')`,
        [now, id],
      );
    });
  }

  async emailDeliveryStats(campaignId: string): Promise<Record<string, number>> {
    return withPgClient(this.env, async (client) => {
      const res = campaignId
        ? await client.query<{ status: string; count: string | number }>(
            `SELECT status, count(*) AS count FROM email_deliveries WHERE campaign_id = $1 GROUP BY status`,
            [campaignId],
          )
        : await client.query<{ status: string; count: string | number }>(
            `SELECT status, count(*) AS count FROM email_deliveries GROUP BY status`,
          );
      const out: Record<string, number> = {};
      for (const r of res.rows) {
        out[r.status] = toNumber(r.count);
      }
      return out;
    });
  }

  async listEmailDeliveries(campaignId: string): Promise<EmailDelivery[]> {
    return withPgClient(this.env, async (client) => {
      const sql = campaignId
        ? `SELECT id, campaign_id, step_id, user_id, subject, category, delivery_mode, status, attempts, due_at, sent_at, last_error, created_at, updated_at
           FROM email_deliveries WHERE campaign_id = $1 ORDER BY created_at DESC, id DESC LIMIT 100`
        : `SELECT id, campaign_id, step_id, user_id, subject, category, delivery_mode, status, attempts, due_at, sent_at, last_error, created_at, updated_at
           FROM email_deliveries ORDER BY created_at DESC, id DESC LIMIT 100`;
      const res = await client.query<{
        id: string;
        campaign_id: string;
        step_id: string;
        user_id: string;
        subject: string;
        category: string;
        delivery_mode: string;
        status: string;
        attempts: number | string;
        due_at: Date | string;
        sent_at: Date | string | null;
        last_error: string;
        created_at: Date | string;
        updated_at: Date | string;
      }>(sql, campaignId ? [campaignId] : []);
      return res.rows.map((r) => ({
        id: r.id,
        campaignId: r.campaign_id,
        stepId: r.step_id,
        userId: r.user_id,
        subject: r.subject,
        category: r.category,
        deliveryMode: r.delivery_mode,
        status: r.status,
        attempts: toNumber(r.attempts),
        dueAt: toISO(r.due_at),
        sentAt: toNullableISO(r.sent_at),
        lastError: r.last_error,
        createdAt: toISO(r.created_at),
        updatedAt: toISO(r.updated_at),
      }));
    });
  }

  async retryEmailDelivery(id: string, acknowledgeUnknown: boolean): Promise<void> {
    const now = new Date().toISOString();
    await withPgTx(this.env, async (client) => {
      const delRes = await client.query<{ id: string; campaign_id: string }>(
        `SELECT id, campaign_id FROM email_deliveries WHERE id = $1 LIMIT 1`,
        [id],
      );
      const delivery = delRes.rows[0];
      if (!delivery) {
        throw new HttpError(404, "not_found", "email record not found");
      }
      if (delivery.campaign_id) {
        const campRes = await client.query<{ status: string }>(
          `SELECT status FROM email_campaigns WHERE id = $1 LIMIT 1`,
          [delivery.campaign_id],
        );
        if (!campRes.rows[0]) {
          throw new HttpError(404, "not_found", "email record not found");
        }
        if (campRes.rows[0].status === "cancelled") {
          throw new HttpError(409, "email_queue_conflict", "email campaign or delivery changed; reload before continuing");
        }
      }
      const statuses = acknowledgeUnknown ? ["failed", "uncertain"] : ["failed"];
      const res = await client.query(
        `UPDATE email_deliveries
         SET status = 'retry', due_at = $1, attempts = 0, last_error = '', updated_at = $1
         WHERE id = $2 AND status = ANY($3::text[])`,
        [now, id, statuses],
      );
      if ((res.rowCount ?? 0) !== 1) {
        throw new HttpError(409, "email_queue_conflict", "email campaign or delivery changed; reload before continuing");
      }
    });
  }

  async confirmEmailAcceptance(id: string): Promise<void> {
    const now = new Date().toISOString();
    await withPgClient(this.env, async (client) => {
      const res = await client.query(
        `UPDATE email_deliveries
         SET status = 'sent', sent_at = $1, last_error = 'smtp_acceptance_confirmed_by_root',
             lease_token = '', lease_until = NULL, updated_at = $1
         WHERE id = $2 AND status = 'uncertain'`,
        [now, id],
      );
      if ((res.rowCount ?? 0) !== 1) {
        throw new HttpError(409, "email_queue_conflict", "email campaign or delivery changed; reload before continuing");
      }
    });
  }

  private mapOnboardingRow(r: {
    id: string;
    version: number | string;
    enabled: boolean;
    subject: string;
    body: string;
    action_label: string;
    action_url: string;
    subject_en: string;
    body_en: string;
    action_label_en: string;
    delay_hours: number | string;
    max_age_hours: number | string;
    skip_paid_subscribers: boolean;
    activated_at: Date | string;
    updated_by: string;
    updated_at: Date | string;
  }): EmailOnboardingStep {
    return {
      id: r.id,
      version: toNumber(r.version),
      enabled: Boolean(r.enabled),
      subject: r.subject,
      body: r.body,
      actionLabel: r.action_label,
      actionUrl: r.action_url,
      subjectEn: r.subject_en ?? "",
      bodyEn: r.body_en ?? "",
      actionLabelEn: r.action_label_en ?? "",
      delayHours: toNumber(r.delay_hours),
      maxAgeHours: toNumber(r.max_age_hours),
      skipPaidSubscribers: Boolean(r.skip_paid_subscribers),
      activatedAt: toISO(r.activated_at),
      updatedBy: r.updated_by,
      updatedAt: toISO(r.updated_at),
    };
  }

  async listOnboardingSteps(): Promise<EmailOnboardingStep[]> {
    return withPgClient(this.env, async (client) => {
      const selectSQL = `SELECT id, version, enabled, subject, body, action_label, action_url,
                                subject_en, body_en, action_label_en, delay_hours, max_age_hours,
                                skip_paid_subscribers, activated_at, updated_by, updated_at
                         FROM email_onboarding_steps
                         ORDER BY delay_hours ASC, id ASC`;
      const res = await client.query<Parameters<PgMarketingStore["mapOnboardingRow"]>[0]>(selectSQL);
      const rows = res.rows.map((r) => this.mapOnboardingRow(r));
      const existing = new Set(rows.map((r) => r.id));
      const defaults = defaultOnboardingSteps(new Date().toISOString());
      let inserted = false;
      for (const def of defaults) {
        if (existing.has(def.id)) continue;
        const ins = await client.query(
          `INSERT INTO email_onboarding_steps
           (id, version, enabled, subject, body, action_label, action_url, subject_en, body_en, action_label_en, delay_hours, max_age_hours, skip_paid_subscribers, activated_at, updated_by, updated_at)
           VALUES ($1, $2, $3, $4, $5, $6, $7, $8, $9, $10, $11, $12, $13, $14, $15, $16)
           ON CONFLICT (id) DO NOTHING`,
          [
            def.id,
            def.version,
            def.enabled,
            def.subject,
            def.body,
            def.actionLabel,
            def.actionUrl,
            def.subjectEn,
            def.bodyEn,
            def.actionLabelEn,
            def.delayHours,
            def.maxAgeHours,
            def.skipPaidSubscribers,
            def.activatedAt,
            def.updatedBy,
            def.updatedAt,
          ],
        );
        if ((ins.rowCount ?? 0) > 0) inserted = true;
      }
      if (!inserted) return rows;
      const reloaded = await client.query<Parameters<PgMarketingStore["mapOnboardingRow"]>[0]>(selectSQL);
      return reloaded.rows.map((r) => this.mapOnboardingRow(r));
    });
  }

  async saveOnboardingStep(step: EmailOnboardingStep, actor: string): Promise<void> {
    const err = validateOnboardingStep(step);
    if (err) {
      throw new HttpError(400, "invalid_step", err);
    }
    const now = new Date().toISOString();
    await withPgTx(this.env, async (client) => {
      const existingRes = await client.query<{ version: number | string; enabled: boolean; activated_at: Date | string }>(
        `SELECT version, enabled, activated_at FROM email_onboarding_steps WHERE id = $1 LIMIT 1`,
        [step.id],
      );
      const old = existingRes.rows[0];
      if (old && toNumber(old.version) !== step.version) {
        throw new HttpError(409, "email_queue_conflict", "email campaign or delivery changed; reload before continuing");
      }
      let activatedAt = old ? toISO(old.activated_at) : new Date(0).toISOString();
      if (step.enabled && (!old || !old.enabled || Date.parse(activatedAt) <= 0)) {
        activatedAt = now;
      }
      if (!old) {
        if (step.version !== 0) {
          throw new HttpError(409, "email_queue_conflict", "email campaign or delivery changed; reload before continuing");
        }
        const ins = await client.query(
          `INSERT INTO email_onboarding_steps
           (id, version, enabled, subject, body, action_label, action_url, subject_en, body_en, action_label_en, delay_hours, max_age_hours, skip_paid_subscribers, activated_at, updated_by, updated_at)
           VALUES ($1, 1, $2, $3, $4, $5, $6, $7, $8, $9, $10, $11, $12, $13, $14, $15)
           ON CONFLICT (id) DO NOTHING`,
          [
            step.id,
            step.enabled,
            step.subject,
            step.body,
            step.actionLabel,
            step.actionUrl,
            step.subjectEn,
            step.bodyEn,
            step.actionLabelEn,
            step.delayHours,
            step.maxAgeHours,
            step.skipPaidSubscribers,
            activatedAt,
            actor,
            now,
          ],
        );
        if ((ins.rowCount ?? 0) !== 1) {
          throw new HttpError(409, "email_queue_conflict", "email campaign or delivery changed; reload before continuing");
        }
        return;
      }

      const upd = await client.query(
        `UPDATE email_onboarding_steps
         SET version = $1, enabled = $2, subject = $3, body = $4, action_label = $5, action_url = $6,
             subject_en = $7, body_en = $8, action_label_en = $9, delay_hours = $10,
             max_age_hours = $11, skip_paid_subscribers = $12, activated_at = $13, updated_by = $14, updated_at = $15
         WHERE id = $16 AND version = $17`,
        [
          step.version + 1,
          step.enabled,
          step.subject,
          step.body,
          step.actionLabel,
          step.actionUrl,
          step.subjectEn,
          step.bodyEn,
          step.actionLabelEn,
          step.delayHours,
          step.maxAgeHours,
          step.skipPaidSubscribers,
          activatedAt,
          actor,
          now,
          step.id,
          step.version,
        ],
      );
      if ((upd.rowCount ?? 0) !== 1) {
        throw new HttpError(409, "email_queue_conflict", "email campaign or delivery changed; reload before continuing");
      }
    });
  }

  async listEmailSuppressions(): Promise<EmailSuppression[]> {
    return withPgClient(this.env, async (client) => {
      const res = await client.query<{
        email: string;
        reason: string;
        updated_by: string;
        created_at: Date | string;
      }>(`SELECT email, reason, updated_by, created_at FROM email_suppressions ORDER BY created_at DESC LIMIT 100`);
      return res.rows.map((r) => ({
        email: r.email,
        reason: r.reason,
        updatedBy: r.updated_by,
        createdAt: toISO(r.created_at),
      }));
    });
  }

  async putEmailSuppression(email: string, reason: string, actor: string): Promise<void> {
    const normalized = email.trim().toLowerCase();
    const now = new Date().toISOString();
    await withPgClient(this.env, async (client) => {
      await client.query(
        `INSERT INTO email_suppressions (email, reason, updated_by, created_at)
         VALUES ($1, $2, $3, $4)
         ON CONFLICT (email) DO UPDATE SET
           reason = EXCLUDED.reason,
           updated_by = EXCLUDED.updated_by,
           created_at = EXCLUDED.created_at`,
        [normalized, reason, actor, now],
      );
    });
  }

  async insertEmailDeliveries(rows: EmailDelivery[]): Promise<number> {
    if (rows.length === 0) return 0;
    return withPgTx(this.env, async (client) => {
      let inserted = 0;
      for (const r of rows) {
        const res = await client.query(
          `INSERT INTO email_deliveries
           (id, dedupe_key, campaign_id, step_id, user_id, email, subject, body, action_label, action_url,
            category, delivery_mode, audience, status, attempts, due_at, lease_token, lease_until, sent_at, last_error, created_at, updated_at)
           VALUES ($1, $2, $3, $4, $5, $6, $7, $8, $9, $10, $11, $12, $13, $14, $15, $16, '', NULL, NULL, '', $17, $18)
           ON CONFLICT DO NOTHING`,
          [
            r.id,
            r.dedupeKey ?? `onboarding:${r.stepId}:${r.userId}`,
            r.campaignId,
            r.stepId,
            r.userId,
            (r.email ?? "").trim().toLowerCase(),
            r.subject,
            r.body ?? "",
            r.actionLabel ?? "",
            r.actionUrl ?? "",
            r.category,
            r.deliveryMode,
            r.audience ?? "all",
            r.status,
            r.attempts,
            r.dueAt,
            r.createdAt,
            r.updatedAt,
          ],
        );
        inserted += res.rowCount ?? 0;
      }
      return inserted;
    });
  }
}
