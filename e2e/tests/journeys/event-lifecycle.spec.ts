import { test, expect } from "../../helpers/fixtures";
import { Page } from "@playwright/test";
import { fullSeed, SeedResult, getTokenFromCookie } from "../../helpers/seed";
import { AUTH_FILE } from "../../helpers/auth";
import { goToAllView, loadAllRows } from "../../helpers/nav";
import {
  randomFutureDate,
  titleWithDate,
  isoDate,
  hhmm,
  EVENT_DATE_MIN_DAYS,
  EVENT_DATE_MAX_DAYS,
} from "../../fixtures/data";

const API_BASE = process.env.API_URL ?? "http://localhost:8000";

let seed: SeedResult;

async function authedGet(page: Page, token: string, path: string) {
  return page.request.fetch(`${API_BASE}${path}`, {
    headers: { Authorization: `Bearer ${token}` },
  });
}

// The admin create form redirects to /admin/events/{id}/edit on success
// (adminEventCreateHandler's default intent) — pull the new id from there
// rather than looking events up by title.
function idFromEditURL(url: string): number {
  const m = url.match(/\/admin\/events\/(\d+)\/edit/);
  if (!m) throw new Error(`not an event edit URL: ${url}`);
  return parseInt(m[1], 10);
}

function inTable(page: Page, title: string) {
  return page.locator(".event-tile, tr.event-row").filter({ hasText: title });
}

