/**
 * Suggest-an-event wizard — full lifecycle (closes #1257).
 *
 * Covers four scenarios end-to-end:
 *   A  Unauthenticated visitor submits a suggestion via the 6-step wizard.
 *      The event must NOT appear publicly before an admin publishes it.
 *   B  Admin finds the suggestion in the "not verified" filter, publishes it,
 *      and the event becomes publicly visible.
 *   C  Suggester uses the manage-link (from the confirmation email) to update
 *      the event description before it is published.  The update is applied
 *      directly (no pending-edit queue needed while still unpublished).
 *   D  After publish, the suggester submits a change via the manage-link,
 *      touching both a "safe" field (description, applied immediately —
 *      patchSuggestManageEvent treats a plain-text edit from the event's
 *      own suggester as low-risk) and a "pending-review" field
 *      (contact_email, deferred to pending_edit_json) in one submit, so
 *      both halves of that split get exercised; the contact email only
 *      updates once an admin approves the pending edit.
 *
 * The test skips automatically when suggest is not configured on the running
 * instance (GET /events/suggest → 404).  A one-time dev setup is required:
 *
 *   config.yaml:   smtp.sendmail: /abs/path/to/e2e/bin/fake-sendmail
 *                  smtp.from:     noreply@example.com
 *   web.yaml:      smtp_sendmail: /abs/path/to/e2e/bin/fake-sendmail
 *
 * The fake-sendmail script writes raw emails to $DANSAL_MAIL_FILE
 * (default /tmp/dansal-e2e-mail.mbox) so waitForManageToken() can extract
 * the token without a real MTA.
 */
import { test, expect } from "@playwright/test";
import { clearMailbox, waitForManageToken } from "../../helpers/mailbox";
import { skipWithoutMailbox } from "../../helpers/mailguard";
import { getTokenFromCookie } from "../../helpers/seed";
import { wizGo, wizNext } from "../../helpers/nav";

const WEB_BASE = process.env.BASE_URL ?? "http://localhost:8080";
const API_BASE = process.env.API_URL ?? "http://localhost:8000";

/** A unique event title for this run so concurrent runs don't clash. */
function uniqueTitle(): string {
  return `E2E Suggest ${Date.now()}`;
}

/** ISO date string 30 days from now (no time component). */
function futureDateStr(): string {
  const d = new Date();
  d.setDate(d.getDate() + 30);
  return d.toISOString().slice(0, 10);
}

/**
 * Fill and submit the six-step wizard on whatever page it is currently
 * showing.
 *
 * Split out of submitSuggestWizard so the "suggest another event" scenario
 * (#1468) can reuse it after clicking the done page's button — that lands on
 * the wizard via ?next=1 instead of a fresh goto, and the tab-local
 * sessionStorage prefill is exactly what that scenario is asserting.
 *
 * The custom date-picker widget is bypassed via page.evaluate() — we set the
 * hidden sg-date-from / sg-date-to inputs directly.  The form's onsubmit
 * handler then reads these to compose the final start_time / end_time values.
 *
 * The email field on step 6 is only rendered when HintSMTP is true (i.e.
 * when smtp_sendmail or smtp_host is configured in web.yaml), so `email` is
 * only required in that configuration — which is exactly when we need it to
 * receive the manage-link.
 */
