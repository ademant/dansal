import { test, expect } from "../../helpers/fixtures";

// #2284–#2288: the v2 design, served on a second domain (web.yaml
// ui_variants). Runs only when V2_BASE_URL names that domain, e.g. a scratch
// instance with `ui_variants: {127.0.0.1: v2}` and domain localhost:
//   V2_BASE_URL=http://127.0.0.1:18080
// The main domain (BASE_URL) must keep rendering v1.
const V2 = process.env.V2_BASE_URL ?? "";

test.describe("v2 design @public-smoke", () => {
  test.skip(!V2, "V2_BASE_URL not set (no ui_variants domain on this target)");

  test("v2 host renders the v2 frame, main domain stays v1", async ({ page, baseURL }) => {
    await page.goto(V2 + "/help");
    await expect(page.locator("html.v2")).toHaveCount(1);
    await expect(page.locator(".v2-header .v2-brand")).toBeVisible();
    await expect(page.locator("footer.v2-footer .footer-alt-view a")).toHaveAttribute("href", /\/help$/);
    await expect(page.locator('link[rel="canonical"]')).toHaveAttribute("href", /\/help$/);

    await page.goto((baseURL ?? "") + "/help");
    await expect(page.locator("html.v2")).toHaveCount(0);
  });

  test("language and menu popovers open and close with Escape", async ({ page }) => {
    await page.goto(V2 + "/help");
    const lang = page.locator("details.v2-lang");
    await lang.locator("summary").click();
    await expect(lang).toHaveAttribute("open", "");
    await page.keyboard.press("Escape");
    await expect(lang).not.toHaveAttribute("open", "");
    const menu = page.locator("details.v2-menu");
    await menu.locator("summary").click();
    await expect(menu.locator(".v2-menu-panel")).toBeVisible();
  });

  test("home: hero, list and filters narrow the list", async ({ page }) => {
    await page.goto(V2 + "/?lang=de");
    await expect(page.locator(".v2-hero-title")).toBeVisible();
    await expect(page.locator("#v2-search input[type=search]")).toBeVisible();
    const rows = page.locator("#v2-tbody tr.v2-row");
    const visible = page.locator("#v2-tbody tr.v2-row:not([hidden])");
    const all = await rows.count();
    test.skip(all === 0, "no upcoming events on this target");
    await expect(visible).toHaveCount(all);

    // A search no event matches empties the list and shows the empty note.
    await page.fill("#v2-q", "zzqx-no-such-event");
    await expect(visible).toHaveCount(0);
    await expect(page.locator("#v2-empty")).toBeVisible();
    await page.fill("#v2-q", "");
    await expect(visible).toHaveCount(all);

    // "This weekend" keeps only rows overlapping the coming weekend.
    await page.locator('[data-qf="weekend"]').click();
    await expect(page.locator('[data-qf="weekend"]')).toHaveAttribute("aria-pressed", "true");
    const range = await page.evaluate(() => (window as any).V2.quickRange("weekend", new Date()));
    for (const r of await visible.all()) {
      const start = (await r.getAttribute("data-date"))!;
      const end = (await r.getAttribute("data-end-date")) || start;
      expect(start <= range[1] && end >= range[0]).toBeTruthy();
    }
    await page.locator('[data-qf="weekend"]').click();

    // Hiding a kind hides rows that have only that kind.
    const kindBtn = page.locator(".v2-type-row [data-kind]").first();
    if (await kindBtn.count()) {
      const key = (await kindBtn.getAttribute("data-kind"))!;
      await kindBtn.click();
      await expect(kindBtn).toHaveAttribute("aria-pressed", "false");
      await expect(page.locator(`#v2-tbody tr.v2-row:not([hidden])[data-kinds="${key} "]`)).toHaveCount(0);
    }
  });

  test("event page: sections, venue and board form", async ({ page }) => {
    await page.goto(V2 + "/?lang=de");
    const first = page.locator("#v2-tbody tr.v2-row .v2-row-link").first();
    test.skip((await first.count()) === 0, "no upcoming events on this target");
    await first.click();
    await expect(page.locator(".v2-evt-title")).toBeVisible();
    for (const id of ["info", "details", "programm", "veranstalter", "pinnwand"]) {
      await expect(page.locator(`#${id}`)).toHaveCount(1);
    }
    // Section nav jumps to the board; its post form opens with required marks.
    await page.locator('.v2-evt-tabs a[href="#pinnwand"]').click();
    await page.locator("#pinnwand .board-post-details > summary").click();
    const form = page.locator("#pinnwand form.board-post-form");
    await expect(form).toBeVisible();
    await expect(form.locator("#board-nickname")).toHaveAttribute("required", "");
    // Print and watchlist actions are present in the band.
    await expect(page.locator("[data-v2-print]")).toBeVisible();
    await expect(page.locator(".v2-evt-actions [data-wl-star]")).toBeVisible();
  });
});
