/**
 * Passkey login (#2384), with Chromium's virtual authenticator: register a
 * passkey in /settings, sign in with and without an identifier, and get the
 * same kind of answer for an address nobody has.
 *
 * Asserts ids and status codes, not texts: the UI language differs per instance.
 */
import { test, expect, type Page } from "@playwright/test";
import { createUser, deleteUser, loginViaApi } from "../../helpers/seed";

const WEB_BASE = process.env.BASE_URL ?? "http://localhost:8080";
const EMAIL = "e2e-passkey@example.com";
const PASSWORD = "E2e-passkey-login-2384-only";

/** Open /login signed out and press one of the two passkey buttons. */
async function passkeyLogin(page: Page, identifier: string, button: string) {
  await page.context().clearCookies();
  await page.goto(`${WEB_BASE}/login`);
  await page.locator("#identifier").fill(identifier);
  const begin = page.waitForResponse((r) => r.url().endsWith("/auth/webauthn/login/begin"));
  await page.locator(button).click();
  return await begin;
}

test("passkey: register, sign in with and without an identifier", async ({ browser }) => {
  test.setTimeout(60_000);
  deleteUser(EMAIL);
  createUser(EMAIL, PASSWORD, "user");
  const { context, page } = await loginViaApi(browser, EMAIL, PASSWORD);
  try {
    const cdp = await context.newCDPSession(page);
    await cdp.send("WebAuthn.enable");
    await cdp.send("WebAuthn.addVirtualAuthenticator", {
      options: {
        protocol: "ctap2",
        transport: "internal",
        hasResidentKey: true,
        hasUserVerification: true,
        isUserVerified: true,
        automaticPresenceSimulation: true,
      },
    });

    await page.goto(`${WEB_BASE}/settings#sec-security`);
    const registered = page.waitForResponse((r) => r.url().includes("/settings/passkeys/register/finish"));
    await page.locator("#btn-add-passkey").click();
    expect((await registered).status()).toBe(201);
    await expect(page.locator('form[action^="/settings/passkeys/"]')).toHaveCount(1);

    for (const [identifier, button] of [
      [EMAIL, ".btn-passkey-alt"],
      ["", "#btn-passkey-instant"],
    ]) {
      const begin = await passkeyLogin(page, identifier, button);
      expect(begin.status()).toBe(200);
      await page.waitForURL(`${WEB_BASE}/`);
      const names = (await context.cookies()).map((c) => c.name);
      expect(names, `signed in via ${button}`).toContain("dsw_token");
    }

    // An unknown address: same status and options, then one generic message.
    const begin = await passkeyLogin(page, "e2e-nobody@example.com", ".btn-passkey-alt");
    expect(begin.status()).toBe(200);
    expect((await begin.json()).options.publicKey.allowCredentials).toHaveLength(1);
    await expect(page.locator("#passkey-msg")).toBeVisible({ timeout: 30_000 });
    await expect(page.locator("#passkey-msg")).not.toBeEmpty();
    expect(page.url()).toContain("/login");
  } finally {
    await context.close();
    deleteUser(EMAIL);
  }
});