async function submitWizardOnCurrentPage(
  page: import("@playwright/test").Page,
  title: string,
  email: string,
  dateStr: string
): Promise<void> {
  // Step 1: fill title
  await page.fill("#wiz-title", title);

  // Set date hidden inputs (bypasses the calendar popup widget)
  await page.evaluate((d) => {
    (document.getElementById("sg-date-from") as HTMLInputElement).value = d;
    (document.getElementById("sg-date-to") as HTMLInputElement).value = d;
  }, dateStr);

  // Advance 1 → 2 → 3. Only step 1 has a Next-click guard (title must be
  // non-empty); later steps advance freely.
  for (let i = 0; i < 2; i++) {
    await wizNext(page);
  }

  // Step 3: the send button stays disabled until a venue is chosen (sgVenueReady,
  // #1666). Use a new venue unless the page already has one (?next=1 prefill).
  const venueReady = await page.evaluate(
    () => !!(window as any).sgVenueReady?.()
  );
  if (!venueReady) {
    await page.locator("#sg-venue-new-btn").click();
    await page.locator("#sg-location").fill(`E2E venue ${Date.now()}`);
    await page.locator("#sg-town").fill("Karlsruhe");
  }

  // Advance 3 → 4 → 5 → 6.
  for (let i = 0; i < 3; i++) {
    await wizNext(page);
  }

  // Step 6: fill email (required when HintSMTP is true). On the ?next=1 page
  // it is already prefilled from sessionStorage — refilling is a no-op.
  const emailInput = page.locator('input[name="email"]');
  if (await emailInput.isVisible()) {
    await emailInput.fill(email);
  }

  // /events/suggest/submit runs through the shared guardFormSubmit prologue
  // (formguard.go), whose consumeFormToken enforces a 1s *minimum* age on
  // the page's _form_token — an anti-bot check a real visitor clears
  // naturally while filling six steps, but this wizard has no per-step
  // network round trip to slow Playwright down, so the whole goto→submit
  // flow can complete in well under a second and get rejected as "too
  // fast" ("Submission failed. Please try again."). Same class of gotcha
  // as board.spec.ts's #1260 form-token wait.
  await page.waitForTimeout(1100);
  // Submit (the form's onsubmit listener reads sg-date-from / sg-start-time
  // and writes the combined ISO datetime into sg-start / name="start_time").
  // On success the handler 303s to /events/suggest/done; on any rejection
  // (rate limit, throttle, pending lock, bad token) suggestError re-renders
  // the wizard in place with a .form-error alert and the URL stays on
  // /events/suggest/submit — so wait for either outcome instead of blocking
  // for the full test timeout on a navigation that will never happen.
  await page.locator('.wiz-step[data-step="6"] button[type="submit"]').click();
  try {
    await page.waitForURL(/\/events\/suggest\/done/, { timeout: 15000 });
  } catch {
    const err = page.locator(".form-error").first();
    if (await err.count()) {
      const text = (await err.innerText()).trim();
      // The API's per-IP suggest limit (server.suggest_rate_limit, 3 per 10
      // min by default). Name it, so a run that hits it is not read as a
      // form bug (#1804). The fix is the limit on the e2e instance.
      if (/too many requests|zu viele anfragen/i.test(text)) {
        throw new Error(
          `suggest submit rate-limited (server.suggest_rate_limit reached for this IP): ${text}`
        );
      }
      throw new Error(`suggest submit was rejected: ${text}`);
    }
    throw new Error("suggest submit did not reach the done page");
  }
}

async function submitSuggestWizard(
  page: import("@playwright/test").Page,
  title: string,
  email: string
): Promise<string> {
  await page.goto(`${WEB_BASE}/events/suggest`);
  // Return the date we set so the manage-link steps can assert the prefill
  // actually displayed it (#1389).
  const dateStr = futureDateStr();
  await submitWizardOnCurrentPage(page, title, email, dateStr);
  return dateStr;
}

/**
 * Submit the manage form (pre- or post-publish) to update the description
 * and, optionally, the contact email (same step 4 as description).
 *
 * On the manage page the form is pre-filled via applyWizardData() (an IIFE
 * at page load), so title, date, and time are already set.  We only need to
 * navigate to step 4, change the description (and contact email, if given),
 * then continue to the submit button on step 6.  The email field on step 6
 * is NOT rendered on manage pages ({{if not .ManageToken}}) so no email
 * input is needed here — that's a different field from step 4's
 * contact_email (the event's own public contact address).
 *
 * description and contact_email sit on opposite sides of
 * patchSuggestManageEvent's safe/pending-review split (suggest_manage.go):
 * description auto-applies immediately (unless it contains a link) since a
 * plain-text edit from the event's own suggester is low-risk, while
 * contact_email always goes through pending_edit_json review once the event
 * is published. Passing contactEmail is how callers opt into exercising the
 * review path instead of (or alongside) the always-safe description edit.
 */
async function submitManageUpdate(
  page: import("@playwright/test").Page,
  manageToken: string,
  description: string,
  expectedDate: string,
  contactEmail?: string
): Promise<void> {
  await page.goto(`${WEB_BASE}/events/suggest/manage/${manageToken}`);
  // Wait for the prefill script to have populated wiz-title
  await page.waitForFunction(
    () => (document.getElementById("wiz-title") as HTMLInputElement | null)?.value !== ""
  );

  // #1389: the manage-link prefill shares the import prefill's ordering bug.
  // The submitted date is stored in the hidden input either way, so assert on
  // the button and the new visible field — both used to keep showing 📅.
  await expect(
    page.locator("#sg-date-btn"),
    "manage-link prefill must display the submitted date (#1389)"
  ).toContainText(expectedDate);
  await expect(page.locator("#sg-date-text")).toHaveValue(expectedDate);

  // Navigate to step 4 (description) — 3 Next clicks from step 1
  for (let i = 0; i < 3; i++) {
    await wizNext(page);
  }
  await page.fill('textarea[name="description"]', description);
  if (contactEmail !== undefined) {
    await page.fill('input[name="contact_email"]', contactEmail);
  }

  // Navigate to step 6 — 2 more Next clicks
  for (let i = 0; i < 2; i++) {
    await wizNext(page);
  }

  // Submit
  await page.locator('.wiz-step[data-step="6"] button[type="submit"]').click();
  await page.waitForURL(/\/events\/suggest\/done/);
}

