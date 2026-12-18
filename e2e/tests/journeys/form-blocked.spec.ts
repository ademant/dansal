/**
 * #2220: a Send/Save press that the form checks refuse sends one report
 * (POST /api-internal/form-blocked): form, record id, and per blocking field
 * its name, the problem and whether it could be seen -- never a value.
 */
import { test, expect } from "../../helpers/fixtures";
import type { Browser, Page, Locator, Request } from "@playwright/test";
import { getTokenFromCookie, seedOrg } from "../../helpers/seed";
import { randomFutureDate, isoDate, EVENT_DATE_MIN_DAYS, EVENT_DATE_MAX_DAYS } from "../../fixtures/data";
import { wizGo } from "../../helpers/nav";

async function anonPage(browser: Browser): Promise<Page> {
  const ctx = await browser.newContext({
    storageState: { cookies: [], origins: [] },
    userAgent: `Mozilla/5.0 (E2E form-blocked test ${Date.now()})`,
  });
  return ctx.newPage();
}

// pressDisabled presses a disabled button where a visitor would: a disabled
// button gets no click, the report comes from the pointer press on its box.
async function pressDisabled(page: Page, btn: Locator): Promise<void> {
  await btn.scrollIntoViewIfNeeded();
  await expect(btn).toBeDisabled();
  const box = await btn.boundingBox();
  expect(box, "button on screen").toBeTruthy();
  await page.mouse.click(box!.x + box!.width / 2, box!.y + box!.height / 2);
}

// Playwright does not expose a beacon's Blob body: record what the page
// hands to sendBeacon (the request still goes out).
async function recordBeacons(page: Page): Promise<void> {
  await page.addInitScript(() => {
    const w = window as any;
    w.__beacons = [];
    const orig = navigator.sendBeacon.bind(navigator);
    navigator.sendBeacon = (url: string | URL, data?: BodyInit | null) => {
      if (String(url).includes("/api-internal/form-blocked")) {
        if (data instanceof Blob) data.text().then((t) => w.__beacons.push(t));
        else w.__beacons.push(String(data));
      }
      return orig(url, data);
    };
  });
}

// report(n): the n-th report (1-based), once it was sent.
async function report(page: Page, n: number): Promise<any> {
  await expect.poll(() => page.evaluate(() => (window as any).__beacons.length)).toBeGreaterThanOrEqual(n);
  return JSON.parse(await page.evaluate((i) => (window as any).__beacons[i], n - 1));
}

async function reportCount(page: Page): Promise<number> {
  return page.evaluate(() => (window as any).__beacons.length);
}

const isReport = (r: Request) => r.url().includes("/api-internal/form-blocked") && r.method() === "POST";

test("wizard: a blocked Send reports the fields, problems and visibility, no values (#2220)", async ({ browser }) => {
  const page = await anonPage(browser);
  await recordBeacons(page);
  await page.goto("/events/suggest");
  const secret = `SECRET-${Date.now()}`;
  await wizGo(page, 4);
  await page.locator("#sg-description").fill(secret);
  await wizGo(page, 6);
  const send = page.locator('#wiz-form button[type="submit"]');

  const answered = page.waitForResponse((r) => isReport(r.request()));
  await pressDisabled(page, send);
  expect((await answered).status()).toBe(204);
  const rep = await report(page, 1);
  expect(rep.form).toBe("suggest");
  expect(rep.ref).toBe("");
  expect(rep.build).toMatch(/^[A-Za-z0-9._+-]*$/);
  const title = rep.fields.find((f: any) => f.name === "dansal_title");
  expect(title, JSON.stringify(rep.fields)).toEqual({ name: "dansal_title", problem: "missing", visible: "section" });
  expect(JSON.stringify(rep)).not.toContain(secret);

  // The same blocking set again on this page view: no second report.
  await pressDisabled(page, send);
  await page.waitForTimeout(500);
  expect(await reportCount(page)).toBe(1);
});

test("wizard: a field nobody can see that still blocks is reported visible=false (#2220)", async ({ browser }) => {
  const page = await anonPage(browser);
  await recordBeacons(page);
  await page.goto("/events/suggest");
  await page.locator("#wiz-title").fill(`E2E blocked ${Date.now()}`);
  await wizGo(page, 2);
  const d = isoDate(randomFutureDate(EVENT_DATE_MIN_DAYS, EVENT_DATE_MAX_DAYS));
  await page.evaluate((iso) => (window as any).sgDateApply(iso, iso), d);
  await wizGo(page, 3);
  await page.locator("#sg-venue-new-btn").click();
  await page.fill("#sg-location", "E2E Hall");
  await page.fill("#sg-town", "Testville");
  // A form bug like #2180: a required field in a block nobody can open.
  await page.evaluate(() => {
    const box = document.createElement("div");
    box.style.display = "none";
    box.innerHTML = '<input type="text" name="stray_field" required>';
    document.getElementById("wiz-form")!.appendChild(box);
  });
  await wizGo(page, 6);
  const own = page.locator("#sg-email");
  if (await own.count()) await own.fill(`e2e-blocked-${Date.now()}@example.org`);
  const send = page.locator('#wiz-form button[type="submit"]');
  await expect(send).toBeEnabled();

  await send.click();
  const rep = await report(page, 1);
  expect(rep.form).toBe("suggest");
  expect(rep.fields).toContainEqual({ name: "stray_field", problem: "missing", visible: "false" });
});

test("edit form: a blocked Save reports the record id (#2220)", async ({ page }) => {
  await page.goto("/admin/organizations");
  const token = await getTokenFromCookie(page);
  const orgId = await seedOrg(page, token);
  await recordBeacons(page);
  await page.goto(`/admin/organizations/${orgId}/edit`);
  const name = page.locator("#name");
  await name.fill("");
  await name.press("Tab");
  const save = page.locator("#save-btn");

  await pressDisabled(page, save);
  const rep = await report(page, 1);
  expect(rep.form).toBe("org-edit-form");
  expect(rep.ref).toBe(String(orgId));
  expect(rep.fields).toContainEqual({ name: "name", problem: "missing", visible: "true" });
});
