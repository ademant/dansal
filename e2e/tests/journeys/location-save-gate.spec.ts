import { test, expect } from "../../helpers/fixtures";
import { apiGet, apiPost, getTokenFromCookie } from "../../helpers/seed";
import { everySecond } from "../../helpers/wait";

// #2164: the save gate (#2102) re-checked only on input/change events, and
// the location form's map writes coordinates from script — so a map click
// (or a geocoder pick) left Save disabled and nothing was stored.

test("location edit: a map click enables Save and the coordinates are stored [#2164]", async ({ page }) => {
  await page.goto("/admin/locations");
  const token = await getTokenFromCookie(page);
  // locations.geohash is UNIQUE (~150 m cells): random spot in the Morvan.
  const lat = 47.2 + Math.random() * 0.3;
  const lon = 4.0 + Math.random() * 0.3;
  const created = await apiPost(page, "/api/v1/locations", token, {
    location: `E2E Save Gate ${Date.now()}`,
    town: "E2E Gate",
    country_code: "FR",
    latitude: lat,
    longitude: lon,
  });
  const id: number = (Array.isArray(created) ? created[0] : created).location.id;

  await page.goto(`/admin/locations/${id}/edit`);
  const save = page.locator("#save-btn");
  await expect(save).toBeDisabled();

  // The click backstop must not flag an unchanged page.
  await page.locator("h1").first().click();
  await expect(save).toBeDisabled();

  // With stored coordinates the geocoder panel (and its map) starts collapsed.
  const map = page.locator("#map");
  if (!(await map.isVisible())) await page.locator("#geo-toggle-btn").click();
  await expect(map).toBeVisible();
  const lat0 = await page.inputValue("#latitude");
  const box = await map.boundingBox();
  if (!box) throw new Error("#map has no bounding box");
  await page.mouse.click(box.x + box.width * 0.75, box.y + box.height * 0.3);

  await expect.poll(() => page.inputValue("#latitude"), everySecond(5_000)).not.toBe(lat0);
  await expect(save).toBeEnabled();
  const lat1 = parseFloat(await page.inputValue("#latitude"));
  const lon1 = parseFloat(await page.inputValue("#longitude"));

  await save.click();
  await expect
    .poll(async () => {
      const loc = await apiGet(page, `/api/v1/locations/${id}`);
      return [Math.round(loc.latitude * 1e5), Math.round(loc.longitude * 1e5)];
    }, everySecond())
    .toEqual([Math.round(lat1 * 1e5), Math.round(lon1 * 1e5)]);
});
