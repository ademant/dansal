/**
 * Required and refused fields (stage: #2215–#2218).
 *
 * - #2216: every required field's label carries the shared marker (* plus
 *   "required" for screen readers); it follows a field that becomes required.
 * - #2215: a new event needs date, start and end time; with only a title,
 *   Save is off and lists them.
 * - #2217/#2218: an organisation name another org already uses (here: the
 *   same page URL, differing only in case) is refused by the API, and after
 *   the round trip the name field is marked and focused.
 */
import { test, expect } from "../../helpers/fixtures";
import type { Page } from "@playwright/test";
import { getTokenFromCookie } from "../../helpers/seed";
import { recordCreated } from "../../helpers/cleanup";

const API_BASE = process.env.API_URL ?? "http://localhost:8000";

async function labelMark(page: Page, id: string) {
  return page.locator(`label[for="${id}"] > .req-mark`);
}

test("new event: date and times are required and listed while empty (#2215, #2216)", async ({ page }) => {
  await page.goto("/admin/events/new");
  for (const id of ["title", "date", "start_time", "end_time"]) {
    await expect(await labelMark(page, id), `${id} marked`).toHaveCount(1);
  }
  // Not in the marker's label text twice, and no hand-written star left.
  await expect(page.locator('label[for="title"]')).not.toContainText("* *");

  await page.locator("#title").fill(`E2E required ${Date.now()}`);
  for (const id of ["date", "start_time", "end_time"]) await page.locator(`#${id}`).fill("");
  await page.locator("#title").press("Tab");
  await expect(page.locator("#save-btn")).toBeDisabled();
  const list = page.locator(".save-problems");
  await expect(list).toBeVisible();
  expect(await list.locator("button").count()).toBeGreaterThanOrEqual(3);
});

test("event form: the marker follows a field that becomes required (#2216)", async ({ page }) => {
  await page.goto("/admin/events/new");
  // The new-organisation name is required only while that block is open.
  await expect(await labelMark(page, "new_org_name")).toHaveCount(0);
  await page.evaluate(() => (window as any).openOrgCreateNew());
  await expect(await labelMark(page, "new_org_name")).toHaveCount(1);
  await page.evaluate(() => (window as any).cancelOrgCreateNew());
  await expect(await labelMark(page, "new_org_name")).toHaveCount(0);
});

test("organisation: a name sharing another org's page URL is refused and marked (#2217, #2218)", async ({ page }) => {
  await page.goto("/admin/organizations");
  const token = await getTokenFromCookie(page);
  const base = `e2e slug ${Date.now()}`;
  const resp = await page.request.fetch(`${API_BASE}/api/v1/organizations`, {
    method: "POST",
    headers: { "Content-Type": "application/json", Authorization: `Bearer ${token}` },
    data: JSON.stringify({ name: base }),
  });
  expect(resp.status(), await resp.text()).toBe(201);
  recordCreated("organization", (await resp.json()).id);

  // The API itself: 409 naming the field.
  const dup = await page.request.fetch(`${API_BASE}/api/v1/organizations`, {
    method: "POST",
    headers: { "Content-Type": "application/json", Authorization: `Bearer ${token}` },
    data: JSON.stringify({ name: base.toUpperCase() }),
  });
  expect(dup.status()).toBe(409);
  const body = await dup.json();
  expect(body.field).toBe("name");
  expect(body.error_code).toBe("duplicate");

  // The form: after the round trip the name field is marked and focused.
  await page.goto("/admin/organizations/new");
  await expect(await labelMark(page, "name")).toHaveCount(1);
  await page.locator("#name").fill(base.toUpperCase());
  await page.locator("#save-btn").click();
  await expect(page.locator(".form-error[role=alert]")).toBeVisible();
  const name = page.locator("#name");
  await expect(name).toHaveAttribute("aria-invalid", "true");
  await expect(name).toBeFocused();
  await expect(page.locator("#save-btn")).toBeDisabled();
  // Editing the field clears the server's mark.
  await name.fill(`${base} two`);
  await expect(name).not.toHaveAttribute("aria-invalid", "true");
});
