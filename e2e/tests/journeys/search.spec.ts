/**
 * /search page — filter form scenarios (closes #1267).
 *
 * Covers:
 *   A  Town text filter narrows the visible event list (local-match path).
 *      Map markers stay in sync with the filtered list (#976 regression).
 *   B  Type filter (ball / workshop) hides and restores rows.
 *   C  Date-range picker narrows results to the queried window.
 *   D  Country → Region cascading filter (#1282): selecting a country scopes
 *      results to that country; Region appears only when the selected country
 *      has region data; selecting a region narrows further.
 *      Mutual exclusivity: typing in #sf-town clears the country select, and
 *      selecting a country clears the town input.
 *
 * Geocode-fallback (OSM Nominatim, GEOCODE_MIN_LEN path) is network-dependent
 * and therefore not covered here; A covers the local-match path only.
 *
 * Setup requires fullSeed (published events at LOCATION: France, Testville).
 * A second location — France / Bretagne — is created in beforeAll specifically
 * for scenario D so the Region dropdown appears without modifying the shared
 * LOCATION fixture used by every other spec.
 */
import { test, expect } from "../../helpers/fixtures";
import { Page } from "@playwright/test";
import {
  fullSeed,
  SeedResult,
  getTokenFromCookie,
  apiPost,
} from "../../helpers/seed";
import { AUTH_FILE } from "../../helpers/auth";

const WEB_BASE = process.env.BASE_URL ?? "http://localhost:8080";
const API_BASE = process.env.API_URL ?? "http://localhost:8000";

let seed: SeedResult;
/** Title of the Breton-location event seeded for the country/region test. */
let bretonTitle: string;

// ── Date helpers ──────────────────────────────────────────────────────────────

function addDays(n: number): Date {
  const d = new Date();
  d.setDate(d.getDate() + n);
  return d;
}

function isoDay(d: Date): string {
  const p = (n: number) => String(n).padStart(2, "0");
  return `${d.getFullYear()}-${p(d.getMonth() + 1)}-${p(d.getDate())}`;
}

function isoDateTime(d: Date, hour: number): string {
  return `${isoDay(d)}T${String(hour).padStart(2, "0")}:00:00`;
}

// ── Page helpers ──────────────────────────────────────────────────────────────

// showMonthOf steps the open calendar back or forward until iso's day cell
// is in the grid (#1423).
async function showMonthOf(page: Page, iso: string): Promise<void> {
  for (let i = 0; i < 36; i++) {
    if (await page.locator(`#sf-cal-grid td[data-iso="${iso}"]`).count()) return;
    const first = await page.locator("#sf-cal-grid td[data-iso]").first().getAttribute("data-iso");
    await page.click(first && iso < first ? "#sf-cal-prev" : "#sf-cal-next");
  }
}

/**
 * Open the date-range calendar popup and pick two dates by clicking their
 * grid cells, stepping the calendar to each date's month first (see
 * showMonthOf).  Waits for the /search/results fetch triggered by the
 * second click.
 */
async function setSearchDates(page: Page, from: Date, to: Date): Promise<void> {
  const fromIso = isoDay(from);
  const toIso = isoDay(to);

  await page.click("#sf-date-btn");

  // Navigate to from-date's month. #1423: the calendar opens on the month of
  // the *previous* selection (or today), and dates can be far out (200+ days)
  // — so step back or forward until the target day is shown, comparing it
  // with the first day currently in the grid (capped against endless loops).
  await showMonthOf(page, fromIso);
  await page.click(`#sf-cal-grid td[data-iso="${fromIso}"]`);

  // After the first click the calendar re-renders with pendingStart set
  // (setTimeout 0 in search.html's picker) — give the browser one tick.
  await page.waitForTimeout(50);

  // Navigate to to-date's month, then click — this closes the popup and
  // triggers fetchResults() whose response we await for synchronisation.
  await Promise.all([
    page.waitForResponse((r) => r.url().includes("/search/results")),
    (async () => {
      await showMonthOf(page, toIso);
      await page.click(`#sf-cal-grid td[data-iso="${toIso}"]`);
    })(),
  ]);
}

/**
 * Wait for the initial fetchResults() to finish and render() to populate
 * #sf-info (always non-empty after render, even with 0 results).
 */
async function waitForResults(page: Page): Promise<void> {
  await expect(page.locator("#sf-info")).not.toBeEmpty({ timeout: 15_000 });
}

