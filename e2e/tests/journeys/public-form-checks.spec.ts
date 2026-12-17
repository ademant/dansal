/**
 * Field checks on public forms (#2200): the save gate's field marks and
 * problem list (#2199) on forms without a save gate — board post and event
 * booking. A wrong field gets its message under it when left, Send is off
 * with a list entry, fixing it sends.
 */
import { test, expect } from "../../helpers/fixtures";
import type { Page } from "@playwright/test";
import { fullSeed, SeedResult } from "../../helpers/seed";
import { AUTH_FILE } from "../../helpers/auth";
import { isPhone } from "../../helpers/nav";

const API_BASE = process.env.API_URL ?? "http://localhost:8000";

let seed: SeedResult;

// A unique User-Agent per run: board posts and bookings are throttled per
// IP + UA fingerprint (see board.spec.ts / booking.spec.ts).
test.use({
  storageState: { cookies: [], origins: [] },
  userAgent: `Mozilla/5.0 (E2E public form checks ${Date.now()})`,
});

test.beforeAll(async ({ browser }) => {
  const context = await browser.newContext({ storageState: AUTH_FILE });
  const setupPage = await context.newPage();
  seed = await fullSeed(setupPage);
  const token = (await context.cookies()).find((c) => c.name === "dsw_token")?.value ?? "";
  await setupPage.request.fetch(`${API_BASE}/api/v1/events/${seed.eventIds[0]}`, {
    method: "PATCH",
    headers: { "Content-Type": "application/merge-patch+json", Authorization: `Bearer ${token}` },
    data: JSON.stringify({ booking_enabled: true, tickets_total: 30 }),
  });
  await context.close();
});

// errorTextOf returns the message base.js put under a field (aria-describedby).
async function errorTextOf(page: Page, field: ReturnType<Page["locator"]>): Promise<string> {
  const ids = ((await field.getAttribute("aria-describedby")) ?? "").split(" ");
  const id = ids.find((x) => x.startsWith("fc-err-"));
  expect(id, "field points to its error text").toBeTruthy();
  return (await page.locator(`#${id}`).textContent()) ?? "";
}

test("board post: invalid email is marked, Send is off with a list entry; fixed → sent (#2200)", async ({ page }) => {
  await page.goto(`/events/${seed.eventIds[0]}`);
  if (isPhone(page)) await page.locator('.mtab[data-tab="board"]').click();
  await page.locator(".board-post-details summary").click();
  const form = page.locator(".board-post-form");
  const send = form.locator(".btn-board-submit");
  await expect(send).toBeEnabled(); // form token refreshed (#979)

  // lost_item: no city needed.
  await page.locator('.board-type-tab[data-type="lost_item"]').click();
  await form.locator('textarea[name="message"]').fill(`E2E form checks ${Date.now()}`);
  await form.locator('input[name="nickname"]').fill(`E2E Checks ${Date.now()}`);
  const email = form.locator('input[name="email"]');
  await email.fill("someone@");
  await expect(email).not.toHaveAttribute("aria-invalid", "true"); // not while typing
  await email.press("Tab");

  await expect(email).toHaveAttribute("aria-invalid", "true");
  expect(await errorTextOf(page, email)).not.toBe("");
  await expect(send).toBeDisabled();
  const list = form.locator(".save-problems");
  await expect(list).toBeVisible();
  await expect(list.locator("button")).toHaveCount(1);

  // The list entry leads to the field.
  await form.locator('input[name="nickname"]').focus();
  await list.locator("button").click();
  await expect(email).toBeFocused();

  await email.fill(`e2e-checks-${Date.now()}@example.com`);
  await expect(email).not.toHaveAttribute("aria-invalid", "true");
  await expect(list).toBeHidden();
  await expect(send).toBeEnabled();
  await page.waitForTimeout(1200); // form token minimum age (formguard.go)
  await send.click();
  await page.waitForURL((u) => u.pathname === `/events/${seed.eventIds[0]}`);
  if (isPhone(page)) await page.locator('.mtab[data-tab="board"]').click();
  await expect(page.locator(".msg-ok")).toBeVisible();
});

test("booking: a refused submit marks every problem instead of a bubble (#2200)", async ({ page }) => {
  await page.goto(`/events/${seed.eventIds[0]}`);
  await page.locator(".booking-details summary").click();
  const form = page.locator(".booking-form");
  const send = form.locator('button[type="submit"]');
  const persons = form.locator('input[name="persons"]');
  await persons.fill("0");

  // Untouched name/email: Send is still on; pressing it marks all problems.
  await send.click();
  const name = form.locator('input[name="name"]');
  await expect(name).toBeFocused();
  for (const f of [name, form.locator('input[name="email"]'), persons]) {
    await expect(f).toHaveAttribute("aria-invalid", "true");
  }
  await expect(form.locator(".save-problems button")).toHaveCount(3);
  await expect(send).toBeDisabled();
  await expect(page.locator(".msg-ok")).toHaveCount(0); // nothing sent

  await name.fill("Alice Checks");
  await form.locator('input[name="email"]').fill(`alice+checks${Date.now()}@test.example.com`);
  await persons.fill("2");
  await expect(form.locator(".save-problems")).toBeHidden();
  await expect(send).toBeEnabled();
  await page.waitForTimeout(1500);
  await send.click();
  await expect(page.locator(".msg-ok")).toBeVisible({ timeout: 10_000 });
});
