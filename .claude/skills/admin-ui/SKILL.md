---
name: admin-ui
description: Build/modify dansal web UI — admin_*.html forms, webmin pages, public templates, inline/base.js scripts, Leaflet maps, dialogs, drag-reorder, section-nav edit forms, save-error display, A/B comparison layouts. Use for any template/JS/CSS change in cmd/dansal_web or cmd/dansal_webmin.
---

# Web UI conventions (cmd/dansal_web/templates, static/base.js)

CSP — HARD RULES
- script-src has no 'unsafe-inline' → NO `onclick=`/`onchange=`/`onsubmit=` attributes (dead). Use the base.js dispatcher: `data-fn="name"` + `data-args='[json]'` (`"@this"` = element) + `data-on="change|submit|input"` (default click). New helpers go in `static/base.js` as `window` functions, not per-template inline scripts.
- `<script>`/`<style>` elements need `nonce="{{$.Nonce}}"`. Touching a `style="…"` attribute → move it to a class (see CLAUDE.md style-src section).
- Never 304/conditional GET for HTML rendered via base.html (nonce mismatch breaks all scripts, #1367; see `conditional.go`).

UNSAVED-CHANGES GUARD / SAVE GATE (#2102; rules in CLAUDE.md "Unsaved-changes guard pattern")
- `<form data-save-gate>` (`="create"` for new records) or scripted `dansalSaveGate(form, btn, {…})`. `_formDirty`/`_markDirty()`/`beforeunload` exist ONLY in base.js — never redeclare in a template.
- Programmatic value change without `input`/`change` (fetch/geocoder callback) → `dansalSetValue(el, v)` or `_markDirty()`; not from code that also runs on load.
- Back button: `class="btn-secondary" data-fn="safeGoBack" data-args="[]"`; `safeGoBack()` stays per page (own fallback URL), reads `_formDirty`.
- Custom controls (add/remove/reorder rows) must dispatch `input` AND `change` themselves (`mediaEditorChanged`).
- Reference: `admin_musician_edit.html` (also location/event_form/org/series/timetable/instructor/fetchurl edit).

SECTION-NAV EDIT FORMS (org/location/musician/event)
Adding a section = 3 edits in the same template: (1) nav button `.…-nav-item[data-target="sec-x"]` with `.…-nav-dot` + i18n label, (2) `<section class="form-section" id="sec-x">`, (3) `hasData['sec-x']=function(){…}` (fills dot AND opens section on load). Mobile: nav is a drawer (`#org-nav-toggle`/`#loc-nav-toggle`/`#mus-nav-toggle`).

SHARED BLOCKS
- Reusable piece → `{{define}}` in base.html, call `{{template "name" (dict "S" $.Strings "Links" .Foo)}}` (block sees only its arg). Ref: `media-links-list`, `media-links-editor`+`media-row` (`<template>` clone, parallel arrays `media_kind/media_title/media_url` → `mediaLinksFromForm`).
- Parallel-array forms: zero rows = clear → parser returns non-nil empty slice.

DansalClient READS/WRITES
- Cached getters return a copy of the slice (`cachedSlice`, #2422): sorting/filtering it is fine, but don't write through pointers, maps or inner slices of its elements.
- `updated_by`/`changed_by`/suggester fields are empty without a token (#2437): a page showing them must call the API as the user (`getListAuthed`, token passed to `do`).
- Cached list getters omit heavy fields (`media`…): pages showing/editing those must use the single getter (`GetOrganizationDetail`; `GetLocation`/`GetMusician` already single). Symptom of wrong one: saved but renders empty.
- Optional field needing "untouched vs clear": write wrapper with pointer (`orgWrite`/`locationWrite`/`musicianWrite` + `mediaPtr`): nil omitted, ptr-to-empty sends `[]`.
- Event JSON-array fields: PUT (`EventWriteRequest`) overwrites only if `len>0`; PATCH (`EventMergePatchRequest`, `*[]T`) overwrites when non-nil (incl. `[]`).

MAPS: always `attachTileLayer(map)` (static/base.js; dark/light switching). Never `L.tileLayer`.
- Home map (`index.html`): every event marker through `eventMarker(e)` (`title` = accessible name, `keyboard:false` because the map is aria-hidden, popup) — also for events added later by load-more/past loading (#2132). `zoomSnap:0.25`/`zoomDelta:0.5` so `fitBounds` fills the wide map (#2131); other maps still whole levels.

LAYOUT: CSS `@media` only. Never UA sniffing (server or JS).

RESPONSIVE (from ui-audit Dec 2026; targets current phones: Safari 16+/Chrome 105+ → container queries, `:has()`, `lvh/dvh` OK). Check 320, 390, 641–900 px.
- Media-query override goes AFTER the base rule (same specificity → later wins; #2273 footer never stacked).
- Wide table → `<div class="table-wrap">` AND make sure `.table-wrap{overflow-x:auto}` is defined (per template today, not base.css).
- Grid track holding a table/long content: `minmax(0,1fr)`, not `1fr`. Flex row: let action groups `flex-wrap`; don't pair `flex-shrink:0` siblings with a `min-width:0` label (label collapses to 0).
- Header row h1 + "+ New" button: `flex-wrap:wrap`.
- Form fields on touch: font-size ≥16px (iOS zooms on focus otherwise); never `maximum-scale=1`.
- Tap targets ≥24×24 (WCAG 2.5.8), icon buttons (☆, ⓘ, ↗, row checkboxes) ≥44 on `pointer:coarse` via padding/pseudo hit area.
- Text ≥12px (no `.6rem` badges); no `<a>`/buttons inside a card `<a>` (`markdownHTML` excerpts → strip links).
- Row checkboxes: `aria-label` with the row title. Focusable map markers: `title` (+`alt`) = place/event name.
- Verify: `scripts/ui-audit-run.sh` (ui-audit skill) after deploy to dev, `verify OLD NEW`.

DRAG-TO-REORDER: pointer events, not HTML5 DnD. Reuse/generalize `setupDragReorder(handle, dragEl, item, itemMap, targetSel, axis, onDrop)` + `moveInArray` (`admin_timetable.html`): setPointerCapture, ~4px threshold, dim dragEl, WeakMap el→item rebuilt per render, before/after by target midpoint. Durable order → save from `onDrop` immediately (#1278).

SAVE ERRORS (#1421, #2217): `adminSaveError(err)` (`save_error.go`) → `ErrorKey/ErrorDetail/ErrorRef/ErrorField/ErrorCode` in page data; template `{{$.Strings.T .ErrorKey}}{{template "save-error-extra" (dict "D" .ErrorDetail "R" .ErrorRef "F" .ErrorField "C" .ErrorCode "S" $.Strings)}}`. Never a bare "Save failed". The F/C span makes base.js mark the refused input; input named differently from the API field → `data-field-map='{"api_field":["input","fallback"]}'` on the form. Public forms: put `<span hidden data-server-field data-server-msg>` inside the form.

FORM CHECKS (rules in CLAUDE.md "Required fields…" / "Blocked-form reports…")
- Required = `required` attribute (or toggled by script / `data-disable-hidden` block); never type `*` — `dansalRequiredMarks` adds it. Label must be findable (`label for=id` / wrapping label); single-field add row → `aria-label`. `TestRequiredFieldsHaveLabels` enforces both.
- New gated form (`data-save-gate`, `data-form-check`, scripted gate with `{name:'x'}`) → `data-form-name` (or id) in `blockedFormNames` (`form_blocked.go`); token-edit form → `data-form-ref="<record id>"`. `TestBlockedFormNamesCoverTemplates` enforces it.
- Suggestion completeness → `{{template "fill-meter" (dict "F" .Fill "S" $.Strings)}}`; rule in `fill_indicator.go` + `SG_FILL_ITEMS` (wizard) — change both.
- A script writing text into the DOM on every refresh can loop with MutationObservers (save gate, form check, required marks): write only when the value changed.

DIALOGS
- Destructive: `<form data-on="submit" data-confirm="…">` (native confirm); buttons elsewhere via `form="id"`.
- `<dialog>`+`showModal()`: resolve in button handlers + `oncancel`, NEVER on `close` (not fired in background tabs); add `margin:auto` (global `*{margin:0}` breaks centering). Refs: `confirmUnusualDate()` (#1413), duplicate-check dialog.
- Unusual date check: `dateUnusual(iso)` JS / `unusualDate` template func; opt in with `data-date-check="YYYY-MM-DD"` / `data-date-check-bulk="<selector>"`.
- Flash across redirect-to-referer: own token param read in `tmplData` (`?pubmsg=`).

A/B COMPARISON: `admin_duplicate.html` (#1427): rows=fields, cols A/B tinted `--dup-a`/`--dup-b` (+dark), <640px rows become blocks via CSS, sticky actions top, destructive bottom, `{{range (list .A .B)}}`.

MISC
- Button classes `.btn-primary/.btn-secondary/.btn-sm-secondary/.btn-danger` live in each template's `<style>` — copy them.
- Status tokens `--badge-{warn,danger,ok}-{bg,fg}` light+dark; `--badge-info-*` dark only → `var(--badge-info-bg,#e0f0ff)`. Contrast ≥4.5:1; never fade with `opacity` (#1426).
- Pickers over a template-built JS list (`allMusicians` `{id,name,al}`, `_ttMusicians`, `_allMusicians`): an entry added client-side after quick-create must have the SAME shape as the template's (`al:[]`) — search code reads every field of every entry; a missing one throws and the list/➕ option silently stops rendering (#2271). Extending the template shape → update every `.push(` of that list.
- Venue picker outside admin form: `GET /search/locations?q=`; quick room: `POST /admin/api/location/{id}/room/quick-create`.
- Field names: template `name=` must match API/Go struct field names (see docs/reference/API.md).
- Verify: go build/vet/test + e2e desktop+mobile for behaviour changes.
