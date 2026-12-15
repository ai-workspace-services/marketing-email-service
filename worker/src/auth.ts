import type { AccountUser, WorkerEnv } from "./types.ts";
import { HttpError, isReadOnlyAccount, isRootRole } from "./validation.ts";

export interface JWK {
  kty: string;
  crv: string;
  alg?: string;
  use?: string;
  kid: string;
  x: string;
}

export interface JWKS {
  keys: JWK[];
}

export interface AccessTokenClaims {
  user_id?: string;
  sub?: string;
  email?: string;
  roles?: string[];
  role?: string;
  mfa_verified?: boolean;
  exp?: number;
  nbf?: number;
  iat?: number;
}

export interface AuthUserLookup {
  lookupUserById(userId: string): Promise<AccountUser | null>;
}

export interface AuthOptions {
  jwksUrl?: string;
  hs256Secret?: string;
  internalToken?: string;
  staticEd25519Keys?: Map<string, CryptoKey>;
  fetchFn?: typeof fetch;
  nowSeconds?: () => number;
}

const DEFAULT_CACHE_TTL_MS = 5 * 60_000;
const REFRESH_MIN_GAP_MS = 5_000;

interface CachedJWKS {
  keysByKid: Map<string, CryptoKey>;
  fetchedAt: number;
}

const jwksCache = new Map<string, CachedJWKS>();

export function clearJWKSCacheForTests(): void {
  jwksCache.clear();
}

export function decodeBase64Flexible(input: string): Uint8Array {
  const normalized = input.trim().replace(/-/g, "+").replace(/_/g, "/");
  const pad = normalized.length % 4 === 0 ? "" : "=".repeat(4 - (normalized.length % 4));
  const binary = atob(normalized + pad);
  const bytes = new Uint8Array(binary.length);
  for (let i = 0; i < binary.length; i++) {
    bytes[i] = binary.charCodeAt(i);
  }
  return bytes;
}

function decodeBase64UrlJSON<T>(segment: string): T {
  const bytes = decodeBase64Flexible(segment);
  return JSON.parse(new TextDecoder().decode(bytes)) as T;
}

export function constantTimeEqualBytes(a: Uint8Array, b: Uint8Array): boolean {
  if (a.length !== b.length) return false;
  let diff = 0;
  for (let i = 0; i < a.length; i++) {
    diff |= a[i] ^ b[i];
  }
  return diff === 0;
}

export function constantTimeEqualStrings(a: string, b: string): boolean {
  const enc = new TextEncoder();
  return constantTimeEqualBytes(enc.encode(a), enc.encode(b));
}

async function fetchJWKSKeys(
  jwksUrl: string,
  force: boolean,
  fetchFn: typeof fetch,
): Promise<Map<string, CryptoKey>> {
  const now = Date.now();
  const cached = jwksCache.get(jwksUrl);
  if (cached) {
    if (!force && now - cached.fetchedAt < DEFAULT_CACHE_TTL_MS) {
      return cached.keysByKid;
    }
    if (force && now - cached.fetchedAt < REFRESH_MIN_GAP_MS) {
      return cached.keysByKid;
    }
  }

  const resp = await fetchFn(jwksUrl, { headers: { Accept: "application/json" } });
  if (!resp.ok) {
    if (cached) return cached.keysByKid;
    throw new Error(`JWKS fetch failed: HTTP ${resp.status}`);
  }
  const doc = (await resp.json()) as JWKS;
  const keysByKid = new Map<string, CryptoKey>();
  for (const k of doc.keys ?? []) {
    if (k.kty !== "OKP" || k.crv !== "Ed25519" || !k.kid?.trim() || !k.x?.trim()) {
      continue;
    }
    const key = await crypto.subtle.importKey(
      "jwk",
      { kty: "OKP", crv: "Ed25519", x: k.x },
      "Ed25519",
      false,
      ["verify"],
    );
    keysByKid.set(k.kid.trim(), key);
  }
  jwksCache.set(jwksUrl, { keysByKid, fetchedAt: now });
  return keysByKid;
}

export async function verifyAccessToken(
  rawToken: string,
  options: AuthOptions,
): Promise<AccessTokenClaims> {
  const parts = rawToken.trim().split(".");
  if (parts.length !== 3) {
    throw new Error("malformed JWT");
  }
  const [headerB64, payloadB64, sigB64] = parts;
  const header = decodeBase64UrlJSON<{ alg?: string; kid?: string }>(headerB64);
  const claims = decodeBase64UrlJSON<AccessTokenClaims>(payloadB64);
  const signingInput = new TextEncoder().encode(`${headerB64}.${payloadB64}`);
  const sigBytes = decodeBase64Flexible(sigB64);
  const fetchFn = options.fetchFn ?? fetch;

  let verified = false;
  if (header.alg === "EdDSA") {
    const kid = (header.kid ?? "").trim();
    let pubKey = kid ? options.staticEd25519Keys?.get(kid) : undefined;
    if (!pubKey && !kid && options.staticEd25519Keys?.size === 1) {
      pubKey = options.staticEd25519Keys.values().next().value;
    }
    if (!pubKey && options.jwksUrl) {
      let keys = await fetchJWKSKeys(options.jwksUrl, false, fetchFn);
      pubKey = kid ? keys.get(kid) : keys.size === 1 ? keys.values().next().value : undefined;
      if (!pubKey) {
        keys = await fetchJWKSKeys(options.jwksUrl, true, fetchFn);
        pubKey = kid ? keys.get(kid) : keys.size === 1 ? keys.values().next().value : undefined;
      }
    }
    if (!pubKey) {
      throw new Error(`signing key "${kid}" not found`);
    }
    verified = await crypto.subtle.verify("Ed25519", pubKey, sigBytes, signingInput);
  } else if (header.alg === "HS256") {
    const secret = (options.hs256Secret ?? "").trim();
    if (!secret) {
      throw new Error("HS256 verification key not configured");
    }
    const hmacKey = await crypto.subtle.importKey(
      "raw",
      new TextEncoder().encode(secret),
      { name: "HMAC", hash: "SHA-256" },
      false,
      ["sign"],
    );
    const expected = new Uint8Array(await crypto.subtle.sign("HMAC", hmacKey, signingInput));
    verified = constantTimeEqualBytes(expected, sigBytes);
  } else {
    throw new Error(`unsupported JWT algorithm: ${header.alg ?? "none"}`);
  }

  if (!verified) {
    throw new Error("invalid access token signature");
  }

  const nowSec = options.nowSeconds ? options.nowSeconds() : Math.floor(Date.now() / 1000);
  if (typeof claims.exp === "number" && nowSec >= claims.exp) {
    throw new Error("token expired");
  }
  if (typeof claims.nbf === "number" && nowSec < claims.nbf) {
    throw new Error("token not active yet");
  }
  return claims;
}