/**
 * Delete every event (published or not) carrying `title` — the suggestion this
 * run created. The shared dev instance keeps whatever a run leaves behind, and
 * an interrupted/failed run (before the publish step, or after it) otherwise
 * piles up "E2E Suggest …" rows in the admin's pending-suggestions list and
 * on the dashboard's hint. Best-effort: cleanup must never mask the test's
 * own failure, so errors are swallowed.
 */
async function deleteSuggestionsByTitle(
  page: import("@playwright/test").Page,
  token: string,
  title: string
): Promise<void> {
  try {
    for (const filter of ["is_published=false", "is_published=true"]) {
      const resp = await page.request.fetch(
        `${API_BASE}/api/v1/events?${filter}&include_past=true&limit=1000`,
        { headers: { Authorization: `Bearer ${token}` } }
      );
      const events = await resp.json();
      for (const e of Array.isArray(events) ? events : []) {
        if (e.title !== title) continue;
        await page.request.fetch(`${API_BASE}/api/v1/events/${e.id}`, {
          method: "DELETE",
          headers: { Authorization: `Bearer ${token}` },
        });
      }
    }
  } catch {
    // best-effort
  }
}

/**
 * #1386 — `input[type=url]` was missing from the `.form-row` width rule in
 * events_suggest.html, so both URL fields fell through to the UA default
 * (~200px) while every sibling in the same container was full-width. The
 * import field additionally had no <label> and was introduced by a centred
 * muted divider, which read as an afterthought next to the drop zone.
 *
 * Pure layout: no form submit, so it costs nothing from the
 * suggest-preview rate-limit budget (5 per 10 min per IP — see
 * suggest-import-preview.spec.ts).
 */
test("suggest-wizard: URL fields are full-width and the import URL has a label", async ({
  page,
}) => {
  const checkResp = await fetch(`${WEB_BASE}/events/suggest`);
  if (checkResp.status === 404) {
    test.skip(true, "suggest not configured (set smtp_sendmail in web.yaml)");
    return;
  }

  await page.goto(`${WEB_BASE}/events/suggest`);

  // Import tab: #import-url must match a sibling text input in the form.
  await page.click('.tab-btn[data-args=\'["@this","import"]\']');
  const importURL = page.locator("#import-url");
  await expect(importURL).toBeVisible();

  // The label is a real associated <label>, not a bare divider div.
  // Count first so a regression fails fast and legibly instead of timing
  // out on a locator that will never resolve.
  const importLabel = page.locator('label[for="import-url"]');
  await expect(importLabel).toHaveCount(1);
  expect((await importLabel.innerText()).trim().length).toBeGreaterThan(0);
  await expect(page.locator(".import-url-divider")).toHaveCount(0);

  const importWidth = (await importURL.boundingBox())!.width;
  const dropZoneWidth = (await page.locator("#drop-zone").boundingBox())!.width;
  // Both fill the same .form-row container, so they should agree.
  expect(Math.abs(importWidth - dropZoneWidth)).toBeLessThanOrEqual(2);

  // Manual tab: the website field is also a URL input and was also unstyled.
  // It lives in wizard step 4 (Details), so walk the wizard there first — a
  // hidden step has no layout, so boundingBox() would be null. Step 1 refuses
  // to advance without a title, and the progress arrows only jump to
  // already-visited steps, so fill the title and click Next three times.
  await page.click('.tab-btn[data-args=\'["@this","manual"]\']');
  await page.fill("#wiz-title", "E2E URL width probe");
  for (let i = 0; i < 3; i++) {
    await wizNext(page);
  }
  const website = page.locator('.wiz-step[data-step="4"] input[name="url"][type="url"]');
  await expect(website).toBeVisible();
  const websiteRow = (await website.boundingBox())!.width;
  const rowWidth = (await website.evaluate(
    (el) => el.parentElement!.getBoundingClientRect().width,
  ))!;
  expect(Math.abs(websiteRow - rowWidth)).toBeLessThanOrEqual(2);
});

