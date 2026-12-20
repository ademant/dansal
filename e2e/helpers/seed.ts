import { execSync } from "child_process";
import { APIResponse, Browser, BrowserContext, Page } from "@playwright/test";
import { recordCreated } from "./cleanup";
import {
  ADMIN,
  EDITOR,
  VIEWER,
  ORG,
  LOCATION,
  MUSICIAN,
  INSTRUCTOR,
  EVENT_DATE_MIN_DAYS,
  EVENT_DATE_MAX_DAYS,
  seedEvents,
  seedTimetable,
  randomFutureDate,
  isoDateTime,
  titleWithDate,
} from "../fixtures/data";

// The index page renders only the soonest ~100 published future events
// (cmd/dansal_web/frontend.go's indexHandler). A static day-range guess for
// "future" would silently go stale as a shared/pre-filled database (e.g.
// the persistent dev instance) accumulates more events over time — so this
// looks at what's actually there and picks a day count comfortably inside
// however many of the *next* INDEX_EVENT_CAP events are already scheduled.
const INDEX_EVENT_CAP = 100;
const INDEX_SAFETY_MARGIN = 40; // stay clear of the cap even mid-run

const API_BASE = process.env.API_URL ?? "http://localhost:8000";
const BASE_URL = process.env.BASE_URL ?? "http://localhost:8080";
const ADMIN_CLI = process.env.ADMIN_CLI ?? "dansal_admin";
const ADMIN_SOCKET =
  process.env.ADMIN_SOCKET ?? "/var/lib/dansal/dev/dansal.sock";
const SUDO = process.env.ADMIN_NO_SUDO === "1" ? "" : "sudo -n ";

// Runs the admin CLI. A failure rethrows with the CLI's stderr in the message:
// execSync's own message is only "spawnSync ... ETIMEDOUT" or "exit status 1",
// which hides what the CLI actually said.
function cli(args: string): string {
  const cmd = `${SUDO}${ADMIN_CLI} --socket ${ADMIN_SOCKET} ${args}`;
  try {
    return execSync(cmd, { encoding: "utf-8", timeout: 30_000, stdio: ["ignore", "pipe", "pipe"] }).trim();
  } catch (err: any) {
    const stderr = String(err?.stderr ?? "").trim();
    const reason = err?.code ? ` (${err.code})` : ` (exit ${err?.status ?? "?"})`;
    throw new Error(
      `admin CLI failed${reason}: ${args.split(" ")[0]}\n  ${stderr || err?.message || "no output"}`,
    );
  }
}

function extractUserId(output: string): number {
  const m = output.match(/id=(\d+)/);
  if (!m) throw new Error(`Cannot extract user ID from: ${output}`);
  return parseInt(m[1], 10);
}

// Look up an existing user's ID from `list-users` table output; -1 if absent.
function findExistingUserId(email: string): number {
  const out = cli("list-users");
  for (const line of out.split("\n")) {
    const cols = line.trim().split(/\s+/);
    if (cols.includes(email) && /^\d+$/.test(cols[0])) {
      return parseInt(cols[0], 10);
    }
  }
  return -1;
}

// Exported so specs needing a one-off dedicated user (e.g. TOTP/magic-link
// coverage, #1262) can create one directly rather than going through
// createUsers()'s hardcoded ADMIN/EDITOR/VIEWER trio.
export function createUser(email: string, password: string, role: string): number {
  try {
    const out = cli(
      `create-user --email ${email} --password "${password}" --role ${role}`
    );
    return extractUserId(out);
  } catch (e) {
    const msg = String(e);
    if (msg.includes("already exists")) {
      const id = findExistingUserId(email);
      if (id !== -1) return id;
    }
    throw e;
  }
}

// Deletes a user (dansal_admin delete-user); a no-op if it doesn't exist.
// Lets a spec start from a known-clean fixture account — e.g. auth-totp.spec.ts
// wipes its dedicated user first so an earlier interrupted run that left
// TOTP enabled (no cleanup ran) can't lock the next run out at loginViaApi.
export function deleteUser(email: string): void {
  try {
    cli(`delete-user --email ${email}`);
  } catch (e) {
    if (!String(e).includes("not found")) throw e;
  }
}

