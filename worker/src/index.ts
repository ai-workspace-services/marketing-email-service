import { Hono, type Context } from "hono";
import {
  assertRootUser,
  authenticateRequest,
  verifyInternalServiceToken,
  type AuthOptions,
} from "./auth.ts";
import { PgMarketingStore, type MarketingStore, type StoreFactory } from "./db.ts";
import type {
  AccountUser,
  EmailDelivery,
  EmailManagementSettings,
  EmailOnboardingStep,
  EmailPreferences,
  WorkerEnv,
} from "./types.ts";
import {
  HttpError,
  isPlainEmailAddress,
  mergeBilingual,
  onboardingCategory,
  parseBoolFlag,
  renderMarketingFooter,
  utf8ByteLength,
  validateEmailCampaign,
  validateEmailManagementSettings,
} from "./validation.ts";

export interface AppDeps {
  createStore?: StoreFactory;
  authOptions?: AuthOptions;
  now?: () => Date;
}

const FALLBACK_HEADER_NAME = "X-Marketing-Fallback";
const FALLBACK_HEADER_VALUE = "origin-go";

function setPrivacyHeaders(c: Context): void {
  c.header("Cache-Control", "no-store");
  c.header("Referrer-Policy", "no-referrer");
  c.header("X-Robots-Tag", "noindex, nofollow");
}

function fallbackResponse(c: Context, code = "origin_fallback_required", message = "origin Go fallback required") {
  c.header(FALLBACK_HEADER_NAME, FALLBACK_HEADER_VALUE);
  return c.json({ error: code, message }, 503);
}

async function readJsonBodyWithLimit<T>(c: Context, maxBytes: number): Promise<T> {
  const raw = await c.req.text();
  if (utf8ByteLength(raw) > maxBytes) {
    throw new HttpError(400, "invalid_request", "request body too large");
  }
  try {
    return JSON.parse(raw) as T;
  } catch {
    throw new HttpError(400, "invalid_request", "invalid JSON request");
  }
}

function subscriptionValidityActive(user: AccountUser, now: Date): boolean {
  if (!user.subscriptionValidUntil) return false;
  if (user.subscriptionValidFrom) {
    const fromMs = Date.parse(user.subscriptionValidFrom);
    if (!Number.isNaN(fromMs) && now.getTime() < fromMs) {
      return false;
    }
  }
  const end = new Date(user.subscriptionValidUntil);
  if (Number.isNaN(end.getTime())) return false;
  const expiresAt = Date.UTC(end.getUTCFullYear(), end.getUTCMonth(), end.getUTCDate() + 1, 0, 0, 0, 0);
  return now.getTime() < expiresAt;
}

function subscriptionMetaExpiresAt(meta: Record<string, unknown>): Date | null {
  const raw = meta["expiresAt"];
  if (typeof raw !== "string" || !raw.trim()) return null;
  const trimmed = raw.trim();
  const ms = Date.parse(trimmed);
  if (!Number.isNaN(ms)) return new Date(ms);
  return null;
}

async function isFreeAudienceUser(store: MarketingStore, user: AccountUser, now: Date): Promise<boolean> {
  if (!user.active || !user.emailVerified || user.role.toLowerCase() !== "user" || user.readOnly) {
    return false;
  }
  const membership = await store.getNetworkMembership(user.id);
  if (membership.teamId) {
    const teams = await store.listNetworkTeams();
    for (const t of teams) {
      if (t.id === membership.teamId && t.active) {
        const fromMs = Date.parse(t.validFrom);
        const untilMs = Date.parse(t.validUntil);
        if (!Number.isNaN(fromMs) && !Number.isNaN(untilMs) && now.getTime() >= fromMs && now.getTime() < untilMs) {
          return false;
        }
      }
    }
  }
  if (subscriptionValidityActive(user, now)) {
    return false;
  }
  const subs = await store.listSubscriptionsByUser(user.id);
  for (const sub of subs) {
    if (sub.kind !== "subscription") continue;
    const status = sub.status.toLowerCase();
    if (
      status === "active" ||
      status === "trialing" ||
      status === "canceling" ||
      status === "canceled" ||
      status === "cancelled"
    ) {
      const extIso = await store.referralExtensionEnd(sub.id);
      const endDate = extIso ? new Date(extIso) : subscriptionMetaExpiresAt(sub.meta);
      if (endDate && !Number.isNaN(endDate.getTime()) && now.getTime() < endDate.getTime()) {
        return false;
      }
    }
  }
  return true;
}