test("suggest-wizard: full lifecycle (A→C→B→D→approve)", async ({
  page,
  browser,
}) => {
  skipWithoutMailbox(); // #1423
  // Four scenarios (A, C, B, D) with email round trips; longer than the 90 s default.
  test.setTimeout(180_000);
  // ── Skip guard ──────────────────────────────────────────────────────────
  // The suggest page returns 404 when SMTP / sendmail / Telegram is not
  // configured in web.yaml — skip gracefully in that case.
  const checkResp = await page.request.fetch(`${WEB_BASE}/events/suggest`);
  if (checkResp.status() === 404) {
    test.skip(
      true,
      "suggest not configured (set smtp_sendmail in web.yaml to run this test)"
    );
    return;
  }

  const title = uniqueTitle();
  const SUBMITTER_EMAIL = "e2e-suggest@example.com";
  const adminToken = await getTokenFromCookie(page);

  clearMailbox();

  // ── Scenario A: unauthenticated submission ─────────────────────────────
  // playwright.config.ts's use.storageState (AUTH_FILE, the admin's saved
  // session) is a per-project default that browser.newContext() silently
  // inherits unless explicitly overridden — an unqualified newContext()
  // here still carries the admin's session, not the anonymous visitor this
  // scenario is meant to be (see helpers/seed.ts's loginViaApi doc comment
  // for the full story; caught while building board.spec.ts's #1260 work).
  // suggestSubmitHandler also shares publicThrottle (ip+user-agent,
  // 10 requests / 10 min by default) with every other public form handler
  // (booking, board) — a per-run UA sidesteps repeated-local-run collisions
  // the same way board.spec.ts's own UA fix does for its own throttle.
  const anonCtx = await browser.newContext({
    storageState: { cookies: [], origins: [] },
    userAgent: `Mozilla/5.0 (E2E suggest-wizard test ${Date.now()})`,
  });
  const anonPage = await anonCtx.newPage();
  try {
    const submittedDate = await submitSuggestWizard(
      anonPage,
      title,
      SUBMITTER_EMAIL
    );

    // ── Pre-publish visibility assertion ────────────────────────────────
    // The public events API only returns is_published = 1 rows.
    // The suggestion is inserted with is_published = 0, so it must not appear.
    const publicEventsResp = await page.request.fetch(
      `${API_BASE}/api/v1/events?limit=1000`
    );
    const publicEvents = await publicEventsResp.json();
    expect(
      Array.isArray(publicEvents) &&
        publicEvents.find((e: any) => e.title === title),
      "event must NOT be publicly visible before admin publishes it"
    ).toBeFalsy();

    // ── Get manage token from fake-sendmail mbox ─────────────────────────
    // The API sends the email in a goroutine; waitForManageToken polls with a
    // 15 s timeout.
    const manageToken = await waitForManageToken();

    // ── Scenario C: pre-publish manage update ───────────────────────────
    // The suggestion is still unpublished → update is applied directly.
    const prePublishDesc = `Pre-publish description ${Date.now()}`;
    await submitManageUpdate(
      anonPage,
      manageToken,
      prePublishDesc,
      submittedDate
    );

    // ── Admin finds the suggestion in the "not verified" filter ─────────
    // filterNotVerified keeps events where !is_published || pending_edit_json.
    await page.goto(`${WEB_BASE}/admin/events?not_verified=1`);
    const eventRow = page
      .locator("tr[data-evt-row]")
      .filter({ hasText: title });
    await expect(eventRow).toBeVisible({
      message: "suggestion must appear in admin not_verified filter",
    });

    const eventId = await eventRow.getAttribute("data-evt-id");
    expect(eventId, "event row must have a data-evt-id attribute").toBeTruthy();

    // Verify the pre-publish description was applied (admin can read
    // unpublished events from the API with a bearer token).
    const descResp = await page.request.fetch(
      `${API_BASE}/api/v1/events/${eventId}`,
      { headers: { Authorization: `Bearer ${adminToken}` } }
    );
    expect(descResp.status()).toBe(200);
    const descData = await descResp.json();
    expect(descData.description).toBe(prePublishDesc);

    // ── Scenario B: admin publishes ────────────────────────────────────
    // POST /admin/events/{id}/publish uses the session cookie (not bearer token).
    // page.request uses the admin browser context and therefore sends cookies.
    // #2366: the wizard created a new venue, so publishing is refused until
    // the venue check is done; the redirect target shows why, with the link.
    const refused = await page.request.fetch(`${WEB_BASE}/admin/events/${eventId}/publish`, { method: "POST" });
    const refusedHTML = await refused.text();
    expect(refusedHTML, "publish refused while the venue check is open").toContain("publish-blocked-flash");
    expect(refusedHTML).toContain(`/admin/events/${eventId}/edit#venue-check`);
    const keep = await page.request.fetch(`${API_BASE}/api/v1/events/${eventId}/venue-check`, {
      method: "POST",
      headers: { Authorization: `Bearer ${adminToken}`, "Content-Type": "application/json" },
      data: { keep: true },
    });
    expect(keep.ok(), `keep the new venue: ${keep.status()}`).toBe(true);
    const publishResp = await page.request.fetch(
      `${WEB_BASE}/admin/events/${eventId}/publish`,
      { method: "POST" }
    );
    expect(
      [200, 302, 303].includes(publishResp.status()),
      `publish should succeed (got ${publishResp.status()})`
    ).toBe(true);

    // Verify the event is now publicly visible.
    const publicAfterResp = await page.request.fetch(
      `${API_BASE}/api/v1/events?limit=1000`
    );
    const publicAfterEvents = await publicAfterResp.json();
    const publishedEvent = Array.isArray(publicAfterEvents)
      ? publicAfterEvents.find((e: any) => e.title === title)
      : undefined;
    expect(publishedEvent, "event must be publicly visible after publish").toBeDefined();

    // ── Scenario D: post-publish pending edit ──────────────────────────
    // Same manage token, same page — but now the event is published.
    // patchSuggestManageEvent (suggest_manage.go) splits the submitted
    // fields: description is a "safe" field (a plain-text edit from the
    // event's own suggester) and applies immediately regardless of
    // publish state, while contact_email is always deferred to
    // pending_edit_json once published, since it's a higher-risk field an
    // admin should see before it goes live. Changing both in one submit
    // exercises both halves of that split in a single flow.
    const pendingDesc = `Post-publish pending description ${Date.now()}`;
    const pendingContactEmail = `e2e-suggest-pending-${Date.now()}@example.com`;
    await submitManageUpdate(
      anonPage,
      manageToken,
      pendingDesc,
      submittedDate,
      pendingContactEmail
    );
    // The manage-submit handler redirects to /events/suggest/done?review=1
    // when a pending edit was created.  waitForURL already matched the done
    // page; verify the ?review=1 query param was set.
    expect(anonPage.url()).toContain("review=1");

    // The description (a safe field) is already live on the public event —
    // no admin action needed — while contact_email (pending review) is not.
    const preApproveResp = await page.request.fetch(
      `${API_BASE}/api/v1/events/${eventId}`
    );
    expect(preApproveResp.status()).toBe(200);
    const preApproveEvent = await preApproveResp.json();
    expect(
      preApproveEvent.description,
      "description is a safe field and must apply immediately, even pre-approval"
    ).toBe(pendingDesc);
    expect(
      preApproveEvent.contact_email,
      "contact_email must NOT apply until the pending edit is approved"
    ).not.toBe(pendingContactEmail);

    // Admin sees the ✏ badge (pending_edit_json set) in the not_verified list.
    await page.goto(`${WEB_BASE}/admin/events?not_verified=1`);
    const rowWithEdit = page.locator(
      `tr[data-evt-row][data-evt-id="${eventId}"]`
    );
    await expect(rowWithEdit).toBeVisible();
    // The pending-edit badge is a <span class="badge"> containing ✏
    await expect(
      rowWithEdit.locator('span.badge').filter({ hasText: "✏" })
    ).toBeVisible({
      message: "pending-edit badge must be visible after post-publish manage submit",
    });

    // Admin approves the pending edit.
    const approveResp = await page.request.fetch(
      `${WEB_BASE}/admin/events/${eventId}/pending-edit/approve`,
      { method: "POST" }
    );
    expect(
      [200, 302, 303].includes(approveResp.status()),
      `pending-edit approve should succeed (got ${approveResp.status()})`
    ).toBe(true);

    // After approval the contact email on the public event matches the pending edit.
    const finalResp = await page.request.fetch(
      `${API_BASE}/api/v1/events/${eventId}`
    );
    expect(finalResp.status()).toBe(200);
    const finalEvent = await finalResp.json();
    expect(finalEvent.contact_email).toBe(pendingContactEmail);
    expect(finalEvent.description).toBe(pendingDesc);
  } finally {
    await anonCtx.close();
    await deleteSuggestionsByTitle(page, adminToken, title);
  }
});

