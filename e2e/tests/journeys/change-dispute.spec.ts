// #2439: a change in a venue's change log is reported as wrong by another
// member of the venue's organization; the person who made the change gets
// the notice (mail on dev), sees the yellow "reported as wrong" line and
// closes the report, after which the reporter is told and the mark is gone.
import { test, expect } from "../../helpers/fixtures";
import { getTokenFromCookie, apiPost, loginViaApi, createUser, addOrgMember } from "../../helpers/seed";
import { recordCreated } from "../../helpers/cleanup";
import { skipWithoutMailbox } from "../../helpers/mailguard";
import { clearMailbox, waitForMail } from "../../helpers/mailbox";

const API_BASE = process.env.API_URL ?? "http://localhost:8000";

test.describe("disputed changes", () => {
  test("report a wrong change, notify the editor, resolve it", async ({ page, browser }) => {
    skipWithoutMailbox();
    const stamp = Date.now();
    const adminToken = await getTokenFromCookie(page);

    const org = await apiPost(page, "/api/v1/organizations", adminToken, { name: `E2E Dispute Org ${stamp}` });
    const orgId = (Array.isArray(org) ? org[0] : org).id as number;
    recordCreated("organisation", orgId);
    const created = await apiPost(page, "/api/v1/locations", adminToken, {
      location: `E2E Dispute Hall ${stamp}`,
      town: "Rightville",
      organization_ids: [orgId],
    });
    const locId = (Array.isArray(created) ? created[0] : created).location.id as number;
    recordCreated("location", locId);

    const editorEmail = `e2e-dispute-editor-${stamp}@example.com`;
    const reporterEmail = `e2e-dispute-reporter-${stamp}@example.com`;
    const password = "Jt7vKq2mXw9pRb4N";
    for (const email of [editorEmail, reporterEmail]) {
      createUser(email, password, "user");
      recordCreated("user", 0, email);
      addOrgMember(orgId, email);
    }
    const editor = await loginViaApi(browser, editorEmail, password);
    const reporter = await loginViaApi(browser, reporterEmail, password);
    try {
      // The editor makes the change that will be reported.
      const patch = await editor.page.request.fetch(`${API_BASE}/api/v1/locations/${locId}`, {
        method: "PATCH",
        headers: { "Content-Type": "application/merge-patch+json", Authorization: `Bearer ${editor.token}` },
        data: JSON.stringify({ town: "Wrongtown" }),
      });
      expect(patch.ok()).toBeTruthy();

      // The reporter reports it from the change list.
      await reporter.page.goto(`/admin/locations/${locId}/edit`);
      const history = reporter.page.locator("#sec-history");
      if (!(await history.evaluate((d) => (d as HTMLDetailsElement).open))) {
        await history.locator("> summary").click();
      }
      const entry = history.locator(".eh-list > li").first();
      await entry.locator("details.eh-dispute > summary").click();
      await entry.locator("textarea[name=message]").fill(`The town is Rightville (${stamp}).`);
      clearMailbox();
      await entry.locator("details.eh-dispute button[type=submit]").click();
      await reporter.page.waitForURL(/dispute=sent/);
      await expect(reporter.page.locator(".disputed-line")).toBeVisible();

      // Only the editor is notified, with the message and the edit link.
      const mail = await waitForMail(new RegExp(`To: ${editorEmail}[\\s\\S]*?${stamp}[\\s\\S]*?/admin/locations/${locId}/edit`));
      expect(mail[0]).not.toContain(`To: ${reporterEmail}`);

      // The editor sees the mark and the message, and closes the report.
      await editor.page.goto(`/admin/locations/${locId}/edit`);
      await expect(editor.page.locator(".disputed-line")).toBeVisible();
      await expect(editor.page.locator(".eh-dispute-text")).toContainText(`${stamp}`);
      clearMailbox();
      await editor.page.locator(".eh-close button[value=resolved]").click();
      await editor.page.waitForURL(/dispute=closed/);
      await expect(editor.page.locator(".disputed-line")).toHaveCount(0);
      await expect(editor.page.locator(".eh-dispute-closed")).toBeVisible();

      // The reporter is told once.
      await waitForMail(new RegExp(`To: ${reporterEmail}[\\s\\S]*?/admin/locations/${locId}/edit`));

      // Visitors (no login) never reach the change list or the marks.
      const anon = await browser.newContext({ storageState: { cookies: [], origins: [] } });
      const resp = await anon.request.get(`${API_BASE}/api/v1/change-disputes`);
      expect(resp.status()).toBe(401);
      await anon.close();
    } finally {
      await editor.context.close();
      await reporter.context.close();
    }
  });
});
