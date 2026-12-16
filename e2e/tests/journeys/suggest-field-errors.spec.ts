/**
 * Suggest wizard field errors (#2180, #2181). Client-only: nothing is submitted.
 *
 * - A website without a scheme gets "https://" when the field is left (#2180).
 * - A wrong field is marked when left: red, aria-invalid, text under it; its
 *   step tab shows "!"; the last step lists the problem under a disabled Send;
 *   the list entry leads back to the field; fixing it clears all of that.
 * - An untouched empty required field is not marked on page load.
 */
import { test, expect } from "../../helpers/fixtures";
import type { Browser, Page, Locator } from "@playwright/test";
import { randomFutureDate, isoDate, EVENT_DATE_MIN_DAYS, EVENT_DATE_MAX_DAYS } from "../../fixtures/data";
import { wizGo } from "../../helpers/nav";

async function anonPage(browser: Browser): Promise<Page> {
  const ctx = await browser.newContext({
    storageState: { cookies: [], origins: [] },
    userAgent: `Mozilla/5.0 (E2E suggest-field-errors test ${Date.now()})`,
  });
  return ctx.newPage();
}

// The message element a marked field points to via aria-describedby.
async function errText(page: Page, field: Locator): Promise<Locator> {
  const ids = ((await field.getAttribute("aria-describedby")) ?? "").split(" ");
  const id = ids.find((x) => x.startsWith("sg-err-"));
  expect(id, "field points to its error text").toBeTruthy();
  return page.locator(`#${id}`);
}

// Both step bars (desktop arrows, phone tabs) carry the "!" badge.
function badges(page: Page, step: number): Locator[] {
  return [
    page.locator(`#wiz-arrows .wiz-arrow[data-step="${step}"] .wiz-err`),
    page.locator(`#wiz-mtabs .mtab[data-step="${step}"] .wiz-err`),
  ];
}

async function expectBadge(page: Page, step: number, shown: boolean): Promise<void> {
  for (const b of badges(page, step)) await expect(b).toHaveJSProperty("hidden", !shown);
}

test("website without a scheme gets https:// when the field is left (#2180)", async ({ browser }) => {
  const page = await anonPage(browser);
  await page.goto("/events/suggest");
  await wizGo(page, 4);
  const url = page.locator("#sg-url");
  await url.fill("www.example.org");
  await url.press("Tab");
  await expect(url).toHaveValue("https://www.example.org");
  await expect(url).not.toHaveAttribute("aria-invalid", "true");
  expect(await url.evaluate((el: HTMLInputElement) => el.validity.valid)).toBe(true);
});