/**
 * Suggest-an-event wizard — several events in a row from ONE email address
 * (#1468, #2381: the done page's two buttons).
 *
 * "Suggest the same event on another date" (the default) links to
 * /events/suggest?next=1 and restores everything but the date and time from
 * the tab-local (sessionStorage) snapshot taken on the previous submit, then
 * opens the date step. "Suggest another event (blank)" links to
 * ?next=blank and keeps only the sender's email and name. A further date at
 * the same venue stays in that venue's bucket (#2382), so the venue count
 * does not tick down.
 *
 * ⚠ Rate-limit budget: POST /api/v1/events/suggest is capped per client IP
 * (server.suggest_rate_limit, default 3 per 10 min); this test spends 2 and
 * the lifecycle test 1 (see #1804). Raise the limit on an instance that runs
 * the suite often.
 */
test("suggest-wizard: same event on another date, then a blank one (#1468, #2381)", async ({
  page,
  browser,
}) => {
  skipWithoutMailbox(); // #1423
  const checkResp = await page.request.fetch(`${WEB_BASE}/events/suggest`);
  if (checkResp.status() === 404) {
    test.skip(true, "suggest not configured (set smtp_sendmail in web.yaml to run this test)");
    return;
  }

  const title1 = `${uniqueTitle()} A`;
  const title2 = `${uniqueTitle()} B`;
  const SUBMITTER_EMAIL = `e2e-suggest-multi-${Date.now()}@example.com`;
  const adminToken = await getTokenFromCookie(page);

  const anonCtx = await browser.newContext({
    storageState: { cookies: [], origins: [] },
    userAgent: `Mozilla/5.0 (E2E suggest-multi test ${Date.now()})`,
  });
  const anonPage = await anonCtx.newPage();
  const params = async (sel: string) =>
    new URLSearchParams(((await anonPage.locator(sel).getAttribute("href")) ?? "").split("?")[1] ?? "");
  try {
    // ── First event ────────────────────────────────────────────────────
    await submitSuggestWizard(anonPage, title1, SUBMITTER_EMAIL);
    await expect(anonPage.locator("#suggest-done-same"), "default button: same event").toBeVisible();
    await expect(anonPage.locator("#suggest-done-blank"), "second button: blank").toBeVisible();
    const first = await params("#suggest-done-same");
    const cap = Number(first.get("cap"));
    expect(cap, "the per-address venue cap must be reported").toBeGreaterThan(0);
    expect(Number(first.get("left")), "one venue used").toBe(cap - 1);

    // ── Same event on another date: everything but the date ────────────
    await anonPage.locator("#suggest-done-same").click();
    await anonPage.waitForURL(/\/events\/suggest\?next=1/);
    await expect(anonPage.locator("#wiz-title")).toHaveValue(title1);
    await expect(anonPage.locator('input[name="email"]')).toHaveValue(SUBMITTER_EMAIL);
    await expect(anonPage.locator("#sg-date-from")).toHaveValue("");
    await expect(anonPage.locator(".wiz-step:not([hidden])").first(), "the date step opens first").toHaveAttribute("data-step", "2");
    await expect(anonPage.locator("#sg-next-hint")).toBeVisible();
    expect(await anonPage.evaluate(() => !!(window as any).sgVenueReady?.()), "the venue is carried over").toBe(true);

    const date2 = new Date();
    date2.setDate(date2.getDate() + 31);
    await wizGo(anonPage, 1);
    await submitWizardOnCurrentPage(anonPage, title2, SUBMITTER_EMAIL, date2.toISOString().slice(0, 10));
    expect(
      Number((await params("#suggest-done-same")).get("left")),
      "a further date at the same venue uses no further venue place (#2382)"
    ).toBe(cap - 1);

    // ── Blank: only the sender stays ───────────────────────────────────
    await anonPage.locator("#suggest-done-blank").click();
    await anonPage.waitForURL(/\/events\/suggest\?next=blank/);
    await expect(anonPage.locator('input[name="email"]')).toHaveValue(SUBMITTER_EMAIL);
    await expect(anonPage.locator("#wiz-title")).toHaveValue("");
    await expect(anonPage.locator("#sg-location")).toHaveValue("");

    // ── Both suggestions wait for review under the one address ──────────
    const listResp = await page.request.fetch(
      `${API_BASE}/api/v1/events?is_published=false&include_past=true&limit=1000`,
      { headers: { Authorization: `Bearer ${adminToken}` } }
    );
    const unpublished = await listResp.json();
    for (const title of [title1, title2]) {
      const found = Array.isArray(unpublished) ? unpublished.find((e: any) => e.title === title) : undefined;
      expect(found, `suggestion "${title}" must be waiting for review`).toBeTruthy();
      expect(found.suggester_email).toBe(SUBMITTER_EMAIL);
    }
  } finally {
    await deleteSuggestionsByTitle(page, adminToken, title1);
    await deleteSuggestionsByTitle(page, adminToken, title2);
    await anonCtx.close().catch(() => {});
  }
});

