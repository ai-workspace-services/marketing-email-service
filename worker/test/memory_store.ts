import { generateOpaqueToken, sha256Hex } from "../src/auth.ts";
import type { MarketingStore } from "../src/db.ts";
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
} from "../src/types.ts";
import {
  HttpError,
  defaultOnboardingSteps,
  isReadOnlyAccount,
  validateEmailCampaign,
  validateEmailManagementSettings,
  validateOnboardingStep,
} from "../src/validation.ts";

export class MemoryMarketingStore implements MarketingStore {
  users = new Map<string, AccountUser>();
  memberships = new Map<string, string>();
  teams = new Map<string, NetworkTeam>();
  subscriptions = new Map<string, SubscriptionRecord[]>();
  extensions = new Map<string, string>();
  preferences = new Map<string, EmailPreferences>();
  preferenceEvents: Array<{ id: string; userId: string; source: string; preferences: string }> = [];
  tokens = new Map<string, EmailPreferenceTokenRecord>();
  settings: EmailManagementSettings = {
    version: 0,
    companyName: "",
    postalAddress: "",
    contactEmail: "",
    consoleUrl: "",
    slackInviteUrl: "",
    slackInviteExpiresAt: null,
  };
  campaigns = new Map<string, EmailCampaign>();
  deliveries = new Map<string, EmailDelivery>();
  onboardingSteps = new Map<string, EmailOnboardingStep>();
  suppressions = new Map<string, EmailSuppression>();
  failPing = false;

  putUser(u: AccountUser): void {
    const normalized: AccountUser = {
      ...u,
      email: u.email.trim().toLowerCase(),
      role: u.role || "user",
      readOnly: u.readOnly || isReadOnlyAccount(u.role || "user", u.groups || []),
    };
    this.users.set(u.id, normalized);
  }

  async ping(): Promise<void> {
    if (this.failPing) {
      throw new HttpError(503, "database_unavailable", "Database unavailable", true);
    }
  }

  async lookupUserById(userId: string): Promise<AccountUser | null> {
    return this.users.get(userId.trim()) ?? null;
  }

  async getNetworkMembership(userId: string): Promise<{ userId: string; teamId: string }> {
    return { userId, teamId: this.memberships.get(userId) ?? "" };
  }

  async listNetworkTeams(): Promise<NetworkTeam[]> {
    return Array.from(this.teams.values());
  }

  async listSubscriptionsByUser(userId: string): Promise<SubscriptionRecord[]> {
    return this.subscriptions.get(userId) ?? [];
  }

  async referralExtensionEnd(subscriptionId: string): Promise<string | null> {
    return this.extensions.get(subscriptionId) ?? null;
  }

  async getEmailPreferences(userId: string): Promise<EmailPreferences> {
    return (
      this.preferences.get(userId) ?? {
        productUpdates: false,
        tutorials: false,
        offers: false,
        frequency: "monthly",
        version: 0,
      }
    );
  }

  async saveEmailPreferences(
    userId: string,
    prefs: EmailPreferences,
    source: string,
  ): Promise<EmailPreferences> {
    if (prefs.frequency !== "monthly" && prefs.frequency !== "important") {
      throw new HttpError(400, "invalid_request", "invalid email frequency");
    }
    const existing = this.preferences.get(userId);
    const currentVersion = existing?.version ?? 0;
    if (currentVersion !== prefs.version) {
      throw new HttpError(409, "email_preference_conflict", "email preferences changed; reload and try again");
    }
    const saved: EmailPreferences = {
      productUpdates: prefs.productUpdates,
      tutorials: prefs.tutorials,
      offers: prefs.offers,
      frequency: prefs.frequency,
      version: currentVersion + 1,
    };
    this.preferences.set(userId, saved);
    this.preferenceEvents.push({
      id: crypto.randomUUID(),
      userId,
      source,
      preferences: JSON.stringify(saved),
    });
    return saved;
  }

  async unsubscribeEmail(userId: string, source: string): Promise<void> {
    const existing = this.preferences.get(userId);
    const nextVersion = (existing?.version ?? 0) + 1;
    this.preferences.set(userId, {
      productUpdates: false,
      tutorials: false,
      offers: false,
      frequency: existing?.frequency ?? "monthly",
      version: nextVersion,
    });
    this.preferenceEvents.push({
      id: crypto.randomUUID(),
      userId,
      source,
      preferences: '{"productUpdates":false,"tutorials":false,"offers":false}',
    });
  }