// ── Seed ──────────────────────────────────────────────────────────────────────

test.beforeAll(async ({ browser }) => {
  const ctx = await browser.newContext({ storageState: AUTH_FILE });
  const page = await ctx.newPage();
  try {
    seed = await fullSeed(page);
    const token = await getTokenFromCookie(page);

    // Second location: France + region "Bretagne" — gives the country filter
    // a second option in the Region dropdown when "France" is selected, so
    // #sf-region-field becomes visible.  Jitter prevents geohash collisions
    // with the LOCATION fixture's own entries.
    const jitter = () => (Math.random() - 0.5) * 0.5;
    const locData = await apiPost(page, "/api/v1/locations", token, {
      location: "Salle Bretagne Test",
      short_name: "Salle Bretagne",
      town: "Rennes",
      country: "France",
      country_code: "FR",
      region: "Bretagne",
      latitude: 48.1173 + jitter(),
      longitude: -1.6778 + jitter(),
    });
    const bretonLocId: number = locData[0].location.id;

    // A published ball event at the Breton location, 15 days out.
    const eventDate = addDays(15);
    bretonTitle = `Fest-Noz Rennes Test ${Date.now()}`;
    await apiPost(page, "/api/v1/events", token, {
      title: bretonTitle,
      start_time: isoDateTime(eventDate, 20),
      end_time: isoDateTime(eventDate, 23),
      tags: ["bal-folk"],
      organization_id: seed.orgId,
      location_id: bretonLocId,
    });
  } finally {
    await ctx.close();
  }
});

// ── A: Town filter + map sync ─────────────────────────────────────────────────

test("town filter narrows results and clears on reset; map stays in sync [#976]", async ({
  page,
}) => {
  await page.goto(`${WEB_BASE}/search`);

  // Widen the date range to catch seeded events (3–45 days out by default).
  await setSearchDates(page, addDays(0), addDays(45));
  await waitForResults(page);

  // Wait for the Leaflet map to initialise (the deferred <script> must run
  // and attachTileLayer must have been called before we check markers).
  // .leaflet-map-pane (not .leaflet-pane): Leaflet creates 7 .leaflet-pane
  // divs per map, so the broad selector trips strict mode.
  await expect(
    page.locator("#map-container .leaflet-map-pane")
  ).toBeAttached({ timeout: 10_000 });

  // ── local-match path: "Testville" is in the loaded locs array ──
  await page.fill("#sf-town", "Testville");

  const sfInfo = page.locator("#sf-info");
  // After typing, render() fires synchronously — info updates immediately.
  await expect(sfInfo).toContainText(/^[1-9]/);

  // Seeded events are visible.
  const firstSeedRow = page
    .locator("#sf-event-tbody .event-row")
    .filter({ hasText: seed.eventTitles[0] });
  await expect(firstSeedRow).toBeVisible();

  // ── filter to a nonexistent town → empty state + no map markers ──
  await page.fill("#sf-town", "XxzNoSuchTownZzq");
  await expect(page.locator("#sf-empty-state")).toBeVisible();
  await expect(sfInfo).toContainText("0");

  // #976 regression: markers must be removed from the map when the list is
  // empty, not left over from the previous full-set render.
  await expect(
    page.locator("#map-container .leaflet-marker-icon")
  ).toHaveCount(0);
  await expect(
    page.locator("#map-container .leaflet-marker-cluster")
  ).toHaveCount(0);

  // ── reset restores the full list ──
  await page.click("#sf-reset-btn");
  await expect(page.locator("#sf-event-table")).toBeVisible();
  await expect(sfInfo).toContainText(/^[1-9]/);
});

// ── B: Type filter ────────────────────────────────────────────────────────────

test("type filter hides and restores typed rows", async ({ page }) => {
  await page.goto(`${WEB_BASE}/search`);
  await setSearchDates(page, addDays(0), addDays(45));
  await waitForResults(page);

  // eventTitles[0] = "Bal de Testville …" → tags: [bal-folk] → data-ball="1"
  // eventTitles[1] = "Atelier Bourrée …"  → tags: [dance-workshop] → data-workshop="1"
  const balRow = page
    .locator("#sf-event-tbody .event-row")
    .filter({ hasText: seed.eventTitles[0] });
  const atelierRow = page
    .locator("#sf-event-tbody .event-row")
    .filter({ hasText: seed.eventTitles[1] });

  await expect(balRow).toBeVisible();
  await expect(atelierRow).toBeVisible();

  // Uncheck ball → pure-ball events disappear; workshop events remain.
  await page.locator("#sf-type-ball").uncheck();
  await expect(balRow).toBeHidden();
  await expect(atelierRow).toBeVisible();

  // Re-check ball → bal event reappears.
  await page.locator("#sf-type-ball").check();
  await expect(balRow).toBeVisible();
});

