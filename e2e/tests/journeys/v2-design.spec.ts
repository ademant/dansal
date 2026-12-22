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

  test("week calendar: week navigation and event window", async ({ page }) => {
    await page.goto(V2 + "/?lang=de");
    await page.locator('[data-view="calendar"]').click();
    await expect(page.locator("#v2-cal")).toBeVisible();
    await expect(page.locator("#v2-list")).toBeHidden();
    await expect(page).toHaveURL(/view=calendar/);
    const label = page.locator("#v2-cal-range");
    const first = await label.textContent();
    await page.locator('[data-week-step="1"]').click();
    await expect(label).not.toHaveText(first || "");
    await page.locator('[data-week-step="0"]').click();
    await expect(label).toHaveText(first || "");
    // Find a week with an event (up to 8 weeks ahead), open it by keyboard.
    const entry = page.locator(".v2-bar:visible, .v2-cal-entry:visible").first();
    for (let i = 0; i < 8 && (await entry.count()) === 0; i++) {
      await page.locator('[data-week-step="1"]').click();
    }
    test.skip((await entry.count()) === 0, "no events in the next 8 weeks");
    await entry.focus();
    await page.keyboard.press("Enter");
    const dlg = page.locator("#v2-dialog");
    await expect(dlg).toBeVisible();
    await expect(dlg.locator(".v2-dialog-go")).toHaveAttribute("href", /^\/events\/\d+$/);
    await page.keyboard.press("Escape");
    await expect(dlg).toBeHidden();
    // A reload keeps the calendar view; the list toggle drops it from the URL.
    await page.reload();
    await expect(page.locator("#v2-cal")).toBeVisible();
    await page.locator('[data-view="list"]').click();
    await expect(page.locator("#v2-list")).toBeVisible();
    await expect(page).not.toHaveURL(/view=calendar/);
  });

  test("board: filters, reply form and new entry", async ({ page }) => {
    await page.goto(V2 + "/board?lang=de");
    await expect(page.locator(".v2-band-title")).toBeVisible();
    const posts = page.locator(".v2-post");
    const total = await posts.count();
    if (total > 0) {
      // Category chip: only that category stays visible.
      const cat = (await posts.first().getAttribute("data-cat")) || "";
      await page.locator(`[data-bcat="${cat}"]`).click();
      await expect(page.locator(`.v2-post:visible:not([data-cat="${cat}"])`)).toHaveCount(0);
      await page.locator('[data-bcat=""]').click();
      await expect(page.locator(".v2-post:visible")).toHaveCount(total);
      // Reply opens the contact form; Telegram swaps the required field.
      const reply = page.locator("[data-reply]").first();
      if ((await reply.count()) > 0) {
        await reply.click();
        const form = page.locator("form.v2-reply:visible").first();
        await expect(form.locator('input[name="email"]')).toBeVisible();
        await form.locator('input[value="telegram"]').check();
        await expect(form.locator('input[name="email"]')).toBeHidden();
        await expect(form.locator('input[name="telegram"]')).toBeVisible();
        await expect(form.locator('input[name="email"]')).toBeDisabled();
      }
    }
    // New entry: every required field is marked; the Telegram box swaps email.
    const form = page.locator('form[data-form-name="board-new-post"]');
    for (const id of ["bn-event_id", "bn-city", "bn-nickname", "bn-email"]) {
      await expect(page.locator(`label[for="${id}"] .req-mark`)).toHaveCount(1);
    }
    await form.locator("[data-post-tg]").check();
    await expect(form.locator("#bn-email")).toBeDisabled();
    await expect(form.locator("#bn-telegram")).toBeVisible();
    await form.locator("[data-post-tg]").uncheck();
    const options = form.locator("#bn-event_id option");
    test.skip((await options.count()) < 2, "no upcoming events to post on");
    const eventID = await options.nth(1).getAttribute("value");
    await form.locator("#bn-category").selectOption("sleep");
    await form.locator("#bn-dir").selectOption("request");
    await form.locator("#bn-event_id").selectOption(eventID || "");
    await form.locator("#bn-city").fill("Teststadt");
    await form.locator("#bn-nickname").fill("e2e-v2");
    await form.locator("#bn-email").fill("e2e-v2-board@example.invalid");
    await expect(form.locator('input[name="_form_token"]')).not.toHaveValue("");
    await form.locator('button[type="submit"]').click();
    // The per-event handler answers on the event page.
    await expect(page).toHaveURL(new RegExp(`/events/${eventID}(\\?|#|$)`));
  });
});
