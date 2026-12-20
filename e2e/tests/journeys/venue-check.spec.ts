/**
 * #2204: a suggestion with an unknown venue creates a new location; the
 * approval form says so, offers the existing venue next to it, and "Use this
 * venue" moves the event there, removes the new row and keeps its name as an
 * alias.
 */
import { test, expect } from "../../helpers/fixtures";
import type { Page } from "@playwright/test";
import { apiGet, getTokenFromCookie, seedLocation } from "../../helpers/seed";
import { recordCreated } from "../../helpers/cleanup";
import { randomFutureDate, isoDate, EVENT_DATE_MIN_DAYS, EVENT_DATE_MAX_DAYS } from "../../fixtures/data";

const API_BASE = process.env.API_URL ?? "http://localhost:8000";

async function openLocationSection(page: Page): Promise<void> {
  if (await page.locator("#sec-location").isVisible()) return;
  const btn = page.locator('.evt-nav-item[data-target="sec-location"]');
  if (!(await btn.isVisible())) await page.locator("#evt-nav-toggle").click();
  await btn.click();
  await expect(page.locator("#sec-location")).toBeVisible();
}

test("venue check: a suggested new venue next to an existing one → use the existing (#2204)", async ({ page }) => {
  await page.goto("/admin/events");
  const token = await getTokenFromCookie(page);
  const existingId = await seedLocation(page, token);
  const existing = await apiGet(page, `/api/v1/locations/${existingId}`);

  // ~100 m north, under a spelling the DB doesn't know.
  const newName = `E2E Venue Check ${Date.now()}`;
  const title = `E2E venue check ${Date.now()}`;
  const d = isoDate(randomFutureDate(EVENT_DATE_MIN_DAYS, EVENT_DATE_MAX_DAYS));
  const resp = await page.request.post(`${API_BASE}/api/v1/events/suggest`, {
    headers: { "Content-Type": "application/json" },
    data: {
      title,
      start_time: `${d}T20:00:00`,
      // Required whenever the instance sends mail (CI does).
      email: `e2e-venue-check-${Date.now()}@example.com`,
      location: {
        location: newName,
        town: existing.town ?? "",
        latitude: existing.latitude + 0.0009,
        longitude: existing.longitude,
      },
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
  const newLocId: number = ev.location_id;
  expect(newLocId).not.toBe(existingId);

  await page.goto(`/admin/events/${ev.id}/edit`);
  await openLocationSection(page);
  const box = page.locator("#venue-check");
  await expect(box).toBeVisible();
  await expect(box).toContainText(newName);
  const first = box.locator("#venue-check-list li").first();
  await expect(first).toContainText(existing.location);

  page.once("dialog", (dlg) => dlg.accept()); // "Move the event to … ?"
  await first.locator('button[name="use_location_id"]').click();
  await page.waitForURL(/venue=used/);
  await expect(page.locator(".venue-check-outcome")).toBeVisible();
  await expect(page.locator("#venue-check")).toHaveCount(0);

  const after = await (
    await page.request.fetch(`${API_BASE}/api/v1/events/${ev.id}`, { headers: { Authorization: `Bearer ${token}` } })
  ).json();
  expect(after.location_id).toBe(existingId);
  const gone = await page.request.fetch(`${API_BASE}/api/v1/locations/${newLocId}`, { maxRedirects: 0 });
  expect([404, 410, 301, 308]).toContain(gone.status());
  const loc = await apiGet(page, `/api/v1/locations/${existingId}`);
  expect(loc.aliases ?? []).toContain(newName);
});