/**
 * #2381: changing the date on a manage link asks first — move this event,
 * or suggest it as a new one (the wizard then starts with everything but the
 * date). Costs 1 from the suggest rate-limit budget.
 */
test("suggest-wizard: date change on the manage link asks move or new (#2381)", async ({
  page,
  browser,
}) => {
  skipWithoutMailbox();
  const checkResp = await page.request.fetch(`${WEB_BASE}/events/suggest`);
  if (checkResp.status() === 404) {
    test.skip(true, "suggest not configured (set smtp_sendmail in web.yaml to run this test)");
    return;
  }
  const title = `${uniqueTitle()} D`;
  const email = `e2e-suggest-date-${Date.now()}@example.com`;
  const adminToken = await getTokenFromCookie(page);
  const anonCtx = await browser.newContext({
    storageState: { cookies: [], origins: [] },
    userAgent: `Mozilla/5.0 (E2E suggest-date test ${Date.now()})`,
  });
  const anonPage = await anonCtx.newPage();
  const newDate = new Date();
  newDate.setDate(newDate.getDate() + 40);
  const newDateStr = newDate.toISOString().slice(0, 10);
  const openAndChangeDate = async (token: string) => {
    await anonPage.goto(`${WEB_BASE}/events/suggest/manage/${token}`);
    await anonPage.waitForFunction(
      () => (document.getElementById("wiz-title") as HTMLInputElement | null)?.value !== ""
    );
    await anonPage.waitForTimeout(100); // the loaded date is recorded after the prefill
    await anonPage.evaluate((d) => {
      (document.getElementById("sg-date-from") as HTMLInputElement).value = d;
      (document.getElementById("sg-date-to") as HTMLInputElement).value = d;
    }, newDateStr);
    await wizGo(anonPage, 6);
    await anonPage.locator('.wiz-step[data-step="6"] button[type="submit"]').click();
    await expect(anonPage.locator("#sg-date-dialog"), "the date change asks first").toBeVisible();
  };
  try {
    clearMailbox();
    await submitSuggestWizard(anonPage, title, email);
    const token = await waitForManageToken();

    // Back: nothing sent, the dialog closes.
    await openAndChangeDate(token);
    await anonPage.locator("#sg-date-cancel").click();
    await expect(anonPage.locator("#sg-date-dialog")).toBeHidden();
    expect(anonPage.url()).toContain(`/events/suggest/manage/${token}`);

    // New event: the wizard starts with everything but the date.
    await anonPage.locator('.wiz-step[data-step="6"] button[type="submit"]').click();
    await expect(anonPage.locator("#sg-date-dialog")).toBeVisible();
    await anonPage.locator("#sg-date-new").click();
    await anonPage.waitForURL(/\/events\/suggest\?next=1/);
    await expect(anonPage.locator("#wiz-title")).toHaveValue(title);
    await expect(anonPage.locator("#sg-date-from")).toHaveValue("");

    // Move: the event itself gets the new date.
    await openAndChangeDate(token);
    await anonPage.locator("#sg-date-move").click();
    await anonPage.waitForURL(/\/events\/suggest\/done/);
    await expect
      .poll(async () => {
        const r = await page.request.fetch(`${API_BASE}/api/v1/events?is_published=false&include_past=true&limit=1000`, {
          headers: { Authorization: `Bearer ${adminToken}` },
        });
        const ev = ((await r.json()) as any[]).find((e) => e.title === title);
        return ev ? String(ev.start_time).slice(0, 10) : "";
      }, { message: "the moved event has the new date" })
      .toBe(newDateStr);
  } finally {
    await deleteSuggestionsByTitle(page, adminToken, title);
    await anonCtx.close().catch(() => {});
  }
});