// Mints a one-time passwordless login token for a user via the local admin
// socket (`dansal_admin magic-link`) and returns just the token. Admin-role
// accounts can no longer log in with a password (#1495, cmd/dansal/auth.go),
// and the public /magic flow requires a verified email, so global-setup uses
// this admin-channel link to establish the suite's admin session instead.
// The URL returned by the API is built from its own base_url (which may be a
// different origin than the web frontend), so only the token path is used.
export function adminMagicLinkToken(email: string): string {
  const out = cli(`magic-link --email ${email}`);
  const m = out.match(/\/login\/magic\/([A-Za-z0-9_-]+)/);
  if (!m) throw new Error(`Cannot extract magic-login token from: ${out}`);
  return m[1];
}

// Adds an existing user to an org (dansal_admin add-member), the same
// membership a real org invite/registration would grant — used by specs
// exercising org-member-scoped approval flows (e.g. feed-suggestion
// approval, suggest-feed.spec.ts) that need a non-admin member without
// going through the full invite/registration UI just to seed one.
export function addOrgMember(orgId: number, email: string): void {
  cli(`add-member --org-id ${orgId} --email ${email}`);
}

export interface SeedResult {
  adminId: number;
  editorId: number;
  viewerId: number;
  orgId: number;
  locationId: number;
  eventIds: number[];
  eventTitles: string[];
  musicianId: number;
  instructorId: number;
}

export function createUsers(): {
  adminId: number;
  editorId: number;
  viewerId: number;
} {
  return {
    adminId: createUser(ADMIN.email, ADMIN.password, "admin"),
    editorId: createUser(EDITOR.email, EDITOR.password, "publisher"),
    viewerId: createUser(VIEWER.email, VIEWER.password, "user"),
  };
}

export async function loginAs(
  page: Page,
  email: string,
  password: string
): Promise<void> {
  await page.goto("/login");
  await page.fill("#identifier", email);
  await page.fill("#password", password);
  // Kept (#2144): the login token's minimum age is only 100 ms (auth.go
  // loginMinAge), but this second-login path is fragile (e2e-testing skill);
  // not shortened without a run proving it.
  await page.waitForTimeout(3500);
  await page.click("#btn-login");
  // A generous margin: under a heavily loaded dev instance (many
  // concurrent test/build processes) the native form POST + 303 redirect
  // can take noticeably longer than a quiet instance would need.
  await page.waitForURL((url) => !url.pathname.startsWith("/login"), {
    timeout: 30_000,
  });
}

// loginViaApi logs a *second* (non-admin) role into a fresh context/page
// without ever touching the real /login form. loginAs() (the form) has
// reproducibly hung indefinitely for a second login inside a test — root
// cause never found (the login page itself is fine when checked manually;
// global-setup's own one real admin login always works) — so route around
// it entirely: log in through the raw API and inject the resulting token
// as the dsw_token cookie directly.
//
// Takes `browser`, not an already-created context, and always creates its
// own context here with an *explicit* empty storageState — this matters:
// playwright.config.ts's use.storageState (AUTH_FILE, the admin's saved
// session) is a per-project default that browser.newContext() silently
// inherits unless every key is overridden, including from a plain
// `browser.newContext({ baseURL: ... })` call that never mentions
// storageState at all. Such a context starts with the admin's already-
// *signed* dsw_user cookie present and valid — and authRefreshMiddleware
// (cmd/dansal_web/session.go) only ever re-derives dsw_user when none is
// already present, so it never looks at the dsw_token this function sets
// at all. The result isn't a login failure you'd notice — every request
// silently succeeds, just as admin, regardless of whose token is in
// dsw_token (confirmed happening: an admin-only POST returned 200 instead
// of the expected 403 for a "viewer" context built this way). Passing an
// explicit empty storageState is what makes injecting only dsw_token
// sufficient — with no dsw_user at all, authRefreshMiddleware's condition
// is met and it re-derives the session from dsw_token on the next request,
// exactly as intended.
export async function loginViaApi(
  browser: Browser,
  email: string,
  password: string
): Promise<{ context: BrowserContext; page: Page; token: string }> {
  const context = await browser.newContext({
    baseURL: BASE_URL,
    storageState: { cookies: [], origins: [] },
  });
  const page = await context.newPage();
  const resp = await page.request.fetch(`${API_BASE}/api/v1/login`, {
    method: "POST",
    headers: { "Content-Type": "application/json" },
    data: JSON.stringify({ email, password }),
  });
  const body = await resp.json();
  if (!body.token) {
    throw new Error(`loginViaApi: no token in response for ${email}: ${JSON.stringify(body)}`);
  }
  await context.addCookies([{ name: "dsw_token", value: body.token, url: BASE_URL }]);
  return { context, page, token: body.token as string };
}