  async issueEmailPreferenceToken(userId: string, email: string, purpose: string): Promise<string> {
    const token = generateOpaqueToken();
    const hash = await sha256Hex(token);
    const ttlMs = (purpose === "unsubscribe" ? 180 : 30) * 24 * 3600 * 1000;
    this.tokens.set(hash, {
      hash,
      userId,
      email: email.trim().toLowerCase(),
      purpose,
      expiresAt: new Date(Date.now() + ttlMs).toISOString(),
    });
    return token;
  }

  async resolveEmailPreferenceToken(
    token: string,
    purpose: string,
  ): Promise<EmailPreferenceTokenRecord | null> {
    if (token.length !== 43) return null;
    const hash = await sha256Hex(token);
    const rec = this.tokens.get(hash);
    if (!rec || rec.purpose !== purpose) return null;
    if (Date.parse(rec.expiresAt) <= Date.now()) return null;
    return rec;
  }

  async getEmailManagementSettings(): Promise<EmailManagementSettings> {
    return { ...this.settings };
  }

  async saveEmailManagementSettings(
    settings: EmailManagementSettings,
    _actor: string,
  ): Promise<EmailManagementSettings> {
    const validated = validateEmailManagementSettings(settings);
    if (validated.error || !validated.value) {
      throw new HttpError(400, "invalid_settings", validated.error ?? "invalid settings");
    }
    const clean = validated.value;
    if (this.settings.version !== clean.version) {
      throw new HttpError(409, "email_preference_conflict", "email preferences changed; reload and try again");
    }
    const saved: EmailManagementSettings = {
      ...clean,
      version: clean.version + 1,
    };
    this.settings = saved;
    return { ...saved };
  }

  async listEmailCampaigns(): Promise<EmailCampaign[]> {
    const out: EmailCampaign[] = [];
    for (const c of this.campaigns.values()) {
      const copy = { ...c };
      if (copy.status === "queued") {
        const pending = Array.from(this.deliveries.values()).filter(
          (d) =>
            d.campaignId === copy.id &&
            (d.status === "queued" || d.status === "retry" || d.status === "processing" || d.status === "sending"),
        ).length;
        if (pending === 0) copy.status = "completed";
      }
      out.push(copy);
    }
    return out.sort((a, b) => b.createdAt.localeCompare(a.createdAt)).slice(0, 100);
  }

  async getEmailCampaign(id: string): Promise<EmailCampaign | null> {
    const c = this.campaigns.get(id);
    return c ? { ...c } : null;
  }

  async createEmailCampaign(
    campaign: Pick<EmailCampaign, "kind" | "subject" | "body" | "actionLabel" | "actionUrl" | "audience" | "deliveryMode">,
    actor: string,
  ): Promise<EmailCampaign> {
    const err = validateEmailCampaign(campaign);
    if (err) throw new HttpError(400, "invalid_campaign", err);
    const now = new Date().toISOString();
    const row: EmailCampaign = {
      id: crypto.randomUUID(),
      version: 1,
      ...campaign,
      status: "draft",
      createdBy: actor,
      createdAt: now,
      updatedAt: now,
    };
    this.campaigns.set(row.id, row);
    return { ...row };
  }

  async saveEmailCampaign(
    campaign: Pick<EmailCampaign, "id" | "version" | "kind" | "subject" | "body" | "actionLabel" | "actionUrl" | "audience" | "deliveryMode">,
  ): Promise<EmailCampaign> {
    const err = validateEmailCampaign(campaign);
    if (err) throw new HttpError(400, "invalid_campaign", err);
    const existing = this.campaigns.get(campaign.id);
    if (!existing || existing.version !== campaign.version || existing.status !== "draft") {
      throw new HttpError(409, "email_queue_conflict", "email campaign or delivery changed; reload before continuing");
    }
    const updated: EmailCampaign = {
      ...existing,
      ...campaign,
      version: existing.version + 1,
      updatedAt: new Date().toISOString(),
    };
    this.campaigns.set(updated.id, updated);
    return { ...updated };
  }

  async cancelEmailCampaign(id: string): Promise<void> {
    const existing = this.campaigns.get(id);
    if (!existing || (existing.status !== "draft" && existing.status !== "queued")) {
      throw new HttpError(409, "email_queue_conflict", "email campaign or delivery changed; reload before continuing");
    }
    existing.status = "cancelled";
    existing.version += 1;
    existing.updatedAt = new Date().toISOString();
    for (const d of this.deliveries.values()) {
      if (d.campaignId === id && (d.status === "queued" || d.status === "retry" || d.status === "processing")) {
        d.status = "cancelled";
        d.updatedAt = existing.updatedAt;
      }
    }
  }

