/**
 * #2221: fill indicator -- percentage and colour (red: something blocks,
 * yellow: a key detail is missing, green: neither) in the suggest wizard
 * near Send and for open suggestions in the admin event list.
 */
import { test, expect } from "../../helpers/fixtures";
import type { Browser, Page } from "@playwright/test";
import { getTokenFromCookie } from "../../helpers/seed";
import { recordCreated } from "../../helpers/cleanup";
import { randomFutureDate, isoDate, EVENT_DATE_MIN_DAYS, EVENT_DATE_MAX_DAYS } from "../../fixtures/data";
import { wizGo } from "../../helpers/nav";

const API_BASE = process.env.API_URL ?? "http://localhost:8000";

async function anonPage(browser: Browser): Promise<Page> {
  const ctx = await browser.newContext({
    storageState: { cookies: [], origins: [] },
    userAgent: `Mozilla/5.0 (E2E suggest-fill test ${Date.now()})`,
  });
  return ctx.newPage();
}

async function percent(page: Page): Promise<number> {
  return Number(await page.locator("#sg-fill meter").evaluate((m: HTMLMeterElement) => m.value));
}

test("wizard: red → yellow → green while filling; a timetable raises the percentage (#2221)", async ({ browser }) => {
  const page = await anonPage(browser);
  await page.goto("/events/suggest");
  const fill = page.locator("#sg-fill");

  await wizGo(page, 6);
  await expect(fill).toHaveAttribute("data-fill-level", "red");
  await expect(fill).toContainText("%");
  const empty = await percent(page);

  // The required steps: nothing blocks any more, key details still missing.
  await wizGo(page, 1);
  await page.locator("#wiz-title").fill(`E2E fill ${Date.now()}`);
  await wizGo(page, 2);
  const d = isoDate(randomFutureDate(EVENT_DATE_MIN_DAYS, EVENT_DATE_MAX_DAYS));
  await page.evaluate((iso) => (window as any).sgDateApply(iso, iso), d);
  await wizGo(page, 3);
  await page.locator("#sg-venue-new-btn").click();
  await page.fill("#sg-location", "E2E Hall");
  await page.fill("#sg-town", "Testville");
  // With mail set up, the suggester's own address is required too.
  await wizGo(page, 6);
  const own = page.locator("#sg-email");
  if ((await own.count()) && (await own.evaluate((el: HTMLInputElement) => el.required))) {
    await expect(fill).toHaveAttribute("data-fill-level", "red");
    await own.fill(`e2e-fill-${Date.now()}@example.org`);
  }
  await expect(fill).toHaveAttribute("data-fill-level", "yellow");
  const required = await percent(page);
  expect(required).toBeGreaterThan(empty);

  // A timetable entry counts too.
  await wizGo(page, 5);
  await page.locator('[name="tt_title"]').first().fill("Bal");
  await expect.poll(() => percent(page)).toBeGreaterThan(required);

  // Key details: description, website, contact → green.
  await wizGo(page, 4);
  await page.locator("#sg-description").fill("A ball.");
  await page.locator("#sg-url").fill("https://example.org/bal");
  await page.locator("#sg-url").press("Tab");
  await expect(fill).toHaveAttribute("data-fill-level", "yellow");
  await page.locator("#sg-contact-name").fill("E2E Contact");
  await expect(fill).toHaveAttribute("data-fill-level", "green");
});

test("admin list: an open suggestion with an unchecked new venue is red (#2221, #2204)", async ({ page }) => {
  await page.goto("/admin/events");
  const token = await getTokenFromCookie(page);
  const title = `E2E fill venue ${Date.now()}`;
  const d = isoDate(randomFutureDate(EVENT_DATE_MIN_DAYS, EVENT_DATE_MAX_DAYS));
  const resp = await page.request.post(`${API_BASE}/api/v1/events/suggest`, {
    headers: { "Content-Type": "application/json" },
    data: {
      title,
      start_time: `${d}T20:00:00`,
      email: `e2e-fill-${Date.now()}@example.org`,
      location: { location: `E2E Fill Venue ${Date.now()}`, town: "Testville", latitude: 47.3 + (Date.now() % 100000) / 1e6, longitude: 3.1 },
    },
  });
  expect(resp.status(), await resp.text()).toBe(202);
  const list = await (
    await page.request.fetch(`${API_BASE}/api/v1/events?is_published=false&include_past=true&limit=1000`, {
      headers: { Authorization: `Bearer ${token}` },
    })
  ).json();
  const ev = (Array.isArray(list) ? list : []).find((e: any) => e.title === title);
  expect(ev, "suggestion stored").toBeTruthy();
  recordCreated("event", ev.id);
  try {
    expect(ev.venue_unchecked).toBe(true);
    await page.goto(`/admin/events?unpublished=1&date_from=${d}&date_to=${d}`);
    const ind = page.locator(`tr[data-evt-id="${ev.id}"] .fill-indicator`);
    await expect(ind).toHaveAttribute("data-fill-level", "red");

    // The approval form shows the same.
    await page.goto(`/admin/events/${ev.id}/edit`);
    await expect(page.locator(".evt-fill .fill-indicator")).toHaveAttribute("data-fill-level", "red");
  } finally {
    await page.request.fetch(`${API_BASE}/api/v1/events/${ev.id}`, {
      method: "DELETE",
      headers: { Authorization: `Bearer ${token}` },
    });
  }
});
