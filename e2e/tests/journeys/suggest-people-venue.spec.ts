import { test, expect } from "../../helpers/fixtures";
import type { Browser, Page } from "@playwright/test";
import { randomFutureDate, isoDate, EVENT_DATE_MIN_DAYS, EVENT_DATE_MAX_DAYS } from "../../fixtures/data";
import { wizGo, wizNext } from "../../helpers/nav";

// Suggest wizard as an anonymous visitor (nothing is submitted, so no review
// queue clutter):
//  - #1418 ⓘ help buttons toggle their inline text
//  - #1412 comma-separated musician list → status chips; a typo opens the
//    "did you mean" dialog
//  - #1414 venue picker: a known venue becomes a chip; "venue not listed"
//    opens the new-venue block, warns about an address-like name and blocks
//    "next" until name + town are set
// Known musicians/venues are taken from what the target already has (the
// web layer caches those lists, so freshly API-seeded rows could be
// invisible for up to the cache TTL).

const API_BASE = process.env.API_URL ?? "http://localhost:8000";

async function anonPage(browser: Browser): Promise<Page> {
  const ctx = await browser.newContext({
    storageState: { cookies: [], origins: [] },
    userAgent: `Mozilla/5.0 (E2E suggest-people-venue test ${Date.now()})`,
  });
  return ctx.newPage();
}

// typo swaps two inner letters, e.g. "Accordéon" → "Accrodéon".
// #1987: a single-letter substitution is one edit, which personSimilarity
// accepts for any name of 5+ characters. A swap of two letters counts as two
// edits and only matched when the first suitable name on the target happened
// to be 12+ characters long.
function typo(name: string): string {
  const mid = Math.floor(name.length / 2);
  for (let d = 0; d < name.length; d++) {
    for (const i of [mid + d, mid - d]) {
      if (i < 1 || i >= name.length || !/[a-z]/i.test(name[i])) continue;
      const repl = name[i].toLowerCase() === "x" ? "q" : "x";
      return name.slice(0, i) + repl + name.slice(i + 1);
    }
  }
  return name;
}

// knownMusician picks a musician name of 8+ characters the target already has
// and waits until the web layer reports it "known" (skips the test if none).
async function knownMusician(page: Page): Promise<string> {
  const musicians = await (await page.request.get(`${API_BASE}/api/v1/musicians?limit=200`)).json();
  const known = (Array.isArray(musicians) ? musicians : [])
    .map((m: any) => m.bandname as string)
    .find((n: string) => n && n.length >= 8 && !/[,;]/.test(n) && /[a-z]/i.test(n.slice(1)));
  test.skip(!known, "target has no musician name of 8+ characters (with a letter to mistype) to match against");

  // #1753: the API list is fresh, but the web's musician lookup is cached for
  // 30 s (musiciansTTL). A musician seeded just before this test is "new" to
  // the web until that cache refreshes. Wait for the web to report it known,
  // so the chip checks below test the form, not the cache age.
  await expect
    .poll(
      async () => {
        const r = await page.request.get(`/search/people?kind=musician&name=${encodeURIComponent(known!)}`);
        const body = await r.json();
        return body?.[0]?.status ?? "";
      },
      { timeout: 45_000, intervals: [2_000] }
    )
    .toBe("known");

  return known!;
}

test("help buttons and the musician list with status chips", async ({ browser }) => {
  const page = await anonPage(browser);
  const known = await knownMusician(page);

  await page.goto("/events/suggest");

  // #1418: the ⓘ next to "Musicians" opens its help text.
  const help = page.locator("#sg-help-musicians");
  await expect(help).toBeHidden();
  await page.locator('[aria-controls="sg-help-musicians"]').click();
  await expect(help).toBeVisible();

  // #1412: known (lower-cased → stored spelling) + new.
  const fresh = `E2E New Band ${Date.now()}`;
  const input = page.locator("#sg-musicians");
  await input.fill(`${known!.toLowerCase()}, ${fresh}`);
  // #1757: the lookup fires on blur. Wait for its response so a slow server
  // shows as a slow response, not as a chip that never gets its class.
  const lookup = page.waitForResponse(
    (r) => r.request().method() === "GET" && new URL(r.url()).pathname === "/search/people",
    { timeout: 30_000 }
  );
  await input.press("Tab");
  // On a timeout, say what the input held when the blur should have fired the
  // lookup, not just "waiting for response" (#1830).
  const status = await lookup.then(
    (r) => r.status(),
    async (err) => {
      throw new Error(
        `no /search/people response within 30 s of blur; input was ${JSON.stringify(await input.inputValue())}: ${err.message}`
      );
    }
  );
  expect(status, "/search/people response").toBe(200);
  const chips = page.locator("#sg-musician-chips .musician-chip");
  await expect(chips).toHaveCount(2);
  await expect(chips.nth(0)).toHaveClass(/is-known/);
  await expect(chips.nth(1)).toHaveClass(/is-new/);
  await expect(input).toHaveValue(`${known}, ${fresh}`);

  // A typo opens the dialog; picking the candidate makes it known.
  await input.fill(typo(known!));
  await input.press("Tab");
  const dlg = page.locator("#sg-people-dialog");
  await expect(dlg).toBeVisible();
  // The musician candidate (an instructor one would carry a ".people-kind"
  // label and move the name to the other field).
  await dlg.locator("label:not(:has(.people-kind))", { hasText: known! }).first().locator("input").check();
  await page.locator("#sg-people-dialog-ok").click();
  await expect(dlg).toBeHidden();
  await expect(input).toHaveValue(known!);
  await expect(page.locator("#sg-musician-chips .musician-chip").first()).toHaveClass(/is-known/);
});