export async function getTokenFromCookie(page: Page): Promise<string> {
  const cookies = await page.context().cookies();
  const tok = cookies.find((c) => c.name === "dsw_token");
  return tok?.value ?? "";
}

// Opens the admin events list narrowed to the day around one event.
// /admin/events?include_past=1 alone returns the whole table sorted
// oldest-first, capped at 1000 rows (apiListLimit) — and the shared dev DB
// keeps accumulating fixture events across runs, so past ~1000 the newest
// (i.e. freshly created) events silently fall off the end and their
// tr[data-evt-id] row never renders (#1348). Bounding by date keeps the
// row inside the window no matter how large the table grows. The +/-1 day
// margin sidesteps UTC-vs-local day-boundary questions.
export async function gotoAdminEventsFor(page: Page, eventId: number): Promise<void> {
  const token = await getTokenFromCookie(page);
  const resp = await page.request.fetch(`${API_BASE}/api/v1/events/${eventId}`, {
    headers: { Authorization: `Bearer ${token}` },
  });
  const ev = await resp.json();
  const start = new Date(ev.start_time).getTime();
  const day = 24 * 60 * 60 * 1000;
  const iso = (ms: number) => new Date(ms).toISOString().slice(0, 10);
  await page.goto(
    `/admin/events?include_past=1&date_from=${iso(start - day)}&date_to=${iso(start + day)}`
  );
}

// Exported (not just used internally) so other fixture helpers — e.g.
// helpers/indexFixture.ts's ensureIndexWeekFixture() — can reuse the same
// request + auth + JSON-decode plumbing instead of hand-rolling it again.
export async function apiPost(
  page: Page,
  path: string,
  token: string,
  body: unknown
): Promise<any> {
  const resp = await page.request.fetch(`${API_BASE}${path}`, {
    method: "POST",
    headers: {
      "Content-Type": "application/json",
      Authorization: `Bearer ${token}`,
    },
    data: JSON.stringify(body),
  });
  return jsonOrThrow(resp, "POST", path);
}

export async function apiGet(page: Page, path: string): Promise<any> {
  const resp = await page.request.fetch(`${API_BASE}${path}`, {
    method: "GET",
  });
  return jsonOrThrow(resp, "GET", path);
}

// jsonOrThrow (#1423): a rejected seed call (e.g. 429 from the per-account
// mutation limit) used to surface later as an unrelated
// "Cannot read properties of undefined" — fail right here with the reason.
async function jsonOrThrow(resp: APIResponse, method: string, path: string): Promise<any> {
  if (!resp.ok()) {
    const body = (await resp.text().catch(() => "")).slice(0, 500);
    throw new Error(`${method} ${path} → ${resp.status()}: ${body}`);
  }
  return resp.json();
}

// seedOrg reuses an existing "Bal Test Association" org rather than creating
// a fresh one every run — organizations aren't deduped server-side, so
// against a pre-filled/persistent database (e.g. the shared dev instance)
// repeated runs would otherwise pile up same-named orgs and make
// create-event.spec.ts's label-based <select> pick ambiguous.
//
// Parallel workers can race: both see an empty list and both POST simultaneously.
// The second POST gets a UNIQUE constraint violation (409 after #1777, 500
// before). Either way, retry the GET to find the now-existing org.
export async function seedOrg(page: Page, token: string): Promise<number> {
  const existing = await apiGet(page, "/api/v1/organizations");
  const found = Array.isArray(existing)
    ? existing.find((o: any) => o.name === ORG.name)
    : undefined;
  if (found) return found.id;
  try {
    const data = await apiPost(page, "/api/v1/organizations", token, ORG);
    return data.id;
  } catch {
    // Race: another worker created the org between our GET and POST.
    const retry = await apiGet(page, "/api/v1/organizations");
    const found2 = Array.isArray(retry)
      ? retry.find((o: any) => o.name === ORG.name)
      : undefined;
    if (found2) return found2.id;
    throw new Error(`seedOrg: POST failed and '${ORG.name}' not found on retry`);
  }
}