async function resolvePreferenceIdentity(
  c: Context<{ Bindings: WorkerEnv }>,
  store: MarketingStore,
  purpose: "preferences" | "unsubscribe",
  authOptions: AuthOptions,
): Promise<AccountUser> {
  const token = (c.req.query("key") ?? "").trim();
  if (!token) {
    return authenticateRequest(c.req.raw.headers, c.env, store, authOptions);
  }
  const record = await store.resolveEmailPreferenceToken(token, purpose);
  if (!record) {
    throw new HttpError(401, "invalid_token", "invalid or expired email preference link");
  }
  const user = await store.lookupUserById(record.userId);
  if (!user || user.email.trim().toLowerCase() !== record.email.trim().toLowerCase()) {
    throw new HttpError(401, "invalid_token", "invalid or expired email preference link");
  }
  return user;
}

export function createApp(deps: AppDeps = {}) {
  const app = new Hono<{ Bindings: WorkerEnv }>();
  const createStore: StoreFactory = deps.createStore ?? ((env) => new PgMarketingStore(env));
  const authOptions = deps.authOptions ?? {};
  const nowFn = deps.now ?? (() => new Date());

  app.onError((err, c) => {
    if (err instanceof HttpError) {
      if (err.fallbackOrigin) {
        c.header(FALLBACK_HEADER_NAME, FALLBACK_HEADER_VALUE);
      }
      return c.json({ error: err.code, message: err.message }, err.status as 400);
    }
    c.header(FALLBACK_HEADER_NAME, FALLBACK_HEADER_VALUE);
    return c.json({ error: "internal_error", message: "Internal Server Error" }, 500);
  });

  // Health & Readiness endpoints
  const healthHandler = (c: Context) =>
    c.json({
      status: "ok",
      service: "marketing-email-service",
      executor: "cf-worker",
      mode: "http-edge",
    });

  app.get("/healthz", healthHandler);
  app.get("/api/health", healthHandler);

  app.get("/readyz", async (c) => {
    try {
      const store = createStore(c.env);
      await store.ping();
      return c.json({
        status: "ready",
        database: "ok",
        service: "marketing-email-service",
        executor: "cf-worker",
      });
    } catch {
      c.header(FALLBACK_HEADER_NAME, FALLBACK_HEADER_VALUE);
      return c.json({ status: "not_ready", database: "unavailable" }, 503);
    }
  });

  app.get("/api/ping", (c) =>
    c.json({
      service: "marketing-email-service",
      executor: "cf-worker",
      status: "ok",
    }),
  );

  // Defense-in-depth origin fallback for heavy batch scans & SMTP/mail dispatch routes.
  app.post("/api/auth/admin/email-campaigns/:campaignId/preview", (c) =>
    fallbackResponse(c, "origin_fallback_required", "campaign preview requires origin Go service"),
  );
  app.post("/api/auth/admin/email-campaigns/:campaignId/launch", (c) =>
    fallbackResponse(c, "origin_fallback_required", "campaign launch requires origin Go service"),
  );
  app.post("/api/auth/admin/email-onboarding-batch/preview", (c) =>
    fallbackResponse(c, "origin_fallback_required", "onboarding batch preview requires origin Go service"),
  );
  app.post("/api/auth/admin/email-onboarding-batch/send", (c) =>
    fallbackResponse(c, "origin_fallback_required", "onboarding batch send requires origin Go service"),
  );
  app.post("/api/auth/admin/email-dispatch", (c) =>
    fallbackResponse(c, "origin_fallback_required", "email dispatch requires origin Go service"),
  );
  app.post("/api/internal/marketing-email/dispatch", (c) =>
    fallbackResponse(c, "origin_fallback_required", "internal email dispatch requires origin Go service"),
  );

  // Public / self-service preference & RFC 8058 one-click unsubscribe endpoints
  app.get("/api/auth/email-preferences", async (c) => {
    setPrivacyHeaders(c);
    const store = createStore(c.env);
    const user = await resolvePreferenceIdentity(c, store, "preferences", authOptions);
    const prefs = await store.getEmailPreferences(user.id);
    return c.json(prefs);
  });

  app.put("/api/auth/email-preferences", async (c) => {
    setPrivacyHeaders(c);
    const store = createStore(c.env);
    const user = await resolvePreferenceIdentity(c, store, "preferences", authOptions);
    if (user.readOnly) {
      return c.json({ error: "read_only_account", message: "read-only account" }, 403);
    }
    const body = await readJsonBodyWithLimit<Partial<EmailPreferences>>(c, 16 * 1024);
    if (body.frequency !== "monthly" && body.frequency !== "important") {
      return c.json({ error: "invalid_request", message: "invalid preferences" }, 400);
    }
    const prefs: EmailPreferences = {
      productUpdates: Boolean(body.productUpdates),
      tutorials: Boolean(body.tutorials),
      offers: Boolean(body.offers),
      frequency: body.frequency,
      version: typeof body.version === "number" ? body.version : 0,
    };
    const source = (c.req.query("key") ?? "").trim() ? "email_preference_link" : "account_settings";
    const saved = await store.saveEmailPreferences(user.id, prefs, source);
    return c.json(saved);
  });

  app.post("/api/auth/email-unsubscribe", async (c) => {
    setPrivacyHeaders(c);
    const store = createStore(c.env);
    const user = await resolvePreferenceIdentity(c, store, "unsubscribe", authOptions);
    await store.unsubscribeEmail(user.id, "unsubscribe_link");
    return c.body(null, 204);
  });

  // Root-only admin routes
  async function requireRoot(c: Context<{ Bindings: WorkerEnv }>, store: MarketingStore): Promise<AccountUser> {
    const user = await authenticateRequest(c.req.raw.headers, c.env, store, authOptions);
    return assertRootUser(user);
  }

  app.get("/api/auth/admin/email-campaigns", async (c) => {
    const store = createStore(c.env);
    await requireRoot(c, store);
    const campaigns = await store.listEmailCampaigns();
    return c.json({
      campaigns,
      senderReady: parseBoolFlag(c.env.MARKETING_SENDER_READY, false),
      backgroundEnabled: parseBoolFlag(c.env.MARKETING_BACKGROUND_ENABLED, false),
    });
  });

  app.post("/api/auth/admin/email-campaigns", async (c) => {
    const store = createStore(c.env);
    const actor = await requireRoot(c, store);
    const req = await readJsonBodyWithLimit<Record<string, unknown>>(c, 20 * 1024);
    const candidate = {
      kind: String(req.kind ?? ""),
      subject: String(req.subject ?? ""),
      body: String(req.body ?? ""),
      actionLabel: String(req.actionLabel ?? ""),
      actionUrl: String(req.actionUrl ?? ""),
      audience: String(req.audience ?? ""),
      deliveryMode: String(req.deliveryMode ?? ""),
    };
    const err = validateEmailCampaign(candidate);
    if (err) {
      return c.json({ error: "invalid_campaign", message: err }, 400);
    }
    const created = await store.createEmailCampaign(candidate, actor.id);
    return c.json(created, 201);
  });

  app.put("/api/auth/admin/email-campaigns/:campaignId", async (c) => {
    const store = createStore(c.env);
    await requireRoot(c, store);
    const req = await readJsonBodyWithLimit<Record<string, unknown>>(c, 20 * 1024);
    const candidate = {
      id: c.req.param("campaignId"),
      version: typeof req.version === "number" ? req.version : 0,
      kind: String(req.kind ?? ""),
      subject: String(req.subject ?? ""),
      body: String(req.body ?? ""),
      actionLabel: String(req.actionLabel ?? ""),
      actionUrl: String(req.actionUrl ?? ""),
      audience: String(req.audience ?? ""),
      deliveryMode: String(req.deliveryMode ?? ""),
    };
    const err = validateEmailCampaign(candidate);
    if (err) {
      return c.json({ error: "invalid_campaign", message: err }, 400);
    }
    const saved = await store.saveEmailCampaign(candidate);
    return c.json(saved);
  });

  app.post("/api/auth/admin/email-campaigns/:campaignId/cancel", async (c) => {
    const store = createStore(c.env);
    await requireRoot(c, store);
    await store.cancelEmailCampaign(c.req.param("campaignId"));
    return c.body(null, 204);
  });

  app.get("/api/auth/admin/email-campaigns/:campaignId/deliveries", async (c) => {
    const store = createStore(c.env);
    await requireRoot(c, store);
    let campaignId = c.req.param("campaignId");
    if (campaignId === "all") campaignId = "";
    const [stats, deliveries] = await Promise.all([
      store.emailDeliveryStats(campaignId),
      store.listEmailDeliveries(campaignId),
    ]);
    return c.json({ stats, deliveries });
  });

  app.post("/api/auth/admin/email-deliveries/:deliveryId/retry", async (c) => {
    const store = createStore(c.env);
    await requireRoot(c, store);
    const req = await readJsonBodyWithLimit<{ acknowledgeUnknown?: boolean }>(c, 16 * 1024);
    await store.retryEmailDelivery(c.req.param("deliveryId"), Boolean(req.acknowledgeUnknown));
    return c.body(null, 204);
  });

  app.post("/api/auth/admin/email-deliveries/:deliveryId/confirm-accepted", async (c) => {
    const store = createStore(c.env);
    await requireRoot(c, store);
    const req = await readJsonBodyWithLimit<{ confirmed?: boolean }>(c, 16 * 1024);
    if (!req.confirmed) {
      return c.json(
        { error: "confirmation_required", message: "confirm provider acceptance before resolving" },
        400,
      );
    }
    await store.confirmEmailAcceptance(c.req.param("deliveryId"));
    return c.body(null, 204);
  });

  app.get("/api/auth/admin/email-onboarding", async (c) => {
    const store = createStore(c.env);
    await requireRoot(c, store);
    const steps = await store.listOnboardingSteps();
    return c.json({ steps });
  });

  app.put("/api/auth/admin/email-onboarding/:stepId", async (c) => {
    const store = createStore(c.env);
    const actor = await requireRoot(c, store);
    const req = await readJsonBodyWithLimit<Partial<EmailOnboardingStep>>(c, 64 * 1024);
    const step: EmailOnboardingStep = {
      id: c.req.param("stepId"),
      version: typeof req.version === "number" ? req.version : 0,
      enabled: Boolean(req.enabled),
      subject: typeof req.subject === "string" ? req.subject : "",
      body: typeof req.body === "string" ? req.body : "",
      actionLabel: typeof req.actionLabel === "string" ? req.actionLabel : "",
      actionUrl: typeof req.actionUrl === "string" ? req.actionUrl : "",
      subjectEn: typeof req.subjectEn === "string" ? req.subjectEn : "",
      bodyEn: typeof req.bodyEn === "string" ? req.bodyEn : "",
      actionLabelEn: typeof req.actionLabelEn === "string" ? req.actionLabelEn : "",
      delayHours: typeof req.delayHours === "number" ? req.delayHours : -1,
      maxAgeHours: typeof req.maxAgeHours === "number" ? req.maxAgeHours : 0,
      skipPaidSubscribers: Boolean(req.skipPaidSubscribers),
      activatedAt: typeof req.activatedAt === "string" ? req.activatedAt : "",
      updatedBy: actor.id,
      updatedAt: nowFn().toISOString(),
    };
    if (step.enabled) {
      if (!parseBoolFlag(c.env.MARKETING_SENDER_READY, false)) {
        return fallbackResponse(c, "smtp_unavailable", "configure SMTP before enabling onboarding");
      }
      const settings = await store.getEmailManagementSettings();
      const validated = validateEmailManagementSettings(settings);
      if (validated.error) {
        return c.json({ error: "settings_required", message: validated.error }, 400);
      }
    }
    await store.saveOnboardingStep(step, actor.id);
    return c.body(null, 204);
  });

  const handleSuppressions = async (c: Context<{ Bindings: WorkerEnv }>) => {
    const store = createStore(c.env);
    const actor = await requireRoot(c, store);
    if (c.req.method === "PUT") {
      const req = await readJsonBodyWithLimit<{ email?: string; reason?: string }>(c, 16 * 1024);
      const email = typeof req.email === "string" ? req.email.trim() : "";
      const reason = typeof req.reason === "string" ? req.reason : "";
      if (!isPlainEmailAddress(email) || (reason !== "bounce" && reason !== "complaint")) {
        return c.json(
          { error: "invalid_request", message: "valid email and bounce/complaint reason required" },
          400,
        );
      }
      await store.putEmailSuppression(email, reason, actor.id);
    }
    const suppressions = await store.listEmailSuppressions();
    return c.json({ suppressions });
  };
  app.get("/api/auth/admin/email-suppressions", handleSuppressions);
  app.put("/api/auth/admin/email-suppressions", handleSuppressions);

  app.get("/api/auth/admin/email-management", async (c) => {
    setPrivacyHeaders(c);
    const store = createStore(c.env);
    await requireRoot(c, store);
    const settings = await store.getEmailManagementSettings();
    return c.json(settings);
  });

  app.put("/api/auth/admin/email-management", async (c) => {
    setPrivacyHeaders(c);
    const store = createStore(c.env);
    const actor = await requireRoot(c, store);
    const req = await readJsonBodyWithLimit<Partial<EmailManagementSettings>>(c, 32 * 1024);
    const saved = await store.saveEmailManagementSettings(req as EmailManagementSettings, actor.id);
    return c.json(saved);
  });

  app.post("/api/auth/admin/email-management/preview", async (c) => {
    setPrivacyHeaders(c);
    const store = createStore(c.env);
    const actor = await requireRoot(c, store);
    const settings = await store.getEmailManagementSettings();
    const validated = validateEmailManagementSettings(settings);
    if (validated.error || !validated.value) {
      return c.json({ error: "settings_required", message: "save sender identity first" }, 400);
    }
    const [pref, unsub] = await Promise.all([
      store.issueEmailPreferenceToken(actor.id, actor.email, "preferences"),
      store.issueEmailPreferenceToken(actor.id, actor.email, "unsubscribe"),
    ]);
    const prefUrl = `${validated.value.consoleUrl}/email/preferences?key=${pref}`;
    const unsubUrl = `${validated.value.consoleUrl}/email/unsubscribe?key=${unsub}`;
    const oneClickUrl = `${validated.value.consoleUrl}/api/auth/email-unsubscribe?key=${unsub}`;
    const rendered = renderMarketingFooter(validated.value, prefUrl, unsubUrl);
    return c.json({
      plainBody: rendered.plain,
      htmlBody: rendered.html,
      preferencesUrl: prefUrl,
      unsubscribeUrl: unsubUrl,
      oneClickUrl,
    });
  });

  // Internal single-user onboarding enrollment endpoint
  app.post("/api/internal/marketing-email/onboarding/enroll", async (c) => {
    verifyInternalServiceToken(c.req.raw.headers, c.env.INTERNAL_SERVICE_TOKEN);
    const store = createStore(c.env);
    const req = await readJsonBodyWithLimit<{ userId?: string }>(c, 16 * 1024);
    const userId = (req.userId ?? "").trim();
    if (!userId) {
      return c.json({ error: "invalid_request", message: "userId is required" }, 400);
    }
    const user = await store.lookupUserById(userId);
    if (!user) {
      return c.json({ error: "user_not_found", message: "account user not found" }, 404);
    }

    if (user.active && user.emailVerified && user.role.toLowerCase() === "user" && !user.readOnly) {
      const steps = await store.listOnboardingSteps();
      const now = nowFn();
      const createdMs = Date.parse(user.createdAt);
      if (!Number.isNaN(createdMs) && createdMs > 0) {
        let freeChecked = false;
        let freeMatch = false;
        const rows: EmailDelivery[] = [];
        for (const step of steps) {
          if (!step.enabled) continue;
          const activatedMs = Date.parse(step.activatedAt);
          if (Number.isNaN(activatedMs) || createdMs < activatedMs) continue;
          if (step.maxAgeHours > 0 && now.getTime() > createdMs + step.maxAgeHours * 3600 * 1000) {
            continue;
          }
          if (step.skipPaidSubscribers) {
            if (!freeChecked) {
              freeMatch = await isFreeAudienceUser(store, user, now);
              freeChecked = true;
            }
            if (!freeMatch) continue;
          }
          const category = onboardingCategory(step.id);
          const merged = mergeBilingual(step);
          const nowIso = now.toISOString();
          const dueIso = new Date(createdMs + step.delayHours * 3600 * 1000).toISOString();
          rows.push({
            id: crypto.randomUUID(),
            dedupeKey: `onboarding:${step.id}:${user.id}`,
            campaignId: "",
            stepId: step.id,
            userId: user.id,
            email: user.email.trim().toLowerCase(),
            subject: merged.subject,
            body: merged.body,
            actionLabel: merged.actionLabel,
            actionUrl: step.actionUrl,
            category,
            deliveryMode: "important",
            audience: "all",
            status: "queued",
            attempts: 0,
            dueAt: dueIso,
            sentAt: null,
            lastError: "",
            createdAt: nowIso,
            updatedAt: nowIso,
          });
        }
        if (rows.length > 0) {
          await store.insertEmailDeliveries(rows);
        }
      }
    }

    return c.json({ enrolled: true, userId: user.id }, 202);
  });

  return app;
}

const app = createApp();
export default app;
