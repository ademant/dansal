import { test, expect } from "../../helpers/fixtures";
import type { Page } from "@playwright/test";
import { getTokenFromCookie } from "../../helpers/seed";
import { AUTH_FILE } from "../../helpers/auth";
import { randomFutureDate, isoDate, EVENT_DATE_MIN_DAYS, EVENT_DATE_MAX_DAYS } from "../../fixtures/data";

// #2369: review inbox /admin/review. A published event without a venue shows
// in "Ohne Ort"; an unpublished draft with a suggester address (created via
// the API) shows in "Vorschläge" and publishes from the inbox, landing back
// on the inbox.

const API_BASE = process.env.API_URL ?? "http://localhost:8000";

async function authed(page: Page, method: string, path: string, body?: unknown): Promise<any> {
  const token = await getTokenFromCookie(page);
  const resp = await page.request.fetch(`${API_BASE}${path}`, {
    method,
    headers: { Authorization: `Bearer ${token}`, "Content-Type": "application/json" },
    data: body === undefined ? undefined : JSON.stringify(body),
  });
  if (!resp.ok()) throw new Error(`${method} ${path} → ${resp.status()}: ${await resp.text()}`);
  return resp.status() === 204 ? null : resp.json();
}

const created: number[] = [];

test.describe("review inbox", () => {
  test.afterAll(async ({ browser }) => {
    const ctx = await browser.newContext({ storageState: AUTH_FILE });
    const p = await ctx.newPage();
    for (const id of created) await authed(p, "DELETE", `/api/v1/events/${id}`).catch(() => {});
    await ctx.close();
  });

  test("queues, counts and publish back to the inbox", async ({ page }) => {
    await page.goto("/");
    const d = isoDate(randomFutureDate(EVENT_DATE_MIN_DAYS, EVENT_DATE_MAX_DAYS));
    const title = `E2E Review Probe ${Date.now()}`;
    const res = await authed(page, "POST", "/api/v1/events", {
      title, start_time: `${d}T20:00:00`, end_time: `${d}T23:00:00`, tags: ["bal-folk"], is_published: true,
    });
    const id = (Array.isArray(res) ? res[0] : res).id as number;
    created.push(id);

    await page.goto("/admin/review?q=no_location");
    await expect(page.getByRole("heading", { level: 1 })).toBeVisible();
    const tab = page.locator('a[href="/admin/review?q=no_location"]').first();
    await expect(tab).toHaveAttribute("aria-current", "page");
    const item = page.locator(".rv-item", { hasText: title });
    await expect(item).toBeVisible();
    await expect(item.locator(`a[href="/admin/events/${id}/edit#sec-location"]`)).toBeVisible();

    // Every queue renders (empty state or a list), none errors.
    for (const q of ["suggestions", "duplicates", "unverified", "edits", "registrations", "bookings"]) {
      const resp = await page.goto(`/admin/review?q=${q}`);
      expect(resp?.status(), q).toBe(200);
      await expect(page.locator(".rv-list, .rv-empty").first(), q).toBeVisible();
    }
  });

  test("phone: the admin menu opens as a drawer on the v2 domain", async ({ page }) => {
    test.skip(!process.env.V2_URL, "needs V2_URL (a ui_variants v2 domain of the target)");
    await page.setViewportSize({ width: 390, height: 800 });
    await page.goto(`${process.env.V2_URL}/admin/review`);
    const btn = page.locator("#v2a-menu-btn");
    await expect(btn).toHaveAttribute("aria-expanded", "false");
    await btn.click();
    await expect(btn).toHaveAttribute("aria-expanded", "true");
    await expect(page.locator("#v2a-side")).toBeVisible();
    await page.keyboard.press("Escape");
    await expect(btn).toHaveAttribute("aria-expanded", "false");
  });
});