  async emailDeliveryStats(campaignId: string): Promise<Record<string, number>> {
    const stats: Record<string, number> = {};
    for (const d of this.deliveries.values()) {
      if (campaignId && d.campaignId !== campaignId) continue;
      stats[d.status] = (stats[d.status] ?? 0) + 1;
    }
    return stats;
  }

  async listEmailDeliveries(campaignId: string): Promise<EmailDelivery[]> {
    return Array.from(this.deliveries.values())
      .filter((d) => !campaignId || d.campaignId === campaignId)
      .sort((a, b) => b.createdAt.localeCompare(a.createdAt))
      .slice(0, 100);
  }

  async retryEmailDelivery(id: string, acknowledgeUnknown: boolean): Promise<void> {
    const d = this.deliveries.get(id);
    if (!d) throw new HttpError(404, "not_found", "email record not found");
    if (d.campaignId) {
      const c = this.campaigns.get(d.campaignId);
      if (!c) throw new HttpError(404, "not_found", "email record not found");
      if (c.status === "cancelled") {
        throw new HttpError(409, "email_queue_conflict", "email campaign or delivery changed; reload before continuing");
      }
    }
    const allowed = d.status === "failed" || (acknowledgeUnknown && d.status === "uncertain");
    if (!allowed) {
      throw new HttpError(409, "email_queue_conflict", "email campaign or delivery changed; reload before continuing");
    }
    const now = new Date().toISOString();
    d.status = "retry";
    d.dueAt = now;
    d.attempts = 0;
    d.lastError = "";
    d.updatedAt = now;
  }

  async confirmEmailAcceptance(id: string): Promise<void> {
    const d = this.deliveries.get(id);
    if (!d || d.status !== "uncertain") {
      throw new HttpError(409, "email_queue_conflict", "email campaign or delivery changed; reload before continuing");
    }
    const now = new Date().toISOString();
    d.status = "sent";
    d.sentAt = now;
    d.lastError = "smtp_acceptance_confirmed_by_root";
    d.updatedAt = now;
  }

  async listOnboardingSteps(): Promise<EmailOnboardingStep[]> {
    const now = new Date().toISOString();
    for (const def of defaultOnboardingSteps(now)) {
      if (!this.onboardingSteps.has(def.id)) {
        this.onboardingSteps.set(def.id, { ...def });
      }
    }
    return Array.from(this.onboardingSteps.values()).sort(
      (a, b) => a.delayHours - b.delayHours || a.id.localeCompare(b.id),
    );
  }

  async saveOnboardingStep(step: EmailOnboardingStep, actor: string): Promise<void> {
    const err = validateOnboardingStep(step);
    if (err) throw new HttpError(400, "invalid_step", err);
    const old = this.onboardingSteps.get(step.id);
    if (old && old.version !== step.version) {
      throw new HttpError(409, "email_queue_conflict", "email campaign or delivery changed; reload before continuing");
    }
    if (!old && step.version !== 0) {
      throw new HttpError(409, "email_queue_conflict", "email campaign or delivery changed; reload before continuing");
    }
    const now = new Date().toISOString();
    let activatedAt = old ? old.activatedAt : new Date(0).toISOString();
    if (step.enabled && (!old || !old.enabled || Date.parse(activatedAt) <= 0)) {
      activatedAt = now;
    }
    this.onboardingSteps.set(step.id, {
      ...step,
      version: (old?.version ?? 0) + 1,
      activatedAt,
      updatedBy: actor,
      updatedAt: now,
    });
  }

  async listEmailSuppressions(): Promise<EmailSuppression[]> {
    return Array.from(this.suppressions.values()).sort((a, b) => b.createdAt.localeCompare(a.createdAt));
  }

  async putEmailSuppression(email: string, reason: string, actor: string): Promise<void> {
    const normalized = email.trim().toLowerCase();
    this.suppressions.set(normalized, {
      email: normalized,
      reason,
      updatedBy: actor,
      createdAt: new Date().toISOString(),
    });
  }

  async insertEmailDeliveries(rows: EmailDelivery[]): Promise<number> {
    let inserted = 0;
    const existingKeys = new Set(Array.from(this.deliveries.values()).map((d) => d.dedupeKey));
    for (const r of rows) {
      const key = r.dedupeKey ?? `onboarding:${r.stepId}:${r.userId}`;
      if (existingKeys.has(key)) continue;
      existingKeys.add(key);
      this.deliveries.set(r.id, { ...r, dedupeKey: key });
      inserted++;
    }
    return inserted;
  }
}