// #2176: the name check fires on blur. Switching to the "time" step at once
// hid step 1 before the answer came; the "did you mean" dialog then opened
// inside the hidden step, invisible, and left the whole page inert.
test("similar-name dialog after switching straight to the time step", async ({ browser }) => {
  const page = await anonPage(browser);
  const known = await knownMusician(page);
  await page.goto("/events/suggest");

  await page.fill("#wiz-title", `E2E people dialog ${Date.now()}`);
  await page.locator("#sg-musicians").fill(typo(known));
  const lookup = page.waitForResponse(
    (r) => r.request().method() === "GET" && new URL(r.url()).pathname === "/search/people",
    { timeout: 30_000 }
  );
  await wizGo(page, 2);
  await lookup;
  await expect(page.locator('.wiz-step[data-step="2"]')).toBeVisible();

  const dlg = page.locator("#sg-people-dialog");
  await expect(dlg).toBeVisible();
  const box = await dlg.boundingBox();
  expect(box && box.width > 0 && box.height > 0, "dialog has a size").toBeTruthy();
  // Keep the name as typed (the preselected option) and close the dialog.
  await page.locator("#sg-people-dialog-ok").click();
  await expect(dlg).toBeHidden();

  // The page is usable again: no modal left open, and the step tabs and
  // fields take input (an open modal makes them inert, so these would time out).
  expect(await page.evaluate(() => document.querySelector("dialog:modal") === null), "no modal open").toBe(true);
  await wizGo(page, 1);
  const title = page.locator("#wiz-title");
  await title.fill("E2E people dialog edited");
  await expect(title).toHaveValue("E2E people dialog edited");
});

test("venue picker: known venue chip, new-venue block with address warning", async ({ browser }) => {
  const page = await anonPage(browser);
  await page.goto("/events/suggest");

  // Step 1 → 3 (title + a future date are needed to move on).
  await page.fill("#wiz-title", `E2E venue picker ${Date.now()}`);
  await wizNext(page);
  const d = isoDate(randomFutureDate(EVENT_DATE_MIN_DAYS, EVENT_DATE_MAX_DAYS));
  await page.evaluate((iso) => (window as any).sgDateApply(iso, iso), d);
  await wizNext(page);
  await expect(page.locator('.wiz-step[data-step="3"]')).toBeVisible();

  const hits = await (await page.request.get(`/search/locations?q=Testville`)).json();
  if (Array.isArray(hits) && hits.length > 0) {
    await page.fill("#nominatim-q", "Testville");
    await page.locator("#nominatim-btn").click();
    const first = page.locator("#sg-venue-known li").first();
    await expect(first).toBeVisible();
    await first.click();
    await expect(page.locator("#sg-venue-chip")).toBeVisible();
    await expect(page.locator("#sg-venue-new")).toBeHidden();
    await expect(page.locator("#sg-location")).toHaveValue(hits[0].name);
    await page.locator("#sg-venue-change").click();
  }

  // Venue not listed → separate new-venue block.
  await page.locator("#sg-venue-new-btn").click();
  await expect(page.locator("#sg-venue-new")).toBeVisible();
  const name = page.locator("#sg-location");
  await name.fill("76227 Karlsruhe-Durlach, Pfinztalstraße 9");
  await expect(page.locator("#sg-venue-name-note")).toBeVisible();

  // Name + town are required for a new venue. Navigation is not gated any
  // more (#1666): Next moves on, and the send button is what waits for the
  // required steps. The venue error text is only set by the send-time check
  // (sgVenueValid), which a disabled send button never reaches. So the
  // check here is: the send button is disabled, and the error is not shown.
  await wizNext(page);
  await expect(page.locator('.wiz-step[data-step="4"]')).toBeVisible();
  await expect(page.locator('#wiz-form button[type="submit"]')).toBeDisabled();
  await wizGo(page, 3);
  await expect(page.locator('.wiz-step[data-step="3"]')).toBeVisible();
  await expect(page.locator("#sg-venue-new")).toBeVisible();
  await expect(page.locator("#sg-venue-err")).toBeHidden();

  await name.fill("Karlsburg Durlach");
  await expect(page.locator("#sg-venue-name-note")).toBeHidden();
  await page.fill("#sg-town", "Karlsruhe");
  await wizNext(page);
  await expect(page.locator('.wiz-step[data-step="4"]')).toBeVisible();
});