// ── C: Date range ─────────────────────────────────────────────────────────────

test("date range narrows results to the queried window", async ({ page }) => {
  await page.goto(`${WEB_BASE}/search`);

  // Far-future window: no seeded events (3–45 days out) land here.
  await setSearchDates(page, addDays(200), addDays(210));
  await waitForResults(page);

  // Either empty state or a very small count that doesn't include seeded events.
  // We can't guarantee zero (there may be real events on the instance), but
  // none of the seeded events should be visible.
  const balRow = page
    .locator("#sf-event-tbody .event-row")
    .filter({ hasText: seed.eventTitles[0] });
  await expect(balRow).toHaveCount(0);

  // Widen back to include seeded events → they reappear.
  await setSearchDates(page, addDays(0), addDays(45));
  await waitForResults(page);
  await expect(balRow).toBeVisible();
});

// ── D: Country → Region cascade + mutual exclusivity ─────────────────────────

test("country → region cascade narrows results; mutually exclusive with town filter [#1282]", async ({
  page,
}) => {
  test.setTimeout(120_000);
  const balRow = page
    .locator("#sf-event-tbody .event-row")
    .filter({ hasText: seed.eventTitles[0] });
  const bretonRow = page
    .locator("#sf-event-tbody .event-row")
    .filter({ hasText: bretonTitle });

  // ── Region-independent checks first (#2140) ──
  // They need only the France option, which the seed location already gives.
  await page.goto(`${WEB_BASE}/search`);
  await setSearchDates(page, addDays(0), addDays(45));
  await waitForResults(page);

  await page.locator("#sf-country").selectOption("France");
  // Town input must be cleared (mutual exclusivity).
  await expect(page.locator("#sf-town")).toHaveValue("");
  // French seeded events must be visible, the Breton one too (both France).
  await expect(balRow).toBeVisible();
  await expect(bretonRow).toBeVisible();

  // Typing in town clears the country select and hides the region field.
  await page.fill("#sf-town", "Testville");
  await expect(page.locator("#sf-country")).toHaveValue("");
  await expect(page.locator("#sf-region-field")).toBeHidden();

  // Selecting a country clears town.
  await page.locator("#sf-country").selectOption("France");
  await expect(page.locator("#sf-town")).toHaveValue("");

  // Reset clears both selects.
  await page.click("#sf-reset-btn");
  await expect(page.locator("#sf-country")).toHaveValue("");
  await expect(page.locator("#sf-region-field")).toBeHidden();

  // ── Region dropdown appears ──
  // The region options come from dansal-web's location list, cached for
  // locationsTTL (30 s, cmd/dansal_web/dansal.go). beforeAll created the
  // Bretagne location through the raw API, which doesn't invalidate that
  // cache, so reload until it shows up (the checks above, and the earlier
  // tests of this file, already used up part of the wait).
  await expect
    .poll(
      async () => {
        await page.goto(`${WEB_BASE}/search`);
        await page.locator("#sf-country").selectOption("France");
        return page.locator('#sf-region option[value="Bretagne"]').count();
      },
      {
        intervals: [1_000],
        timeout: 50_000,
        message: "region Bretagne never offered (locations cache not refreshed?)",
      }
    )
    .toBeGreaterThan(0);
  await expect(page.locator("#sf-region-field")).toBeVisible();

  // ── Select region → further narrows ──
  await setSearchDates(page, addDays(0), addDays(45));
  await waitForResults(page);
  await page.locator("#sf-country").selectOption("France");
  await page.locator("#sf-region").selectOption("Bretagne");

  // Only the Breton event survives (it's the only one with region=Bretagne).
  await expect(bretonRow).toBeVisible();
  // Testville events have no region set → data-region="" → excluded.
  await expect(balRow).toBeHidden();
});

// ── E: capped result set degrades gracefully (#1373) ─────────────────────────