// seedLocation creates a fresh location every run, with the fixture's
// lat/lon jittered by a small random offset. Two things need this to NOT
// just reuse one shared row (unlike seedOrg/createUser):
//  1. locations.geohash carries a UNIQUE index (cmd/dansal/locations.go) —
//     POSTing the fixture's exact fixed coordinates twice 500s once a prior
//     run has already created that geohash.
//  2. A shared location_id would defeat the whole point of seedEvents'
//     randomized dates: dansal's dedup tier 3 matches on
//     location_id + start_time ±3h with NO title check (see
//     cmd/dansal/dedup.go), so two runs landing on the same day at the same
//     *shared* location would silently get merged into one event — which is
//     exactly what happened before this fix (timetable.spec.ts read back
//     timetable-management.spec.ts's replaced entries because both runs'
//     "Bal de Testville" picked the same location + a close enough time).
// A precision-7 geohash cell is only ~150m across, so a small jitter isn't
// enough margin against the birthday paradox once dozens of prior runs
// have already scattered locations nearby (confirmed in practice: a ~1km
// jitter started colliding after ~50 runs in one session). ~0.5° (~50km)
// keeps thousands of distinct cells in play while still reading as "the
// same general area" for anything the specs assert on.
function jitteredLocation() {
  const jitter = () => (Math.random() - 0.5) * 1.0;
  return {
    ...LOCATION,
    latitude: LOCATION.latitude + jitter(),
    longitude: LOCATION.longitude + jitter(),
  };
}

// overrides: e.g. a unique location/short_name, for a test that has to find
// its own venue by name on a shared DB where every seeded venue is otherwise
// named LOCATION.location / LOCATION.short_name.
export async function seedLocation(
  page: Page,
  token: string,
  overrides: Record<string, unknown> = {}
): Promise<number> {
  // POST /api/v1/locations always responds with an array of
  // {location, similar_locations} wrappers (it accepts bulk request
  // bodies too) — never a flat object with .id at the top level, even for
  // a single-location request.
  const data = await apiPost(page, "/api/v1/locations", token, { ...jitteredLocation(), ...overrides });
  const id: number = data[0].location.id;
  recordCreated("location", id);
  return id;
}

// safeMaxDaysOut looks at the database's actual published-future-event
// density and returns a days-out bound that keeps a newly seeded event
// inside the index page's top-INDEX_EVENT_CAP soonest-events window, so
// discover.spec.ts's event-table assertions find it regardless of how much
// other data the (shared/pre-filled) instance already has scheduled soon.
async function safeMaxDaysOut(page: Page): Promise<number> {
  const events = await apiGet(page, "/api/v1/events?limit=1000");
  if (!Array.isArray(events)) return EVENT_DATE_MAX_DAYS;
  const now = Date.now();
  const futureMs = events
    .map((e: any) => (e.start_time ? new Date(e.start_time).getTime() : NaN))
    .filter((t: number) => !isNaN(t) && t > now)
    .sort((a: number, b: number) => a - b);
  const idx = Math.max(0, INDEX_EVENT_CAP - INDEX_SAFETY_MARGIN - 1);
  const cutoffMs =
    futureMs.length > idx
      ? futureMs[idx]
      : now + EVENT_DATE_MAX_DAYS * 86_400_000;
  const days = Math.floor((cutoffMs - now) / 86_400_000);
  return Math.max(EVENT_DATE_MIN_DAYS + 2, Math.min(days, EVENT_DATE_MAX_DAYS));
}

export interface SeededEvent {
  id: number;
  title: string;
}

