/**
 * #2202: musician name variants and merge. Variants are edited one per line
 * on the musician form; merging folds a second entry into the first, moves
 * its event links and keeps its name as a variant.
 */
import { test, expect } from "../../helpers/fixtures";
import type { Page } from "@playwright/test";
import { getTokenFromCookie } from "../../helpers/seed";
import { recordCreated } from "../../helpers/cleanup";

const API_BASE = process.env.API_URL ?? "http://localhost:8000";

async function createMusician(page: Page, token: string, body: object): Promise<number> {
  const resp = await page.request.fetch(`${API_BASE}/api/v1/musicians`, {
    method: "POST",
    headers: { "Content-Type": "application/json", Authorization: `Bearer ${token}` },
    data: JSON.stringify(body),
  });
  expect(resp.status(), await resp.text()).toBe(201);
  const out = await resp.json();
  const id = (Array.isArray(out) ? out[0] : out).id as number;
  recordCreated("musician", id);
  return id;
}

async function getMusician(page: Page, id: number) {
  return page.request.fetch(`${API_BASE}/api/v1/musicians/${id}`, { maxRedirects: 0 });
}

test("musician: name variants on the form, merge keeps the other name (#2202)", async ({ page }) => {
  await page.goto("/admin/musicians");
  const token = await getTokenFromCookie(page);
  const stamp = Date.now();
  const keepName = `E2E Foo & Bar ${stamp}`;
  const dropName = `E2E FooandBar ${stamp}`;
  const keepId = await createMusician(page, token, { bandname: keepName, genre: "folk" });
  const dropId = await createMusician(page, token, { bandname: dropName, genre: "trad" });

  // Variants by hand.
  await page.goto(`/admin/musicians/${keepId}/edit`);
  await page.locator("#aliases").fill(`E2E Foo and Bar ${stamp}`);
  await page.locator("#save-btn").click();
  await page.waitForLoadState("networkidle");
  let m = await (await getMusician(page, keepId)).json();
  expect(m.aliases).toEqual([`E2E Foo and Bar ${stamp}`]);

  // Merge: pick the second entry, keep our name, take the other's genre.
  await page.goto(`/admin/musicians/${keepId}/edit`);
  await page.locator(`a[href="/admin/musicians/${keepId}/merge"]`).click();
  await page.locator("#merge-with").selectOption(String(dropId));
  await page.locator(`form[method="get"][action="/admin/musicians/${keepId}/merge"] button[type="submit"]`).click();
  await page.locator('input[name="choice_bandname"][value="keep"]').check({ force: true });
  await page.locator('input[name="choice_genre"][value="merge"]').check({ force: true });
  await page.locator(`form[method="post"][action="/admin/musicians/${keepId}/merge"] button[type="submit"]`).click();
  await page.waitForURL(new RegExp(`/admin/musicians/${keepId}/edit`));

  m = await (await getMusician(page, keepId)).json();
  expect(m.bandname).toBe(keepName);
  expect(m.genre).toBe("trad");
  expect(m.aliases).toEqual(expect.arrayContaining([dropName, `E2E Foo and Bar ${stamp}`]));
  expect((await getMusician(page, dropId)).status()).toBe(404);
  await expect(page.locator("#aliases")).toHaveValue(new RegExp(dropName.replace(/[.*+?^${}()|[\]\\]/g, "\\$&")));
});