// The handler used to answer too_many=true with no rows at all, and the page
// then hid the table, the empty state AND the map — so a wide date range on a
// busy calendar produced a blank screen, with the client-side town/type/dance
// filters left with no data to narrow. too_many is now advisory.
//
// The response is stubbed rather than waited for a real over-cap window, so
// this spec is deterministic and does not depend on how busy the instance is.
test("capped results still render rows, map and a counted banner [#1373]", async ({
  page,
}) => {
  const capped = {
    rows_html:
      '<tr class="event-row" data-id="900001" data-title="Capped Stub Event"' +
      ' data-date="2030-01-01" data-end-date="2030-01-01" data-town="Testville"' +
      ' data-country="France" data-region="" data-organizer="Stub Org"' +
      ' data-tags="bal-folk " data-dances=" " data-ball="1" data-workshop="0"' +
      ' data-festival="0" data-start="2030-01-01T20:00:00+01:00">' +
      '<td><a href="/events/900001">Capped Stub Event</a></td></tr>',
    // geo keys are the short forms eventsToGeo emits (see geoEvent in
    // cmd/dansal_web/frontend.go): t/s/loc/c, not title/start. Omitting t or s
    // makes buildPopup's escHtml() throw, which aborts rebuildMarkers() before
    // render() ever runs and leaves #sf-info blank.
    geo: [
      {
        id: 900001,
        t: "Capped Stub Event",
        s: "2030-01-01T20:00:00+01:00",
        loc: "Stub Hall",
        town: "Testville",
        c: "France",
        lat: 48.1173,
        lng: -1.6778,
        url: "/events/900001",
      },
    ],
    total: 628,
    shown: 500,
    too_many: true,
  };

  await page.route("**/search/results*", (route) =>
    route.fulfill({
      status: 200,
      contentType: "application/json",
      body: JSON.stringify(capped),
    })
  );

  await page.goto(`${WEB_BASE}/search`);
  await setSearchDates(page, addDays(0), addDays(45));
  await waitForResults(page);

  // Banner is shown and carries both counts (assert the numbers, not the words,
  // so the spec survives a non-English instance).
  const banner = page.locator("#sf-too-many");
  await expect(banner).toBeVisible();
  await expect(banner).toContainText("500");
  await expect(banner).toContainText("628");

  // The regression proper: content is rendered, not blanked.
  const stubRow = page
    .locator("#sf-event-tbody .event-row")
    .filter({ hasText: "Capped Stub Event" });
  await expect(stubRow).toBeVisible();
  await expect(page.locator("#sf-event-table")).toBeVisible();
  await expect(page.locator("#sf-empty-state")).toBeHidden();

  // Map stays up, with the stub point plotted (marker or cluster).
  await expect(page.locator("#map-container")).toBeVisible();
  await expect(
    page
      .locator("#map-container .leaflet-marker-icon, #map-container .leaflet-marker-cluster")
      .first()
  ).toBeVisible({ timeout: 15_000 });

  // A subsequent uncapped fetch must clear the banner again.
  await page.unroute("**/search/results*");
  await setSearchDates(page, addDays(200), addDays(210));
  await expect(banner).toBeHidden();
});

// ── F: radius deep link — markers appear without panning (#1465) ────────────

// A venue page's "no upcoming events here, but N within X km" link (#1436)
// opens /search with ?lat&lng&radius&from&to already set. fetchResults() can
// resolve before initMap() has created clusterGroup (leaflet.js is a
// deferred <script>) — rebuildMarkers() used to throw on the null
// clusterGroup, silently aborting the rest of the promise chain, so render()
// never ran and the map stayed empty until the visitor panned or zoomed.
// Stubbing /search/results (rather than relying on live seeded data at the
// exact deep-link coordinates) keeps this deterministic regardless of which
// order fetch vs. map-init actually wins in a given run — the fix makes
// both orderings converge on the same correct end state, so this doesn't
// need to force one ordering to be a meaningful regression test.
test("radius deep link shows map markers without the visitor panning first [#1465]", async ({
  page,
}) => {
  const stub = {
    rows_html:
      '<tr class="event-row" data-id="900002" data-title="Deep Link Stub Event"' +
      ' data-date="2030-01-01" data-end-date="2030-01-01" data-town="Testville"' +
      ' data-country="France" data-region="" data-organizer="Stub Org"' +
      ' data-tags="bal-folk " data-dances=" " data-ball="1" data-workshop="0"' +
      ' data-festival="0" data-start="2030-01-01T20:00:00+01:00">' +
      '<td><a href="/events/900002">Deep Link Stub Event</a></td></tr>',
    geo: [
      {
        id: 900002,
        t: "Deep Link Stub Event",
        s: "2030-01-01T20:00:00+01:00",
        loc: "Stub Hall",
        town: "Testville",
        c: "France",
        lat: 52.845,
        lng: 10.409,
        url: "/events/900002",
      },
    ],
    total: 1,
    shown: 1,
    too_many: false,
  };
  await page.route("**/search/results*", (route) =>
    route.fulfill({
      status: 200,
      contentType: "application/json",
      body: JSON.stringify(stub),
    })
  );

  const from = isoDay(addDays(0));
  const to = isoDay(addDays(90));
  await page.goto(
    `${WEB_BASE}/search?lat=52.844823&lng=10.408878&radius=100&from=${from}&to=${to}`
  );
  await waitForResults(page);

  // The regression proper: a marker (or its cluster) is visible without any
  // pan/zoom — the old code left the map empty until a moveend-triggered
  // render() finally ran.
  await expect(
    page
      .locator(
        "#map-container .leaflet-marker-icon, #map-container .leaflet-marker-cluster"
      )
      .first()
  ).toBeVisible({ timeout: 15_000 });

  // The radius select reflects the deep link (#1436).
  await expect(page.locator("#sf-radius")).toHaveValue("100");
});

