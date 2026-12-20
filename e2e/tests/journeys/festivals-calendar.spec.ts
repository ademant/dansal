/**
 * Festivals page mobile month carousel (#1519): desktop keeps the fixed
 * 12-month grid (#1144/#1161); mobile (<=600px) switches #fest-calendar into
 * the shared carousel mode (#1167, reused from /org/{slug}'s rolling-month
 * calendar via base.js's renderMiniCalendar), opened on the current calendar
 * month rather than always January.
 */
import { test, expect } from "../../helpers/fixtures";
import { apiPost, getTokenFromCookie, seedLocation, seedOrg } from "../../helpers/seed";
import { openMobileTab } from "../../helpers/nav";

function isoDateTime(d: Date, hour: number, minute = 0): string {
  const dd = new Date(d);
  dd.setHours(hour, minute, 0, 0);
  return dd.toISOString().replace(".000Z", "");
}

// Seeds one published, festival-tagged event a few days out (same month or
// the next — either way still well inside the current calendar year), so
// /festivals' default (current-year) view has at least one YearEvents entry
// and actually renders the calendar instead of hiding it (renderMiniCalendar
// hides #fest-calendar entirely when calEvents is empty).
async function seedFestivalEvent(page: import("@playwright/test").Page) {
  const token = await getTokenFromCookie(page);
  const orgId = await seedOrg(page, token);
  const locationId = await seedLocation(page, token);
  const date = new Date();
  date.setDate(date.getDate() + 5);
  const nonce = Math.random().toString(36).slice(2, 8);
  const data = await apiPost(page, "/api/v1/events", token, [
    {
      title: `E2E Festival ${nonce}`,
      description: "Seeded festival event for #1519 calendar carousel spec.",
      start_time: isoDateTime(date, 10, 0),
      end_time: isoDateTime(date, 22, 0),
      tags: ["festival"],
      organization_id: orgId,
      location_id: locationId,
    },
  ]);
  return (Array.isArray(data) ? data[0] : data).id as number;
}

// #2229: /festivals defaults to next year from October, so the tests open the
// seeded festival's year explicitly. The carousel opens on the current month
// for the current year, on January for any other.
const seededDate = () => new Date(Date.now() + 5 * 86400000);
const festivalsURL = () => `/festivals?year=${seededDate().getFullYear()}`;

test.describe("Festivals page month calendar (#1519)", () => {
  test("desktop shows the full 12-month grid, no carousel nav", async ({ page }, testInfo) => {
    test.skip(testInfo.project.name !== "desktop", "grid-vs-carousel split is viewport-driven");
    await seedFestivalEvent(page);
    await page.goto(festivalsURL());

    const wrap = page.locator("#fest-cal-wrap");
    await expect(wrap).toBeVisible();
    await expect(page.locator("#fest-calendar")).not.toHaveClass(/fest-carousel/);
    await expect(page.locator(".fest-month-title")).toHaveCount(12);
    await expect(page.locator("#fest-cal-prev")).toBeHidden();
    await expect(page.locator("#fest-cal-next")).toBeHidden();
  });

  test("mobile shows a one-month carousel opened on the current month; next advances exactly one month", async ({
    page,
  }, testInfo) => {
    test.skip(testInfo.project.name !== "mobile", "grid-vs-carousel split is viewport-driven");
    await seedFestivalEvent(page);
    await page.goto(festivalsURL());
    // Phones show only the active tab panel; the calendar is its own tab (#1816).
    await openMobileTab(page, "calendar");

    const wrap = page.locator("#fest-cal-wrap");
    await expect(wrap).toBeVisible();
    await expect(page.locator("#fest-calendar")).toHaveClass(/fest-carousel/);
    await expect(page.locator("#fest-cal-prev")).toBeVisible();
    await expect(page.locator("#fest-cal-next")).toBeVisible();
    // All 12 months still exist in the DOM (one wide carousel track) — only
    // one is scrolled into view at a time.
    await expect(page.locator(".fest-month-title")).toHaveCount(12);

    const monthIndex = () =>
      page.evaluate(() => {
        const cal = document.getElementById("fest-calendar")!;
        const months = Array.from(cal.querySelectorAll(".fest-month"));
        const step = months[0].getBoundingClientRect().width + 16;
        return Math.round(cal.scrollLeft / step);
      });

    const now = new Date();
    // 0-based, matches the page's startMonth-1
    const expectedCurrent = seededDate().getFullYear() === now.getFullYear() ? now.getMonth() : 0;
    await expect.poll(monthIndex).toBe(expectedCurrent);

    // The carousel holds January..December of the current year (#1938): in
    // December it opens on the last month, so Next is disabled there and the
    // round trip goes back one month first.
    if (expectedCurrent === 11) {
      await expect(page.locator("#fest-cal-next")).toBeDisabled();
      await page.locator("#fest-cal-prev").click();
      await expect.poll(monthIndex).toBe(expectedCurrent - 1);
      await page.locator("#fest-cal-next").click();
      await expect.poll(monthIndex).toBe(expectedCurrent);
      return;
    }

    await page.locator("#fest-cal-next").click();
    await expect.poll(monthIndex).toBe(expectedCurrent + 1);

    await page.locator("#fest-cal-prev").click();
    await expect.poll(monthIndex).toBe(expectedCurrent);
  });
});