/**
 * #2383: several dates in one suggestion. The visitor adds dates in the
 * date step (and removes one), sends once; the admin sees one block on the
 * review page. "Publish all" first stops at the new venue's check (#2366),
 * one answer clears it for every date, and the second press publishes all.
 * Costs 1 from the suggest rate-limit budget.
 */
test("suggest-wizard: several dates in one send, published as a group (#2383)", async ({
  page,
  browser,
}) => {
  skipWithoutMailbox();
  const checkResp = await page.request.fetch(`${WEB_BASE}/events/suggest`);
  if (checkResp.status() === 404) {
    test.skip(true, "suggest not configured (set smtp_sendmail in web.yaml to run this test)");
    return;
  }
  const title = `${uniqueTitle()} Season`;
  const email = `e2e-suggest-dates-${Date.now()}@example.com`;
  const adminToken = await getTokenFromCookie(page);
  const day = (n: number) => {
    const d = new Date();
    d.setDate(d.getDate() + n);
    return `${d.getFullYear()}-${String(d.getMonth() + 1).padStart(2, "0")}-${String(d.getDate()).padStart(2, "0")}`;
  };
  const anonCtx = await browser.newContext({
    storageState: { cookies: [], origins: [] },
    userAgent: `Mozilla/5.0 (E2E suggest-dates ${Date.now()})`,
  });
  const anon = await anonCtx.newPage();
  const mine = async () => {
    const r = await page.request.fetch(`${API_BASE}/api/v1/events?include_past=true&limit=1000&is_published=false`, {
      headers: { Authorization: `Bearer ${adminToken}` },
    });
    const all = await r.json();
    return (Array.isArray(all) ? all : []).filter((e: any) => e.title === title);
  };
  try {
    await anon.goto(`${WEB_BASE}/events/suggest`);
    await anon.fill("#wiz-title", title);
    await anon.evaluate((d) => {
      (document.getElementById("sg-date-from") as HTMLInputElement).value = d;
      (document.getElementById("sg-date-to") as HTMLInputElement).value = d;
    }, day(30));
    await wizNext(anon);

    // Add two dates (a week apart by default), remove the first of them,
    // add one again, and give the last its own start time.
    const rows = anon.locator("#sg-more-list .sg-more-row");
    await anon.locator("#sg-more-add").click();
    await anon.locator("#sg-more-add").click();
    await expect(rows).toHaveCount(2);
    await expect(rows.nth(0).locator(".sg-more-date")).toHaveValue(day(37));
    await expect(rows.nth(1).locator(".sg-more-date")).toHaveValue(day(44));
    await expect(rows.nth(0).locator(".sg-more-start"), "the time comes from the first date").toHaveValue(
      await anon.locator("#sg-start-time").inputValue()
    );
    await rows.nth(0).locator(".sg-more-del").click();
    await expect(rows).toHaveCount(1);
    await expect(rows.nth(0).locator(".sg-more-date")).toHaveValue(day(44));
    await anon.locator("#sg-more-add").click();
    await expect(rows).toHaveCount(2);
    await expect(rows.nth(1).locator(".sg-more-date")).toHaveValue(day(51));
    await rows.nth(1).locator(".sg-more-start").fill("20:30");

    await wizNext(anon);
    await anon.locator("#sg-venue-new-btn").click();
    await anon.locator("#sg-location").fill(`E2E season hall ${Date.now()}`);
    await anon.locator("#sg-town").fill("Karlsruhe");
    for (let i = 0; i < 3; i++) await wizNext(anon);
    await anon.locator('input[name="email"]').fill(email);
    await anon.waitForTimeout(1100);
    await anon.locator('.wiz-step[data-step="6"] button[type="submit"]').click();
    await anon.waitForURL(/\/events\/suggest\/done/, { timeout: 15000 });
    await expect(anon.locator("#suggest-done-dates"), "the done page counts the dates").toContainText("3");

    // Three events, one group, in the chosen dates.
    let events: any[] = [];
    await expect.poll(async () => (events = await mine()).length).toBe(3);
    const groups = new Set(events.map((e) => e.suggestion_group_id));
    expect(groups.size, "one group").toBe(1);
    const gid = [...groups][0];
    expect(gid, "the group is named after an event").toBeTruthy();
    const starts = events.map((e) => e.start_time.slice(0, 10)).sort();
    expect(starts).toEqual([day(30), day(44), day(51)]);
    const late = events.find((e) => e.start_time.slice(0, 10) === day(51));
    expect(late.start_time.slice(11, 16), "the last date's own start time").toBe("20:30");

    // Review page: one block; "publish all" stops at the new venue (#2366).
    await page.goto(`${WEB_BASE}/admin/review?q=suggestions`);
    const head = page.locator(`.rv-group[data-group="${gid}"]`);
    await expect(head).toBeVisible();
    await expect(page.locator(`li.rv-grouped:has(a:text-is("${title}"))`)).toHaveCount(3);
    await head.locator('button[type="submit"]').click();
    await expect(page.locator(".publish-blocked-flash li"), "every date waits for the venue check").toHaveCount(3);
    expect((await mine()).length, "nothing published while the venue is unchecked").toBe(3);

    // One answer to the venue check clears it for every date.
    const keep = await page.request.fetch(`${API_BASE}/api/v1/events/${events[0].id}/venue-check`, {
      method: "POST",
      headers: { Authorization: `Bearer ${adminToken}`, "Content-Type": "application/json" },
      data: { keep: true },
    });
    expect(keep.ok(), `venue check: ${keep.status()}`).toBe(true);
    await page.goto(`${WEB_BASE}/admin/review?q=suggestions`);
    await page.locator(`.rv-group[data-group="${gid}"] button[type="submit"]`).click();
    await expect.poll(async () => (await mine()).length, { message: "all three dates published" }).toBe(0);
  } finally {
    await deleteSuggestionsByTitle(page, adminToken, title);
    await anonCtx.close().catch(() => {});
  }
});
