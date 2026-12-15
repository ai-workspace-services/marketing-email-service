import type {
  AccountUser,
  EmailCampaign,
  EmailManagementSettings,
  EmailOnboardingStep,
  EmailPreferences,
} from "./types.ts";

export const EMAIL_CONSENT_POLICY_VERSION = "email-preferences-v1";

const encoder = new TextEncoder();

export function utf8ByteLength(value: string): number {
  return encoder.encode(value).length;
}

export class HttpError extends Error {
  readonly status: number;
  readonly code: string;
  readonly fallbackOrigin: boolean;

  constructor(status: number, code: string, message: string, fallbackOrigin = false) {
    super(message);
    this.status = status;
    this.code = code;
    this.fallbackOrigin = fallbackOrigin;
  }
}

export function isReadOnlyAccount(role: string, groups: string[] = []): boolean {
  const normalizedRole = role.trim().toLowerCase();
  if (normalizedRole === "readonly" || normalizedRole === "demo") {
    return true;
  }
  return groups.some((g) => g.trim().toLowerCase() === "readonly role");
}

export function isRootRole(role: string): boolean {
  const r = role.trim().toLowerCase();
  return r === "root" || r === "superadmin";
}

export function escapeHtml(value: string): string {
  return value
    .replaceAll("&", "&amp;")
    .replaceAll("<", "&lt;")
    .replaceAll(">", "&gt;")
    .replaceAll('"', "&quot;")
    .replaceAll("'", "&#39;");
}

export function parseBoolFlag(raw: string | undefined, defaultValue = false): boolean {
  if (!raw || !raw.trim()) return defaultValue;
  switch (raw.trim().toLowerCase()) {
    case "1":
    case "true":
    case "yes":
    case "on":
      return true;
    default:
      return false;
  }
}

export function validateEmailContent(
  subject: string,
  body: string,
  label: string,
  link: string,
): string | null {
  if (
    subject.trim() === "" ||
    utf8ByteLength(subject) > 200 ||
    subject.includes("\r") ||
    subject.includes("\n") ||
    body.trim() === "" ||
    utf8ByteLength(body) > 12000
  ) {
    return "subject (1–200 characters) and plain-text content (up to 12000 bytes) are required";
  }
  if (utf8ByteLength(label) > 120 || (label === "") !== (link === "")) {
    return "action label and URL must be supplied together";
  }
  if (link !== "") {
    if (link.includes("\r") || link.includes("\n")) {
      return "action URL must be HTTPS";
    }
    try {
      const parsed = new URL(link);
      if (
        parsed.protocol !== "https:" ||
        !parsed.hostname ||
        parsed.username !== "" ||
        parsed.password !== ""
      ) {
        return "action URL must be HTTPS";
      }
    } catch {
      return "action URL must be HTTPS";
    }
  }
  return null;
}

export function validateEmailCampaign(
  c: Pick<EmailCampaign, "kind" | "audience" | "deliveryMode" | "subject" | "body" | "actionLabel" | "actionUrl">,
): string | null {
  if (c.kind !== "feature" && c.kind !== "app_release" && c.kind !== "announcement") {
    return "invalid announcement kind";
  }
  if (c.audience !== "all" && c.audience !== "free" && c.audience !== "subscriber" && c.audience !== "team") {
    return "invalid audience";
  }
  if (c.deliveryMode !== "important" && c.deliveryMode !== "monthly") {
    return "invalid delivery mode";
  }
  return validateEmailContent(c.subject, c.body, c.actionLabel, c.actionUrl);
}

export function validateOnboardingStep(step: EmailOnboardingStep): string | null {
  if (step.id !== "hello" && step.id !== "first_steps" && step.id !== "discover_more") {
    return "invalid onboarding step";
  }
  if (
    !Number.isInteger(step.delayHours) ||
    step.delayHours < 0 ||
    step.delayHours > 720 ||
    (step.id === "hello" && step.delayHours !== 0) ||
    (step.id !== "hello" && step.delayHours < 24)
  ) {
    return "Hello is immediate; tutorial delay must be 24–720 hours";
  }
  if (
    !Number.isInteger(step.maxAgeHours) ||
    (step.maxAgeHours !== 0 && (step.maxAgeHours <= step.delayHours || step.maxAgeHours > 720))
  ) {
    return "maxAgeHours must be 0 or greater than delayHours and at most 720";
  }
  if (step.id === "discover_more" && !step.skipPaidSubscribers) {
    return "discover_more must skip paid subscribers";
  }
  const contentErr = validateEmailContent(step.subject, step.body, step.actionLabel, step.actionUrl);
  if (contentErr) {
    return contentErr;
  }
  const hasSubjectEn = step.subjectEn.trim() !== "";
  const hasBodyEn = step.bodyEn.trim() !== "";
  if (
    (step.subjectEn !== "" && !hasSubjectEn) ||
    (step.bodyEn !== "" && !hasBodyEn) ||
    hasSubjectEn !== hasBodyEn
  ) {
    return "subjectEn and bodyEn must either both be empty or both be non-empty";
  }
  if (utf8ByteLength(step.subjectEn) > 200 || step.subjectEn.includes("\r") || step.subjectEn.includes("\n")) {
    return "English subject must be at most 200 bytes without line breaks";
  }
  if (utf8ByteLength(step.bodyEn) > 12000) {
    return "English body must be at most 12000 bytes";
  }
  if (utf8ByteLength(step.actionLabelEn) > 120 || (step.actionLabelEn !== "" && step.actionLabelEn.trim() === "")) {
    return "English action label must be at most 120 bytes";
  }
  if (step.actionLabelEn !== "" && step.actionUrl === "") {
    return "actionLabelEn requires actionUrl";
  }
  return null;
}

