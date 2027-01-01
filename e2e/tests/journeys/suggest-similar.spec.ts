/**
 * #2365: the suggest wizard points at an event that may already be listed —
 * same day, a new venue record at the seeded venue's spot — and leaves Send
 * enabled (one building can host different events). Nothing is submitted.
 */
import { test, expect } from "../../helpers/fixtures";
import { apiGet, apiPost, getTokenFromCookie, seedLocation, seedOrg } from "../../helpers/seed";
import { recordCreated } from "../../helpers/cleanup";
import { randomFutureDate, isoDate, EVENT_DATE_MIN_DAYS, EVENT_DATE_MAX_DAYS } from "../../fixtures/data";
import { isPhone, wizGo } from "../../helpers/nav";

test("wizard shows a possibly already listed event and keeps Send enabled (#2365)", async ({ page, browser }) => {
  await page.goto("/admin/events");
  const token = await getTokenFromCookie(page);
  const orgId = await seedOrg(page, token);
  const locId = await seedLocation(page, token, { location: `E2E Similar Venue ${Date.now()}` });
  const loc = await apiGet(page, `/api/v1/locations/${locId}`);
  const d = isoDate(randomFutureDate(EVENT_DATE_MIN_DAYS, EVENT_DATE_MAX_DAYS));
  const title = `E2E listed ball ${Date.now()}`;
  const created = await apiPost(page, "/api/v1/events", token, {
    title,
    start_time: `${d}T20:00:00`,
    end_time: `${d}T23:00:00`,
    tags: ["bal-folk"],
    organization_id: orgId,
    location_id: locId,
    is_published: true,
  });
  const ev = Array.isArray(created) ? created[0] : created;
  recordCreated("event", ev.id);

  const ctx = await browser.newContext({
    storageState: { cookies: [], origins: [] },
    userAgent: `Mozilla/5.0 (E2E suggest-similar test ${Date.now()})`,
  });
  const anon = await ctx.newPage();
  await anon.goto("/events/suggest");
  await anon.fill("#wiz-title", "Ball im Saal");
  await anon.evaluate((day) => {
    (document.getElementById("sg-date-from") as HTMLInputElement).value = day;
    (document.getElementById("sg-date-to") as HTMLInputElement).value = day;
  }, d);
  await wizGo(anon, 2);
  // #2409: phones hide the time input behind the +/- control (default 18:00).
  const startTime = anon.locator("#sg-start-time");
  if (isPhone(anon)) {
    const hourUp = anon.locator('#sg-start-time-swipe [data-part="h"] [data-dir="1"]');
    await hourUp.click();
    await hourUp.click();
  } else {
    await startTime.fill("20:00");
  }
  await expect(startTime).toHaveValue("20:00");
  await wizGo(anon, 3);
  const hint = anon.locator("#sg-similar");
  await expect(hint).toBeHidden();

  // Another spelling of the venue, a few metres away (same geohash-7 cell).
  await anon.locator("#sg-venue-new-btn").click();
  await anon.locator("#sg-location").fill(`Saal am ${loc.location}`);
  await anon.locator("#sg-town").fill(loc.town || "Testville");
  await anon.evaluate(([lat, lon]) => {
    (document.getElementById("sg-lat") as HTMLInputElement).value = String(lat);
    (document.getElementById("sg-lon") as HTMLInputElement).value = String(lon);
  }, [loc.latitude + 0.00005, loc.longitude]);
  await anon.locator("#sg-location").press("Tab");

  await expect(hint).toBeVisible({ timeout: 15_000 });
  const link = hint.locator(`a[href="/events/${ev.id}"]`);
  await expect(link).toHaveText(title);

  await wizGo(anon, 6);
  // Required when the instance sends mail; the hint itself never blocks.
  const email = anon.locator('input[name="email"]');
  if (await email.isVisible()) await email.fill(`e2e-similar-${Date.now()}@example.com`);
  await expect(anon.locator('#wiz-form button[type="submit"]').first()).toBeEnabled();
  await ctx.close();
});
