import { test, expect, gotoAndMeasure } from "../../helpers/fixtures";
import { fullSeed, SeedResult } from "../../helpers/seed";
import { AUTH_FILE } from "../../helpers/auth";
import { EVENT_HREF_PREFIX } from "../../fixtures/data";
import { openMobileTab } from "../../helpers/nav";

let seed: SeedResult;

test.describe("Timetable view", () => {
  test.beforeAll(async ({ browser }) => {
    const context = await browser.newContext({ storageState: AUTH_FILE });
    const setupPage = await context.newPage();
    seed = await fullSeed(setupPage);
    await context.close();
  });

  test("timetable section shows entries for seeded event", { tag: "@smoke" }, async ({
    page,
    metrics,
  }) => {
    const m = await gotoAndMeasure(
      page,
      `${EVENT_HREF_PREFIX}${seed.eventIds[0]}`,
      metrics,
      "timetable_view"
    );
    const ttRows = page.locator(".tt-row");
    const count = await ttRows.count();
    expect(count).toBeGreaterThanOrEqual(3);
    await expect(ttRows.first()).toContainText("Accueil");
    expect(m.dom.nodeCount).toBeGreaterThan(30);
  });

  test("workshop entries have distinct badge", async ({ page }) => {
    await page.goto(`${EVENT_HREF_PREFIX}${seed.eventIds[0]}`);
    // On phones only the active tab panel shows; open the timetable tab (#1816).
    await openMobileTab(page, "timetable");
    // event.html renders each timetable entry twice — once in the compact
    // list (.tt-title) and once in the detail panel (.tt-panel-title) — so
    // one workshop entry legitimately produces two .tt-badge-ws elements.
    // Scoped to the compact list, which holds exactly one per entry.
    const wsBadge = page.locator(".tt-title .tt-badge-ws");
    await expect(wsBadge).toBeVisible();
  });

  // #2104: /events/{id}#tt-entry-N (the printed timetable's QR codes) opens
  // that entry's details.
  test("deep link to an entry opens its details", async ({ page }) => {
    const href = `${EVENT_HREF_PREFIX}${seed.eventIds[0]}`;
    await page.goto(href);
    const row = page.locator(".tt-row", { hasText: "Accueil" }).first();
    const entryId = await row.getAttribute("data-entry-id");
    expect(entryId).toBeTruthy();
    await page.goto(`${href}#tt-entry-${entryId}`);
    const dialog = page.locator("#tt-detail-dialog");
    await expect(dialog).toBeVisible();
    await expect(dialog).toContainText("Accueil");
  });

  test("printable timetable SVG and print page", async ({ page }) => {
    const id = seed.eventIds[0];
    const svg = await page.request.get(`/events/${id}/timetable.svg?theme=dark&orientation=portrait`);
    expect(svg.status()).toBe(200);
    expect(svg.headers()["content-type"]).toContain("image/svg+xml");
    expect(await svg.text()).toContain("Accueil &amp; musique");
    await page.goto(`/events/${id}/timetable/print`);
    await expect(page.locator(".tt-page svg")).toHaveCount(1);
  });
});
