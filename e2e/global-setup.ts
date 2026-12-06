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
export default async function globalSetup(config: FullConfig): Promise<void> {
  // Idempotent — safe even if the fixture users already exist from a prior
  // run (createUsers() looks up the existing ID rather than failing).
  createUsers();

  const baseURL =
    config.projects[0]?.use?.baseURL ??
    process.env.BASE_URL ??
    "http://localhost:8080";

  const browser = await chromium.launch();
  const page = await browser.newPage({ baseURL });
  const token = adminMagicLinkToken(ADMIN.email);
  // The magic link's GET only shows a confirm button; the POST it submits
  // logs in (#1968, #1983).
  await openEmailedLink(page, `/login/magic/${token}`, {
    waitForURL: (url) => url.pathname === "/dashboard",
  });

  fs.mkdirSync(path.dirname(AUTH_FILE), { recursive: true });
  await page.context().storageState({ path: AUTH_FILE });

  await browser.close();

  // Entities left behind by a crashed earlier run (#1793). Runs after the
  // fresh admin session was saved, so the token is current.
  await cleanupStaleLedgers({
    apiBase: process.env.API_URL ?? "http://localhost:8000",
    token: tokenFromAuthFile(AUTH_FILE),
    urls: [baseURL],
  });
}
