/**
 * Shared form checks on gated admin forms (stage 29).
 *
 * - #2206: Save is not cancelled by a "leave page?" dialog: a gate check
 *   queued by the click (#2164 backstop) ran after the submit listener and
 *   flagged the form dirty again.
 * - #2198: an invalid value left in a block a toggle hides (price, online
 *   link) no longer blocks Save silently.
 * - #2199: a website without a scheme gets https://; a wrong field is marked
 *   when left; a disabled Save lists why, each entry leads to the field.
 */
import { test, expect } from "../../helpers/fixtures";
import type { Page } from "@playwright/test";
import { apiGet, apiPost, getTokenFromCookie, seedOrg, seedLocation } from "../../helpers/seed";
import { recordCreated } from "../../helpers/cleanup";
import { everySecond } from "../../helpers/wait";
import { randomFutureDate, isoDate, EVENT_DATE_MIN_DAYS, EVENT_DATE_MAX_DAYS } from "../../fixtures/data";

// openSection opens a collapsed section of a section-nav edit form; on phones
// the nav is a drawer behind its toggle.
async function openSection(page: Page, itemClass: string, toggleId: string, target: string): Promise<void> {
  if (await page.locator(`#${target}`).isVisible()) return;
  const btn = page.locator(`.${itemClass}[data-target="${target}"]`);
  if (!(await btn.isVisible())) await page.locator(`#${toggleId}`).click();
  await btn.click();
  await expect(page.locator(`#${target}`)).toBeVisible();
}

const openEvtSection = (page: Page, target: string) => openSection(page, "evt-nav-item", "evt-nav-toggle", target);

// An event without a venue, owned by a fresh org.
async function seedBareEvent(page: Page, token: string): Promise<{ id: number; title: string }> {
  const orgId = await seedOrg(page, token);
  const d = isoDate(randomFutureDate(EVENT_DATE_MIN_DAYS, EVENT_DATE_MAX_DAYS));
  const title = `E2E form checks ${Date.now()}`;
  const data = await apiPost(page, "/api/v1/events", token, {
    title,
    start_time: `${d}T20:00:00`,
    end_time: `${d}T23:00:00`,
    organization_id: orgId,
  });
  const created = Array.isArray(data) ? data[0] : data;
  recordCreated("event", created.id);
  return { id: created.id, title };
}

// Every dialog is recorded and dismissed: a beforeunload dialog dismissed
// cancels the navigation, which is what users saw (#2206).
function recordDialogs(page: Page): string[] {
  const seen: string[] = [];
  page.on("dialog", async (d) => {
    seen.push(d.type());
    await d.dismiss();
  });
  return seen;
}

async function saveAndWait(page: Page, id: number): Promise<void> {
  const save = page.locator("#save-btn");
  await expect(save).toBeEnabled();
  await save.click();
  await page.waitForURL(`**/admin/events/${id}/edit`);
}

test("event form: assigning a venue and saving asks nothing and stores it (#2206)", async ({ page }) => {
  await page.goto("/admin/events");
  const token = await getTokenFromCookie(page);
  const ev = await seedBareEvent(page, token);
  // The picker lists a venue by its short name; a unique one finds this
  // test's venue among all the identically named seeded ones.
  const short = `E2E Picker ${Date.now()}${Math.floor(Math.random() * 1000)}`;
  const locId = await seedLocation(page, token, { location: `${short} Hall`, short_name: short });
  const dialogs = recordDialogs(page);

  // dansal-web keeps its venue list for a couple of seconds, and the visit
  // above has just filled it: reload until the new venue is listed.
  const pick = page.locator("#loc-picker-table tr").filter({ hasText: short }).locator('button[data-fn="assignLoc"]');
  await expect(async () => {
    await page.goto(`/admin/events/${ev.id}/edit`);
    await expect(pick).toHaveCount(1, { timeout: 1_000 });
  }).toPass({ timeout: 20_000 });
  await page.locator("#loc-add-btn").click();
  await page.locator("#loc-picker-filter").fill(short);
  await pick.click();
  const post = page.waitForRequest((r) => r.method() === "POST" && r.url().includes(`/admin/events/${ev.id}`));
  await saveAndWait(page, ev.id);
  await post;
  expect(dialogs).not.toContain("beforeunload");
  await expect
    .poll(async () => (await apiGet(page, `/api/v1/events/${ev.id}`)).location_id, everySecond())
    .toBe(locId);
});

test("event form: an invalid price in a hidden block does not block Save (#2198)", async ({ page }) => {
  await page.goto("/admin/events");
  const token = await getTokenFromCookie(page);
  const ev = await seedBareEvent(page, token);

  await page.goto(`/admin/events/${ev.id}/edit`);
  await openEvtSection(page, "sec-pricing");
  await page.locator("#pricing_type").selectOption("single");
  await page.locator("#pricing_amount").fill("-5");
  await page.locator("#pricing_amount").press("Tab");
  await expect(page.locator("#save-btn")).toBeDisabled();
  // Admission free: the amount block is hidden, its fields are switched off.
  await page.locator("#pricing_type").selectOption("free");
  await expect(page.locator("#pricing_amount")).toBeDisabled();
  await saveAndWait(page, ev.id);
  await expect
    .poll(async () => (await apiGet(page, `/api/v1/events/${ev.id}`)).pricing?.type, everySecond())
    .toBe("free");
});