// ── G: "Search this area" button (#1465 extension) ──────────────────────────

// With a radius filter active, mapBoundsActive-driven viewport filtering was
// bypassed entirely (geoFilter short-circuited past it in matchesFilters()),
// so panning the map while a radius search was active did nothing — the list
// stayed pinned to the original search point. The fix surfaces a button once
// the visitor (not the page itself) moves the map, letting them explicitly
// switch to "follow the map" mode instead of silently doing nothing.
test("'Search this area' button appears after panning with a radius filter active, then clears it [#1465]", async ({
  page,
}) => {
  const stub = {
    rows_html:
      '<tr class="event-row" data-id="900003" data-title="Pan Stub Event"' +
      ' data-date="2030-01-01" data-end-date="2030-01-01" data-town="Testville"' +
      ' data-country="France" data-region="" data-organizer="Stub Org"' +
      ' data-tags="bal-folk " data-dances=" " data-ball="1" data-workshop="0"' +
      ' data-festival="0" data-start="2030-01-01T20:00:00+01:00">' +
      '<td><a href="/events/900003">Pan Stub Event</a></td></tr>',
    geo: [
      {
        id: 900003,
        t: "Pan Stub Event",
        s: "2030-01-01T20:00:00+01:00",
        loc: "Stub Hall",
        town: "Testville",
        c: "France",
        lat: 52.845,
        lng: 10.409,
        url: "/events/900003",
      },
    ],
    total: 1,
    shown: 1,
    too_many: false,
  };
  await page.route("**/search/results*", (route) =>
    route.fulfill({
      status: 200,
      contentType: "application/json",
      body: JSON.stringify(stub),
    })
  );

  const from = isoDay(addDays(0));
  const to = isoDay(addDays(90));
  await page.goto(
    `${WEB_BASE}/search?lat=52.844823&lng=10.408878&radius=100&from=${from}&to=${to}`
  );
  await waitForResults(page);

  const btn = page.locator("#sf-search-area-btn");
  await expect(btn).toBeHidden();

  // Pan the map by dragging it — the page's own setView/fitBounds calls
  // (deep-link centering, the post-fetch fitBounds) set programmaticMove
  // first specifically so they don't trigger this button; only a drag the
  // visitor performs themselves should.
  const box = await page.locator("#map-container").boundingBox();
  if (!box) throw new Error("#map-container has no bounding box");
  const cx = box.x + box.width / 2;
  const cy = box.y + box.height / 2;
  await page.mouse.move(cx, cy);
  await page.mouse.down();
  await page.mouse.move(cx + 120, cy + 80, { steps: 10 });
  await page.mouse.up();

  await expect(btn).toBeVisible({ timeout: 15_000 });

  await btn.click();

  // Clicking drops the radius filter: the button hides again, the town
  // field (which mirrored the deep-linked label) clears, and the deep-link
  // params are stripped from the URL so a reload reflects the map view
  // instead of restarting the original radius search.
  await expect(btn).toBeHidden();
  await expect(page.locator("#sf-town")).toHaveValue("");
  const url = new URL(page.url());
  for (const p of ["lat", "lng", "radius", "label"]) {
    expect(url.searchParams.has(p)).toBe(false);
  }
});