test.describe("Admin: event lifecycle", () => {
  test.beforeAll(async ({ browser }) => {
    const context = await browser.newContext({ storageState: AUTH_FILE });
    const setupPage = await context.newPage();
    seed = await fullSeed(setupPage);
    await context.close();
  });

  test("create as draft, edit, publish, merge, and cancel", async ({
    page,
  }) => {
    const token = await getTokenFromCookie(page);
    const eventDate = randomFutureDate(EVENT_DATE_MIN_DAYS, EVENT_DATE_MAX_DAYS);
    const titleA = titleWithDate("E2E Lifecycle Bal", eventDate);

    // -- A: create as a draft, using only strict event fields (title, date,
    //    time — no org, no location, no timetable). Unchecking "Published"
    //    must actually keep it unpublished (#1273: the checkbox used to have
    //    no effect on create). --
    await page.goto("/admin/events/new");
    await expect(page.locator("#evt-form")).toBeVisible();
    await page.fill('input[name="title"]', titleA);
    await page.fill("#date", isoDate(eventDate));
    await page.fill('input[name="start_time"]', hhmm(20, 0));
    await page.fill('input[name="end_time"]', hhmm(22, 0));
    await page.locator('input[name="is_published"]').uncheck();
    await page.locator("#save-btn").click();
    await page.waitForURL(/\/admin\/events\/\d+\/edit/);
    const idA = idFromEditURL(page.url());

    // A draft must not be visible anywhere public: not via a single-event
    // fetch (the same is_published gate event.html/ics-export/syndication
    // all share, #1272), and not on the public index...
    const draftResp = await page.request.fetch(`${API_BASE}/api/v1/events/${idA}`);
    expect(draftResp.status()).toBe(404);
    await page.goto("/");
    await goToAllView(page);
    await loadAllRows(page);
    await expect(inTable(page, titleA)).toHaveCount(0);
    // ...only reachable through the admin "unpublished" filter.
    await page.goto("/admin/events?unpublished=1&include_past=1");
    await expect(page.locator(`tr[data-evt-id="${idA}"]`)).toBeVisible();

    // -- Edit A: the form must still carry the values just entered, then
    //    publish it. --
    await page.goto(`/admin/events/${idA}/edit`);
    // #1409: external syndication is untested and off by default
    // (enable_syndication unset in web.yaml) — the section must not render.
    await expect(page.locator("#sec-syndication")).toHaveCount(0);
    await expect(page.locator('input[name="title"]')).toHaveValue(titleA);
    await expect(page.locator('input[name="start_time"]')).toHaveValue(
      hhmm(20, 0)
    );
    await page.locator('input[name="is_published"]').check();
    await page.locator("#save-btn").click();
    // Regex, not a glob: the URL may carry a query string after save (#1830).
    await page.waitForURL(new RegExp(`/admin/events/${idA}/edit(\\?.*)?$`));

    // Now published: visible both via a bare fetch and on the public index.
    await expect
      .poll(
        async () =>
          (await page.request.fetch(`${API_BASE}/api/v1/events/${idA}`)).status(),
        { message: "event should become publicly visible after publishing" }
      )
      .toBe(200);
    // Checked on the event's own page, by id. The index lists only the
    // soonest ~100 events, so a fresh test event may not be on it (#1807).
    await page.goto(`/events/${idA}`);
    await expect(page.locator("h1")).toContainText(titleA);

    // -- B: a second event at the same date/hour as A, deliberately with no
    //    org and no location — a plausible accidental duplicate an admin
    //    would want to merge by hand, but not one dansal's own dedup tiers
    //    would ever catch automatically (tier 3 needs a shared location_id
    //    > 0; tier 4 needs *both* sides at location_id = 0 — A has a
    //    location_id of its own here, so it can never match B via either
    //    tier, whatever the titles are). --
    const titleB = titleWithDate("E2E Lifecycle Bal Dup", eventDate);
    await page.goto("/admin/events/new");
    await page.fill('input[name="title"]', titleB);
    await page.fill("#date", isoDate(eventDate));
    await page.fill('input[name="start_time"]', hhmm(20, 0));
    await page.fill('input[name="end_time"]', hhmm(22, 0));
    await page.locator("#save-btn").click();
    await page.waitForURL(/\/admin\/events\/\d+\/edit/);
    const idB = idFromEditURL(page.url());

    // -- Both visible on /admin/events, then merged via the multi-select
    //    tool. A is published by now and B defaults to published too (its
    //    form was never touched), so the earlier "unpublished" filter no
    //    longer applies — narrow by date instead, since both share one.
    const eventDateISO = isoDate(eventDate);
    await page.goto(
      `/admin/events?date_from=${eventDateISO}&date_to=${eventDateISO}`
    );
    await expect(page.locator(`tr[data-evt-id="${idA}"]`)).toBeVisible();
    await expect(page.locator(`tr[data-evt-id="${idB}"]`)).toBeVisible();

    // The .event-cb checkboxes are hidden on mobile (shown only in touch
    // multi-select mode), so set them via JS and dispatch change — same
    // pattern locations.spec.ts uses for its own merge tool, and it still
    // runs the page's updateCount() that enables the merge button.
    for (const id of [idA, idB]) {
      await page
        .locator(`tr[data-evt-id="${id}"] .event-cb`)
        .evaluate((el) => {
          (el as HTMLInputElement).checked = true;
          el.dispatchEvent(new Event("change", { bubbles: true }));
        });
    }
    // On mobile the bulk-actions bar (including .btn-merge) lives in a
    // drawer that's CSS-hidden until body.actions-open — which the page
    // only ever sets from a real long-press gesture on a row
    // (enterMultiSelect(), wired to touchstart+setTimeout). Reproducing an
    // actual long-press is unnecessary to test the merge tool itself: apply
    // the same end state directly, same spirit as the .event-cb checkboxes
    // above.
    await page.evaluate(() => {
      document.body.classList.add("ms-active", "actions-open");
      const btn = document.getElementById("mt-actions-btn");
      if (btn) (btn as HTMLButtonElement).hidden = false;
    });
    const mergeBtn = page.locator(".btn-merge");
    await expect(mergeBtn).toBeEnabled();
    page.once("dialog", (d) => d.accept());
    await mergeBtn.click();
    // Poll the state the merge should reach, instead of a fixed wait (#1830).
    const statuses = async () =>
      [
        (await authedGet(page, token, `/api/v1/events/${idA}`)).status(),
        (await authedGet(page, token, `/api/v1/events/${idB}`)).status(),
      ].sort();
    await expect
      .poll(statuses, {
        message: "merge must leave exactly one of A/B alive (200) and drop the other (410: tombstoned, #1455)",
      })
      .toEqual([200, 410]);
    const respA = await authedGet(page, token, `/api/v1/events/${idA}`);
    const survivorId = respA.status() === 200 ? idA : idB;

    // -- Cancel the survivor from the events list; the public event page
    //    must then render the cancelled state. --
    await page.goto(
      `/admin/events?date_from=${eventDateISO}&date_to=${eventDateISO}`
    );
    // #2138: the row's 🚫 button submits a form outside the bulk form (a
    // nested <form> is dropped by the parser) — reached via form="".
    const cancelBtn = page.locator(
      `tr[data-evt-id="${survivorId}"] button[form="row-cancel-${survivorId}"]`
    );
    page.once("dialog", (d) => d.accept());
    await cancelBtn.click();
    await expect
      .poll(async () => (await (await authedGet(page, token, `/api/v1/events/${survivorId}`)).json()).is_cancelled, {
        message: "cancel must set is_cancelled on the survivor",
      })
      .toBe(true);

    await page.goto(`/events/${survivorId}`);
    await expect(page.locator(".badge.cancelled")).toBeVisible();
    const finalResp = await authedGet(page, token, `/api/v1/events/${survivorId}`);
    const finalJson = await finalResp.json();
    expect(finalJson.is_cancelled).toBe(true);
  });
});
