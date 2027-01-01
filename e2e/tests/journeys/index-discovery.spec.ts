import { everySecond } from "../../helpers/wait";
import { test, expect } from "../../helpers/fixtures";
import { fullSeed, SeedResult, getTokenFromCookie } from "../../helpers/seed";
import { AUTH_FILE } from "../../helpers/auth";
import { openHomeTab } from "../../helpers/nav";
import { ensureIndexWeekFixture, ensureFollowingWeekFixture, IndexWeekFixture, INSTANCE_TZ } from "../../helpers/indexFixture";

// Covers the index page's actual discovery mechanics (#1266) — type
// filtering, the map (clustering + popups), the mini-calendar heatmap, and
// week/month/day navigation all staying in sync — as opposed to
// discover.spec.ts, which only covers the plain list/load-more/click-through.
let seed: SeedResult;
let fixture: IndexWeekFixture;

test.describe("Index page: discovery mechanics", () => {
  // #1989: the page computes "this week" and "today" in the browser's zone;
  // run it in the instance's zone, like the fixture, instead of the host's.
  test.use({ timezoneId: INSTANCE_TZ });

  test.beforeAll(async ({ browser }) => {
    const context = await browser.newContext({ storageState: AUTH_FILE });
    const setupPage = await context.newPage();
    seed = await fullSeed(setupPage);
    const token = await getTokenFromCookie(setupPage);
    fixture = await ensureIndexWeekFixture(setupPage, token, seed.orgId);
    await ensureFollowingWeekFixture(setupPage, token, seed.orgId, fixture.nearbyLocationId);
    await context.close();
  });

  // #2239: other specs running in parallel create and delete events in this
  // week; re-ensure (idempotent: creates only what is missing) right before
  // each test so a test never depends on what beforeAll saw minutes ago.
  test.beforeEach(async ({ page }) => {
    await page.goto("/admin/events");
    const token = await getTokenFromCookie(page);
    fixture = await ensureIndexWeekFixture(page, token, seed.orgId);
  });

  test("toggling a type filter narrows the week view", async ({ page }) => {
    await page.goto("/");
    const links = () => page.locator(".week-table a[href]");
    // The week table is built by the page script; wait until it holds the
    // fixture's events before taking the baseline (#2239).
    await expect.poll(() => links().count(), { message: "week table filled" }).toBeGreaterThan(0);
    const before = await links().count();

    // "workshop" is one of the home-group tags ensureIndexWeekFixture()
    // guarantees at least one representative event for this week.
    const workshopBtn = page.locator('.type-btn[data-type="workshop"]');
    await expect(workshopBtn).toHaveClass(/type-active/);
    await workshopBtn.click();
    await expect(workshopBtn).not.toHaveClass(/type-active/);

    await expect.poll(() => links().count(), { message: "workshop rows hidden" }).toBeLessThan(before);

    // Toggling back on restores the original count.
    await workshopBtn.click();
    await expect(workshopBtn).toHaveClass(/type-active/);
    await expect.poll(() => links().count(), { message: "rows restored" }).toBe(before);
  });

  test("each type filter button narrows results by its own tag", async ({ page }) => {
    await page.goto("/");
    const links = () => page.locator(".week-table a[href]");
    const buttons = await page.locator(".type-btn").all();
    expect(buttons.length).toBeGreaterThan(0);

    await expect.poll(() => links().count(), { message: "week table filled" }).toBeGreaterThan(0);
    for (const btn of buttons) {
      const before = await links().count();
      await btn.click();
      // Every home-group has >=1 seeded event this week (ensureIndexWeekFixture
      // invariant 4), so toggling any one of them off must remove >=1 row —
      // a button with no effect would mean either the fixture invariant or
      // the filter wiring itself is broken.
      await expect.poll(() => links().count(), { message: `${await btn.textContent()} rows hidden` }).toBeLessThan(before);
      await btn.click(); // restore before testing the next button
      await expect.poll(() => links().count()).toBe(before);
    }
  });

  test("clicking the far marker opens its popup and links to the right event", async ({ page }) => {
    await page.goto("/");
    await openHomeTab(page, "map");
    // The far event (Tokyo) can sit in a cluster: with other events at low
    // zoom, or with further far-fixture events at the very same spot (#2072).
    // Zoom into the cluster at the far location — the east-most one, since
    // every other fixture and real event is in Europe — never the largest,
    // which zooms Tokyo out of view. A same-spot cluster spreads its markers
    // out (spiderfy) once clicked at full zoom.
    const marker = page.locator(`.leaflet-marker-icon[title="${fixture.farEventTitle}"]`);
    // #2138: on a phone the map is filled only once its tab opens (and after
    // the events past the first 100 are fetched); wait for it, or the loop
    // below finds no cluster and gives up at once.
    await expect(page.locator(".leaflet-marker-icon, .marker-cluster").first()).toBeVisible({ timeout: 15_000 });
    await expect
      .poll(async () => (await marker.isVisible()) || (await page.locator(".marker-cluster").count()) > 0, {
        timeout: 15_000,
      })
      .toBe(true);
    // #2173: a cluster can be on the map before the far marker is: markers
    // outside the start view were drawn only after the opening fit's zoom
    // animation. Give the marker a moment on its own before clicking any
    // cluster — clicking the only (European) cluster then zooms Tokyo out of
    // view for good.
    await marker.waitFor({ state: "visible", timeout: 3_000 }).catch(() => {});
    for (let i = 0; i < 10 && !(await marker.isVisible().catch(() => false)); i++) {
      const clusters = page.locator(".marker-cluster");
      const n = await clusters.count();
      let best = -1;
      let bestX = -Infinity;
      for (let j = 0; j < n; j++) {
        const box = await clusters.nth(j).boundingBox();
        if (box && box.x > bestX) {
          bestX = box.x;
          best = j;
        }
      }
      if (best < 0) break;
      await clusters.nth(best).click();
      // Zoom animation: stop waiting as soon as the marker shows; otherwise
      // the next round picks the right-most cluster again.
      await marker.waitFor({ state: "visible", timeout: 2_000 }).catch(() => {});
    }
    if (!(await marker.isVisible().catch(() => false))) {
      // #1989: say whether the event reached the page at all (the home page
      // loads only the first 100 upcoming events) or only the map lost it.
      const inList = await page.locator(".week-table a", { hasText: fixture.farEventTitle }).count();
      const markers = await page.locator(".leaflet-marker-icon[title]").count();
      throw new Error(
        `far marker "${fixture.farEventTitle}" never visible; ` +
          `in week list: ${inList > 0 ? "yes" : "no (not loaded?)"}, ` +
          `titled markers on map: ${markers}, clusters: ${await page.locator(".marker-cluster").count()}`
      );
    }
    await marker.click();
    const popupLink = page.locator(".leaflet-popup a", { hasText: fixture.farEventTitle });
    await expect(popupLink).toBeVisible();
    await popupLink.click();
    await expect(page.locator("h1")).toContainText(fixture.farEventTitle);
  });

  test("clicking a cluster zooms in to reveal individual markers; zooming out re-groups them", async ({ page }) => {
    await page.goto("/");
    await openHomeTab(page, "map");
    // The nearby pair shares one location, so at the map's initial
    // fit-bounds zoom they render as a single cluster icon, not two
    // separate markers.
    const cluster = page.locator(".marker-cluster").first();
    await expect(cluster).toBeVisible();
    await cluster.click();

    // Leaflet.markercluster's default click behavior zooms/fits to the
    // cluster's children; the assertion below waits for the animation.
    const individualMarkers = page.locator(".leaflet-marker-icon[title]:not(.marker-cluster)");
    await expect(individualMarkers.first()).toBeVisible();

    // Zoom back out a fixed handful of notches rather than trying to land on
    // one exact original zoom level (fragile — depends on fitBounds' own
    // math) — asserting it re-groups at *some* zoomed-out level is the
    // robust check.
    //
    // The map has no zoom buttons: #1299 set zoomControl:false so the
    // aria-hidden map holds no focusable controls, so drive Leaflet's
    // scroll-wheel zoom instead (the map itself is IIFE-scoped, not
    // reachable from page.evaluate).
    const box = await page.locator("#map-container").boundingBox();
    if (!box) throw new Error("#map-container has no bounding box");
    await page.mouse.move(box.x + box.width / 2, box.y + box.height / 2);
    for (let i = 0; i < 6; i++) {
      await page.mouse.wheel(0, 240);
      await page.waitForTimeout(150); // input pacing: Leaflet merges wheel events closer than its debounce
    }
    await expect(page.locator(".marker-cluster").first()).toBeVisible();
  });

  test("mini-calendar heatmap: colors vary and the busiest day is the most intense", async ({ page }) => {
    // #1989: with only today left in the week (Sunday) every visible day has
    // the same rank, so "colors vary" can't hold.
    test.skip(
      fixture.visibleDates.length < 2,
      `only ${fixture.visibleDates.join(", ")} is left in this week; the heat-map check needs two days`
    );
    await page.goto("/");
    const rank: Record<string, number> = { "": 0, "heat-1": 1, "heat-2": 2, "heat-3": 3, "heat-4": 4 };

    // Device-adaptive (see helpers/nav.ts's expectEventListVisible for the
    // established pattern): desktop shows the monthly mini-cal, mobile
    // swaps it out for the day-selector strip — both derive their color
    // from the same heatClass() function, so the same relative check
    // applies to whichever is actually visible.
    const miniCal = page.locator("#week-mini-cal");
    const isMiniCalVisible = await miniCal.isVisible().catch(() => false);

    let ranks: number[];
    // Index (Mon=0) of a day the view leaves uncoloured on purpose: the
    // mobile strip's active day. -1 on desktop.
    let skipIdx = -1;
    if (isMiniCalVisible) {
      const selectedRow = miniCal.locator("tr.mc-week.mc-sel");
      const cells = await selectedRow.locator("td").all();
      expect(cells.length).toBe(7);
      const classes = await Promise.all(cells.map((c) => c.getAttribute("class")));
      ranks = classes.map((c) => rank[(c || "").match(/heat-\d/)?.[0] || ""]);
    } else {
      const dayCodes = await page.locator(".week-mobile-days .day-code").all();
      expect(dayCodes.length).toBe(7);
      const classes = await Promise.all(dayCodes.map((c) => c.getAttribute("class")));
      ranks = classes.map((c) => rank[(c || "").match(/heat-\d/)?.[0] || ""]);
      skipIdx = classes.findIndex((c) => /\bactive\b/.test(c || ""));
    }

    expect(new Set(ranks).size).toBeGreaterThan(1); // colors do vary

    // #1989 follow-up: compare against the page's own per-day counts, not the
    // fixture's. The page counts every loaded row (other published events,
    // federated events) and a multi-day event on each day it spans, so on a
    // shared instance a day other than fixture.busiestDate can be busier.
    // Same counting as index.html's getEventCounts(), on date strings.
    const rowSpans = await page
      .locator("#event-tbody .event-row")
      .evaluateAll((rows) =>
        rows.map((r) => [(r as HTMLElement).dataset.date || "", (r as HTMLElement).dataset.endDate || ""])
      );
    const nextIso = (iso: string) => {
      const d = new Date(`${iso}T12:00:00Z`);
      d.setUTCDate(d.getUTCDate() + 1);
      return d.toISOString().slice(0, 10);
    };
    const counts: Record<string, number> = {};
    for (const [start, end] of rowSpans) {
      if (!start) continue;
      for (let d = start; d <= (end || start); d = nextIso(d)) counts[d] = (counts[d] || 0) + 1;
    }
    // Past days use the paler heat-past-* scale (rank 0 here), so only
    // today..Sunday are compared.
    const idxs = fixture.weekDates
      .map((d, i) => i)
      .filter((i) => fixture.visibleDates.includes(fixture.weekDates[i]) && i !== skipIdx);
    const summary = idxs.map((i) => `${fixture.weekDates[i]}: ${counts[fixture.weekDates[i]] || 0} → rank ${ranks[i]}`).join(", ");
    // The heat scale is monotonic: a busier day never gets a paler colour…
    for (const a of idxs) {
      for (const b of idxs) {
        if ((counts[fixture.weekDates[a]] || 0) > (counts[fixture.weekDates[b]] || 0)) {
          expect(ranks[a], `busier day ranked below a quieter one (${summary})`).toBeGreaterThanOrEqual(ranks[b]);
        }
      }
    }
    // …and the week's busiest day carries its highest rank.
    const busiestIdx = idxs.reduce((best, i) =>
      (counts[fixture.weekDates[i]] || 0) > (counts[fixture.weekDates[best]] || 0) ? i : best
    );
    expect(ranks[busiestIdx], `busiest day is not the most intense (${summary})`).toBe(
      Math.max(...idxs.map((i) => ranks[i]))
    );
  });

  test("week navigation (arrows and mini-cal week-row) updates the map together with the view", async ({ page }) => {
    await page.goto("/");
    const isDesktop = await page.locator("#week-prev").isVisible().catch(() => false);
    if (!isDesktop) test.skip(true, "desktop-only: mobile's week arrows are covered in the mobile view test");

    const weekLabel = page.locator(".week-label");
    const initialLabel = await weekLabel.textContent();
    // Wait for the map's async load (#1215) to actually settle before
    // reading a "before" count — otherwise a slow first paint reads as 0
    // and the later real count just looks like an unrelated change.
    await expect(page.locator(".leaflet-marker-icon, .marker-cluster").first()).toBeVisible();
    // #2138: compare which markers are shown, not how many — two weeks can
    // show the same number of markers and clusters (3 and 3 on a Saturday).
    // Titled markers by title, clusters by their child count.
    const mapSignature = () =>
      page.locator(".leaflet-marker-icon").evaluateAll((els) =>
        els
          .map((el) => el.getAttribute("title") || `cluster:${(el.textContent || "").trim()}`)
          .sort()
          .join("|")
      );
    await expect.poll(mapSignature).not.toBe("");
    const initialSignature = await mapSignature();

    await page.click("#week-next");
    await expect(weekLabel).not.toHaveText(initialLabel || "");
    // The following week's fixture events differ from this week's, so the
    // markers on screen must change — proving updateMapMarkers(true) ran
    // rather than only the week table re-rendering.
    await expect
      .poll(mapSignature, { message: "map markers must change with the week", timeout: 10_000 })
      .not.toBe(initialSignature);
    // #2131: the refit after a week change keeps every marker and cluster of
    // the week inside the map (fractional zoom fills it without cutting any).
    // Polled: the fitBounds animation moves the markers for a moment.
    const outsideMap = async () => {
      const mapBox = await page.locator("#map-container").boundingBox();
      if (!mapBox) return ["#map-container has no bounding box"];
      const out: string[] = [];
      for (const icon of await page.locator(".leaflet-marker-icon").all()) {
        const b = await icon.boundingBox();
        if (!b) continue;
        const cx = b.x + b.width / 2;
        const cy = b.y + b.height / 2;
        if (!(cx >= mapBox.x && cx <= mapBox.x + mapBox.width && cy >= mapBox.y && cy <= mapBox.y + mapBox.height)) {
          out.push(`${(await icon.getAttribute("title")) || "(cluster)"} at ${Math.round(cx)},${Math.round(cy)}`);
        }
      }
      return out;
    };
    await expect.poll(outsideMap, everySecond(10_000, "markers outside the map")).toEqual([]);

    await page.click("#week-prev");
    await expect(weekLabel).toHaveText(initialLabel ?? "");

    // Jumping via a mini-cal week-row should land on the same week and also
    // refresh the map.
    // #1751: the row after the selected week, not the second row. The
    // selected week is not always row 0 of the mini-calendar.
    // #2409: it can also be the last row (28 Dec – 3 Jan); then the row
    // before it.
    const nextRow = page.locator("#week-mini-cal tr.mc-sel + tr.mc-week");
    const prevRow = page.locator("#week-mini-cal tr.mc-week:has(+ tr.mc-sel)");
    await ((await nextRow.count()) > 0 ? nextRow : prevRow).click();
    await expect(weekLabel).not.toHaveText(initialLabel ?? "");
  });

  test("month navigation updates the heatmap", async ({ page }) => {
    await page.goto("/");
    const mcNext = page.locator("#mc-next");
    if (!(await mcNext.isVisible().catch(() => false))) {
      test.skip(true, "desktop-only: mini-calendar is hidden on mobile");
    }
    const header = page.locator("#week-mini-cal .mc-header span");
    const before = await header.textContent();
    await mcNext.click();
    await expect(header).not.toHaveText(before ?? "");
  });

  test("mobile: daily view replaces the weekly table; day switching leaves the map alone", async ({ page }) => {
    await page.goto("/");
    const weekTab = page.locator("#mtab-week");
    if (!(await weekTab.isVisible().catch(() => false))) {
      test.skip(true, "mobile-only view");
    }
    // #1613: the phone homepage opens on the list; the calendar is one tab away.
    await openHomeTab(page, "week");
    const weekMobile = page.locator(".week-mobile");
    await expect(weekMobile).toBeVisible();
    await expect(page.locator("#week-mini-cal")).toBeHidden();

    // The map is on its own tab (#1613) and loads once the browser is idle.
    await openHomeTab(page, "map");
    // The map loads asynchronously (Leaflet's CSS/tiles load non-blocking,
    // #1215) — wait for at least one marker/cluster to actually render
    // before taking the "before" count, or a slow first paint reads as 0
    // and any later async settling looks like a false change.
    await expect(page.locator(".leaflet-marker-icon, .marker-cluster").first()).toBeVisible();
    const initialMarkers = await page.locator(".leaflet-marker-icon, .marker-cluster").count();
    await openHomeTab(page, "week");
    const dayCodes = page.locator(".week-mobile-days .day-code");
    const otherDay = dayCodes.nth(2);
    await otherDay.click();
    await expect(otherDay).toHaveClass(/active/);
    // Day switching re-renders only the daily content, not the map.
    expect(await page.locator(".leaflet-marker-icon, .marker-cluster").count()).toBe(initialMarkers);

    // The mobile week arrows (same handlers as desktop's) do move the map.
    await page.click("#wm-next");
    await expect
      .poll(() => page.locator(".leaflet-marker-icon, .marker-cluster").count(), everySecond(10_000))
      .not.toBe(initialMarkers);
  });
});
