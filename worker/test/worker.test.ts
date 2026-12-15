import assert from "node:assert/strict";
import test from "node:test";
import { createApp } from "../src/index.ts";
import type { WorkerEnv } from "../src/types.ts";
import { MemoryMarketingStore } from "./memory_store.ts";

function toBase64Url(bytes: Uint8Array): string {
  let binary = "";
  for (const b of bytes) binary += String.fromCharCode(b);
  return btoa(binary).replace(/\+/g, "-").replace(/\//g, "_").replace(/=+$/, "");
}

async function signEdDSA(kid: string, privateKey: CryptoKey, payload: Record<string, unknown>): Promise<string> {
  const header = toBase64Url(new TextEncoder().encode(JSON.stringify({ alg: "EdDSA", typ: "JWT", kid })));
  const body = toBase64Url(new TextEncoder().encode(JSON.stringify(payload)));
  const sig = new Uint8Array(await crypto.subtle.sign("Ed25519", privateKey, new TextEncoder().encode(`${header}.${body}`)));
  return `${header}.${body}.${toBase64Url(sig)}`;
}

async function setupEnv() {
  const kp = (await crypto.subtle.generateKey("Ed25519", true, ["sign", "verify"])) as CryptoKeyPair;
  const store = new MemoryMarketingStore();
  const now = new Date("2026-12-15T10:00:00Z");
  const createdRecent = new Date(now.getTime() - 2 * 3600 * 1000).toISOString();

  store.putUser({
    id: "root-1",
    name: "root",
    email: "root@example.com",
    role: "root",
    groups: [],
    active: true,
    suspended: false,
    emailVerified: true,
    readOnly: false,
    createdAt: createdRecent,
    subscriptionValidFrom: null,
    subscriptionValidUntil: null,
  });
  store.putUser({
    id: "user-1",
    name: "Alice",
    email: "alice@example.com",
    role: "user",
    groups: [],
    active: true,
    suspended: false,
    emailVerified: true,
    readOnly: false,
    createdAt: createdRecent,
    subscriptionValidFrom: null,
    subscriptionValidUntil: null,
  });

  await store.saveEmailManagementSettings(
    {
      version: 0,
      companyName: "Example LLC",
      postalAddress: "Example Street 1",
      contactEmail: "support@example.com",
      consoleUrl: "https://console.example",
      slackInviteUrl: "",
      slackInviteExpiresAt: null,
    },
    "root-1",
  );

  const env: WorkerEnv = {
    INTERNAL_SERVICE_TOKEN: "internal-secret",
    MARKETING_SENDER_READY: "true",
    MARKETING_BACKGROUND_ENABLED: "true",
  };
  const app = createApp({
    createStore: () => store,
    authOptions: { staticEd25519Keys: new Map([["test-k1", kp.publicKey]]) },
    now: () => now,
  });
  const nowSec = Math.floor(Date.now() / 1000);
  const rootToken = await signEdDSA("test-k1", kp.privateKey, { user_id: "root-1", exp: nowSec + 3600 });
  const userToken = await signEdDSA("test-k1", kp.privateKey, { user_id: "user-1", exp: nowSec + 3600 });
  return { app, env, store, rootToken, userToken, now };
}

test("healthz, readyz, ping, and Hyperdrive fallback headers", async () => {
  const { app, env, store } = await setupEnv();

  for (const path of ["/healthz", "/api/health"]) {
    const res = await app.request(path, { method: "GET" }, env);
    assert.equal(res.status, 200);
    const body = (await res.json()) as Record<string, string>;
    assert.deepEqual(body, {
      status: "ok",
      service: "marketing-email-service",
      executor: "cf-worker",
      mode: "http-edge",
    });
  }

  const pingRes = await app.request("/api/ping", { method: "GET" }, env);
  assert.equal(pingRes.status, 200);
  assert.deepEqual(await pingRes.json(), {
    service: "marketing-email-service",
    executor: "cf-worker",
    status: "ok",
  });

  const readyOk = await app.request("/readyz", { method: "GET" }, env);
  assert.equal(readyOk.status, 200);

  store.failPing = true;
  const readyFail = await app.request("/readyz", { method: "GET" }, env);
  assert.equal(readyFail.status, 503);
  assert.equal(readyFail.headers.get("X-Marketing-Fallback"), "origin-go");

  // Real PgMarketingStore with missing HYPERDRIVE returns 503 + X-Marketing-Fallback: origin-go
  const prodApp = createApp();
  const noHyperdrive = await prodApp.request("/readyz", { method: "GET" }, {});
  assert.equal(noHyperdrive.status, 503);
  assert.equal(noHyperdrive.headers.get("X-Marketing-Fallback"), "origin-go");
});

test("heavy batch/preview/launch/dispatch endpoints return 503 + X-Marketing-Fallback: origin-go", async () => {
  const { app, env, rootToken } = await setupEnv();
  const heavyPaths = [
    "/api/auth/admin/email-campaigns/camp-1/preview",
    "/api/auth/admin/email-campaigns/camp-1/launch",
    "/api/auth/admin/email-onboarding-batch/preview",
    "/api/auth/admin/email-onboarding-batch/send",
    "/api/auth/admin/email-dispatch",
    "/api/internal/marketing-email/dispatch",
  ];
  for (const path of heavyPaths) {
    const res = await app.request(
      path,
      {
        method: "POST",
        headers: { Authorization: `Bearer ${rootToken}`, "Content-Type": "application/json" },
        body: "{}",
      },
      env,
    );
    assert.equal(res.status, 503, `expected 503 for ${path}`);
    assert.equal(res.headers.get("X-Marketing-Fallback"), "origin-go", `missing fallback header on ${path}`);
  }
});

test("email preferences and RFC 8058 unsubscribe enforce privacy headers, token scope, and CAS", async () => {
  const { app, env, store, userToken } = await setupEnv();
  const prefToken = await store.issueEmailPreferenceToken("user-1", "alice@example.com", "preferences");
  const unsubToken = await store.issueEmailPreferenceToken("user-1", "alice@example.com", "unsubscribe");

  const getRes = await app.request(`/api/auth/email-preferences?key=${prefToken}`, { method: "GET" }, env);
  assert.equal(getRes.status, 200);
  assert.equal(getRes.headers.get("Cache-Control"), "no-store");
  assert.equal(getRes.headers.get("Referrer-Policy"), "no-referrer");
  assert.equal(getRes.headers.get("X-Robots-Tag"), "noindex, nofollow");

  const p0 = (await getRes.json()) as Record<string, unknown>;
  assert.equal(p0.productUpdates, false);
  assert.equal(p0.version, 0);

  const putRes = await app.request(
    `/api/auth/email-preferences?key=${prefToken}`,
    {
      method: "PUT",
      headers: { "Content-Type": "application/json" },
      body: JSON.stringify({ productUpdates: true, tutorials: true, offers: false, frequency: "important", version: 0 }),
    },
    env,
  );
  assert.equal(putRes.status, 200);
  const p1 = (await putRes.json()) as Record<string, unknown>;
  assert.equal(p1.version, 1);

  // Token purpose isolation: unsubscribe token cannot mutate preferences
  const wrongPurpose = await app.request(
    `/api/auth/email-preferences?key=${unsubToken}`,
    {
      method: "PUT",
      headers: { "Content-Type": "application/json" },
      body: JSON.stringify({ productUpdates: false, tutorials: false, offers: false, frequency: "monthly", version: 1 }),
    },
    env,
  );
  assert.equal(wrongPurpose.status, 401);

  // Idempotent unsubscribe
  for (let i = 0; i < 2; i++) {
    const unsubRes = await app.request(`/api/auth/email-unsubscribe?key=${unsubToken}`, { method: "POST" }, env);
    assert.equal(unsubRes.status, 204);
    assert.equal(unsubRes.headers.get("Cache-Control"), "no-store");
  }

  // Stale CAS rejected with 409
  const staleRes = await app.request(
    `/api/auth/email-preferences?key=${prefToken}`,
    {
      method: "PUT",
      headers: { "Content-Type": "application/json" },
      body: JSON.stringify({ productUpdates: true, tutorials: false, offers: false, frequency: "important", version: 1 }),
    },
    env,
  );
  assert.equal(staleRes.status, 409);

  // Authenticated JWT read works too
  const jwtGet = await app.request(
    "/api/auth/email-preferences",
    { method: "GET", headers: { Authorization: `Bearer ${userToken}` } },
    env,
  );
  assert.equal(jwtGet.status, 200);
  const latest = (await jwtGet.json()) as Record<string, unknown>;
  assert.equal(latest.productUpdates, false);
  assert.equal(store.preferenceEvents.length, 3);
});

test("admin CRUD, onboarding validation, management Slack URL, and suppressions work end-to-end", async () => {
  const { app, env, store, rootToken, userToken } = await setupEnv();
  const rootHeaders = { Authorization: `Bearer ${rootToken}`, "Content-Type": "application/json" };

  // Non-root rejected
  const nonRoot = await app.request(
    "/api/auth/admin/email-campaigns",
    { method: "GET", headers: { Authorization: `Bearer ${userToken}` } },
    env,
  );
  assert.equal(nonRoot.status, 403);

  // Campaign create -> update -> cancel
  const createCamp = await app.request(
    "/api/auth/admin/email-campaigns",
    {
      method: "POST",
      headers: rootHeaders,
      body: JSON.stringify({
        kind: "feature",
        subject: "v2.0 Launch",
        body: "Details here",
        actionLabel: "Open",
        actionUrl: "https://console.example/open",
        audience: "all",
        deliveryMode: "important",
      }),
    },
    env,
  );
  assert.equal(createCamp.status, 201);
  const camp = (await createCamp.json()) as { id: string; version: number };

  const updCamp = await app.request(
    `/api/auth/admin/email-campaigns/${camp.id}`,
    {
      method: "PUT",
      headers: rootHeaders,
      body: JSON.stringify({
        version: camp.version,
        kind: "feature",
        subject: "v2.1 Launch",
        body: "Updated details",
        actionLabel: "",
        actionUrl: "",
        audience: "free",
        deliveryMode: "monthly",
      }),
    },
    env,
  );
  assert.equal(updCamp.status, 200);

  const cancelCamp = await app.request(
    `/api/auth/admin/email-campaigns/${camp.id}/cancel`,
    { method: "POST", headers: rootHeaders },
    env,
  );
  assert.equal(cancelCamp.status, 204);

  // Onboarding GET + PUT validation & bilingual fields
  const getOnb = await app.request("/api/auth/admin/email-onboarding", { method: "GET", headers: rootHeaders }, env);
  assert.equal(getOnb.status, 200);
  const onbBody = (await getOnb.json()) as { steps: Array<Record<string, unknown>> };
  assert.equal(onbBody.steps.length, 3);
  const discover = onbBody.steps.find((s) => s.id === "discover_more")!;
  assert.equal(discover.skipPaidSubscribers, true);
  assert.equal(discover.maxAgeHours, 168);

  const badDiscover = await app.request(
    "/api/auth/admin/email-onboarding/discover_more",
    {
      method: "PUT",
      headers: rootHeaders,
      body: JSON.stringify({ ...discover, skipPaidSubscribers: false }),
    },
    env,
  );
  assert.equal(badDiscover.status, 400);

  const goodHello = onbBody.steps.find((s) => s.id === "hello")!;
  const saveHello = await app.request(
    "/api/auth/admin/email-onboarding/hello",
    {
      method: "PUT",
      headers: rootHeaders,
      body: JSON.stringify({
        ...goodHello,
        subject: "你好 {{name}}",
        body: "中文\n加入：{{slack_url}}",
        subjectEn: "Hello {{name}}",
        bodyEn: "English\nJoin: {{slack_url}}",
      }),
    },
    env,
  );
  assert.equal(saveHello.status, 204);

  // Management settings with Slack invite URL + preview
  const getMgmt = await app.request("/api/auth/admin/email-management", { method: "GET", headers: rootHeaders }, env);
  const mgmt = (await getMgmt.json()) as Record<string, unknown>;
  const putMgmt = await app.request(
    "/api/auth/admin/email-management",
    {
      method: "PUT",
      headers: rootHeaders,
      body: JSON.stringify({
        ...mgmt,
        slackInviteUrl: "https://join.slack.com/t/xworkmate/shared_invite/test",
        slackInviteExpiresAt: "2026-12-30T00:00:00Z",
      }),
    },
    env,
  );
  assert.equal(putMgmt.status, 200);

  const previewFooter = await app.request(
    "/api/auth/admin/email-management/preview",
    { method: "POST", headers: rootHeaders, body: "{}" },
    env,
  );
  assert.equal(previewFooter.status, 200);
  const previewJson = (await previewFooter.json()) as Record<string, string>;
  assert.ok(previewJson.oneClickUrl.includes("/api/auth/email-unsubscribe?key="));

  // Suppressions PUT + GET
  const putSupp = await app.request(
    "/api/auth/admin/email-suppressions",
    { method: "PUT", headers: rootHeaders, body: JSON.stringify({ email: "bounced@example.com", reason: "bounce" }) },
    env,
  );
  assert.equal(putSupp.status, 200);
  const suppJson = (await putSupp.json()) as { suppressions: Array<{ email: string }> };
  assert.equal(suppJson.suppressions[0].email, "bounced@example.com");

  // Delivery retry & confirm-accepted
  store.deliveries.set("del-1", {
    id: "del-1",
    dedupeKey: "campaign:c1:u1",
    campaignId: "",
    stepId: "hello",
    userId: "user-1",
    subject: "Hi",
    category: "",
    deliveryMode: "important",
    status: "uncertain",
    attempts: 1,
    dueAt: new Date().toISOString(),
    sentAt: null,
    lastError: "unknown",
    createdAt: new Date().toISOString(),
    updatedAt: new Date().toISOString(),
  });
  const confirmDel = await app.request(
    "/api/auth/admin/email-deliveries/del-1/confirm-accepted",
    { method: "POST", headers: rootHeaders, body: JSON.stringify({ confirmed: true }) },
    env,
  );
  assert.equal(confirmDel.status, 204);
  assert.equal(store.deliveries.get("del-1")?.status, "sent");
});

test("internal onboarding enroll respects windows, skipPaidSubscribers, and bilingual merge", async () => {
  const { app, env, store, now } = await setupEnv();
  const steps = await store.listOnboardingSteps();
  for (const s of steps) {
    await store.saveOnboardingStep(
      {
        ...s,
        enabled: true,
        subject: `ZH ${s.id}`,
        body: `Body ${s.id}`,
        subjectEn: `EN ${s.id}`,
        bodyEn: `English ${s.id}`,
        skipPaidSubscribers: s.id === "discover_more",
      },
      "root-1",
    );
  }
  // Set activatedAt in the past so users created 30h ago qualify
  const pastActivated = new Date(now.getTime() - 100 * 3600 * 1000).toISOString();
  for (const s of store.onboardingSteps.values()) {
    s.activatedAt = pastActivated;
  }

  // Free user created 30h ago: hello window (24h) expired, first_steps (72h) & discover_more (168h) enrolled
  const created30hAgo = new Date(now.getTime() - 30 * 3600 * 1000).toISOString();
  store.putUser({
    id: "free-30h",
    name: "Free",
    email: "free@example.com",
    role: "user",
    groups: [],
    active: true,
    suspended: false,
    emailVerified: true,
    readOnly: false,
    createdAt: created30hAgo,
    subscriptionValidFrom: null,
    subscriptionValidUntil: null,
  });

  // Paid user created 30h ago: discover_more skipped!
  store.putUser({
    id: "paid-30h",
    name: "Paid",
    email: "paid@example.com",
    role: "user",
    groups: [],
    active: true,
    suspended: false,
    emailVerified: true,
    readOnly: false,
    createdAt: created30hAgo,
    subscriptionValidFrom: null,
    subscriptionValidUntil: null,
  });
  store.subscriptions.set("paid-30h", [
    {
      id: "sub-1",
      userId: "paid-30h",
      kind: "subscription",
      status: "active",
      meta: { expiresAt: new Date(now.getTime() + 48 * 3600 * 1000).toISOString() },
    },
  ]);

  const enrollFree = await app.request(
    "/api/internal/marketing-email/onboarding/enroll",
    {
      method: "POST",
      headers: { "X-Internal-Service-Token": "internal-secret", "Content-Type": "application/json" },
      body: JSON.stringify({ userId: "free-30h" }),
    },
    env,
  );
  assert.equal(enrollFree.status, 202);

  const freeDeliveries = Array.from(store.deliveries.values()).filter((d) => d.userId === "free-30h");
  assert.equal(freeDeliveries.length, 2);
  assert.deepEqual(
    freeDeliveries.map((d) => d.stepId).sort(),
    ["discover_more", "first_steps"],
  );
  assert.equal(freeDeliveries[0].subject, `ZH ${freeDeliveries[0].stepId} | EN ${freeDeliveries[0].stepId}`);

  const enrollPaid = await app.request(
    "/api/internal/marketing-email/onboarding/enroll",
    {
      method: "POST",
      headers: { "X-Internal-Service-Token": "internal-secret", "Content-Type": "application/json" },
      body: JSON.stringify({ userId: "paid-30h" }),
    },
    env,
  );
  assert.equal(enrollPaid.status, 202);
  const paidDeliveries = Array.from(store.deliveries.values()).filter((d) => d.userId === "paid-30h");
  assert.deepEqual(
    paidDeliveries.map((d) => d.stepId),
    ["first_steps"],
  );
});

test("sender readiness gate, onboarding version conflict, and completed campaign projection", async () => {
  const { app, env, store, rootToken } = await setupEnv();
  const rootHeaders = { Authorization: `Bearer ${rootToken}`, "Content-Type": "application/json" };

  // When MARKETING_SENDER_READY is false, enabling an onboarding step returns 503 + X-Marketing-Fallback: origin-go
  const steps = await store.listOnboardingSteps();
  const hello = steps.find((s) => s.id === "hello")!;
  const noSenderRes = await app.request(
    "/api/auth/admin/email-onboarding/hello",
    {
      method: "PUT",
      headers: rootHeaders,
      body: JSON.stringify({ ...hello, enabled: true }),
    },
    { ...env, MARKETING_SENDER_READY: "false" },
  );
  assert.equal(noSenderRes.status, 503);
  assert.equal(noSenderRes.headers.get("X-Marketing-Fallback"), "origin-go");

  // Save hello once, then attempt stale version update -> 409
  const okSave = await app.request(
    "/api/auth/admin/email-onboarding/hello",
    {
      method: "PUT",
      headers: rootHeaders,
      body: JSON.stringify({ ...hello, subject: "Updated Hello" }),
    },
    env,
  );
  assert.equal(okSave.status, 204);

  const staleSave = await app.request(
    "/api/auth/admin/email-onboarding/hello",
    {
      method: "PUT",
      headers: rootHeaders,
      body: JSON.stringify({ ...hello, subject: "Stale Hello" }),
    },
    env,
  );
  assert.equal(staleSave.status, 409);

  // Queued campaign with 0 pending deliveries projects status="completed"
  const c = await store.createEmailCampaign(
    {
      kind: "announcement",
      subject: "Completed",
      body: "Done",
      actionLabel: "",
      actionUrl: "",
      audience: "all",
      deliveryMode: "important",
    },
    "root-1",
  );
  store.campaigns.get(c.id)!.status = "queued";
  const listRes = await app.request("/api/auth/admin/email-campaigns", { method: "GET", headers: rootHeaders }, env);
  assert.equal(listRes.status, 200);
  const listBody = (await listRes.json()) as {
    campaigns: Array<{ id: string; status: string }>;
    senderReady: boolean;
    backgroundEnabled: boolean;
  };
  assert.equal(listBody.senderReady, true);
  assert.equal(listBody.backgroundEnabled, true);
  assert.equal(listBody.campaigns.find((item) => item.id === c.id)?.status, "completed");
});
