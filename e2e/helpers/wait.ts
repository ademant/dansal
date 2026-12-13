/**
 * #2144: wait for a condition instead of sleeping a fixed time. Options for
 * expect.poll — checked at once, then every second until `timeout`:
 *
 *   await expect.poll(() => apiValue(), everySecond(15_000)).toBe(42);
 *
 * UI state: prefer web-first assertions (toBeVisible, toHaveText, …), which
 * retry on their own. A fixed page.waitForTimeout stays only where nothing
 * observable exists (form-token minimum age, waiting for something NOT to
 * happen, input pacing) — with a comment saying which.
 */
export function everySecond(timeout = 15_000, message?: string) {
  return { intervals: [1_000], timeout, message };
}
