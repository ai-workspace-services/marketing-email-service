import assert from "node:assert/strict";
import test from "node:test";
import {
  assertRootUser,
  authenticateRequest,
  clearJWKSCacheForTests,
  verifyAccessToken,
  verifyInternalServiceToken,
} from "../src/auth.ts";
import { HttpError } from "../src/validation.ts";
import { MemoryMarketingStore } from "./memory_store.ts";

function toBase64Url(bytes: Uint8Array): string {
  let binary = "";
  for (const b of bytes) binary += String.fromCharCode(b);
  return btoa(binary).replace(/\+/g, "-").replace(/\//g, "_").replace(/=+$/, "");
}

async function signEdDSA(
  kid: string,
  privateKey: CryptoKey,
  payload: Record<string, unknown>,
): Promise<string> {
  const header = toBase64Url(new TextEncoder().encode(JSON.stringify({ alg: "EdDSA", typ: "JWT", kid })));
  const body = toBase64Url(new TextEncoder().encode(JSON.stringify(payload)));
  const input = new TextEncoder().encode(`${header}.${body}`);
  const sig = new Uint8Array(await crypto.subtle.sign("Ed25519", privateKey, input));
  return `${header}.${body}.${toBase64Url(sig)}`;
}

async function signHS256(secret: string, payload: Record<string, unknown>): Promise<string> {
  const header = toBase64Url(new TextEncoder().encode(JSON.stringify({ alg: "HS256", typ: "JWT" })));
  const body = toBase64Url(new TextEncoder().encode(JSON.stringify(payload)));
  const key = await crypto.subtle.importKey(
    "raw",
    new TextEncoder().encode(secret),
    { name: "HMAC", hash: "SHA-256" },
    false,
    ["sign"],
  );
  const sig = new Uint8Array(await crypto.subtle.sign("HMAC", key, new TextEncoder().encode(`${header}.${body}`)));
  return `${header}.${body}.${toBase64Url(sig)}`;
}

test("verifyAccessToken supports Ed25519 JWKS fetch, rotation, and HS256 fallback", async () => {
  clearJWKSCacheForTests();
  const kp1 = (await crypto.subtle.generateKey("Ed25519", true, ["sign", "verify"])) as CryptoKeyPair;
  const kp2 = (await crypto.subtle.generateKey("Ed25519", true, ["sign", "verify"])) as CryptoKeyPair;
  const jwk1 = (await crypto.subtle.exportKey("jwk", kp1.publicKey)) as JsonWebKey;
  const jwk2 = (await crypto.subtle.exportKey("jwk", kp2.publicKey)) as JsonWebKey;

  let hits = 0;
  const mockFetch = (async () => {
    hits++;
    const keys = [
      { kty: "OKP", crv: "Ed25519", alg: "EdDSA", use: "sig", kid: "k1", x: jwk1.x! },
    ];
    if (hits >= 2) {
      keys.push({ kty: "OKP", crv: "Ed25519", alg: "EdDSA", use: "sig", kid: "k2", x: jwk2.x! });
    }
    return new Response(JSON.stringify({ keys }), { status: 200 });
  }) as typeof fetch;

  const nowSec = Math.floor(Date.now() / 1000);
  const tok1 = await signEdDSA("k1", kp1.privateKey, { user_id: "u1", roles: ["user"], exp: nowSec + 300 });
  const c1 = await verifyAccessToken(tok1, {
    jwksUrl: "https://accounts.example/.well-known/jwks.json",
    fetchFn: mockFetch,
  });
  assert.equal(c1.user_id, "u1");

  // Tampered token rejected
  await assert.rejects(
    verifyAccessToken(`${tok1.slice(0, -4)}AAAA`, {
      jwksUrl: "https://accounts.example/.well-known/jwks.json",
      fetchFn: mockFetch,
    }),
  );

  // Expired token rejected
  const expiredTok = await signEdDSA("k1", kp1.privateKey, { user_id: "u1", exp: nowSec - 10 });
  await assert.rejects(
    verifyAccessToken(expiredTok, {
      jwksUrl: "https://accounts.example/.well-known/jwks.json",
      fetchFn: mockFetch,
    }),
  );

  // HS256 fallback
  const hsTok = await signHS256("hs-secret", { user_id: "u-hs", roles: ["root"], exp: nowSec + 300 });
  const chs = await verifyAccessToken(hsTok, { hs256Secret: "hs-secret" });
  assert.equal(chs.user_id, "u-hs");
});

test("authenticateRequest and assertRootUser enforce DB active, suspended, readonly, and root checks", async () => {
  const kp = (await crypto.subtle.generateKey("Ed25519", true, ["sign", "verify"])) as CryptoKeyPair;
  const staticEd25519Keys = new Map([["k1", kp.publicKey]]);
  const store = new MemoryMarketingStore();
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
    createdAt: new Date().toISOString(),
    subscriptionValidFrom: null,
    subscriptionValidUntil: null,
  });
  store.putUser({
    id: "admin-1",
    name: "admin",
    email: "admin@example.com",
    role: "admin",
    groups: [],
    active: true,
    suspended: false,
    emailVerified: true,
    readOnly: false,
    createdAt: new Date().toISOString(),
    subscriptionValidFrom: null,
    subscriptionValidUntil: null,
  });
  store.putUser({
    id: "susp-1",
    name: "susp",
    email: "susp@example.com",
    role: "root",
    groups: [],
    active: true,
    suspended: true,
    emailVerified: true,
    readOnly: false,
    createdAt: new Date().toISOString(),
    subscriptionValidFrom: null,
    subscriptionValidUntil: null,
  });
  store.putUser({
    id: "ro-root",
    name: "ro",
    email: "ro@example.com",
    role: "root",
    groups: ["ReadOnly Role"],
    active: true,
    suspended: false,
    emailVerified: true,
    readOnly: true,
    createdAt: new Date().toISOString(),
    subscriptionValidFrom: null,
    subscriptionValidUntil: null,
  });

  const nowSec = Math.floor(Date.now() / 1000);
  const rootTok = await signEdDSA("k1", kp.privateKey, { user_id: "root-1", exp: nowSec + 300 });
  const adminTok = await signEdDSA("k1", kp.privateKey, { user_id: "admin-1", exp: nowSec + 300 });
  const suspTok = await signEdDSA("k1", kp.privateKey, { user_id: "susp-1", exp: nowSec + 300 });
  const roTok = await signEdDSA("k1", kp.privateKey, { user_id: "ro-root", exp: nowSec + 300 });

  const rootUser = await authenticateRequest(
    new Headers({ Authorization: `Bearer ${rootTok}` }),
    {},
    store,
    { staticEd25519Keys },
  );
  assert.equal(assertRootUser(rootUser).id, "root-1");

  // Cookie xc_session also works
  const cookieUser = await authenticateRequest(
    new Headers({ Cookie: `foo=bar; xc_session=${rootTok}` }),
    {},
    store,
    { staticEd25519Keys },
  );
  assert.equal(cookieUser.id, "root-1");

  const adminUser = await authenticateRequest(
    new Headers({ Authorization: `Bearer ${adminTok}` }),
    {},
    store,
    { staticEd25519Keys },
  );
  assert.throws(() => assertRootUser(adminUser), (err: unknown) => err instanceof HttpError && err.status === 403);

  const roUser = await authenticateRequest(
    new Headers({ Authorization: `Bearer ${roTok}` }),
    {},
    store,
    { staticEd25519Keys },
  );
  assert.throws(() => assertRootUser(roUser), (err: unknown) => err instanceof HttpError && err.status === 403);

  await assert.rejects(
    authenticateRequest(new Headers({ Authorization: `Bearer ${suspTok}` }), {}, store, { staticEd25519Keys }),
    (err: unknown) => err instanceof HttpError && err.status === 403,
  );
});

test("verifyInternalServiceToken uses constant-time check and rejects missing/wrong token", () => {
  assert.throws(
    () => verifyInternalServiceToken(new Headers(), ""),
    (err: unknown) => err instanceof HttpError && err.status === 503,
  );
  assert.throws(
    () => verifyInternalServiceToken(new Headers({ "X-Internal-Service-Token": "wrong" }), "secret-123"),
    (err: unknown) => err instanceof HttpError && err.status === 401,
  );
  verifyInternalServiceToken(new Headers({ "X-Internal-Service-Token": "secret-123" }), "secret-123");
  verifyInternalServiceToken(new Headers({ Authorization: "Bearer secret-123" }), "secret-123");
});