export async function seedEventsAndTimetable(
  page: Page,
  token: string,
  orgId: number,
  locationId: number
): Promise<SeededEvent[]> {
  const maxDays = await safeMaxDaysOut(page);
  const payloads = seedEvents(orgId, locationId, maxDays);
  const events: SeededEvent[] = [];
  for (const payload of payloads) {
    const data = await apiPost(page, "/api/v1/events", token, payload);
    const created = Array.isArray(data) ? data[0] : data;
    events.push({ id: created?.id, title: created?.title ?? payload.title });
    recordCreated("event", created?.id);
  }
  if (events.length > 0) {
    const tt = seedTimetable(events[0].id);
    // PUT (replace) rather than POST (append): belt-and-suspenders against
    // timetable accumulation if dedup somehow still merges two runs' events —
    // PUT resets the timetable to exactly the 3 seed entries (#1207).
    await page.request.fetch(
      `${API_BASE}/api/v1/events/${events[0].id}/timetable`,
      {
        method: "PUT",
        headers: {
          "Content-Type": "application/json",
          Authorization: `Bearer ${token}`,
        },
        data: JSON.stringify(tt),
      }
    );
  }
  return events;
}

// seedFestival creates one published, festival-tagged event at the seeded
// location (which has coordinates), so /festivals has a map to build on a
// fresh database (#2081). Returns the event id and the year it falls in:
// /festivals shows the current year by default, and a date a few weeks out
// can already be next year.
export async function seedFestival(
  page: Page,
  token: string,
  orgId: number,
  locationId: number
): Promise<{ id: number; year: number }> {
  const date = randomFutureDate(EVENT_DATE_MIN_DAYS, EVENT_DATE_MAX_DAYS);
  const nonce = Math.random().toString(36).slice(2, 6);
  const data = await apiPost(page, "/api/v1/events", token, {
    title: titleWithDate("Festival de Testville", date) + ` [${nonce}]`,
    description: "Un festival test sur deux jours.",
    start_time: isoDateTime(date, 10, 0),
    end_time: isoDateTime(date, 23, 0),
    tags: ["festival"],
    organization_id: orgId,
    location_id: locationId,
  });
  const created = Array.isArray(data) ? data[0] : data;
  recordCreated("event", created?.id);
  return { id: created?.id, year: date.getFullYear() };
}

export async function seedMusician(
  page: Page,
  token: string
): Promise<number> {
  // Unlike instructors, POST /api/v1/musicians always responds with an
  // array of created musicians (it accepts bulk request bodies too) — same
  // wrapper shape as /api/v1/locations. A flat data.id here is always
  // undefined, which was the actual cause of the WCAG sweep hitting
  // /musicians/undefined (#1195 item 4): not a broken template, a broken
  // seed helper.
  const data = await apiPost(page, "/api/v1/musicians", token, MUSICIAN);
  recordCreated("musician", data[0].id);
  return data[0].id;
}

export async function seedInstructor(
  page: Page,
  token: string
): Promise<number> {
  const data = await apiPost(page, "/api/v1/instructors", token, INSTRUCTOR);
  recordCreated("instructor", data.id);
  return data.id;
}

export async function fullSeed(page: Page): Promise<SeedResult> {
  const users = createUsers();
  // No login here (#1252) — `page`'s context is expected to already carry
  // the admin session, either via playwright.config.ts's use.storageState
  // (the `page` fixture) or an explicit
  // browser.newContext({ storageState: AUTH_FILE }) (a beforeAll's
  // setupPage). Both load global-setup.ts's one real login instead of each
  // fullSeed() call submitting the form itself.
  const token = await getTokenFromCookie(page);
  const orgId = await seedOrg(page, token);
  const locationId = await seedLocation(page, token);
  const events = await seedEventsAndTimetable(page, token, orgId, locationId);
  const musicianId = await seedMusician(page, token);
  const instructorId = await seedInstructor(page, token);
  return {
    adminId: users.adminId,
    editorId: users.editorId,
    viewerId: users.viewerId,
    orgId,
    locationId,
    eventIds: events.map((e) => e.id),
    eventTitles: events.map((e) => e.title),
    musicianId,
    instructorId,
  };
}
