---
name: ui-audit
description: Run/analyse ui-audit (responsive layout auditor, Playwright) against dansal: public or signed-in runs, admin form runs, grouping findings into issues, telling real bugs from dansal-specific false positives, verify after a fix. Use when asked to audit layout/mobile, analyse .ui-audit results, or check a UI fix with a re-run.
---

# ui-audit for dansal

TOOL: `ui-audit` (pip, ~/.local/bin). Config `ui-audit.toml` (repo root; base_url dev, widths 320–1920, `mobile_below = 768` = touch emulation). Output `.ui-audit/<run>/` (gitignored): `report.json`, `index.html`, `shots/<route>__<state>__<width>[__annotated].png`, `semantic-review.md`.

RUN — `scripts/ui-audit-run.sh`
- `public [name]` anonymous; `auth [name]` signed in (crawl reaches /admin/*, /dashboard, /settings; max_routes 25); `forms [name]` signed in, admin new/edit forms (edit ids = first id of public API lists) + /settings + /events/suggest.
- `login` = interactive browser sign-in → `.ui-audit/auth.json` (mode 600). Holds a live session cookie: never read, print, commit or send it. Expired session → routes render /login; re-run `login`.
- `verify OLD NEW` after a fix. Env `BROWSERS=chromium,webkit` (Safari engine — matters for iOS), `EXTRA="--route /x --fast"`, `BASE_URL`.
- ~16 min per 25-route run. Run in background; build/deploy rules unchanged (audit hits the deployed dev instance, so a fix must be deployed to dev first — only when the user asks).

ANALYSE
1. `ui-audit show <run>` = groups by cause (id, severity, count, routes, widths, message, source guess). `ui-audit show <run> --group <id>` for selectors/screenshots. Raw: `report.json` keys `groups[]` (`issue_ids`), `issues[]` (`check`,`severity`,`route`,`selector`,`widths`,`message`).
2. `source:` hint is a guess (often wrong template, e.g. admin_bookings for /admin/dances) — grep the selector's class in `cmd/dansal_web/templates/*.html` + `static/base.css`.
3. Look at the annotated shot at the smallest flagged width before calling it real. Shots are 6000px tall; crop with PIL into the scratchpad before Read.
4. Group findings by root cause (one CSS rule ≠ one issue per route), rank by mobile impact, propose issues (ship-feature format), create only after the user's ok.
5. Target devices: current phones (Safari 16+, Chrome 105+). Container queries, `:has()`, `lvh/dvh`, `min()/max()` are fine; no legacy fallbacks.

DANSAL FALSE POSITIVES (don't report)
- `.wl-hp` (watchlist honeypot, aria-hidden, tabindex -1): unnamed-control / small-input-font.
- `.wl-tile-star` overlapping `a.ev-card`: intended corner placement (size is a real issue).
- Fixed `.mtabs` bottom bar drawn mid-page in full-page shots; blank area under short tab panels = `min-height:100lvh` (#1928).
- `img.evt-hero-img[role=button]` "no accessible name": has `alt`.

KNOWN CAUSES (check before re-diagnosing)
- Mobile override placed BEFORE the base rule at equal specificity → never applies (footer, #2273).
- `.table-wrap{overflow-x:auto}` defined per template, not in base.css → pages using the class without defining it overflow.
- `.page-header` / `.bulk-edit-layout` copied per template; grid `1fr` holding a table needs `minmax(0,1fr)`.
- Flex row with `flex-shrink:0` actions + `min-width:0` text → text collapses to 0 width (dashboard org rows).
- Fields <16px on touch → iOS focus zoom (#2275); `markdownHTML` inside a card `<a>` → nested links (#2277); Leaflet markers default alt "Marker" (#2278).
- Rules for new UI: admin-ui skill, RESPONSIVE.