// #1962: parallel festivals as stacked stripes. Rendered into a scratch
// container on /festivals (base.js loaded), so no seeding is needed.
test.describe("Mini calendar parallel festivals (#1962)", () => {
  const ev = (id: number, s: string, e: string) => ({ id, t: `Fest ${id}`, s, e });
  // 1026: Fri–Sun, 1263: Sat–Sun (overlaps), 500: a later lone weekend,
  // 1–4: four festivals on the same September weekend.
  const events = [
    ev(1263, "2027-07-03T10:00:00", "2027-07-04T18:00:00"),
    ev(1026, "2027-07-02T18:00:00", "2027-07-04T14:00:00"),
    ev(500, "2027-07-17T10:00:00", "2027-07-18T18:00:00"),
    ev(1, "2027-09-04T10:00:00", "2027-09-05T18:00:00"),
    ev(2, "2027-09-04T10:00:00", "2027-09-05T18:00:00"),
    ev(3, "2027-09-04T10:00:00", "2027-09-05T18:00:00"),
    ev(4, "2027-09-04T10:00:00", "2027-09-05T18:00:00"),
  ];

  async function renderScratch(page: import("@playwright/test").Page) {
    await page.goto("/festivals");
    await page.evaluate((evs) => {
      const div = document.createElement("div");
      div.id = "mc-test";
      div.className = "fest-calendar";
      document.body.prepend(div);
      // @ts-expect-error base.js global
      renderMiniCalendar("mc-test", evs, [new Date(2027, 6, 1), new Date(2027, 8, 1)]);
    }, events);
  }
  const day = (page: import("@playwright/test").Page, key: string) =>
    page.locator(`#mc-test td.fest-day[data-day="${key}"]`).first();

  test("overlapping festivals keep lane and colour across days", async ({ page }) => {
    await renderScratch(page);
    // 2 July: only 1026, one stripe in colour 0.
    await expect(day(page, "2027-7-2").locator(".mc-stripe")).toHaveCount(1);
    await expect(day(page, "2027-7-2").locator(".mc-stripe").first()).toHaveClass(/mc-c0/);
    // 3 July: 1026 on top (colour 0), 1263 below (colour 1).
    const stripes = day(page, "2027-7-3").locator(".mc-stripe");
    await expect(stripes).toHaveCount(2);
    await expect(stripes.nth(0)).toHaveClass(/mc-c0/);
    await expect(stripes.nth(1)).toHaveClass(/mc-c1/);
    // Tooltip lists both.
    await expect(day(page, "2027-7-3")).toHaveAttribute("title", "Fest 1026\nFest 1263");
    // The later lone weekend starts the palette again.
    await expect(day(page, "2027-7-17").locator(".mc-stripe").first()).toHaveClass(/mc-c0/);
  });

  test("more than three parallel festivals: three stripes and a +", async ({ page }) => {
    await renderScratch(page);
    const cell = day(page, "2027-9-4");
    await expect(cell.locator(".mc-stripe")).toHaveCount(3);
    await expect(cell.locator(".mc-more")).toHaveText("+");
    await expect(cell).toHaveAttribute("title", "Fest 1\nFest 2\nFest 3\nFest 4");
  });

  test("click: one festival navigates, several open a popover", async ({ page }) => {
    await renderScratch(page);
    await day(page, "2027-9-4").click();
    const pop = page.locator("#mc-pop");
    await expect(pop).toBeVisible();
    await expect(pop.locator("a")).toHaveCount(4);
    await expect(pop.locator("a").first()).toHaveAttribute("href", "/events/1");
    await page.keyboard.press("Escape");
    await expect(pop).toHaveCount(0);
    // Second click on the same day toggles it closed.
    await day(page, "2027-7-3").click();
    await expect(pop).toBeVisible();
    await day(page, "2027-7-3").click();
    await expect(pop).toHaveCount(0);
    // A single-festival day goes straight to the event.
    await day(page, "2027-7-17").click();
    await expect(page).toHaveURL(/\/events\/500$/);
  });
});
