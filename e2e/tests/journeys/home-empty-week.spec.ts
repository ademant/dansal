import { test, expect } from "@playwright/test";

// #2098: with no event in the current week, autoAdvanceToNextEventWeek moved
// the shown week into the future, renderWeek asked for a past load of a
// future range, that resolved as a no-op but still re-rendered, and the
// re-render asked again -- an endless microtask loop. The page never fired
// `load` and the tab's memory grew until the browser (or the CI runner)
// died. A fresh database, as in CI's @public-smoke jobs, hit it on the very
// first test.
//
// The test removes every server-rendered event row and answers the page's
// background fetches with "nothing", so it reproduces the empty instance
// on any test target regardless of its data.
test.describe("Home page without events in the current week (#2098)", () => {
  test("loads and stays responsive", { tag: "@public-smoke" }, async ({ browser }) => {
    const context = await browser.newContext({ storageState: { cookies: [], origins: [] } });
    const page = await context.newPage();
    await page.route(
      (url) => url.pathname === "/",
      async (route) => {
        const resp = await route.fetch();
        const html = (await resp.text()).replace(
          /<tbody id="event-tbody">[\s\S]*?<\/tbody>/,
          '<tbody id="event-tbody"></tbody>'
        );
        await route.fulfill({ response: resp, body: html });
      }
    );
    const empty = { rows_html: "", geo: [], total: 0, done: true };
    await page.route(/\/events-(more|past)\?/, (route) =>
      route.fulfill({ contentType: "application/json", body: JSON.stringify(empty) })
    );
    const errors: string[] = [];
    page.on("pageerror", (e) => errors.push(e.message.slice(0, 160)));

    // Before the fix this never resolved (the test timed out after 90 s).
    await page.goto("/", { waitUntil: "load", timeout: 20_000 });
    // The main thread must be free again, not just past `load`.
    const started = Date.now();
    await page.evaluate(() => new Promise((r) => setTimeout(r, 0)));
    expect(Date.now() - started).toBeLessThan(2_000);
    expect(errors, errors.join("\n")).toEqual([]);
    await context.close();
  });
});
