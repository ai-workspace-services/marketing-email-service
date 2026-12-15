export interface HyperdriveBinding {
  connectionString: string;
}

export interface WorkerEnv {
  HYPERDRIVE?: HyperdriveBinding;
  ACCOUNTS_JWKS_URL?: string;
  JWT_ACCESS_SECRET?: string;
  INTERNAL_SERVICE_TOKEN?: string;
  MARKETING_SENDER_READY?: string;
  MARKETING_BACKGROUND_ENABLED?: string;
}

export interface EmailCampaign {
  id: string;
  version: number;
  kind: string;
  subject: string;
  body: string;
  actionLabel: string;
  actionUrl: string;
  audience: string;
  deliveryMode: string;
  status: string;
  createdBy: string;
  createdAt: string;
  updatedAt: string;
}

export interface EmailOnboardingStep {
  id: string;
  version: number;
  enabled: boolean;
  subject: string;
  body: string;
  actionLabel: string;
  actionUrl: string;
  subjectEn: string;
  bodyEn: string;
  actionLabelEn: string;
  delayHours: number;
  maxAgeHours: number;
  skipPaidSubscribers: boolean;
  activatedAt: string;
  updatedBy: string;
  updatedAt: string;
}

export interface EmailDelivery {
  id: string;
  dedupeKey?: string;
  campaignId: string;
  stepId: string;
  userId: string;
  email?: string;
  subject: string;
  body?: string;
  actionLabel?: string;
  actionUrl?: string;
  category: string;
  deliveryMode: string;
  audience?: string;
  status: string;
  attempts: number;
  dueAt: string;
  sentAt: string | null;
  lastError: string;
  createdAt: string;
  updatedAt: string;
}

export interface EmailSuppression {
  email: string;
  reason: string;
  updatedBy: string;
  createdAt: string;
}

export interface EmailManagementSettings {
  version: number;
  companyName: string;
  postalAddress: string;
  contactEmail: string;
  consoleUrl: string;
  slackInviteUrl: string;
  slackInviteExpiresAt: string | null;
}

export interface EmailPreferences {
  productUpdates: boolean;
  tutorials: boolean;
  offers: boolean;
  frequency: "monthly" | "important" | string;
  version: number;
}

export interface EmailPreferenceTokenRecord {
  hash: string;
  userId: string;
  email: string;
  purpose: "preferences" | "unsubscribe" | string;
  expiresAt: string;
}

export interface AccountUser {
  id: string;
  name: string;
  email: string;
  role: string;
  groups: string[];
  active: boolean;
  suspended: boolean;
  emailVerified: boolean;
  readOnly: boolean;
  createdAt: string;
  subscriptionValidFrom: string | null;
  subscriptionValidUntil: string | null;
}

export interface NetworkTeam {
  id: string;
  name: string;
  validFrom: string;
  validUntil: string;
  active: boolean;
}

export interface SubscriptionRecord {
  id: string;
  userId: string;
  kind: string;
  status: string;
  meta: Record<string, unknown>;
}
