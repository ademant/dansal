/**
 * #2380: a public form never waits with an empty token -- a page rendered
 * without tokens fetches them right after load, and the expired-manage-link
 * page (a normal suggestion form) comes with valid ones.
 */
import { test, expect } from "../../helpers/fixtures";
import type { Page } from "@playwright/test";

test.use({
  storageState: { cookies: [], origins: [] },
  userAgent: `Mozilla/5.0 (E2E form tokens ${Date.now()})`,
});

const TOKEN = '#wiz-form input[name="_form_token"]';
const geoToken = (page: Page) => page.evaluate(() => (window as any)._geoToken as string);

test("tokens missing at load are fetched at once (#2380)", async ({ page }) => {
  let blanked = false;
  await page.route("**/events/suggest", async (route) => {
    const res = await route.fetch();
    const html = await res.text();
    const body = html
      .replace(/(name="_form_token" value=")[^"]+"/, '$1"')
      .replace(/setGeoToken\((["']).+?\1\)/, 'setGeoToken("")');
    blanked = body.includes('name="_form_token" value=""') && body.includes('setGeoToken("")');
    await route.fulfill({ response: res, body });
  });
  await page.goto("/events/suggest");
  expect(blanked).toBe(true);
  await expect(page.locator(TOKEN)).not.toHaveValue("", { timeout: 5000 });
  await expect.poll(() => geoToken(page), { timeout: 5000 }).not.toBe("");
});

test("an expired manage link shows a form with tokens (#2380)", async ({ page }) => {
  await page.goto("/events/suggest/manage/e2e-no-such-token");
  await expect(page.locator(TOKEN)).not.toHaveValue("");
  expect(await geoToken(page)).not.toBe("");
});