const SIMPLE_EMAIL_RE = /^[^\s@<>]+@[^\s@<>]+\.[^\s@<>]+$/;

export function isPlainEmailAddress(raw: string): boolean {
  const s = raw.trim();
  if (!s || s.includes("\r") || s.includes("\n")) return false;
  return SIMPLE_EMAIL_RE.test(s);
}

export function validateEmailManagementSettings(
  input: Partial<EmailManagementSettings>,
): { value?: EmailManagementSettings; error?: string } {
  const companyName = (input.companyName ?? "").trim();
  const postalAddress = (input.postalAddress ?? "").trim();
  const contactEmail = (input.contactEmail ?? "").trim();
  const consoleUrl = (input.consoleUrl ?? "").trim().replace(/\/+$/, "");
  const slackInviteUrl = (input.slackInviteUrl ?? "").trim();
  const rawExpires = input.slackInviteExpiresAt ?? null;
  const version = typeof input.version === "number" && Number.isFinite(input.version) ? input.version : 0;

  if (!companyName || utf8ByteLength(companyName) > 200 || !postalAddress || utf8ByteLength(postalAddress) > 1000) {
    return { error: "company name and postal address are required" };
  }
  if (!isPlainEmailAddress(contactEmail) || contactEmail !== (input.contactEmail ?? "").trim()) {
    return { error: "valid contact email is required" };
  }

  let parsedConsole: URL;
  try {
    parsedConsole = new URL(consoleUrl);
  } catch {
    return { error: "console URL must be an HTTPS origin" };
  }
  if (
    parsedConsole.protocol !== "https:" ||
    !parsedConsole.hostname ||
    parsedConsole.username !== "" ||
    parsedConsole.password !== "" ||
    parsedConsole.search !== "" ||
    parsedConsole.hash !== "" ||
    (parsedConsole.pathname !== "" && parsedConsole.pathname !== "/")
  ) {
    return { error: "console URL must be an HTTPS origin" };
  }

  if (slackInviteUrl !== "") {
    if (slackInviteUrl.includes("\r") || slackInviteUrl.includes("\n")) {
      return { error: "Slack invite URL must not contain line breaks" };
    }
    let su: URL;
    try {
      su = new URL(slackInviteUrl);
    } catch {
      return { error: "Slack invite URL must be an HTTPS slack.com URL" };
    }
    const host = su.hostname.toLowerCase();
    const validSlackHost = host === "join.slack.com" || (host.endsWith(".slack.com") && host.length > ".slack.com".length);
    if (su.protocol !== "https:" || su.username !== "" || su.password !== "" || !validSlackHost) {
      return { error: "Slack invite URL must be an HTTPS slack.com URL" };
    }
  }

  let slackInviteExpiresAt: string | null = null;
  if (rawExpires !== null && rawExpires !== undefined && String(rawExpires).trim() !== "") {
    const dt = new Date(String(rawExpires).trim());
    if (Number.isNaN(dt.getTime())) {
      return { error: "slackInviteExpiresAt must be valid RFC3339 timestamp" };
    }
    slackInviteExpiresAt = dt.toISOString();
  }

  return {
    value: {
      version,
      companyName,
      postalAddress,
      contactEmail,
      consoleUrl,
      slackInviteUrl,
      slackInviteExpiresAt,
    },
  };
}

export function onboardingCategory(stepId: string): string {
  switch (stepId) {
    case "hello":
      return "";
    case "first_steps":
      return "tutorials";
    case "discover_more":
      return "offers";
    default:
      return "tutorials";
  }
}