test("field error: marked on blur, ! on the tab, listed under Send, link back to the field (#2181)", async ({ browser }) => {
  const page = await anonPage(browser);
  await page.goto("/events/suggest");

  // Untouched: no mark on page load, even for the empty required title.
  const title = page.locator("#wiz-title");
  await expect(title).not.toHaveAttribute("aria-invalid", "true");
  await expectBadge(page, 1, false);
  // Left empty → marked, with a text under it and "!" on step 1.
  await title.focus();
  await title.press("Tab");
  await expect(title).toHaveAttribute("aria-invalid", "true");
  await expect(await errText(page, title)).toBeVisible();
  await expectBadge(page, 1, true);
  // Typing a valid value removes it at once.
  await title.fill(`E2E field errors ${Date.now()}`);
  await expect(title).not.toHaveAttribute("aria-invalid", "true");
  await expectBadge(page, 1, false);

  // Required steps: a future date (default times) and a new venue.
  await wizGo(page, 2);
  const d = isoDate(randomFutureDate(EVENT_DATE_MIN_DAYS, EVENT_DATE_MAX_DAYS));
  await page.evaluate((iso) => (window as any).sgDateApply(iso, iso), d);
  await wizGo(page, 3);
  await page.locator("#sg-venue-new-btn").click();
  await page.fill("#sg-location", "E2E Hall");
  await page.fill("#sg-town", "Testville");

  // A wrong contact email on step 4: no mark while typing, marked when left.
  await wizGo(page, 4);
  const mail = page.locator("#sg-contact-email");
  await mail.fill("info@");
  await expect(mail).not.toHaveAttribute("aria-invalid", "true");
  await mail.press("Tab");
  await expect(mail).toHaveAttribute("aria-invalid", "true");
  const msg = await errText(page, mail);
  await expect(msg).toBeVisible();
  await expect(msg).not.toHaveText("");
  await expectBadge(page, 4, true);

  // Last step: Send disabled, the problem listed with its step name.
  await wizGo(page, 6);
  const own = page.locator("#sg-email");
  if (await own.count()) await own.fill("e2e-field-errors@example.org");
  const send = page.locator('#wiz-form button[type="submit"]');
  await expect(send).toBeDisabled();
  const list = page.locator("#sg-err-list");
  await expect(list).toBeVisible();
  const entries = list.locator("li button");
  await expect(entries).toHaveCount(1);
  const stepName = (await page.locator('#wiz-mtabs .mtab[data-step="4"] .mtab-label').textContent())!.trim();
  await expect(entries.first()).toContainText(stepName);

  // The entry opens step 4 with the field focused.
  await entries.first().click();
  await expect(page.locator('.wiz-step[data-step="4"]')).toBeVisible();
  await expect(mail).toBeFocused();

  // Fixed → mark, "!" and list gone, Send enabled.
  await mail.fill("info@example.org");
  await expect(mail).not.toHaveAttribute("aria-invalid", "true");
  await expect(page.locator(".sg-err-msg")).toHaveCount(0);
  await expectBadge(page, 4, false);
  await wizGo(page, 6);
  await expect(list).toBeHidden();
  await expect(send).toBeEnabled();
});

test("invalid value in a block no longer shown does not block Send (#2180)", async ({ browser }) => {
  const page = await anonPage(browser);
  await page.goto("/events/suggest");
  await wizGo(page, 2);
  await page.selectOption("#sg-pricing-type", "single");
  const amount = page.locator('input[name="pricing_amount"]');
  await amount.fill("-5");
  await amount.press("Tab");
  await expect(amount).toHaveAttribute("aria-invalid", "true");
  await expectBadge(page, 2, true);
  // Admission switched to "free": the price block hides, its leftover is
  // cleared instead of silently blocking the submit later.
  await page.selectOption("#sg-pricing-type", "free");
  await expect(amount).toHaveValue("");
  await expect(amount).not.toHaveAttribute("aria-invalid", "true");
  expect(await amount.evaluate((el: HTMLInputElement) => el.validity.valid)).toBe(true);
});

test("website without event data gets no note; an unreachable one does (#2184)", async ({ browser }) => {
  const page = await anonPage(browser);
  // The page check's answer is mocked: the result must not depend on an
  // outside website.
  let status = "no_events";
  await page.route("**/events/suggest/url-dates?**", (r) =>
    r.fulfill({ contentType: "application/json", body: JSON.stringify({ status, dates: [] }) })
  );
  await page.goto("/events/suggest");
  await wizGo(page, 4);
  const url = page.locator("#sg-url");
  const notes = page.locator(".sg-url-note");

  const checked = page.waitForResponse((r) => r.url().includes("/events/suggest/url-dates"));
  await url.fill("https://example.org/band");
  await url.press("Tab");
  await checked;
  await expect(notes.filter({ visible: true })).toHaveCount(0);

  status = "unreachable";
  const again = page.waitForResponse((r) => r.url().includes("/events/suggest/url-dates"));
  await url.fill("https://example.org/other");
  await url.press("Tab");
  await again;
  await expect(page.locator('.sg-url-note[data-status="unreachable"]')).toBeVisible();
});
