# dansal-web Routes Reference

Routes served by the `dansal_web` binary (public frontend + ActivityPub), served
at the base URL configured as `web.dansal_url`/`web.domain` in `web.yaml`. This
covers dansal-web's **integration surface** — pages worth linking to, feeds
worth subscribing to, and widgets worth embedding. It intentionally excludes
internal web-app flows (login, settings, registration, booking, checkin,
passkeys, contact-board management) that aren't integration points.

For the `dansal` REST API (`/api/v1/...`), see [API.md](API.md).

## Table of Contents

- [Content Pages](#content-pages)
- [Feeds](#feeds)
- [Discovery Files](#discovery-files)
- [Map Tile Proxy](#map-tile-proxy)
- [Embeds](#embeds)

## Content Pages

```
GET /                       # index: map, weekly table, upcoming list
GET /events/{id}            # single event
GET /org/{name}             # organization profile + upcoming events (also serves as the ActivityPub actor)
GET /location/{id}          # location profile + upcoming events at that venue
GET /musicians              # musician directory
GET /musicians/{id}         # single musician profile + upcoming events
GET /instructors            # instructor directory
GET /instructors/{id}       # single instructor profile + upcoming events
GET /tags/{slug}            # events carrying one tag (also serves as an ActivityPub OrderedCollection)
GET /dances                 # dance styles with published events, upcoming count each (#2230); 404 when none
GET /dances/{slug}          # one dance style: upcoming events (map + list), towns, past events when none upcoming; 404 for a style without events
GET /organizations          # organization directory
GET /board                  # community ride-share/ticket/lost-and-found board
GET /search                 # search form
GET /search/results         # search results (same query params as GET /api/v1/events, proxied)
GET /festivals              # year-scoped festival planning view (map + calendar + list); ?year=YYYY, default see below
GET /agenda                 # printable, day-grouped next seven days (#1580); the embed filters plus ?tag=, see below
GET /cities                 # city directory: every town with at least one geo-tagged venue with upcoming events
GET /city/{slug}            # per-city hub: map + upcoming events in that town; "show past events" loads GET /city/{slug}/past-events on demand
GET /c/{slug}               # collection page (#2043): name, description, events, map, calendar; also /c/{slug}.ics|.rss|.json
GET /embed/collection/{slug} # the collection's events in the /embed/events widget (?mode=, ?limit=)
GET /display                # full-screen rotating upcoming events for screens (#2035), see below
GET /display/events.json    # the same filtered set as JSON, for the page's 10-minute refresh
GET /display/manifest.json  # the screen's own web app manifest, full screen (#2129)
GET /events/{id}/timetable.svg    # one timetable day as an editable A4 SVG (#2104), see "Display for screens"
GET /events/{id}/timetable/print  # every timetable day on its own A4 page, for printing / PDF (#2104)
```

**Agenda.** `/agenda` lists the next seven days (today included) grouped by day, without cancelled events, for printing or a shared link. It takes the embeds' filters — `?org=`, `?location=`, `?tags=`, `?country=` and `?lat=`/`?lon=`/`?radius_km=` (#2170) — plus its own `?tag=`, which keeps one tag. City pages link to it filtered to their venues. Like `/embed/events` and `/embed/next`, it filters every upcoming event, not the home page's first 100 (#2168): dansal-web keeps all future published events in a 2-second cache and revalidates it with one conditional request against the API's whole-table list `ETag`, so a page view usually costs a single `304`.

**Homepage tabs (phones).** Below 640px the homepage shows one of three panels: map, calendar (the week view) or list. Desktop ignores the tabs. The tab is chosen in this order: `?view=map|week|list` (an explicit tab, also written back to the URL when a visitor switches); `?week=` or `?day=` (opens the calendar); `?mode=all` (opens the list); the last tab the visitor chose, kept in the browser's `localStorage` under `dansal_home_tab`; and the phone default, the map.

**Tab selection on musician pages.** `/musicians/{id}` on phones shows Info, Calendar, Events and Meta tabs. `?tab=events` opens the Events tab directly; the past-events toggle (`include_past=1`) keeps it selected after reload. Calendar, Events and Meta are dimmed when they have nothing to show, but can still be selected.

All public. Each event/org/location/musician/instructor page carries `schema.org`
JSON-LD (`Event`/`Organization`/`Place`/`MusicGroup`/`Person`) and Open Graph
tags for link previews and search-engine structured data.

Every text field sourced from the API (`title`, `description`, location/organizer
names, …) is rendered as **plain text**: dansal-web HTML/JS-escapes it for safe
output wherever it appears (page body, `<meta>` tags, JSON-LD) and never
interprets markup in it. This is a one-way guarantee about dansal-web's own
output, not an entity-decoding step — a client that sends already
HTML-entity-encoded text (see [API.md](API.md#events)) will see that literal
encoded text reproduced (and re-escaped) rather than decoded.

Event page `<title>` includes the event's start date (e.g. "Balfolk im
Stadtgarten – 19 Sep 2027") so that recurring events at the same venue get a
unique title per date instead of sharing one across occurrences. The meta
description uses the event's own description when set; otherwise one is
auto-assembled from structured fields (type tag, date, location,
musicians/instructors) so every event page still gets a distinct, non-generic
description.

A room (e.g. "Grand Hall" within a larger venue) is a normal location whose
`parent_id` points at its building — `GET /location/{id}` on the building
lists its rooms with a link to each one's own page; a room's own page links
back to its building. Events assigned to any of a building's rooms are
aggregated into that building's own upcoming-events list, in addition to
appearing on the room's own page.

`/org/{name}` doubles as the ActivityPub actor URL — `Accept:
application/activity+json` returns the Actor object instead of HTML; see
`/.well-known/webfinger` under [Discovery Files](#discovery-files).

**Recurring events.** An event belonging to a series with a `cadence` set
(free-text, e.g. "every 2nd + 4th Thursday, except holidays") shows that
text on its own `/events/{id}` page and carries a 🔁 badge wherever it's
listed. `/org/{name}` additionally gets a "Recurring events" section listing
each of the org's recurring series, linked to that series' next upcoming
occurrence. This is disclosure-only — there is no RRULE engine computing
occurrences; each instance is still created individually, which is what
makes an exception like "except holidays" correct without dansal needing to
know about holiday calendars.

`/tags/{slug}` works the same way for tags (issue #949): `Accept:
application/activity+json` (or `ld+json`) returns a paged `OrderedCollection`
of `Note` objects (`?page=true` for the embedded items, mirroring
`/org/{name}/outbox`), each attributed to its event's own organization actor
when known, or the relay actor otherwise. `{slug}` must be a real tag slug
(`GET /api/v1/tags`) — anything else 404s rather than rendering an empty
page. The HTML page also carries `<link rel="alternate">` tags to the
Atom/JSON Feed/ActivityPub variants below, and every tag chip shown anywhere
on the site (event/org/location/musician/instructor pages, the weekly table)
links to its `/tags/{slug}` page. `dansal-web` also serves one
API-namespaced convenience route: `GET /api/v1/tags/search?q=...` (#960,
public, no auth) returns the subset of tags whose name or slug contains the
query, case-insensitively — for autocomplete UIs; missing `q` answers `400`,
an upstream API failure `502`.

`/cities` and `/city/{slug}` (#965) are SEO-oriented city hub pages, distinct
from `/search`'s free-text town filter: `/cities` only lists towns that
currently have at least one geo-tagged venue with an upcoming event —
`townSlug()` (shared with the API's `/api/v1/locations/cities` slugs) decides
`{slug}`. `/city/{slug}/past-events` is a separate on-demand endpoint rather
than a query param on the hub page itself, so past events aren't loaded (or
indexed) unless a visitor actually asks for them.

`/festivals` (#1144) is a year-scoped planning view over festival-tagged
events specifically (not every event) — one map/calendar/list dataset per
year, `?year=YYYY`, meant for an organizer scoping a new festival date to
see the whole year's existing landscape at a glance. Without `?year=` it shows
the current year until none of its festivals is still ahead, and next year from
1 October on in any case (#2229); the canonical stays `/festivals`.

**One indexed version per page (#2226).** The canonical URL is the bare path:
no `?lang=` (only the frame is translated — event, venue and org texts are
not) and no filter query (`/agenda?location=7` → `/agenda`). No `hreflang`
alternates; the footer language links stay for visitors, `rel="nofollow"`.
Exception: the guide (`/guide`) in a language other than the default has its
own text, so `/guide?lang=xx` is its own canonical.

**Titles and descriptions (#2227).** `<title>` drops the ` — <site name>`
suffix when the page title is longer than 60 characters; event titles are
trimmed at a word boundary so `<title> – <town>, <date>` stays within 65.
Venue pages: `<venue> (<town>): events & dates`. Town pages lead with the dance
styles danced there (`Balfolk & Volkstanz in Nürnberg`, from `event_dances`,
upcoming events first, past ones otherwise, at most three). Descriptions under
70 characters are padded with page facts (dance styles, last date, address)
and then a generic tail per page type (`seo_tail_*`); a town or venue without
dates says so with the last date, never "0 organisations".

**Next date on past events (#2228).** A past event's page shows a "next date"
box under the "this event took place on …" notice: the first published,
non-cancelled date still ahead of the same series, else organiser + venue,
else the organiser, else the venue. No extra API call: the candidates come
from the calls the page already makes for the "N upcoming events" hints.

**Dance-style pages (#2230).** `/dances/{slug}` uses `dances.slug` (set when
a style is created, kept on rename). Shipped styles (balfolk, bretonic, …)
show a translated name (`dance_style_<slug>` in i18n.yaml), custom ones their
stored name. Event pages link their dance styles to these pages. The sitemap
lists `/dances` and the styles with upcoming events.

**Town names in other languages (#2231).** `city_aliases` rows (web.db,
admin: Enrich → City name aliases) marked "shown" appear under the town's
heading ("also known as: Ratisbonne") and as `Place.alternateName` in the
city page's JSON-LD; hidden rows (spelling variants) only help matching.

**Suggestion fill indicator (#2221).** The suggest wizard (next to Send, updated live) and, for open suggestions, the admin event list and the approval form show how complete an entry is: a percentage of 13 items (14 for admins: plus the organizer) — title, date, venue, type, description, website, contact, image, musicians/instructors, dances, prices, timetable, food/drink — and a colour: red when something blocks (wizard: a required field; admin: an open venue check, a duplicate review, a past date), yellow when description, website or contact (admins: also organizer) is missing, green otherwise. The text names what blocks or is missing. The rule lives in `fill_indicator.go` and, for the wizard, `SG_FILL_ITEMS` in `events_suggest.html`.

**Possibly already listed (#2365) and the publish guard (#2366).** Once a date and a venue are set, the suggest wizard asks `GET /events/suggest/similar` (search throttle) and lists up to 3 published upcoming events the duplicate review would pair with it (`pairCollision`: within 3 h and the same venue, another venue record in the same geohash-7 cell — rooms of one building excepted —, the same title, or a similar title in the same town). Advisory: Send, the save gate and the fill indicator ignore it. A submitted suggestion matching one is flagged with it for duplicate review. `POST /admin/events/{id}/publish` (single and bulk) is refused while the venue check or a duplicate review is open; the page the publish came from shows which, with the link that resolves it (`publish-blocked` partial, `?pubmsg=` flash). Saving the edit form with "published" ticked is not guarded.

**Blocked form reports (#2220).** `POST /api-internal/form-blocked` takes the beacon `base.js` sends when a Send/Save press is refused: `{"form","ref","build","fields":[{"name","problem","visible"}]}`, form names from `blockedFormNames` (`form_blocked.go`), at most 20 fields, 4 KiB, 10 reports per IP per 10 minutes (in memory). Answers 204, 400 for anything malformed, 429 over the limit; writes one `form-blocked:` log line per field (see the admin guide, Logs).

## Feeds

```
GET /events/{id}.ics                        # single event, iCal download
GET /feed/events.{format}                   # all upcoming events
GET /feed/org/{slug}/events.{format}        # one organization's events
GET /feed/musician/{slug}/events.{format}   # one musician's events
GET /feed/instructor/{id}/events.{format}   # one instructor's events
GET /feed/location/{slug}/events.{format}   # one location's events
GET /feed/city/{slug}/events.{format}       # one town's events, every venue there
GET /feed/ball/events.{format}              # events tagged as a ball/bal
GET /feed/workshop/events.{format}          # events tagged as a workshop
GET /feed/festival/events.{format}          # events tagged as a festival
GET /tags/{slug}.atom                       # any tag, Atom 1.0
GET /tags/{slug}.jsonfeed                   # any tag, JSON Feed 1.1 (jsonfeed.org)
```

`{format}` is `ical` (or `ics`), `rss`, or `json`. `{slug}` for org/musician/
location feeds is the same slug used in that entity's page URL
(`orgSlug`/`effectiveSlug`) — not the numeric ID. Instructor feeds use the
numeric `{id}` (matching the `/instructors/{id}` page URL) because instructors
have no unique slug. All feeds are public and contain only published events.

**Town feeds (#2388).** `/feed/city/{slug}` uses the slug of the `/city/{slug}`
page (`townSlug`; both resolve it with `cityBySlug`, so they agree on which
towns exist) and holds the events of every venue in that town. The iCal
calendar is named after the town. A known town without upcoming events answers
an empty calendar (200), not 404, so subscriptions survive a quiet period; an
unknown slug is 404. Town aliases and surrounding towns are not included. The
city page's subscribe button links it (`webcal://…/feed/city/{slug}/events.ics`)
with or without upcoming events.

**iCal windowing (#1590).** iCal feeds (`.ical`/`.ics`) accept two optional
parameters: `?days=N` limits the feed to events starting within the next N
days, and `?count=N` to its next N events (soonest first). Both may be given;
the more restrictive applies. `days` and `count` must be single integers from
1 to the bounds `ical_max_days` (default 3650) and `ical_max_count` (default
1000). Other values get `400`. Without `?days=`, the operator's
`ical_feed_window_days` in `web.yaml` applies (unset means no window).
`webcal://` links take the same parameters. RSS, Atom and JSON Feed are not
windowed.

**Recent past events (#1862).** By default every feed holds only events that
haven't ended yet. iCal feeds accept `?past_days=N` (1 to `ical_max_days`) to
also include events that ended within the last N days, so calendar
subscribers keep some history. `count` then limits only the upcoming events;
every past event in the window is kept. Without the parameter the response is
unchanged.

**Calendar details (#2042).** Every VEVENT (feeds and the per-event `.ics`)
carries `IMAGE` (RFC 7986: the event's own image as JPEG, else an approved
fediverse photo, else the generated banner), `GEO` when the venue (or its
parent building) has coordinates, `COLOR` (the first home-page tag's colour
as the nearest CSS colour name, left out when none is close) and
`ORGANIZER;CN=<org name>:<org page URL>` (never an email). Feeds are named
`<site_name> – <scope>` (organization, musician, instructor, venue, `#tag`;
just the site for all events) in `NAME`/`X-WR-CALNAME`, with a description in
`DESCRIPTION`/`X-WR-CALDESC` and the instance zone in `X-WR-TIMEZONE`.

**Watchlist calendar (#2029).** A watchlist with a server copy can get a
feed token, separate from its key (`POST /watchlist/feed`, form-guarded,
5 new addresses per hour and IP; a new one revokes the old). The calendar is
served at `/watchlist/feed/<token>.ics` (`noindex`, `Cache-Control:
private`, 30 requests per hour per token and IP, disallowed in robots.txt)
with the shared VEVENT builder: the listed events (cancelled ones as
`STATUS:CANCELLED`), plus events dropped from the list in the last 30 days
that have ended (the watchlist page removes ended events from the browser's
list), nothing that ended over 30 days ago, unknown ids dropped. Only hashes
of the key and token are stored (`watchlists.feed_hash`, web migration v17).
Once a key exists, `base.js` pushes every change, debounced, through
`POST /watchlist/save`; updates aren't throttled beyond the form-token
limit, only key creation is. Lists unused for the webmin-set retention
(default 12 months) are deleted with their feed; a feed read counts as use.
Operators should mention this in their privacy statement.

**Add-to-calendar links (#2030).** The event page's 📅 menu also links to
Google Calendar and Outlook (outlook.live.com) with the event in the query
string: times in UTC (a multi-day event as whole days; no end time → 3
hours), venue/address/town, and the first ~500 characters of the description
followed by the event page URL. Hidden for cancelled events; nothing is
loaded from Google or Microsoft until clicked.

Unlike the other feed families, tag feeds aren't limited to the three legacy
ball/workshop/festival slugs — `/tags/{slug}.atom` and `/tags/{slug}.jsonfeed`
work for any tag in `GET /api/v1/tags` (an unknown slug 404s). They're
additive: `/feed/ball|workshop|festival/events.{format}` are unchanged and
keep working for existing subscribers.

## Discovery Files

```
GET /sitemap.xml                     # XML sitemap (30 min cache) — see below
GET /robots.txt                      # crawler directives + sitemap pointer
GET /llms.txt                        # plain-text site summary for LLM crawlers
GET /manifest.json                   # web app manifest (PWA icons/theme)
GET /opensearch.xml                  # OpenSearch description for browser search-bar integration
GET /.well-known/webfinger           # ActivityPub actor discovery (?resource=acct:...)
GET /.well-known/host-meta           # LRDD pointer to WebFinger, XRD/XML (RFC 6415)
GET /.well-known/host-meta.json      # same, JSON LRDD — some Fediverse clients prefer this over XML
GET /.well-known/nodeinfo            # ActivityPub server metadata pointer
GET /.well-known/security.txt        # security contact (RFC 9116)
GET /{indexnow-key}.txt              # IndexNow ownership verification (only if a key is configured)
```

WebFinger resolves both `acct:slug@domain` and the actor's own `https://` URL
(`webfingerSlug` in `actor.go`). Some Fediverse clients probe common
local-part conventions (`admin@domain`, `info@domain`) speculatively, without
being told they exist first; `web.yaml`'s `webfinger_aliases` map lets an
admin route those to a real actor slug (e.g. `{admin: relay}`) instead of a
404 — unconfigured probes still 404 as before.

`/org/{name}` pages also carry a `<link rel="alternate"
type="application/activity+json" href="…">` pointing at their own actor URL,
so crawlers that only look at page `<head>` (rather than sending `Accept:
application/activity+json` and relying on content negotiation) can still
discover the actor.

Every page site-wide additionally carries the same kind of `<link
rel="alternate" type="application/activity+json">` pointing specifically at
the relay actor (`web.yaml`'s `relay_actor_name`, e.g. `/org/relay`) —
issue #951 — so the site's federation identity is discoverable from any
page, not only the pages of orgs that happen to have their own actor.

`/{indexnow-key}.txt` is served dynamically from the `indexnow_key` set in
webmin's site-config — the path segment must exactly match `{key}.txt`, any
other value 404s. When a key is configured, dansal-web pings the IndexNow API
(`https://api.indexnow.org/indexnow`) in the background after admin
create/save/cancel, bulk-publish/bulk-cancel, and feed-import confirm, so
Bing/Yandex/Seznam can (re)index the affected event pages immediately instead
of waiting for their next crawl.

`sitemap.xml` includes: the homepage, `/musicians`, `/instructors`,
`/organizations`, all published events (past and future), all locations, all
organizations (at their `effectiveSlug()`), all musicians, all instructors,
all tags, the cities with upcoming events, and `/dances` plus every dance
style with upcoming events (#2230).
It does not include feed URLs, embeds, or the internal web-app flows excluded
from this document.

## Map Tile Proxy

```
GET /tiles/osm/{z}/{x}/{y}.png         # standard OSM tiles
GET /tiles/osm/{z}/{x}/{y}@2x.png     # retina (@2x) OSM tiles
GET /tiles/token                       # public, no auth — hands back the instance's tile token (#1287)
```

A **proxy endpoint for OpenStreetMap tile images**, served by `dansal_web`.
This allows third-party integrations (e.g., the [wp-dansal](https://github.com/ademant/wp-dansal) WordPress plugin) to embed OSM-based maps without violating OSM's [Tile Usage Policy](https://operations.osmfoundation.org/policies/tiles/), which forbids heavy direct use by distributed applications.

**Features:**
- **Disk-cached** – tiles are cached locally (re-fetched from upstream after 30 days) to avoid repeated upstream fetches. The cache keeps the AVIF re-encoding only; a PNG copy is stored just for tiles a client without AVIF support asked for (#2047)
- **Compliant** – hides visitor IPs from OSM servers; identifies dansal_web as the client via User-Agent
- **Simple URL pattern** – compatible with Leaflet's `L.tileLayer()`
- **Retina support** – `@2x.png` variant for high-DPI displays

**Authentication (#1269):** every request needs one of the following, or it's rejected with `401`. The endpoint used to be completely open, which meant anyone could use a dansal instance as a free, unmetered OSM tile mirror — this is deliberately not hardened, unbreakable security (a query-param token embedded in public page source is inherently readable by anyone viewing that page); the goal is stopping casual/automated hotlinking of the endpoint, not protecting sensitive data.

1. **The instance's public tile token**, as a `?t=` query parameter. This is the *only* mechanism a browser-rendered Leaflet map can use at all — `L.tileLayer` requests tiles as plain `<img>` loads, which cannot carry a custom `Authorization` header. dansal_web's own pages and its `/embed/*` widgets inject this token into their own tile URLs server-side; `GET /tiles/token` (below) hands it to an external integration too. There's no webmin control to rotate it — an admin who needs to invalidate a leaked value updates the `tile_token` row in `site_settings` directly.
2. **A real dansal API key**, via `Authorization: Bearer <key>` — checked (with a short-lived cache) against dansal's own `GET /api/v1/apikeys`. This only works for a server-side/programmatic caller that can set custom headers; it is **not** usable for a plain client-side `L.tileLayer()` call for the same reason the token above exists.

**wp-dansal and other third-party integrations:** the plain Leaflet usage below (a direct browser-rendered map, same as dansal_web's own pages) will get `401` until it also supplies the public token. `GET /tiles/token` (#1287, public, no auth) returns it as `{"token": "..."}` — this isn't a secret being handed out, just the same value already readable from any dansal_web page's HTML source, now fetchable by a non-browser caller too:

```
GET /tiles/token
→ {"token": "392c7d3d5ea946a6db0e70acfea1d2f7e2333181d0f30bc7"}
```

An integration that already has a real API key and can proxy tile requests through its own backend can use the Bearer path instead, entirely avoiding the token question.

**Usage with Leaflet:**
```javascript
L.tileLayer('https://balfolk.jetzt/tiles/osm/{z}/{x}/{y}.png?t=' + TILE_TOKEN, {
  attribution: '© <a href="https://www.openstreetmap.org/copyright">OpenStreetMap</a>',
  maxZoom: 18
}).addTo(map);
```

**Configuration:**
- Cache directory can be set via `web.yaml`'s `tile_cache_dir` (defaults to `<db_path>/tiles`)
- **Cache cleanup (#2047):** a daily sweep (first run a minute after startup) deletes tiles not served for `tile_cache_max_idle_days` (default 180; a negative value disables it) and removes empty directories. Every cache hit records "last served" in the file's access time, set explicitly, so it works on `noatime` mounts; the modification time still means "fetched at". Optional `tile_cache_max_mb` caps the cache size, removing the least recently served tiles first (default 0 = no cap). Both are read at startup; restart dansal-web after changing them.
- On its first sweep after the upgrade, an existing cache drops every PNG that already has an AVIF sibling and leaves a `.png-copies-cleaned` marker in the cache directory, so later PNG copies for non-AVIF clients are kept.
- Currently supports only the `osm` scheme (OpenStreetMap standard tiles)

## Collections

A collection (#2043) is an admin-defined event view — tags with
exclusions, organisations with exclusions, venues (with their rooms), feed
sources, a centre + radius or bounding box, countries/regions, a look-ahead
window. Admins create them at `/admin/collections` (edit form with a live
count and the first matching events, via `POST /admin/collections/preview`).
The filter lives in the API (`GET /api/v1/events?collection=`); dansal-web
never filters a collection's events itself, so the page `/c/{slug}`, the
feeds `/c/{slug}.ics|.rss|.json`, the embed `/embed/collection/{slug}` and
`/display?collection={slug}` always list the same events. An unknown slug is
a 404 everywhere (the display shows its empty state). With
`include_federated`, the page adds federated events (no venue or
organisation, so only time window and tags as hashtags count). The page has
a schema.org `ItemList`; collections with upcoming events are in the
sitemap, and those marked "show on home page" appear as links above the
home page map, in their sort order (empty ones hidden). A follow-able
ActivityPub actor per collection is not part of this yet.

## Display for screens

`GET /display` (#2035) is a standalone full-screen page for an unattended
screen (foyer, bar, festival info point): no navigation, no cookie notice,
`noindex` (header and meta), not in the sitemap. Everything is set by URL
parameters, so a screen just opens one bookmark:

| Param | Default | Notes |
|---|---|---|
| `org` | all | org slug, repeatable |
| `tag` | all | tag slug, repeatable (any of) |
| `town` + `radius` | — | km, default 30; the town is looked up in the local place table, else among known venues; an unknown town shows nothing |
| `lat` + `lon` | — | instead of `town` |
| `location` | — | venue id, repeatable; includes its rooms |
| `collection` | — | a collection slug (#2043); the other parameters narrow it further |
| `days` | 30 | look-ahead window, max 365 |
| `seconds` | 20 | per slide or page, 5–600 |
| `mode` | `rotate` | `rotate`: one event per slide; `list`: 5 rows per page (8 in portrait); `timetable`: an event's timetable, needs `event` |
| `event` | — | event id for `mode=timetable` (#2104); the other filters don't apply |
| `theme` | site default | `light` / `dark` |
| `lang` | site default | |

Each slide shows the event image (event, series, else the generated
banner), time, title, venue, musicians and instructors (two names each,
then "+ N more", #2105), tag badges, the plain-text description (paragraphs
kept, up to 500 words, clamped by `display.js` to the whole lines that fit
the slide), a cancelled band and a QR code to the absolute event URL
(`static/qrcode.min.js`). List rows add a musicians/instructors line. The
events come with `with_musicians=true&with_instructors=true`. In list mode
(#2100) a header says whose events these are: with exactly one `org` its
banner (org image), else its name; otherwise the collection name, the town
or the single venue; none when nothing identifies the selection. From two
pages on, a row of bars under the list shows the pages; the current one
fills over `seconds`. The footer has the site name, "more at <domain>" and
a clock. `static/display.js`
refreshes the events from `/display/events.json` (same query) every 10
minutes, reloads the page every 4 hours, and hides the cursor after 3 s
without movement. **Full screen (#2129):** a ⛶ button (top right, only where
`document.fullscreenEnabled`, so not on iPhones) calls the Fullscreen API and
turns into an exit button; double-click/double-tap on the stage and the `f`
key toggle it too. It hides with the cursor and comes back on mouse move or
tap. Browsers only allow full screen after a user action. Unattended screens
use kiosk mode, or install the page: it links `GET /display/manifest.json` with
the same query, which has `display: fullscreen` (`display_override:
[fullscreen, standalone]`), `scope: /display`, and `start_url` = `id` =
`/display?<query>`, so each configured screen installs as its own app and
opens full screen without a tap. The org dashboard and venue pages have a "Display for
screens" form (the `display-builder` partial in `base.html`) that opens the
URL with org/venue pre-filled.

**Timetable on a screen and on paper (#2104).** `/display?event={id}&mode=timetable`
shows the event's timetable, one day per screen: rooms as columns with time
running down (the event page's `timetableGrid` layout), or a list for a single
room, scrolled to the running slot. A red line marks now, finished slots are
greyed, running ones outlined. Days whose last slot has ended drop out; several
days take turns every `seconds`, with the page bars; the header is the event
title and the day. `/display/events.json` with the same query returns
`{title, days}` (built by `buildTTDays`, `timetable_view.go`). A 404 for an
unknown or unpublished event.
`GET /events/{id}/timetable.svg?day=YYYY-MM-DD&orientation=landscape|portrait&theme=light|dark&banner=1&lang=`
draws one day (default the first) on an A4 page in plain Go
(`timetable_svg.go`): text stays `<text>` in the system font so it can be
edited in Inkscape or Illustrator, QR codes are SVG paths, and `banner=1` links
the event picture (`?format=jpeg`) as the only raster. Only entries with a
description get a QR code (when the slot is tall enough), pointing at
`/events/{id}#tt-entry-{entry}`; on load the event page opens that entry's
detail dialog for such a hash (on phones in the timetable tab). There is no
event-level QR code. `GET /events/{id}/timetable/print?orientation=&theme=`
puts every day (past ones too) on its own printed page (`@page` A4) for the
browser's print dialog or "save as PDF". Both need a published event with a
timetable. The event page (timetable section) and the admin timetable page
(published events only) offer both forms: the `tt-screen-print` partial in
`base.html`.

**Home page cards (#2023).** Below the map, desktop visitors can switch the
event list between ☰ table (default) and ▦ cards; the choice is kept in
`localStorage` (`homeListView`). Phones always get the cards. Both are built
by `buildTile()` in `index.html` from the same filtered `tableRows()`, so
filters, week/all, past events and "load more" behave the same. Cards show
the image (`data-img`: event, else series; else a tint of the first
home-group colour with its emoji), time range, title, venue, a plain-text
excerpt (`data-excerpt`, `metaDesc`, 140 characters), badges and attribute
icons, with "🔁 series" (`data-series`) and "cancelled" labels on the
image. Colours are applied through CSSOM (`data-c` → `--c`), not `style=`.
Images are served full size with `loading="lazy"`; if cards become the
default, add width variants (`?w=`).

## Embeds

```
GET /embed/events            # filterable upcoming event list
GET /embed/event/{id}        # single event card
GET /embed/timetable/{id}    # single event's full multi-room/multi-day timetable grid
GET /embed/org/{slug}        # organization profile card with upcoming events
GET /embed/next              # minimal upcoming events ticker
GET /embed/locations         # map of all locations with event counts
GET /embed/calendar          # combined map + filterable event list
GET /embed/month             # one month as a Mon–Sun calendar grid (#2172)
GET /embed/manifest.json     # machine-readable description of the eight widgets above
```

Designed to be placed in an `<iframe>` on a third-party site (e.g. the
[wp-dansal](https://github.com/ademant/wp-dansal) WordPress plugin). All are
public, unauthenticated, and public-events-only.

**`/embed/manifest.json`** is the machine-readable counterpart to this
section — it lists each widget's path and query params (name, type,
`repeatable`, `default`, description) as JSON, so an integration can
introspect available options at runtime instead of hardcoding them:

```json
{
  "widgets": {
    "events": {
      "path": "/embed/events",
      "description": "Filterable upcoming event list",
      "params": {
        "org": {"type": "string", "repeatable": true, "description": "org slug filter; repeatable, e.g. ?org=a&org=b"},
        "location": {"type": "number", "repeatable": true, "description": "location ID filter; repeatable"},
        "mode": {"type": "string", "default": "agenda", "description": "display mode"},
        "lang": {"type": "string", "description": "override display language (2-letter code)"}
      }
    }
  }
}
```

Common query params across widgets:
- `org=` — organization slug filter, repeatable (`?org=a&org=b`); omit for all orgs
- `location=` — location ID filter, repeatable; omit for all locations
- `tags=` — tag slug filter (`/embed/events`, `/embed/next`, `/embed/calendar`, `/embed/month`;
  #2163): the event has at least one of the tags. Repeatable or
  comma-separated (`?tags=bal-folk&tags=fest-noz`, `?tags=bal-folk,fest-noz`)
- `country=` — venue country as ISO 3166-1 alpha-2 code, case-insensitive
  (same widgets); repeatable or comma-separated; rooms use their
  building's country
- `lat=`, `lon=`, `radius_km=` — venue within `radius_km` kilometres of the
  point (same widgets; #2170), e.g. everything within 50 km of a town.
  Exact great-circle distance from the venue's coordinates; rooms use their
  building's. Events without coordinates are left out. All three are needed
  and must be valid (latitude −90…90, longitude −180…180, radius > 0),
  otherwise the radius filter is off; radii over 500 km count as 500
- `lang=` — override display language (2-letter code); falls back to `Accept-Language`/cookie detection

All filters AND-combine (`/embed/events?org=balfolkkoeln&tags=bal-folk` = that
organisation's bals). A value that resolves to nothing — an unknown tag slug,
a malformed country code, an incomplete or out-of-range radius — is ignored
rather than producing an error, and a filter with no valid value left is off. The filters search every upcoming
event, not only the first page the home page shows (#2168). Collections (`/embed/collection/{slug}`)
are only needed for named views with their own page and feeds.

**Auto-height:** every widget except `/embed/locations` posts
`{type: 'dansal-embed-height', height: <px>}` to the parent window after
rendering and whenever its content resizes, so a host page can size the
iframe to its content. `/embed/locations` fills the height the iframe gives
it and sends no such message.

### `/embed/events`

| Param | Type | Default | Notes |
|---|---|---|---|
| `org` | string, repeatable | — | |
| `location` | number, repeatable | — | |
| `tags` | string, repeatable | — | tag slugs, any-of |
| `country` | string, repeatable | — | ISO 3166-1 alpha-2 |
| `lat`, `lon`, `radius_km` | number | — | venue within the radius (all three needed, ≤ 500 km) |
| `mode` | string | `agenda` | display mode |
| `lang` | string | — | |

```html
<iframe src="https://balfolk.jetzt/embed/events?org=balfolkmarburg" width="100%" height="600" style="border:0"></iframe>
<iframe src="https://balfolk.jetzt/embed/events?country=de&tags=workshop,dance-workshop" width="100%" height="600" style="border:0"></iframe>
<iframe src="https://balfolk.jetzt/embed/calendar?lat=50.6216&lon=7.4261&radius_km=50" width="100%" height="700" style="border:0"></iframe>
```

### `/embed/event/{id}`

Single event card. Only `lang=` is accepted.

```html
<iframe src="https://balfolk.jetzt/embed/event/307" width="400" height="300" style="border:0"></iframe>
```

### `/embed/timetable/{id}`

A single published event's full multi-room/multi-day timetable grid (#1175) — the same rendering as the event page's own timetable section, for a festival that wants to embed just its own program elsewhere. 404s for unknown or unpublished events. Only `lang=` is accepted.

```html
<iframe src="https://balfolk.jetzt/embed/timetable/307" width="100%" height="700" style="border:0"></iframe>
```

### `/embed/org/{slug}`

| Param | Type | Default | Notes |
|---|---|---|---|
| `events` | number | `3` | how many upcoming events to list; `0` hides the list |
| `lang` | string | — | |

```html
<iframe src="https://balfolk.jetzt/embed/org/balfolkmarburg?events=5" width="400" height="500" style="border:0"></iframe>
```

### `/embed/next`

| Param | Type | Default | Notes |
|---|---|---|---|
| `org` | string, repeatable | — | |
| `location` | number, repeatable | — | |
| `tags` | string, repeatable | — | tag slugs, any-of |
| `country` | string, repeatable | — | ISO 3166-1 alpha-2 |
| `lat`, `lon`, `radius_km` | number | — | venue within the radius (all three needed, ≤ 500 km) |
| `count` | number | `5` | max events shown |
| `lang` | string | — | |

```html
<iframe src="https://balfolk.jetzt/embed/next?count=3" width="100%" height="200" style="border:0"></iframe>
```

### `/embed/locations`

The map fills the iframe's height; set it with the iframe's `height`. Unlike
the other widgets it sends no `dansal-embed-height` message (#2165): the map
has no content height, so a host that resized the iframe from that message
would make the map grow without end.

| Param | Type | Default | Notes |
|---|---|---|---|
| `org` | string, repeatable | — | |
| `lang` | string | — | |

```html
<iframe src="https://balfolk.jetzt/embed/locations" width="100%" height="500" style="border:0"></iframe>
```

### `/embed/calendar`

| Param | Type | Default | Notes |
|---|---|---|---|
| `org` | string, repeatable | — | |
| `location` | number, repeatable | — | |
| `tags` | string, repeatable | — | tag slugs, any-of |
| `country` | string, repeatable | — | ISO 3166-1 alpha-2 |
| `lat`, `lon`, `radius_km` | number | — | venue within the radius (all three needed, ≤ 500 km) |
| `from` | string (`YYYY-MM-DD`) | today | |
| `to` | string (`YYYY-MM-DD`) | `from` + 14 days | range capped at 366 days |
| `tag` | string | — | only pre-selects a tag in the client-side filter (visitors can change it); for a hard filter use `tags` |
| `lang` | string | — | |

```html
<iframe src="https://balfolk.jetzt/embed/calendar?from=2026-08-01&to=2026-08-31" width="100%" height="700" style="border:0"></iframe>
```

### `/embed/month`

One calendar month as a grid, weeks starting on Monday (#2172) — the month
view wp-dansal's calendar page offered, for any site. Days of the
neighbouring months are greyed and empty; today is highlighted. Each day
lists its events (start time and title, linking to the event page in the top
window, `target="_top"`); a multi-day event appears on every day it covers,
from the second day on without a time (an end before 05:00 the next morning
counts as the same night). More than three events in a day: the rest behind
a "+N more" toggle. Below 600 px wide the grid becomes a list of the month's
days with events.

← / → link to the previous and next month and keep every other parameter.
`month` is limited to 24 months either side of the current month: further
out is `404`, and those links are left out. The links carry
`rel="nofollow"` and the pages `X-Robots-Tag: noindex`, so crawlers don't
walk the months.

| Param | Type | Default | Notes |
|---|---|---|---|
| `month` | string (`YYYY-MM`) | current month (instance time zone) | malformed → current month; > 24 months away → 404 |
| `org` | string, repeatable | — | |
| `location` | number, repeatable | — | |
| `tags` | string, repeatable | — | tag slugs, any-of |
| `country` | string, repeatable | — | ISO 3166-1 alpha-2 |
| `lat`, `lon`, `radius_km` | number | — | venue within the radius (all three needed, ≤ 500 km) |
| `lang` | string | — | |

```html
<iframe src="https://balfolk.jetzt/embed/month?lat=50.6216&lon=7.4261&radius_km=50" width="100%" height="700" style="border:0"></iframe>
```