export function mergeBilingual(step: Pick<EmailOnboardingStep, "subject" | "subjectEn" | "body" | "bodyEn" | "actionLabel" | "actionLabelEn">): {
  subject: string;
  body: string;
  actionLabel: string;
} {
  let subject = step.subject;
  if (step.subjectEn.trim() !== "") {
    const merged = `${step.subject} | ${step.subjectEn}`;
    if (utf8ByteLength(merged) <= 200) {
      subject = merged;
    }
  }
  let body = step.body;
  if (step.bodyEn.trim() !== "") {
    body = `${step.body}\n\n----------------------------------------\nEnglish\n\n${step.bodyEn}`;
  }
  let actionLabel = step.actionLabel;
  if (step.actionLabelEn.trim() !== "") {
    actionLabel = `${step.actionLabel} / ${step.actionLabelEn}`;
  }
  return { subject, body, actionLabel };
}

export function recipientDisplayName(user: Pick<AccountUser, "name" | "email"> | null | undefined): string {
  if (!user) return "";
  const trimmedName = (user.name ?? "").trim();
  if (trimmedName !== "") return trimmedName;
  const email = (user.email ?? "").trim();
  const at = email.indexOf("@");
  return at > 0 ? email.slice(0, at) : email;
}

export function applyEmailVariables(
  text: string,
  name: string,
  settings: Pick<EmailManagementSettings, "slackInviteUrl" | "slackInviteExpiresAt">,
  now: Date,
): string {
  let out = text.replaceAll("{{name}}", name);
  let slackUrl = (settings.slackInviteUrl ?? "").trim();
  if (slackUrl !== "" && settings.slackInviteExpiresAt) {
    const expMs = Date.parse(settings.slackInviteExpiresAt);
    if (!Number.isNaN(expMs) && now.getTime() >= expMs) {
      slackUrl = "";
    }
  }
  if (slackUrl !== "") {
    return out.replaceAll("{{slack_url}}", slackUrl);
  }
  if (!out.includes("{{slack_url}}")) {
    return out;
  }
  const lines = out.replaceAll("\r\n", "\n").split("\n");
  return lines.filter((line) => !line.includes("{{slack_url}}")).join("\n");
}

export function renderMarketingFooter(
  settings: Pick<EmailManagementSettings, "companyName" | "postalAddress" | "contactEmail">,
  prefUrl: string,
  unsubUrl: string,
): { plain: string; html: string } {
  const reason = "你收到此邮件，是因为你已订阅相应类别的产品更新与优惠。";
  const notice = "退订不会取消套餐；必要的账户、安全与账单通知仍会发送。";
  const identity = `${settings.companyName} · ${settings.postalAddress} · ${settings.contactEmail}`;
  const plain = `${reason}\n管理邮件偏好：${prefUrl}\n取消全部营销邮件：${unsubUrl}\n${notice}\n${identity}`;
  const html = `<footer><p>${reason}</p><p><a href="${escapeHtml(prefUrl)}">管理邮件偏好</a> · <a href="${escapeHtml(unsubUrl)}">取消全部营销邮件</a></p><p>${notice}</p><p>${escapeHtml(identity)}</p></footer>`;
  return { plain, html };
}

export function emailCategoryAllowed(prefs: EmailPreferences, category: string): boolean {
  switch (category) {
    case "productUpdates":
      return prefs.productUpdates;
    case "tutorials":
      return prefs.tutorials;
    case "offers":
      return prefs.offers;
    default:
      return false;
  }
}

export function defaultOnboardingSteps(nowIso: string): EmailOnboardingStep[] {
  return [
    {
      id: "hello",
      version: 1,
      enabled: true,
      subject: "Hello, welcome to XWorkmate",
      body: "Your account is ready. Review account settings, security options and your current plan to get started.",
      actionLabel: "",
      actionUrl: "",
      subjectEn: "",
      bodyEn: "",
      actionLabelEn: "",
      delayHours: 0,
      maxAgeHours: 24,
      skipPaidSubscribers: false,
      activatedAt: nowIso,
      updatedBy: "",
      updatedAt: nowIso,
    },
    {
      id: "first_steps",
      version: 1,
      enabled: true,
      subject: "Your first steps",
      body: "Open the regional entry pool, choose an entry available to your account, and connect in the app.",
      actionLabel: "",
      actionUrl: "",
      subjectEn: "",
      bodyEn: "",
      actionLabelEn: "",
      delayHours: 24,
      maxAgeHours: 72,
      skipPaidSubscribers: false,
      activatedAt: nowIso,
      updatedBy: "",
      updatedAt: nowIso,
    },
    {
      id: "discover_more",
      version: 1,
      enabled: false,
      subject: "Discover more",
      body: "After basic setup, visit integrations to connect the services you use.",
      actionLabel: "",
      actionUrl: "",
      subjectEn: "",
      bodyEn: "",
      actionLabelEn: "",
      delayHours: 72,
      maxAgeHours: 168,
      skipPaidSubscribers: true,
      activatedAt: nowIso,
      updatedBy: "",
      updatedAt: nowIso,
    },
  ];
}
