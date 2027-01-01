---
name: e2e-testing
description: Write/run/debug dansal Playwright e2e specs (e2e/tests/journeys/*.spec.ts) against dev or a scratch instance; seeding fixtures, second-user login, mailbox/token/throttle issues on public forms, mobile drawers, flaky/hanging tests. Also use for one-off curl verification on a scratch instance.
---

# Playwright e2e (e2e/)

RUN AGAINST dev (code under test must already be deployed to dev)
```bash
cd e2e; . bin/node-env.sh   # node >= e2e/.nvmrc from PATH, else nvm ($NVM_DIR, $XDG_CONFIG_HOME/nvm, ~/.config/nvm, ~/.nvm); fails with what it checked
export BASE_URL=https://dev.balfolk.jetzt API_URL=http://127.0.0.1:8000
export ADMIN_CLI=/usr/lib/dansal/dev/dansal_admin ADMIN_SOCKET=/var/lib/dansal/dev/dansal.sock
export DANSAL_MAIL_FILE=/var/lib/dansal-e2e-mail/dansal-e2e-mail.mbox   # NOT the helper default (/tmp; unit has PrivateTmp)
npx playwright test tests/journeys/<f>.spec.ts --project=desktop --reporter=line --workers=1   # retries: config default 1; never --retries=0
```
- Always run BOTH `--project=desktop` and `--project=mobile` (Pixel 7). One-project pass = not done.
- Runs take 15–60 s → `run_in_background`. Stderr `error: email already exists` = noise.
- Admin session: global setup reuses `.auth/admin.json` while `GET /api/v1/me` accepts its token and >3 h remain; else magic-link login, 3 attempts (`[global-setup] …` lines). Force a fresh login: delete `.auth/admin.json`.

FULL SUITE (background, dev)
```bash
scripts/e2e-dev-background.sh --shuffle            # whole suite, 1 playwright call per spec, ~1 h
scripts/e2e-dev-background.sh --smoke              # after a dev deploy
scripts/e2e-dev-background.sh --shuffle=SEED <spec…>   # replay an order / rerun selected specs
scripts/e2e-dev-background.sh --status             # active run (spec N/M) + last finished run
kill "$(cat e2e/full-run.pid)"                     # stop
```
- Per run `<stamp>` in `e2e/runs/`: `<stamp>.log` (`e2e/full-run.log` → latest), `<stamp>.failures.jsonl` (1 line/test: project, title, `outcome` failed|flaky, `cause`, `error`, `error_id`; global-setup failure = project `setup`, `spec`, cause infrastructure), `<stamp>/<spec>/` = test-results copy (trace/screenshot/video) of each spec file whose playwright call exited ≠ 0 (hard failure or setup failure; flaky-only specs get none).
- `runs/index.jsonl`: 1 line per finished run — counts, `failed_tests` (hard only, incl. setup failures), `flaky_tests`, `setup_failed` (spec files where global setup failed → 0 tests ran; not in the passed/failed counts), `causes`, `failures`, `new_failures`/`fixed` vs previous run, `artifacts` dir.

CHECK LAST RUN
- Start with `--status`; it reads the same index.jsonl line. Hard failure = still failing after the retry; flaky = failed, then passed.
- `e2e/test-results/` (`.last-run.json`, `analysis.json`) = LAST SPEC FILE only → can say "passed" despite exit 1. Ignore for full runs; use `runs/<stamp>/<spec>/`.
- Trace: `npx playwright show-trace e2e/runs/<stamp>/<spec>/<test-dir>/trace.zip`.
- Global-setup failure (admin login timed out after 3 attempts) → listed under "global setup failed" in `--status` / `setup_failed`; counts toward the 3-infrastructure-failures abort. Fewer passed than usual (~390–450) without it → check the log.
- More error detail: `grep -nE '^\s+(Error|Test timeout)|^\s+> [0-9]+ \|' e2e/full-run.log`
- Recurring patterns (Dec 2026, causes unconfirmed): timeouts with no assertion (API poll / `waitForURL` after save / `loadAllRows`) → suspect dev slowness first; `L is not defined` / `L.markerClusterGroup is not a function` / `initDateRangePicker is not defined` on public pages → suspected script load-order race. Map fixtures: the home map shows today's already-ended events (date-based); the API default (`end_time >= now`) does not → fixture queries need `include_past=true` (#2072).

CI (GitHub Actions, `e2e.yml`)
- PRs and pushes to main: smoke only (`@smoke` on desktop, `@public-smoke` on firefox/webkit/webkit-iphone). Full suite (every journey on desktop+mobile, WCAG sweep): release tags (gates the release, see release skill), nightly 03:00 UTC, manual `gh workflow run e2e.yml --ref <branch> -f suite=full`. A spec change is only really tested in CI by a full run.
- CI instance config is patched in `e2e.yml` (both jobs): `rate_limit` 1000, `account_mutation_rate_limit` 600, `login_rate_limit` 600 (#2128) in config.yaml; `user_rate_limit_global` 2000 + create/edit `user_rate_limits` 600 in web.yaml (#2173). A new limiter that the suite can hit → raise it there too (sed + `grep -q` check).
- Why a CI run failed: `scripts/ci-failures.sh <run-id|tag|branch> [workflow]` (tests still failing after retry + their errors).
- Weekday-dependent fixtures: `ensureIndexWeekFixture` puts the far/nearby events on later days late in the week (Fri–Sun); in the full suite they are then beyond the first 100 upcoming events and reach the page via load-more. A test that fails only Fri–Sun → suspect the load-more path (#2132).

SCRATCH INSTANCE (code not deployed to dev)
```bash
S=<scratch>; mkdir -p $S/images
go build -o $S/dansal ./cmd/dansal && go build -o $S/dansal_web ./cmd/dansal_web && go build -o $S/dansal_admin ./cmd/dansal_admin
cp packaging/{config,web,webmin}.yaml $S/
sed -i -e 's|^  port: 8000|  port: 18000|' -e 's|^  listen: "127.0.0.1:8000"|  listen: "127.0.0.1:18000"|' \
  -e "s|/var/lib/dansal/calendar.db|$S/calendar.db|" -e "s|/var/lib/dansal/images|$S/images|" \
  -e "s|/var/lib/dansal/dansal.sock|$S/dansal.sock|" -e "s|/var/lib/dansal/backups|$S/backups|" \
  -e 's|^  base_url: ""|  base_url: "http://localhost:18080"|' $S/config.yaml
sed -i -e 's|^listen: "127.0.0.1:8080"|listen: "127.0.0.1:18080"|' -e 's|^domain: "events.example.com"|domain: "localhost"|' \
  -e 's|^dansal_url: "http://127.0.0.1:8000"|dansal_url: "http://127.0.0.1:18000"|' -e "s|/var/lib/dansal-web/web.db|$S/web.db|" $S/web.yaml
printf '%s\n' 'user_rate_limit_global: 2000' 'user_rate_limits:' '  admin_events_create: 600' '  admin_events_edit: 600' '  admin_orgs_create: 600' '  admin_orgs_edit: 600' '  admin_musicians_create: 600' '  admin_musicians_edit: 600' '  admin_instructors_create: 600' '  admin_locations_new: 600' '  admin_locations_edit: 600' >> $S/web.yaml
sed -i -e 's|^  rate_limit: 100$|  rate_limit: 1000\n  suggest_rate_limit: 1000\n  suggest_preview_rate_limit: 1000|' \
  -e 's|^  login_rate_limit: 5|  login_rate_limit: 600|' -e 's|^  account_mutation_rate_limit: 0|  account_mutation_rate_limit: 600|' $S/config.yaml
printf '#!/bin/sh\n{ echo "From e2e $(date)"; cat; echo; } >> %s/mail.mbox\n' $S > $S/fake-sendmail; chmod +x $S/fake-sendmail
echo "smtp_sendmail: \"$S/fake-sendmail\"" >> $S/web.yaml   # /events/suggest is 404 without mail or Telegram (suggestAvailable)
cd $S && (nohup ./dansal -config config.yaml > api.log 2>&1 & echo $! > api.pid); sleep 2; (nohup ./dansal_web -config web.yaml > web.log 2>&1 & echo $! > web.pid)
$S/dansal_admin --socket $S/dansal.sock create-user --email admin@example.com --password '<long, not breached>' --role admin   # password only satisfies the policy; it is never used for login
export BASE_URL=http://localhost:18080 API_URL=http://localhost:18000 ADMIN_CLI=$S/dansal_admin ADMIN_SOCKET=$S/dansal.sock ADMIN_NO_SUDO=1 AUTH_FILE=$S/admin.json DANSAL_MAIL_FILE=$S/mail.mbox
```
- Admin password login is disabled: the suite's global setup logs in by magic link through `ADMIN_CLI`. Own `AUTH_FILE` per instance, so dev's `.auth/admin.json` stays valid. For curl, take `dsw_token` from that file after a run.
- API mail (`smtp.sendmail` in config.yaml) makes the suggester email required (`email is required`): specs that POST `/api/v1/events/suggest` without `email` (venue-check) fail, while manage-link/per-address-cap specs (suggest-wizard lifecycle, #1468) need it. Pick per run; say which failed for that reason.
- Known scratch-only failures (also on main, Dec 2026): form-checks #2206 (venue picker empty for the seeded venue) and the org-form #2199 test on mobile. Compare with a `main` build (`git worktree add`, same instance) before blaming the branch.
- Logs: the services write to the journal, not stderr — web.log/api.log stay empty; check log lines in Go tests (`logtest.Capture`).
- Use `localhost` not 127.0.0.1 (origin must equal web.yaml `domain`; else bare "Forbidden" on POSTs).
- API `base_url` = the WEB address (`:18080`): it is the passkey origin; with the API's own port every passkey registration answers 400 (auth-passkey.spec.ts, #2384).
- Target needs `rate_limit: 1000`, `account_mutation_rate_limit: 600` and `login_rate_limit: 600` in config.yaml, the web form limits in web.yaml (both in e2e/README.md), fake-sendmail mbox for mail specs. A bare "Rate limit exceeded. Please slow down." page = dansal-web's per-user form limiter.
- Stop by PID (`pgrep -af`, `kill`); NEVER `pkill -f <path>` (matches the tool's own shell → exit 144).
- `sudo -n` allowed only for `/usr/lib/dansal/dev/dansal_admin` → other binaries need `ADMIN_NO_SUDO=1`.
- Single request/response question → curl on scratch instance. Multi-step journey or permanent regression → spec.
- A wizard spec timing out with "Test ended" on the first click: check the page exists (`curl -o /dev/null -w '%{http_code}' …/events/suggest`) before suspecting a JS hang.

AUTH
- Admin: suite logs in once (`global-setup.ts` → `.auth/admin.json` = `AUTH_FILE`); never `loginAs()` for admin.
- Second user: `const {context,page,token}=await loginViaApi(browser,email,pw)` (helpers/seed.ts). `loginAs()` form login hangs on a 2nd login (unresolved).
- NEVER build that context yourself with `browser.newContext({baseURL})`: it inherits admin storageState → signed admin `dsw_user` wins → requests silently run as admin (symptom: admin-only endpoint 200 instead of 403).
- Link tokens (suggestion, board, booking, verification) are hashes in the DB (#2432): take them from the mail or the API answer, never by SELECT.
- Anonymous API reads have no `updated_by`/`changed_by`/suggester fields (#2437); assert those with a token.
- API-only reads as a user: `Authorization: Bearer <token>`; `getTokenFromCookie(page)`.

FIXTURES
- Org/location: create via admin UI (`/admin/organizations/new` → `#name`, `#save-btn`; location `#location`, `#town` in `sec-address`), then look up id via API. Raw-API creates reach cached pickers and `/org/{slug}` within ~2 s since #2145 (list ETags; before: ~1 min, #1276). Helpers: `createOrg` (org-location-media.spec.ts), `openSection` (locations.spec.ts).
- dansal-web list caches (events, orgs, locations, musicians, tags, dances) = 2 s burst guard + ETag revalidation (#1423, #2145) → API-seeded data appears within ~2 s on deployed code ≥ #2145.
- Org pages with upcoming/recurring lists: use a fresh org, not `seed.orgId` (`GetAllEventsByOrg` returns the 100 oldest incl. past; shared org overflows).
- Names: `unique(name)` (`${name} ${Date.now()}`).
- Dedup applies to every create: same title ±3h no location → merged; same venue ±3h manual → both flagged for review (#1424). Space fixtures >3h or vary venue; to force/avoid a match control the signals. Flagged pairs land in admin review → delete them. Check: `GET /api/v1/events/{id}/duplicate-check`.
- Admin API create = published; unpublished → PATCH `{"is_published":false}` (merge-patch).
- Cleanup: events/orgs/locations may stay; suggestions/feed suggestions/flagged pairs MUST be deleted (`finally`, `deleteSuggestionsByTitle`). Helpers: `addOrgMember`, `deleteUser`, `gotoAdminEventsFor`.

API GOTCHAS
- PATCH needs `Content-Type: application/merge-patch+json` (else 415).
- `POST /events`, `/musicians` → array `[{…}]`; `POST /locations` → `[{location,similar_locations}]`. `const x=Array.isArray(b)?b[0]:b`.
- `apiPost`/`apiGet` throw on non-2xx with status+body.
- Times are RFC3339 strings: sort via `new Date(a).getTime()`; iCal has second precision → compare `Math.floor(ms/1000)`.
- Save that redirects to the same URL: `expect.poll` the API, not `waitForURL`.

FEED IMPORT TESTS: fetch path blocks localhost (SSRF) → upload instead:
```ts
await page.goto("/admin/events/import");
await page.locator("#file").setInputFiles({name:"feed.ics",mimeType:"text/calendar",buffer:Buffer.from(ics,"utf-8")});
await page.selectOption("#feed-type","ical");
await page.locator('form.import-form button[type="submit"]').click();
```
1 VEVENT → prefilled new-event form in-process (wait for field value, no URL change); ≥2 → preview table. Confirmed merge from preview updates start/end/description, NOT title.

PUBLIC FORMS (board, suggest wizard, booking)
- Form token min age 1 s (`consumeFormToken`): `await page.waitForTimeout(1100)` before final submit. Symptom: "Form data invalid".
- Throttles keyed on ip+UA (`publicThrottle` shared, `hasPendingSubmission`): anonymous context with unique UA per run:
  `browser.newContext({storageState:{cookies:[],origins:[]},userAgent:\`Mozilla/5.0 (E2E x ${Date.now()})\`})`
- `/api/v1/login` limiter (`login_rate_limit`, default 5/min per IP; 600 in CI): sliding, UA doesn't help. "Too many login attempts" → wait 70–90 s with NO login requests (probes refill it).
- Account mutation limiter self-clears in 60–90 s; burst of seed failures across specs is often this.
- Mail: `skipWithoutMailbox()` first; `waitForMailboxURL`/`waitForMail` return the FIRST match → `clearMailbox()` right before the triggering request.
- Client-only checks (chips/pickers/warnings): don't submit.

MOBILE
- Long-press drawers: don't simulate; set end state: `page.evaluate(()=>{document.body.classList.add("ms-active","actions-open"); …})` (copy classes from the template's `enterMultiSelect()`).
- Hidden checkboxes: `el.checked=true; el.dispatchEvent(new Event("change",{bubbles:true}))`.
- Desktop-only inline controls: branch on `.isVisible()` to the mobile quick-edit popup.
- Obstructed button in long table: `scrollIntoViewIfNeeded()` + `click({force:true})`.
- Section nav items TOGGLE; sections with data start open → open only if not visible (`openSection`).
- Date picker reopens on the previously selected month → step either direction (`showMonthOf`).
- `data-confirm` → `page.once("dialog",d=>d.accept())` before click.

TECHNIQUES
- Press a DISABLED button (blocked-Send reports, #2220): `locator.click()` waits for enabled → `page.mouse.click()` at its `boundingBox()` centre after `scrollIntoViewIfNeeded()`.
- `navigator.sendBeacon` bodies (Blob) are invisible to Playwright (`postData()` null): wrap `sendBeacon` in `page.addInitScript` and push `await data.text()` to a window array (form-blocked.spec.ts `recordBeacons`).
- Admin UI language is not English on every instance (default `de`): assert ids, classes, `data-*` (e.g. `data-fill-level`), not translated text.
- No `Math.random()` in request payloads or fixture data: CodeQL's `js/insecure-randomness` fails the PR's CodeQL check. Unique values from `Date.now()` (e.g. coordinate jitter `(Date.now() % 100000) / 1e6`). Legacy: `seed.ts` `jitteredLocation()` still uses it — CodeQL re-opens its alerts as new numbers whenever the flow into `apiPost` changes (#106/107 → #142/143, dismissed "used in tests"); when touching it, switch to `crypto.randomInt`/`Date.now()`.
