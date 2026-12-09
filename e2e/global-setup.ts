import { chromium, FullConfig } from "@playwright/test";
import * as fs from "fs";
import * as path from "path";
import { createUsers, adminMagicLinkToken } from "./helpers/seed";
import { ADMIN } from "./fixtures/data";
import { AUTH_FILE } from "./helpers/auth";
import { cleanupStaleLedgers, tokenFromAuthFile } from "./helpers/cleanup";
import { openEmailedLink } from "./helpers/nav";

// Runs once for the whole suite, before any test file or worker starts —
// regardless of how many spec files call fullSeed() or how many workers run
// them in parallel. Establishes exactly one admin session and persists the
// resulting session cookies to AUTH_FILE. Every spec file's setupPage
// (browser.newContext({ storageState: AUTH_FILE })) and every test's `page`
// fixture (playwright.config.ts's use.storageState) then load
// pre-authenticated instead of logging in again.
//
// The session is obtained with a one-time magic link minted through the
// local admin socket (dansal_admin magic-link, #1495): the suite's admin is
// an admin-role account, and admin password login is disabled
// (cmd/dansal/auth.go), while the public /magic flow would require a
// verified email. This collapses what used to be 13 real logins per full run
// (9 implicit, one per fullSeed()-calling file's beforeAll, plus 4 explicit
// per-test calls) down to 1 — see #1252. It also stops the suite from
// tripping its own target's per-IP login throttle
// (cmd/dansal_web/auth.go's newLoginThrottle) against itself.
// #2076: globalSetup runs once per `playwright test` call, and the
// background runner makes one call per spec file — ~53 magic-link logins
// per full run, each a chance to hit a slow dev instance. A saved session
// that the API still accepts, and that doesn't expire within the next few
// hours, is reused instead.
const SESSION_MIN_REMAINING_S = 3 * 3600;
const LOGIN_ATTEMPTS = 3;

async function savedSessionUsable(authFile: string): Promise<boolean> {
  if (!fs.existsSync(authFile)) return false;
  let cookie: { value: string; expires?: number } | undefined;
  try {
    const state = JSON.parse(fs.readFileSync(authFile, "utf-8"));
    cookie = (state.cookies ?? []).find((c: { name: string }) => c.name === "dsw_token");
  } catch {
    return false;
  }
  if (!cookie?.value) return false;
  // expires is -1 for a session cookie; otherwise seconds since the epoch.
  if (cookie.expires && cookie.expires > 0 && cookie.expires - Date.now() / 1000 < SESSION_MIN_REMAINING_S) {
    return false;
  }
  const apiBase = process.env.API_URL ?? "http://localhost:8000";
  try {
    const resp = await fetch(`${apiBase}/api/v1/me`, {
      headers: { Authorization: `Bearer ${cookie.value}` },
      signal: AbortSignal.timeout(10_000),
    });
    return resp.status === 200;
  } catch {
    return false;
  }
}

// Logs the admin in with a fresh one-time magic link per attempt (a token
// is spent once its POST went through). Each failed attempt is logged with
// its error, so a slow instance stays visible even when a retry succeeds.
async function loginWithRetry(baseURL: string): Promise<void> {
  let lastErr: unknown;
  for (let attempt = 1; attempt <= LOGIN_ATTEMPTS; attempt++) {
    const browser = await chromium.launch();
    try {
      const page = await browser.newPage({ baseURL });
      const token = adminMagicLinkToken(ADMIN.email);
      // The magic link's GET only shows a confirm button; the POST it submits
      // logs in (#1968, #1983).
      await openEmailedLink(page, `/login/magic/${token}`, {
        waitForURL: (url) => url.pathname === "/dashboard",
      });
      fs.mkdirSync(path.dirname(AUTH_FILE), { recursive: true });
      await page.context().storageState({ path: AUTH_FILE });
      if (attempt > 1) console.log(`[global-setup] admin login succeeded on attempt ${attempt}`);
      return;
    } catch (err) {
      lastErr = err;
      const msg = (err instanceof Error ? err.message : String(err)).split("\n")[0];
      console.warn(`[global-setup] admin login attempt ${attempt}/${LOGIN_ATTEMPTS} failed: ${msg}`);
      if (attempt < LOGIN_ATTEMPTS) await new Promise((r) => setTimeout(r, 5_000));
    } finally {
      await browser.close();
    }
  }
  throw lastErr;
}

export default async function globalSetup(config: FullConfig): Promise<void> {
  // Idempotent — safe even if the fixture users already exist from a prior
  // run (createUsers() looks up the existing ID rather than failing).
  createUsers();

  const baseURL =
    config.projects[0]?.use?.baseURL ??
    process.env.BASE_URL ??
    "http://localhost:8080";

  if (await savedSessionUsable(AUTH_FILE)) {
    console.log("[global-setup] reusing the saved admin session (still valid)");
  } else {
    await loginWithRetry(baseURL);
  }

  // Entities left behind by a crashed earlier run (#1793). Runs after the
  // fresh admin session was saved, so the token is current.
  await cleanupStaleLedgers({
    apiBase: process.env.API_URL ?? "http://localhost:8000",
    token: tokenFromAuthFile(AUTH_FILE),
    urls: [baseURL],
  });
}
