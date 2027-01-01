# Admin Guide - System Administration

Complete guide for installing, configuring, and maintaining dansal instances.

## Table of Contents

- [System Requirements](#system-requirements)
- [Installation](#installation)
- [Configuration](#configuration)
- [Updating an Existing Instance](#updating-an-existing-instance)
- [User Management](#user-management)
- [Backup and Recovery](#backup-and-recovery)
- [System Maintenance](#system-maintenance)
- [Troubleshooting](#troubleshooting)

## System Requirements

- **OS**: Linux with systemd (Debian/Ubuntu recommended)
- **Go**: 1.26+ (for building from source)
- **nginx**: Reverse proxy for TLS termination
- **certbot**: Let's Encrypt TLS certificates
- **openssl**: Required by the installer for secret generation

## Installation

### First-Time Setup

Run the interactive installer as root from the source directory:

```bash
sudo scripts/install-instance
```

The installer prompts for:
- **Instance name** (e.g. `dev`, `prod`) — used in all path and unit names
- **Ports** for API (default 8000), web (default 8080), and webmin (default 8090); auto-scans for free ports
- **Domains** for the web frontend, API, and optionally webmin
- **Mail**: local MTA (postfix/sendmail) or remote SMTP server
- **Instance identity**: description, maintainer name/email, security contact for federation metadata
- **mTLS**: optionally creates a CA, an empty revocation list and a client certificate for webmin access (`dansal_admin mtls-init` / `mtls-issue`, in the instance's PKI dir)
- **certbot**: optionally obtains Let's Encrypt certificates and configures nginx

After the installer completes:

```bash
# Review config files before starting
sudo nano /etc/dansal/<instance>/config.yaml
sudo nano /etc/dansal/<instance>/web.yaml
sudo nano /etc/dansal/<instance>/webmin.yaml

# Start timers when ready
sudo systemctl start dansal-fetch@<instance>.timer dansal-backup@<instance>.timer
```

### Manual Setup (without the script)

```bash
# 1. Create directories, install template configs, enable systemd units
sudo make setup-instance INSTANCE=prod

# 2. Edit the three config files
sudo nano /etc/dansal/prod/config.yaml
sudo nano /etc/dansal/prod/web.yaml
sudo nano /etc/dansal/prod/webmin.yaml

# 3. Build and install binaries
make build
sudo make deploy INSTANCE=prod

# 4. Set up nginx and TLS
certbot certonly --nginx -d events.example.com
certbot certonly --nginx -d api.example.com
sudo make deploy-nginx INSTANCE=prod

# 5. Start timers
sudo systemctl start dansal-fetch@prod.timer dansal-backup@prod.timer
```

### First Admin User

There is no auto-created admin account. Create the first admin via `dansal_admin`:

```bash
/usr/lib/dansal/<instance>/dansal_admin \
  --config /etc/dansal/<instance>/config.yaml \
  create-user --email admin@example.com --role admin
```

Add a password with `set-password`, or the user can set one via magic-link login.

### Branding

Before going live, drop custom `logo`, `banner`, and `favicon` files (`.svg`, `.avif`, `.jpg`, or `.gif`) into the instance's images directory (`/var/lib/dansal-web/<instance>/`). These are served immediately without a restart.

## Configuration

Each instance has three config files under `/etc/dansal/<instance>/`.

### API server: `config.yaml`

Key settings (all others have sensible defaults):

| Key | Description |
|---|---|
| `server.port` | TCP port the API listens on (default 8000) |
| `server.listen` | Bind address (default `127.0.0.1:<port>`) |
| `server.db_path` | SQLite database path |
| `server.images_dir` | Directory for uploaded event/musician/org images |
| `server.admin_socket` | Unix socket used by `dansal_admin` and `dansal-webmin` |
| `server.backup_dir` | Directory for database backups |
| `server.backup_keep` | Number of most recent backups to keep per kind (0 = keep all, default) |
| `server.base_url` | Public API URL, used in emails and iCal feeds (required) |
| `server.token_expiration_hours` | Session lifetime in hours (default 24) |
| `server.invite_expiry_hours` | Invite link lifetime (default 48) |
| `server.rate_limit` | Requests per minute per IP (default 100) |
| `server.login_rate_limit` | Login attempts per minute per IP (default 5) |
| `server.suggest_rate_limit` | Anonymous event suggestions per client IP per 10 minutes (default 3). Raise it on a dev/test instance whose e2e suite submits many suggestions |
| `server.suggest_preview_rate_limit` | Anonymous suggestion previews (event and feed) per client IP per 10 minutes (default 5). Raise it on a dev/test instance whose e2e suite previews many suggestions |
| `server.register_rate_limit` | Self-registrations per client IP per 10 minutes (default 3). Raise it on a dev/test instance whose e2e suite registers several accounts per run |
| `server.allow_admin_delete` | Enables `dansal_admin delete` (#1792). Off by default; the prod guard. Set it only on dev and test instances |
| `server.login_max_failures` | Failed passwords before password login of the account is locked for one window (default 10) |
| `server.login_failure_window_secs` | Rolling window for failure counting, and how long the lock lasts (default 600) |
| `server.admin_allowed_ips` | IPs allowed to reach `/api/v1/admin/*` (default loopback) |
| `server.allowed_origins` | CORS origins allowed to call the API (default: all) |
| `server.metrics_port` | Prometheus `/metrics` port (default 9090; 0 to disable) |
| `server.internal_shared_secret` | Shared secret with `dansal-web` to exempt it from rate limiting |
| `server.telegram_bot_token` | Telegram bot for event notifications (optional) |
| `server.telegram_channel_chat_id` | Instance-wide Telegram group the bot announces newly published events in (#1944): numeric id (`-100…`) or `@channelname`. Set it with `dansal_admin telegram-set --channel-chat-id … --channel-enabled` or on the webmin notifications page, which first check that the bot can post there. Organizations can add their own group on their edit page (#1945) |
| `server.telegram_channel_lang` | Language of the group messages (`br ca cs de en es fr it nl pl pt uk`; empty = site default) |
| `server.telegram_channel_enabled` | Post to the group. Events published before it is enabled are not posted |
| `server.matrix_homeserver` | Matrix bot for event notifications (optional) |
| `server.matrix_event_rooms` | Per-event board rooms on Matrix (#2136, default off): the board of every published event shows "Chat on Matrix"; the bot creates a public, unencrypted room on the first click on it (#2159, at most 10 new rooms per visitor IP and hour) or when the board gets its first post, and mirrors every post there (type, town, persons, message, link; never contact details). Webmin notifications page → Matrix → Board rooms per event; no restart |
| `server.matrix_room_lock_days` | Days after the event's end when its room is closed (default 30): a room someone joined gets a final message and becomes read-only and invite-only; a room nobody joined is removed (bot leaves and forgets it; a few KB stay on the homeserver) |
| `server.matrix_room_lang` | Language of the room texts (`br ca cs de en es fr it nl pl pt uk`; empty = site default) |
| `smtp.host` | Remote SMTP server hostname |
| `smtp.port` | SMTP port (default 587) |
| `smtp.username` | SMTP username |
| `smtp.password` | SMTP password (plain text; prefer `password_key`) |
| `smtp.password_key` | Path to file containing the SMTP password |
| `smtp.sendmail` | Local MTA binary path (takes precedence over `host` when set) |
| `smtp.from` | From address for outgoing email |
| `smtp.tls` | TLS mode: `starttls` (default), `tls`, or `none` |

### Web frontend: `web.yaml`

| Key | Description |
|---|---|
| `listen` | Bind address (default `127.0.0.1:8080`) |
| `domain` | Public domain name (used for ActivityPub actor URLs) |
| `dansal_url` | Internal URL of the dansal API |
| `internal_shared_secret` | Must match `server.internal_shared_secret` in `config.yaml` |
| `doc_url` | Base URL of this instance's dansal-doc site. The dashboard and the event, series and location forms link to its how-to pages; empty hides those links (#1881, #1882) |
| `db_path` | SQLite database for ActivityPub keys and followers |
| `poll_secs` | How often to push new events to fediverse followers (default 300) |
| `ap_announce_days` | The relay boost and tag followers get an event this many days before it starts (default 60, `0` = as soon as it is published). See [ActivityPub relay](#activitypub-relay) |
| `pages_file` | Path to YAML file with per-language contact info and Impressum text |
| `i18n_file` | Path to YAML file overriding built-in translations |
| `relay_actor_name` | Name of the ActivityPub relay actor (default `relay`; set before first deploy) |
| `show_federated_events` | Show events from followed organisations on the main page |
| `relay_mode` | `broadcast` (only send) or `bidirectional` (also store incoming events from followed accounts). Unset: `bidirectional` if `show_federated_events` is on, else `broadcast`. See [ActivityPub relay](#activitypub-relay) |
| `ap_event_software` | Server software (NodeInfo `software.name`, case-insensitive) whose users get pushes as an `Event` object instead of a `Note`, e.g. `[gancio, mobilizon]`. Empty: Notes only. See [ActivityPub relay](#activitypub-relay) |
| `ap_event_hosts` | Hosts that always get `Event` objects, without a NodeInfo lookup — for event platforms that have no NodeInfo, e.g. a Pavillion instance (`[calendar.example.org]`) |
| `nodeinfo_description` | Instance description for fediverse crawlers |
| `nodeinfo_maintainer_name` | Maintainer name for NodeInfo |
| `nodeinfo_maintainer_email` | Maintainer email for NodeInfo |
| `webmaster_email` | Address of the suggest form's "Ask for help" link: the visitor's mail program opens with the form state (steps, problems, typed values) as JSON; nothing is sent by dansal. Empty: `nodeinfo_maintainer_email`; both empty: no link |
| `security_contact` | `mailto:` or `https:` URL for `/.well-known/security.txt` |
| `external_overlay_sources` / `external_overlay_api_key` / `external_overlay_poll_mins` | Map pins from outside feeds, not imported (#1220). The API key (admin role) is also used by `external_calendars`. A source whose fetch fails keeps its last pins for 72 h |
| `external_calendars` | Calendars abroad, listed (not imported) on the home page under "Dancing in other countries", one collapsed block per country (#2392). Each entry: `name`, `country` (ISO code), `lang` (language of its titles), `feed_url`, `type` (fetch type, default iCal), `site_url` (the "All dates" link, also the link of events without their own URL), optional `include` / `exclude` title keywords (case-insensitive). Read once at start and then daily through the API's preview (only events dansal doesn't have), kept in memory; a failed calendar keeps its last result for 72 h. The next 5 dates per calendar are shown; nothing goes into JSON-LD, sitemap, search, feeds, ActivityPub, counts, filters or the map. Needs `external_overlay_api_key`. Empty = no section |
| `site_name` | Display name in navigation header (can also be set in the webmin UI) |
| `banner_height_main` | Banner height in pixels on the main page (0 to hide) |
| `dark_mode` | Colour scheme: `auto`, `light`, or `dark` |
| `noindex` | `true` keeps the whole instance out of search indexes (set it on dev/test): `X-Robots-Tag: noindex, nofollow` on every response, a robots meta tag, empty sitemaps, no IndexNow pings. `robots.txt` stays crawlable so already-indexed pages get dropped |
| `telegram_webhook_secret` | Token to validate Telegram webhook calls |
| `telegram_bot_token` | Enable event suggestions with Telegram notification |
| `smtp_host` / `smtp_sendmail` | Enable event suggestions with email verification |
| `captcha_site_key` / `captcha_secret_key` | Cloudflare Turnstile for the suggestion form |
| `ui_variants` | Second domains with another template variant, e.g. `{balfolk.today: v2}` or `{balfolk.page: page}`. See [Second domain](#second-domain-ui_variants) |
| `community_url` / `community_name` | v2 design footer: "More community on <name>" link (e.g. a fediverse instance). Empty URL hides it; empty name shows the URL's host |
| `ui_variant_oidc_providers` | Per second domain, the OIDC provider IDs whose redirect URI is registered for it, e.g. `{balfolk.today: [1]}` |

### Second domain (`ui_variants`)

One dansal-web can serve a second domain with another design (#2283), on the same data and accounts:

```yaml
domain: balfolk.jetzt
ui_variants:
  balfolk.today: v2
```

On the second domain:

- **Search engines**: every page has its `<link rel="canonical">` on the same path of `domain`; JSON-LD URLs point there too. `robots.txt` allows crawling but announces no sitemap; `/sitemap*.xml` redirects (301) to `domain`. `llms.txt` starts with a pointer to `domain`. The footer says "A new view of <domain>" and links to the same page there.
- **No fediverse identity**: actors, inboxes, outboxes, Event objects, WebFinger, NodeInfo and host-meta answer 404; HTML URLs never return ActivityPub JSON. Handles and links in pages use `domain`.
- **Login** works with its own session cookie. Magic links, verification and other mail links use the domain the visitor is on (only `domain` or a `ui_variants` key — never the raw Host header). Passkeys work through WebAuthn Related Origin Requests (#2333): the RP ID stays `domain`, so existing passkeys work on every domain; `domain` serves `/.well-known/webauthn` listing itself and the `ui_variants` domains with login (`page` domains have none), and dansal-web tells the API which domain a passkey request comes from. The passkey buttons show only in browsers that support related origins (Chrome/Edge 128+, Safari 18+); others keep e-mail/Telegram/Matrix links and passwords. Browsers accept at most 5 distinct site labels (`balfolk.jetzt` + `balfolk.today` count as one, `balfolk`); past that dansal-web logs a warning at start. OIDC providers are hidden unless listed in `ui_variant_oidc_providers` — register `https://<second domain>/oidc/<id>/callback` and `/settings/oidc/<id>/link-callback` with the provider first. A Mastodon provider created by self-service registration gets these callbacks for every sign-in domain (`domain` and each `ui_variants` domain except `page`, #2334); Mastodon cannot add callbacks to an existing app, so a Mastodon provider created before a second domain was added must be deleted and created again to work there. `page` domains have no login: listing one in `ui_variant_oidc_providers` is a config error. Telegram and Matrix magic links work. Admin forms accept the second domain as Origin.
- Feeds, emails sent without a visitor (notifications), ActivityPub and IndexNow keep using `domain`.

**Variant `page`** (#2314, e.g. `balfolk.page: page`): only a plain event list at `/`, no JavaScript, no map, no login. Rows grouped by month: date/time, title (link to the event's own `url` if http(s), else `https://<domain>/events/{id}`), price, town/country, style chips (tag `color`), 🎓 for workshops, bands, instructors. Cancelled rows are struck through. Filters are links (`?when=past`, `?country=DE`, `?region=`, `?town=`, `?tag=`, `?type=<group>`, `?musician=<id>`, `?instructor=<id>`, `?page=N`, 300 rows a page; `?workshop=1` = `?type=workshop`). The filter bar has one button per format group of the tag vocabulary (tags with an `emoji`, grouped by `home_group`, as the v1 home page: Ball = bal-folk + fest-noz, Workshop = its four tags, …) (#2362). Below it a place drill-down with event counts: countries → the chosen country's regions → that region's towns (#2363); region spellings are merged through the region aliases (webmin), so add an alias when a region shows twice (e.g. `Saxony` → `Sachsen`); events without a country are not listed there. Every other path redirects (301) to the same path on `domain`. Its canonical is its own `/`.

Hosts not listed get the default variant, as before. Until a variant has its own templates, its pages fall back to the default ones. On a `v2` domain the admin pages keep their v1 content and run in the v2 admin frame (#2368): grouped side menu (Termine, Verzeichnis, Zu prüfen, Import, System; a drawer on phones), "Admin N" badge with everything waiting, v2 colours in light and dark mode. nginx: add the second domain to the `server_name` of the HTTPS server blocks in `deploy/nginx/dansal.conf` and to the certificate (`certbot --expand -d balfolk.jetzt -d balfolk.today`); `proxy_set_header Host $host` must stay, since dansal-web picks the variant from it.

### ActivityPub relay

What dansal sends and accepts, for admins of other fediverse servers, is described in [FEDERATION.md](../../FEDERATION.md).

**Outgoing.** Every published event of an organization is sent, once, three ways:

1. `Create` from the organization's actor to the organization's followers (always).
2. `Announce` (boost) from the relay actor (`relay_actor_name`) to the relay's followers.
3. `Create` from the relay actor to followers of each of the event's tags (`/tags/{slug}`).

**When (#2387).** Every delivery poll (`poll_secs`) looks at all upcoming published events, not only the next 100:

- 1 goes out as soon as the event is published, whatever its start date.
- 2 and 3 go out once the event starts within `ap_announce_days` (default 60; `0` = no limit), so every event gets the same notice period, however many others there are.
- At most 3 new events per audience (relay, tag followers, each organization) per poll, earliest start first; the rest follow in the next polls. A bulk or series import therefore reaches an organization's followers over a few polls, not in one burst.
- Events that have already started, and cancelled events nobody received yet, are not announced.
- Rollout: the first run of this version stores its time (site setting `ap_announce_since`). Events created before it are treated like 2 and 3 for the organization's followers too, so the backlog drains gradually instead of in one go; nothing is skipped or marked as sent without sending.

The poll also pings IndexNow for newly published and cancelled events, in one batch per poll.

An organization can opt out of 2 and 3 on its edit page ("Share through the instance relay and with tag followers", stored as `organizations.relay_opt_out`, default off = shared). Opting out applies from then on; nothing already sent is withdrawn. Opting back in shares the organization's upcoming events that were held back on the next delivery poll. Webmin's "Re-deliver to relay followers" skips opted-out organizations. 
**Changes after sending (#2032).** Every five minutes the web server compares each event it has sent with the event as it is now, whatever changed it (edit form, API, feed import, cancel button):

- content changed (title, time, venue, description, price, availability, cancellation, image) → `Update` to everyone who got it: the organization's followers, the relay's and the tag followers;
- unpublished, deleted or no longer visible → `Delete` (`Tombstone`); moved to another organization → `Move`, and a `Create` to the new organization's followers;
- over → no longer watched.

At most 50 such sends per run; the rest follow in the next run. Events sent before this existed are taken over silently: nothing is resent on the first run. The post shows a ❌ cancelled / 🔁 postponed line, the admission (free, donation, price or price range, sold out, few tickets left) and the ticket link (booking URL, or the event page when registration is open).

**Event objects for event platforms (#2022).** Mastodon and similar servers get a `Note`. Gancio, Mobilizon and Pavillion import `Event` objects and do little with a `Note`, so each push is sent per recipient: an `Event` if the recipient's inbox host is in `ap_event_hosts` or its server software is in `ap_event_software`, otherwise a `Note`. The software comes from the host's NodeInfo, cached in `remote_instances` (web DB) for 24 h, a failed lookup for 1 h; any failure means `Note`. The relay boosts an `Event` with an `Announce` of the Event's address only (FEP-8a8e). The Event lives at `/events/{id}/ap-event` (the Note keeps `/events/{id}`; the outbox stays Notes) and carries the time zone (`timezone`, FEP-8a8e), offers and the payment link (FEP-0ea0), and Mobilizon's `joinMode: external` with the ticket/event link, so Mobilizon doesn't offer its own registration. Pavillion has no NodeInfo: list such instances in `ap_event_hosts`.

**Incoming.** Follows of the relay, organization and tag actors are always accepted. Incoming `Create`/`Announce`/`Update` of events depend on `relay_mode`:

- `broadcast`: acknowledged (202) and ignored; nothing is stored.
- `bidirectional`: stored in `federated_events` only when the sender is an account a local actor follows (accepted follow). Shown on the home page only with `show_federated_events: true`.

Unset, `relay_mode` is `bidirectional` when `show_federated_events` is on and `broadcast` otherwise. Webmin's site-config page shows the effective mode and the opted-out organizations.

**Fediverse accounts as event sources (#2024).** An admin can add a fediverse account (a Mobilizon group, a Gancio instance, any account that publishes `Event` objects) as a feed source: *Feed sources → New*, type "Fediverse account", the account as `@name@server` or URL, and an organization. The organization's actor follows the account; the source list shows the follow state (awaiting confirmation, confirmed, rejected). Nothing is polled: the account's `Create`/`Update`/`Announce` of `Event` objects are imported like a feed (dedup, venue matching, the source's tags, template, category filter, time window and publish mode), a `Delete` or a draft unpublishes the event. These sources are not subject to `relay_mode`, and their events don't go to `federated_events`. dansal-web hands them to the API over the admin socket (`admin_socket` in web.yaml; derived from `db_path` when unset: `/var/lib/dansal/<instance>/dansal.sock`). The organization page lists the confirmed accounts under "Follows:", and the actor has a `following` collection. Follows made earlier on the organization edit page were turned into such sources once, at the first start of this version (no new Follow is sent). Deleting the source sends `Undo{Follow}`. The account's outbox is read when the source is added, when the follow is accepted, and every `ap_outbox_catchup_hours` (web.yaml, default 24, 0 = off): its upcoming events are imported the same way (at most 5 pages / 200 items per read, fetched signed with the relay key). Events missing from the outbox are left alone, since an outbox is paged; only a `Delete` unpublishes. A failed read (e.g. 401/403) shows in the source's last result and counts as a failure like a feed error.

**Integrity proofs (FEP-8b32).** Incoming `proof` fields (Data Integrity / `eddsa-jcs-2022`, as Mastodon 5 forwards them) are not verified and never replace the HTTP signature. dansal does not forward other servers' activities — the relay only boosts this instance's own events — so there is nothing to pass proofs on to. A proof on an incoming Event object is kept unchanged in `federated_events.raw_json`; dansal's own activities carry no proof (its actors have RSA keys only).

Per-user sharing settings (as in Mastodon 5) don't apply: organizations, not users, publish events here.

**Known servers and blocking (#2031).** dansal-web keeps a directory of every fediverse server it talks to (`remote_instances` in web.db): servers of followers, tag followers and followed accounts, servers that send activities, and servers it delivers to. For each it records the last inbound activity, the last successful and failed delivery (with the error), and NodeInfo (software, version, name, user count), refreshed daily (hourly after an error, at most 20 servers every 10 minutes). Servers with no followers or follows that were silent for 180 days are dropped. Webmin's *Fediverse* page lists them with follower/follow counts and the deliveries of the last 7 days, filters by software, errors and blocked, queues a NodeInfo refresh, and blocks or unblocks a server (with a reason). A block takes effect within 30 seconds: the server's signed activities, Follows included, are answered 403, nothing is delivered to it (queued retries are dropped), its outbox isn't read, and its federated events are hidden. Its followers stay stored, so unblocking restores everything.

**Boosts and favourites (#2041).** A `Like` or `Announce` of an event's post (the Note `/events/{id}` or the Event object `/events/{id}/ap-event`) is stored once per remote account and kind in `event_reactions` (web.db); `Undo` removes it, and so does the account deleting itself. The event page shows only the counts ("In the fediverse: 🔁 Boosts 12 · ⭐ Favourites 30"), hidden while both are zero, never who reacted. Reactions on unknown or unpublished events are ignored, blocked servers can't send any, and the counts aren't federated back.

**Event hashtags and fediverse photos (#2034).** Every event's posts carry its own hashtag, `#<event_hashtag_prefix>_<short code>` (web.yaml `event_hashtag_prefix`, default `dansal`, letters and digits; empty turns it off), e.g. `#dansal_4f3a9c21`, in addition to the topic hashtags and not counted against their limit. When an account an organization actor follows (accepted follow, e.g. a Pixelfed photographer) posts a photo with that hashtag, the photo is staged for review and the admins are notified; *Fediverse photos* (`/admin/remote-images`) approves, rejects or removes it. A post with hashtags of several events is ignored. An approved photo is linked, never downloaded or proxied, and shown, with a credit link to the post, only where the event has no uploaded image: event page, JSON-LD, social preview, embed and the event's fediverse posts. Editing the post updates it (a new photo needs approval again; removing the hashtag detaches it), deleting the post removes it. When this version is first deployed, every open fediverse post of an event gets one `Update` (the new hashtag changes its text), spread over the reconciliation runs.

### Review inbox (`/admin/review`, #2369)

One page for everything waiting on a decision, one queue per tab, counts from `GET /api/v1/dashboard/attention` (also the v2 menu and the v1 nav badge): visitor suggestions (address confirmed), possible duplicates, imports in review mode, suggestions with unconfirmed address, published upcoming events without a venue, organizers' pending edits, registrations, fediverse photos, feed suggestions, bookings awaiting approval. Imports, photos and feed suggestions are admin-only; a user sees the other queues for their organizations. Actions are the existing admin routes (publish, decline with reason, reject/unreject, accept duplicate, approve photo/edit/feed); registrations and bookings link to their own pages.

### v2 admin pages (#2370–#2374)

On a `v2` domain, beyond the frame: edit forms with a section nav (event, organization, venue, musician) number their visible sections, sticky action bars sit below the band, simple admin tables become cards on phones (`static/v2/admin.js` labels the cells from the header). Both variants: the users page has a stats line and a client-side filter row (search, role, organization incl. "without organization", only disabled); Feeds, category mappings and the folkdance.page sync/aliases share one tab row; an org dashboard shows how many of its upcoming events wait in the review inbox.

### Webmin: `webmin.yaml`

| Key | Description |
|---|---|
| `listen` | Bind address (default `127.0.0.1:8090`) |
| `dansal_url` | Internal URL of the dansal API |
| `admin_socket` | Must match `server.admin_socket` in `config.yaml` |
| `web_db_path` | Path to dansal-web's `web.db` (for site-config editing) |
| `instance` | Systemd instance name, used for the dashboard unit status |
| `site_name` | Display name in the webmin navigation header |
| `webmin_domain` | Public subdomain for `deploy-nginx-webmin` |
| `crl_path` | CRL shown on the dashboard (default `/var/lib/dansal/<instance>/pki/crl.pem`) |

**Identity in structured data.** Webmin's site-config page has two cards that feed the site-wide `WebSite` JSON-LD in every page, without a restart: *External profile links (sameAs)*, one URL per line (Mastodon, GitHub, Wikidata …), and *Publisher* (#2109): the name of whoever runs the instance, its type (`Organization` for a club or company, `Person` for a privately run instance) and an optional website. With a name set, the `WebSite` node gets `"publisher": {"@type", "name", "url", "logo", "sameAs"}`; `logo` is the site icon (`/apple-touch-icon.png`) and only for an Organization, `sameAs` repeats the profile links. Without a name nothing is emitted. Search engines and AI search systems use this to see who operates the site.

## Updating an Existing Instance

Always rebuild all four binaries together and deploy as a unit:

```bash
# Build (as regular user — sudo doesn't have go in PATH)
make build

# Deploy to a specific instance (installs binaries, restarts services)
sudo make deploy INSTANCE=prod
```

## User Management

### Creating Users

```bash
# Create a user (passwordless — they set one via magic link)
dansal_admin --config /etc/dansal/prod/config.yaml \
  create-user --email user@example.com --role publisher

# Create with a password
dansal_admin --config /etc/dansal/prod/config.yaml \
  create-user --email user@example.com --role admin --password <password>
```

### User Roles

| Role | Description |
|---|---|
| `admin` | Full system access, can manage everything |
| `publisher` | Can create/edit events, manage locations and musicians |
| `user` | Can create events for their own organization only |

### Other User Commands

```bash
dansal_admin list-users
dansal_admin set-role     --email E --role R
dansal_admin set-password --email E --password P
dansal_admin disable-user --email E
dansal_admin enable-user  --email E
dansal_admin delete-user  --email E
```

### Invite Links

Via the webmin interface: **Users → Create Invite**. Set the role and optional organization; the link expires after 48 hours (configurable via `server.invite_expiry_hours`).

Via CLI:
```bash
dansal_admin list-invites
dansal_admin revoke-invite --token TOKEN
```

### Session Management

```bash
dansal_admin list-sessions  --email E
dansal_admin revoke-session --id SESSION_ID
```

### mTLS Certificates for Webmin

The CA, the issued certificates and the revocation list (`crl.pem`) live in the
instance's PKI dir: `server.pki_dir` in `config.yaml`, else `pki/` next to the
database (`/var/lib/dansal/<instance>/pki`). Run the commands as the `dansal` user.

```bash
A="sudo -u dansal /usr/lib/dansal/prod/dansal_admin --config /etc/dansal/prod/config.yaml"
$A mtls-issue --email admin@example.com --days 1095   # also creates the admin user
$A mtls-list                                          # status + CRL expiry
$A mtls-revoke --email user@example.com
$A mtls-crl-renew                                     # re-sign the CRL, keep revocations
```

A certificate opens webmin only for an **enabled admin** whose email is the
certificate's CN. Disabling the user (or changing the role) locks it out at
once — the browser's earlier session cookie is dropped on the next request.

**Revoking a certificate.** `mtls-revoke` adds the serial to `crl.pem`; nginx
refuses the certificate after its next reload. `dansal-crl-reload@<instance>.path`
watches `crl.pem` and reloads nginx whenever it changes — without it, run
`sudo systemctl reload nginx` yourself.

**CRL renewal.** A CRL is valid for one year (its *nextUpdate*). Once that has
passed, nginx refuses **every** client certificate and nobody gets into webmin.
`dansal-crl@<instance>.timer` runs `mtls-crl-renew --due 60` weekly: it re-signs
the CRL when less than 60 days remain, and the path unit reloads nginx. The
webmin dashboard and log warn when less than 30 days remain. With a
passphrase-protected CA key (`mtls-init --encrypt-key`) the timer can't sign:
renew by hand.

**Existing instances** (CA created before #2385): `deploy-nginx-webmin` rewrites
the vhost from the template, which now has `ssl_crl`. It enables it only when
`crl.pem` exists — and then also enables the timer and the path unit:

```bash
sudo make deploy INSTANCE=prod                 # installs the new systemd units
$A mtls-list                                   # check: "CRL valid until …"
$A mtls-crl-renew                              # only if no CRL / expired
sudo make deploy-nginx-webmin INSTANCE=prod    # ssl_crl + timer + path unit
```

A vhost you maintain by hand needs `ssl_crl <pki_dir>/crl.pem;` next to
`ssl_client_certificate`, plus
`sudo systemctl enable --now dansal-crl@prod.timer dansal-crl-reload@prod.path`.
A CA made by older versions of `install-instance` (openssl, in
`/etc/dansal/<instance>/mtls`) can't be used by `dansal_admin`: create a new one
with `mtls-init`, issue new certificates and redeploy the vhost.

### SMTP Configuration

```bash
dansal_admin smtp-show
dansal_admin smtp-set --host smtp.example.com --port 587 --username u@example.com
dansal_admin smtp-set-password
dansal_admin smtp-test --to test@example.com
```

## Backup and Recovery

### Automated Backups

The `dansal-backup@<instance>.timer` systemd timer runs `dansal_admin backup` on a schedule. Enable it during setup:

```bash
sudo systemctl enable --now dansal-backup@prod.timer
sudo systemctl status dansal-backup@prod.timer
```

Backups are written to `server.backup_dir` (default `/var/lib/dansal/<instance>/backups/`).

`server.backup_keep` defaults to 14 (#1493, compliance G13) — after each successful backup, archives beyond that count are deleted, counted separately per kind (full backups, incremental backups, and config backups never evict each other). Set it to any other number to change the retention window, or to `-1` to keep every archive forever. Only dansal's own generated filenames (`dansal-backup-*`, `dansal-incremental-*`, `dansal-config-backup-*`) are ever pruned; anything else placed in `backup_dir` is left alone. A backup written to an explicit `--output` path outside `backup_dir` is never pruned either.

**Upgrading from before #1493:** `backup_keep: 0` used to mean unlimited retention. It now means "use the default" (14). If you were relying on `0` for unlimited retention, change it to `-1` when upgrading.

### Encryption at Rest (#1492, compliance G13)

`scripts/install-instance` (via `make setup-instance`) generates a random key file at `/etc/dansal/<instance>/backup.key` (mode `440`, root:dansal) and points `server.backup_encryption_key_file` at it in `config.yaml`. Whenever that setting is non-empty, every nightly/scheduled backup — both the systemd-timer-driven `dansal_admin backup` and the in-process `backup_interval_hours` scheduler — is encrypted in place with AES-256-GCM immediately after being written, and the plaintext archive is removed. The resulting `dansal-backup-*.tar.gz.enc` files are counted toward `backup_keep`/pruning exactly like unencrypted ones.

Restore an automatically-encrypted archive the same way as a manual `password-backup` one, but pass the key file's contents as the password:

```bash
dansal_admin --config /etc/dansal/prod/config.yaml password-restore \
  --input /var/lib/dansal/prod/backups/dansal-backup-20260101-030000.tar.gz.enc \
  --password "$(cat /etc/dansal/prod/backup.key)"
```

**The key file is not itself backed up by anything in dansal.** Losing it means losing the ability to restore any encrypted archive ever produced with it. Copy it somewhere durable and separate from `backup_dir` as part of initial setup (a password manager, a second host, printed and locked in a drawer — anywhere that isn't next to the backups it protects). Setting `server.backup_encryption_key_file` to empty disables automatic encryption and reverts to plaintext archives.

### Manual Backup

```bash
# Full backup: config + database + images (tar.gz)
dansal_admin --config /etc/dansal/prod/config.yaml backup

# Specify output path
dansal_admin --config /etc/dansal/prod/config.yaml backup --output /tmp/dansal-backup.tar.gz

# Encrypted backup (AES-256-GCM)
dansal_admin --config /etc/dansal/prod/config.yaml password-backup

# Incremental backup (images changed since the previous archive)
dansal_admin --config /etc/dansal/prod/config.yaml backup --mode incremental

# Cumulative backup (images changed since the last full)
dansal_admin --config /etc/dansal/prod/config.yaml backup --mode cumulative
```

### Backup modes and public-key encryption (#1765)

```yaml
server:
  backup_mode: full                 # full | incremental | cumulative (what the nightly timer does)
  backup_encryption_public_key:     # encrypt every archive to these recipients
    - "age1…"                       # age key
    - "ssh-ed25519 AAAA… admin"     # SSH key (ssh-rsa needs >= 2048 bits)
  # backup_encryption_public_key_file: /etc/dansal/prod/backup-recipients.txt
  # backup_include_credentials: true   # keep password hashes in public-key archives only
```

Recipient types the Debian `age` 1.2.1 can decrypt are accepted; post-quantum and plugin recipients are refused. The server keeps only public keys, so keep an identity (an age key or the SSH private key) somewhere else, and a second offline recipient. Decrypt with the Debian tools:

```bash
age -d -i identity.key archive.tar.zst.age | zstd -dc | tar -t
```

Manual passphrase archives: `dansal_admin backup --passphrase-prompt` (or `--passphrase-file`). They are age passphrase archives, and `age -d` decrypts them too.

### What a backup without credentials still contains

Every backup except `password-backup` and `backup_include_credentials: true` removes password hashes, TOTP secrets and pending sign-in flows from `calendar.db`, also from the raw bytes of the file (#2428). Everything else stays, so treat and encrypt every backup as confidential:

| Still in the archive | Why |
|---|---|
| Personal data: accounts, email addresses, bookings, board posts, suggestions | needed for the restore |
| Sessions, API keys, board/manage/verification links | stored as SHA-256 hashes, which don't work as a token |
| Invite links, series invite links, booking QR codes | stored readable, because the site shows them again; invites are single use and expire |
| Passkeys | public keys only |
| OIDC client secrets, syndication API keys | needed by the restored instance |
| ActivityPub private keys (`web.db`) | needed to keep the fediverse identity; encrypted when a database key is configured |
| `config.yaml`, `web.yaml`, `webmin.yaml` in mode archives | hold the SMTP password, bot tokens and session secrets |

**Backups made before this change** may contain password hashes and TOTP secrets in the raw file although they were called credential-free. Delete copies you gave away or stored unencrypted, or treat them like a password database.

### Restore

```bash
# Restore from a backup archive (database restored live, no restart needed)
dansal_admin --config /etc/dansal/prod/config.yaml restore --input /path/to/backup.tar.gz

# Restore encrypted backup
dansal_admin --config /etc/dansal/prod/config.yaml password-restore --input /path/to/backup.enc
```

### Verifying Database Integrity

```bash
sqlite3 /var/lib/dansal/<instance>/calendar.db "PRAGMA integrity_check;"
```

### Restore Testing (#1494, compliance G13)

An unverified backup is not a reliable control — test quarterly that the latest archive actually restores, using a disposable scratch instance so the test never touches live data. This builds on the same scratch-instance pattern used for e2e testing (see the `e2e-testing` skill):

```bash
# 1. Scratch directory with its own config, port, and (empty, fresh) DB.
S=/tmp/dansal-restore-test
mkdir -p "$S/images"
cp packaging/config.yaml "$S/"
sed -i \
    -e 's|^  port: 8000|  port: 18000|' \
    -e 's|^  listen: "127.0.0.1:8000"|  listen: "127.0.0.1:18000"|' \
    -e "s|/var/lib/dansal/calendar.db|$S/calendar.db|" \
    -e "s|/var/lib/dansal/images|$S/images|" \
    -e "s|/var/lib/dansal/dansal.sock|$S/dansal.sock|" \
    -e "s|/var/lib/dansal/backups|$S/backups|" \
    -e 's|^  base_url: ""|  base_url: "http://localhost:18000"|' \
    "$S/config.yaml"

# 2. Start it (uses the binaries already built/deployed for this instance).
/usr/lib/dansal/prod/dansal --config "$S/config.yaml" &
DANSAL_PID=$!
sleep 1

# 3. Restore the latest backup into the scratch instance, not prod.
#    Plaintext archive:
dansal_admin --socket "$S/dansal.sock" restore --input /var/lib/dansal/prod/backups/dansal-backup-<latest>.tar.gz
#    Encrypted archive (#1492):
dansal_admin --socket "$S/dansal.sock" password-restore \
  --input /var/lib/dansal/prod/backups/dansal-backup-<latest>.tar.gz.enc \
  --password "$(cat /etc/dansal/prod/backup.key)"

# 4. Verify.
sqlite3 "$S/calendar.db" "PRAGMA integrity_check;"
sqlite3 "$S/calendar.db" "SELECT COUNT(*) FROM events;"   # sanity-check against the live instance's rough count

# 5. Tear down — never leave the scratch instance running.
kill "$DANSAL_PID"
rm -rf "$S"
```

Record the test date and result (pass/fail, row counts checked) somewhere durable — a line in the operator's own runbook or incident log is enough; there is no automated timer for this yet (a possible follow-up, not currently scheduled).

## System Maintenance

### Database Vacuum

```bash
dansal_admin --config /etc/dansal/prod/config.yaml vacuum
```

### Feed Fetching

**Events gone from their source (#2028).** After every successful run, the source's upcoming published events are compared with what the run delivered. An event missing once is noted silently; missing in the next successful run too, the source's "Event missing from the source" setting applies: *flag* (default) notifies admins and shows a "no longer in source" badge (*Events* list, filter `?source_missing=1`), *cancel* cancels it the normal way (Telegram, fediverse and feeds announce it) and notifies admins. Events are never deleted, and an event edited by hand is only flagged. Not counted as missing: events later than the latest event the run delivered (many feeds only publish the next weeks), events dropped by the category filter, and past events. The check is skipped, with the reason in the source's last result, when the run delivered nothing, an entry failed to import, or the run delivered less than half of the previous run (a broken feed rather than mass deletion; the new level is accepted for the next run). Fediverse sources are never checked.

**How feeds are fetched (#2395).** The scheduled run (`fetch-all`) takes a source only when its "Fetch interval (hours)" (`fetch_interval_hours`, 1–168, default 1) has passed since its last fetch; "Run" and bulk fetches ignore the interval. Sources on the same host are fetched one after another, different hosts in parallel. A timeout, a refused or reset connection, a body cut off mid-transfer or a 502/503/504 is retried once after 3 s; other 4xx/5xx are not. Single-request feeds are asked conditionally (`If-None-Match` / `If-Modified-Since` from the last successful run): a `304` counts as a successful run ("not modified (HTTP 304)" in the last result) and skips the missing-event check, since nothing delivered doesn't mean the events are gone. An HTTP error from a TEC (The Events Calendar) JSON feed is a failure now, not an empty list; only TEC's "page does not exist" past the last page ends the list. A source skipped because robots.txt disallows it is logged as a warning when that changes, otherwise at debug level.

**Sitemap + iCal per event (#2391).** For sites with no calendar feed, only an iCal file per event page (WordPress EventPrime). Type "Sitemap + iCal per event": the URL is the site's `sitemap.xml` (a sitemap index is followed one level), and "Path of the event pages" (`sitemap_path`, e.g. `/Veranstaltung/`) picks the event pages; other paths and other hosts are ignored. Each page's iCal export is imported like a feed, its event type label (e.g. "Balfolk Workshop") becomes the category — map it to a tag under *Category mappings*, one tag per label; a page without a label or with an unmapped one is named in the source's last result, the type is never guessed from the title. Pages are read one at a time (2 s apart, at most 40 per run, robots.txt checked for each page); a page whose sitemap `lastmod` is unchanged is not fetched again (kept in memory; after a restart all pages are read once). The sitemap `lastmod` is the events' change date. If a page fails or the cap is reached, the rest is imported and the missing-event check is skipped, with the reason in the last result. New source: start it in review mode and match its venues once (the iCal location is often an address only).

**Review mode (#2026).** A feed source's "Publish" setting is *automatically* (default) or *after review*. In review mode new events from that source stay unpublished; admins are notified once per run and find them at *Events → 🛂 Awaiting review*. *Reject* keeps an event unpublished for good: later imports update its fields but never publish it, and the reject survives re-imports. Publishing an event by hand also clears a reject. Feed updates no longer re-publish an event an admin unpublished.

```bash
# Manually trigger a fetch of all configured feed sources
dansal_admin --config /etc/dansal/prod/config.yaml fetch-all

# Check the fetch timer
sudo systemctl status dansal-fetch@prod.timer
```

### Deleting an organisation, location, series, musician or instructor (#1792)

`dansal_admin delete --type KIND --id N` removes one entity. Without `--confirm` it only prints what would change; with `--confirm` it applies the change. Requires `server.allow_admin_delete: true`.

- **organisation:** its feed URLs are deleted. Its events and series stay, without the organisation.
- **location:** its events and timetable entries stay, without the location. Its rooms are deleted with it.
- **series:** its events stay and leave the series.
- **musician, instructor:** events stay; only the links are removed.

Event templates that belong to a deleted organisation or location are removed by the web server, at startup and then hourly, because the templates live in its database.

### Pruning Orphaned Images

```bash
dansal_admin --config /etc/dansal/prod/config.yaml prune-images
```

### Location Data Maintenance

```bash
# Fill missing address/town fields by parsing location names (dry-run by default)
dansal_admin --config /etc/dansal/prod/config.yaml fill-location-fields

# Apply changes
dansal_admin --config /etc/dansal/prod/config.yaml fill-location-fields --apply
```

### Logs

Services log to the systemd journal:

```bash
journalctl -u dansal@prod -f
journalctl -u dansal-web@prod -f
journalctl -u dansal-webmin@prod -f
```

**Blocked forms (#2220).** When a visitor presses Send or Save and the form checks refuse it, the browser reports it and dansal-web logs one line per blocking field — never what was typed, never the IP:

```
form-blocked: form=suggest ref=- field=url problem=format visible=false build=v1.8.8-53 os=Linux browser=Firefox/153
form-blocked: form=evt-form ref=4711 field=start_time problem=missing visible=true build=v1.8.8-53
```

`ref` is the record the form edits (then no os/browser), `-` otherwise. `problem` is `missing`, `format`, `too_short`, `too_long`, `range`, `step`, `rule` (a wizard rule), `server` (a field the API refused) or `other`. `visible=false` means the field could not be seen or opened when Send was pressed — almost always a form bug worth an issue; `section` means it sat in a step, section or `<details>` the visitor can open. Find them with `journalctl -u dansal-web@prod --since today | grep form-blocked:`. The privacy page shows a sentence about these reports below your own text.

## Troubleshooting

### Service Won't Start

```bash
# Check status and recent log output
sudo systemctl status dansal@prod
journalctl -u dansal@prod --since "5 min ago"
```

Common causes:
- **Port already in use**: Another process is on the configured port. Check with `ss -tlnp`.
- **Config file missing or malformed**: Confirm `/etc/dansal/prod/config.yaml` exists and has valid YAML; `server.base_url` must be set.
- **Binary not installed**: Run `make build && sudo make deploy INSTANCE=prod`.

### Database Issues

```bash
# Check disk space
df -h /var/lib/dansal/prod/

# Verify integrity
sqlite3 /var/lib/dansal/prod/calendar.db "PRAGMA integrity_check;"
```

### Login Problems

- **"Account disabled"**: Re-enable with `dansal_admin enable-user --email E`.
- **Account locked after failed attempts**: only password login is locked, for `login_failure_window_secs`. The user can sign in with a login link, which also lifts the lock, or you run `dansal_admin enable-user`. An account an admin disabled is never re-enabled automatically. Before #2384 the lock disabled the account for good; such accounts stay disabled until `enable-user`.
- **Admin cannot sign in with a passkey** ("needs PIN or biometrics"): admin accounts need a passkey that verifies the user. Sign in with a login link and register one that has a PIN or biometrics.
- **Passkey errors**: Verify `server.base_url` matches the actual origin (WebAuthn is origin-bound). On a second domain, `https://<domain>/.well-known/webauthn` must list it and be served as JSON without a redirect.

### Feed Import Issues

```bash
# Test a manual fetch to see error output
dansal_admin --config /etc/dansal/prod/config.yaml fetch-all

# Check the fetch timer log
journalctl -u dansal-fetch@prod -n 50
```

---

**Need help?** Open an issue on [GitHub](https://github.com/ademant/dansal/issues).

**Security issues?** Use the contact set in `security_contact` in `web.yaml`, or open a private GitHub advisory.
