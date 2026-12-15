import assert from "node:assert/strict";
import test from "node:test";
import {
  applyEmailVariables,
  defaultOnboardingSteps,
  mergeBilingual,
  recipientDisplayName,
  validateEmailManagementSettings,
  validateOnboardingStep,
} from "../src/validation.ts";

test("mergeBilingual matches Go format and >200 UTF-8 byte subject fallback", () => {
  const merged = mergeBilingual({
    subject: "你好 {{name}}",
    subjectEn: "Hello {{name}}",
    body: "中文正文\n加入 Slack：{{slack_url}}",
    bodyEn: "English body\nJoin Slack: {{slack_url}}",
    actionLabel: "打开控制台",
    actionLabelEn: "Open Console",
  });
  assert.equal(merged.subject, "你好 {{name}} | Hello {{name}}");
  assert.equal(
    merged.body,
    "中文正文\n加入 Slack：{{slack_url}}\n\n----------------------------------------\nEnglish\n\nEnglish body\nJoin Slack: {{slack_url}}",
  );
  assert.equal(merged.actionLabel, "打开控制台 / Open Console");

  // 40 CJK chars (120 UTF-8 bytes) + " | " + 90 ASCII chars > 200 UTF-8 bytes
  const longSubject = "中".repeat(40);
  const longMerged = mergeBilingual({
    subject: longSubject,
    subjectEn: "a".repeat(90),
    body: "body",
    bodyEn: "bodyEn",
    actionLabel: "",
    actionLabelEn: "",
  });
  assert.equal(longMerged.subject, longSubject);
});

test("applyEmailVariables substitutes name fallback and removes expired or empty slack_url lines", () => {
  assert.equal(recipientDisplayName({ name: "  ", email: "alice.local@example.com" }), "alice.local");
  assert.equal(recipientDisplayName({ name: "Bob", email: "bob@example.com" }), "Bob");

  const now = new Date("2026-12-15T10:00:00Z");
  const expired = applyEmailVariables(
    "Hello {{name}}\nJoin Slack: {{slack_url}}\nSee details",
    "alice.local",
    { slackInviteUrl: "https://join.slack.com/t/x/shared_invite/123", slackInviteExpiresAt: "2026-12-15T09:00:00Z" },
    now,
  );
  assert.equal(expired, "Hello alice.local\nSee details");

  const empty = applyEmailVariables(
    "Hello {{name}}\nJoin Slack: {{slack_url}}\nSee details",
    "alice.local",
    { slackInviteUrl: "", slackInviteExpiresAt: null },
    now,
  );
  assert.equal(empty, "Hello alice.local\nSee details");

  const active = applyEmailVariables(
    "Hello {{name}}\nJoin Slack: {{slack_url}}\nSee details",
    "Bob",
    { slackInviteUrl: "https://join.slack.com/t/x/shared_invite/active", slackInviteExpiresAt: "2026-12-16T00:00:00Z" },
    now,
  );
  assert.equal(active, "Hello Bob\nJoin Slack: https://join.slack.com/t/x/shared_invite/active\nSee details");
});

test("validateOnboardingStep enforces window, skipPaidSubscribers, and bilingual rules", () => {
  const defaults = defaultOnboardingSteps(new Date().toISOString());
  const byId = Object.fromEntries(defaults.map((s) => [s.id, s]));

  assert.equal(byId.hello.maxAgeHours, 24);
  assert.equal(byId.first_steps.maxAgeHours, 72);
  assert.equal(byId.discover_more.maxAgeHours, 168);
  assert.equal(byId.discover_more.skipPaidSubscribers, true);
  assert.equal(byId.discover_more.enabled, false);

  assert.equal(validateOnboardingStep({ ...byId.hello, delayHours: 24 }), "Hello is immediate; tutorial delay must be 24–720 hours");
  assert.equal(
    validateOnboardingStep({ ...byId.first_steps, maxAgeHours: 24 }),
    "maxAgeHours must be 0 or greater than delayHours and at most 720",
  );
  assert.equal(
    validateOnboardingStep({ ...byId.discover_more, skipPaidSubscribers: false }),
    "discover_more must skip paid subscribers",
  );
  assert.equal(
    validateOnboardingStep({ ...byId.hello, subjectEn: "Only En", bodyEn: "" }),
    "subjectEn and bodyEn must either both be empty or both be non-empty",
  );
  assert.equal(
    validateOnboardingStep({ ...byId.hello, actionUrl: "", actionLabel: "", actionLabelEn: "Open" }),
    "actionLabelEn requires actionUrl",
  );
  assert.equal(validateOnboardingStep(byId.discover_more), null);
});

test("validateEmailManagementSettings validates slackInviteUrl and slackInviteExpiresAt", () => {
  const base = {
    version: 1,
    companyName: "Example LLC",
    postalAddress: "Example St",
    contactEmail: "support@example.com",
    consoleUrl: "https://console.example",
  };
  for (const bad of [
    "http://join.slack.com/t/abc",
    "https://evil.example.com/t/abc",
    "https://slack.com/t/abc",
    "https://user:pass@join.slack.com/t/abc",
    "https://join.slack.com/t/abc\nfoo",
  ]) {
    const res = validateEmailManagementSettings({ ...base, slackInviteUrl: bad });
    assert.ok(res.error, `expected error for ${bad}`);
  }
  const ok = validateEmailManagementSettings({
    ...base,
    slackInviteUrl: "https://workspace.slack.com/join/shared_invite/zt-123",
    slackInviteExpiresAt: "2026-12-20T00:00:00Z",
  });
  assert.equal(ok.error, undefined);
  assert.equal(ok.value?.slackInviteUrl, "https://workspace.slack.com/join/shared_invite/zt-123");
  assert.equal(ok.value?.slackInviteExpiresAt, "2026-12-20T00:00:00.000Z");
});