test("event form: an invalid online link left behind does not block Save (#2198)", async ({ page }) => {
  await page.goto("/admin/events");
  const token = await getTokenFromCookie(page);
  const ev = await seedBareEvent(page, token);

  await page.goto(`/admin/events/${ev.id}/edit`);
  await page.locator("#attendance_mode").selectOption("online");
  const link = page.locator("#online_url");
  await link.fill("http://example.org/stream"); // pattern wants https://
  await link.press("Tab");
  await expect(link).toHaveAttribute("aria-invalid", "true");
  await page.locator("#attendance_mode").selectOption("offline");
  await expect(link).toBeDisabled();
  // Something to save besides the mode, which may equal the stored one.
  await page.locator("#title").fill(`${ev.title} (edited)`);
  await saveAndWait(page, ev.id);
  await expect
    .poll(async () => (await apiGet(page, `/api/v1/events/${ev.id}`)).title, everySecond())
    .toBe(`${ev.title} (edited)`);
});

test("event form: https:// added, field marked when left, Save lists the problem (#2199)", async ({ page }) => {
  await page.goto("/admin/events");
  const token = await getTokenFromCookie(page);
  const ev = await seedBareEvent(page, token);

  await page.goto(`/admin/events/${ev.id}/edit`);
  const save = page.locator("#save-btn");

  // Website without a scheme.
  const url = page.locator("#url");
  await url.fill("www.example.org");
  await url.press("Tab");
  await expect(url).toHaveValue("https://www.example.org");
  await expect(url).not.toHaveAttribute("aria-invalid", "true");

  // Wrong email: no mark while typing, marked when left, Save off + listed.
  await openEvtSection(page, "sec-contact");
  const mail = page.locator("#evt_contact_email");
  await mail.fill("info@");
  await expect(mail).not.toHaveAttribute("aria-invalid", "true");
  await mail.press("Tab");
  await expect(mail).toHaveAttribute("aria-invalid", "true");
  const msgId = ((await mail.getAttribute("aria-describedby")) ?? "").split(" ").find((x) => x.startsWith("fc-err-"));
  expect(msgId, "field points to its error text").toBeTruthy();
  await expect(page.locator(`#${msgId}`)).toBeVisible();
  await expect(save).toBeDisabled();
  const list = page.locator(".save-problems");
  await expect(list).toBeVisible();
  await expect(list.locator("button")).toHaveCount(1);

  // The entry leads back to the field.
  await page.locator("#title").focus();
  await list.locator("button").first().click();
  await expect(mail).toBeFocused();

  // Fixed: mark, list and the disabled Save are gone.
  await mail.fill("info@example.org");
  await expect(mail).not.toHaveAttribute("aria-invalid", "true");
  await expect(list).toBeHidden();
  await saveAndWait(page, ev.id);
  const stored = await apiGet(page, `/api/v1/events/${ev.id}`);
  expect(stored.url).toBe("https://www.example.org");
  expect(stored.contact_email).toBe("info@example.org");
});

test("org form: the shared checks work on another gated form (#2199)", async ({ page }) => {
  await page.goto("/admin/organizations");
  const token = await getTokenFromCookie(page);
  const orgId = await seedOrg(page, token);

  await page.goto(`/admin/organizations/${orgId}/edit`);
  const save = page.locator("#save-btn");
  await expect(save).toBeDisabled();
  await openSection(page, "org-nav-item", "org-nav-toggle", "sec-contact");

  // #2241: seedOrg reuses one org; values from an earlier run must not
  // equal this run's, or the form stays unchanged and Save rightly off.
  const n = Date.now();
  const host = `www.example-${n}.org`;
  const site = page.locator("#website");
  await site.fill(host);
  await site.press("Tab");
  await expect(site).toHaveValue(`https://${host}`);

  const mail = page.locator("#contact_email");
  await mail.fill("x@");
  await mail.press("Tab");
  await expect(mail).toHaveAttribute("aria-invalid", "true");
  await expect(save).toBeDisabled();
  await expect(page.locator(".save-problems button")).toHaveCount(1);

  await mail.fill(`x${n}@example.org`);
  await expect(page.locator(".save-problems")).toBeHidden();
  await expect(save).toBeEnabled();
  await save.click();
  await page.waitForURL("**/admin/organizations**");
  await expect
    .poll(async () => (await apiGet(page, `/api/v1/organizations/${orgId}`)).website, everySecond())
    .toBe(`https://${host}`);
  expect((await apiGet(page, `/api/v1/organizations/${orgId}`)).contact_email).toBe(`x${n}@example.org`);
});