export function extractBearerOrCookie(headers: Headers): string {
  const auth = headers.get("Authorization") ?? "";
  if (auth.startsWith("Bearer ")) {
    const token = auth.slice("Bearer ".length).trim();
    if (token) return token;
  }
  const cookieHeader = headers.get("Cookie") ?? "";
  if (cookieHeader) {
    for (const part of cookieHeader.split(";")) {
      const eq = part.indexOf("=");
      if (eq <= 0) continue;
      const name = part.slice(0, eq).trim();
      if (name === "xc_session") {
        const val = decodeURIComponent(part.slice(eq + 1).trim());
        if (val) return val;
      }
    }
  }
  return "";
}

export async function authenticateRequest(
  headers: Headers,
  env: WorkerEnv,
  lookup: AuthUserLookup | null,
  options: AuthOptions = {},
): Promise<AccountUser> {
  const token = extractBearerOrCookie(headers);
  if (!token) {
    throw new HttpError(401, "unauthorized", "missing authorization header");
  }

  let claims: AccessTokenClaims;
  try {
    claims = await verifyAccessToken(token, {
      jwksUrl: options.jwksUrl ?? env.ACCOUNTS_JWKS_URL?.trim(),
      hs256Secret: options.hs256Secret ?? env.JWT_ACCESS_SECRET?.trim(),
      staticEd25519Keys: options.staticEd25519Keys,
      fetchFn: options.fetchFn,
      nowSeconds: options.nowSeconds,
    });
  } catch {
    throw new HttpError(401, "invalid_token", "invalid or expired token");
  }

  const userId = (claims.user_id ?? claims.sub ?? "").trim();
  if (!userId || userId === "system") {
    throw new HttpError(401, "invalid_token", "invalid or expired token");
  }

  if (lookup) {
    const dbUser = await lookup.lookupUserById(userId);
    if (!dbUser) {
      throw new HttpError(401, "user_not_found", "user not found");
    }
    if (!dbUser.active || dbUser.suspended) {
      throw new HttpError(403, "account_suspended", "your account has been suspended");
    }
    return dbUser;
  }

  const role =
    claims.roles && claims.roles.length > 0
      ? claims.roles[0].trim() || "user"
      : (claims.role ?? "user").trim() || "user";
  return {
    id: userId,
    name: "",
    email: (claims.email ?? "").trim().toLowerCase(),
    role,
    groups: [],
    active: true,
    suspended: false,
    emailVerified: true,
    readOnly: isReadOnlyAccount(role, []),
    createdAt: new Date(0).toISOString(),
    subscriptionValidFrom: null,
    subscriptionValidUntil: null,
  };
}

export function assertRootUser(user: AccountUser): AccountUser {
  if (!user.active || user.suspended) {
    throw new HttpError(403, "account_suspended", "your account has been suspended");
  }
  if (!isRootRole(user.role) || user.readOnly) {
    throw new HttpError(403, "root_only", "root only");
  }
  return user;
}

export function verifyInternalServiceToken(headers: Headers, expectedToken: string | undefined): void {
  const expected = (expectedToken ?? "").trim();
  if (!expected) {
    throw new HttpError(503, "internal_auth_not_configured", "internal authentication is not configured");
  }
  let candidate = (headers.get("X-Internal-Service-Token") ?? "").trim();
  if (!candidate) {
    const auth = headers.get("Authorization") ?? "";
    if (auth.startsWith("Bearer ")) {
      candidate = auth.slice("Bearer ".length).trim();
    }
  }
  if (!candidate || !constantTimeEqualStrings(candidate, expected)) {
    throw new HttpError(401, "invalid_internal_token", "invalid internal token");
  }
}

export async function sha256Hex(value: string): Promise<string> {
  const digest = await crypto.subtle.digest("SHA-256", new TextEncoder().encode(value));
  return Array.from(new Uint8Array(digest))
    .map((b) => b.toString(16).padStart(2, "0"))
    .join("");
}

export function generateOpaqueToken(): string {
  const bytes = new Uint8Array(32);
  crypto.getRandomValues(bytes);
  let binary = "";
  for (const b of bytes) {
    binary += String.fromCharCode(b);
  }
  return btoa(binary).replace(/\+/g, "-").replace(/\//g, "_").replace(/=+$/, "");
}
