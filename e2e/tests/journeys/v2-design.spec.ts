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
});
