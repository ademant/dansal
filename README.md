# dansal — Dance Event Management System

**Open-source calendar and event platform for folk and social dance communities**

[![License](https://img.shields.io/badge/license-MIT-blue.svg)](LICENSE)
[![Go](https://img.shields.io/badge/go-1.27%2B-blue)](https://go.dev/)
[![SQLite](https://img.shields.io/badge/database-SQLite-blue)](https://sqlite.org/)

## 🎯 What is dansal?

dansal helps dance communities organize, publish, and discover events — from bal-folk and fest-noz to workshops, festivals, and open sessions. It runs as a self-hosted service and federates with the wider fediverse via ActivityPub.

## ✨ Key Features

**Event discovery**
- Interactive map with clustered pins, weekly calendar, and filterable future list
- Filter by type (ball, workshop, festival, concert, …), dance style, town, and date range
- Phone layout: a bottom tab bar switches the homepage between map, calendar and list; swipe to change the day in the calendar
- Synced mini-calendar
- Search by country and region, pages per dance style (`/dances`), and a printable seven-day `/agenda`, filterable by organization or venue
- "Navigate with…" links on event and venue pages (OpenStreetMap, Apple Maps, Google Maps, Android map apps)
- Structured data (JSON-LD Schema.org Event) and per-page titles and descriptions for search engines
- iCal export per event and per venue

**Event management**
- Create, edit, publish, and cancel events via a web admin UI
- Recurring event series with shared banner image and template defaults
- Multi-location events (e.g. workshops and ball in different buildings) with a primary/extra location model
- Image uploads (AVIF/JPEG) for events, series, organizations, musicians, venues, and instructors; AI-generated badge overlay when flagged
- Suggest-an-event wizard for unauthenticated submissions (image upload and later amendments via a standing edit link; text edits on published suggestions go through admin review)
- Multi-step duplicate detection (UID, URL, location+time, title+time, fuzzy), with a side-by-side page to resolve flagged pairs
- Timetable per event (schedule slots)
- Venues with rooms and three-state accessibility attributes (yes / no / not specified: wheelchair, hearing loop, quiet room, smoke-free, …), editable per room and in bulk
- Edit forms that only enable Save when something changed, mark required fields, and point at the field a refused save names
- Musician name variants, and merging duplicate musicians

**Feeds & import**
- Automatic import from iCal, JSON (Gancio), and RSS feeds, attached to organizations
- Import preview with duplicate detection before confirming
- Fediverse accounts (Mobilizon groups, Gancio instances, …) as event sources: their events are imported like a feed
- Per-source review mode: imported events wait for approval before they go public; events that vanish from a feed are detected
- Imports respect robots.txt; title-only cancellations ("ABGESAGT …") are flagged to an admin instead of silently cancelling
- The source of an imported event is credited on its page, in feeds and on the fediverse
- Location alias matching so feed venue names auto-resolve across imports
- Suggest-a-feed wizard for unauthenticated visitors: preview + location mapping up front, admin/org-member approval before the feed goes live
- A venue created by a suggestion is flagged for review, with nearby existing venues offered instead

**Organizations & musicians**
- Organization pages with upcoming/past events and musician rosters
- Musician and instructor profiles with MusicBrainz, Wikidata, Discogs, and social links
- Role-based access: admins manage everything; publishers manage their org's events; users create events

**Community & communication**
- Per-event bulletin board: ride-sharing, accommodation offers, ticket exchange, lost & found
- Board posts with optional image attachments (up to 5)
- Email, Telegram, and Matrix notifications for board activity
- Optional public Matrix room per event that mirrors its board
- Telegram group announcements: new, changed and cancelled events posted to an instance group and to each organization's own group
- Verified board sessions (email confirmation, no account required)

**Fediverse / ActivityPub**
- Each organization has a fediverse actor (`@org@instance`); followers receive event announcements
- Relay actor for cross-instance discovery; organizations can opt out of relay sharing
- `Event` objects for event platforms (Mobilizon, Gancio, Pavillion), `Note`s for microblogs; changes and deletions are sent as updates
- Server directory with blocking of individual instances
- IndexNow pings on publish for fast search-engine indexing

**Embeds, displays & print**
- Embeddable widgets for other websites: event list, next events, calendar, month grid, venue map, single event, organization, timetable (`/embed/…`), filterable by tags, country or distance from a point
- `/display`: full-screen monitor mode for a venue or organization (single events or a list, cycling pages), plus a timetable screen
- Image and poster of an organization's next events, and print/SVG export of timetables

**Booking**
- Optional per-event registration with ticket capacity, pricing (free / donation / fixed / tiered), and booking URL
- Capacity tracking; admin dashboard for registrations

**Authentication**
- Password + optional TOTP second factor
- Passkey (WebAuthn)
- Magic link via email, Telegram, or Matrix
- Invitation-link registration (admin-confirmed or self-service)

**Internationalisation**
- 12 UI languages: Breton, Catalan, Czech, German, English, Spanish, French, Italian, Dutch, Polish, Portuguese, Ukrainian
- Per-visitor language preference stored in a cookie; Accept-Language fallback
- Configurable date and time notation

**Operations**
- SQLite databases; automatic schema migrations
- Five binaries: API server, web frontend, admin CLI, web admin UI, docs server
- Prebuilt `.deb` packages (amd64, arm64) attached to every [GitHub release](https://github.com/ademant/dansal/releases)
- Multi-instance support (dev/test/prod) from one install
- Runtime config without restarts (IndexNow key, site name, banner, board settings, …)
- Automated SQLite backups

## 🏆 Why dansal?

### Vertical Domain Expertise
- **Only platform specifically designed for bal-folk/folk-dance events**
- Pre-built understanding of: venues with multiple rooms, dance workshops, festivals, musicians, instructors, organizations
- **Tag-based categorization** instead of rigid boolean fields (e.g., `bal-folk`, `fest-noz`, `workshop`, `dance-workshop`, `music-course`)

### Advanced Architecture
- **Four independent services** built from a single monorepo:
  - `dansal`: REST API + core logic + calendar.db
  - `dansal-web`: Web frontend + ActivityPub + web.db
  - `dansal-webmin`: Admin web UI
  - `dansal-doc`: Documentation server
- **Dual database design**: Separates content (calendar.db) from presentation/ActivityPub state (web.db)

### Sophisticated Data Management
- **5-tier deduplication** prevents duplicate events from multiple feeds:
  1. Exact UID match
  2. Exact URL match
  3. Location + start_time ±3h
  4. Title + start_time ±3h
  5. Fuzzy title + source + start_time ±3h (flags for admin review)
- **Location aliasing**: Feed locations auto-match to DB locations after first manual mapping
- **Parent-child locations**: Rooms inherit address/coordinates/parking from parent buildings
- **Geocoding cache**: Reduces external API calls

### Flexible Import/Export
- **Supports iCal, JSON, RSS** for both import and export
- **Regular feed imports** with automatic deduplication
- **Single iCal link imports** for one-off events
- **WordPress plugin integration** via REST API
- **Template-based event creation** for recurring events

### Multi-Interface Administration
- **CLI (`dansal_admin`)** for power users and scripting
- **Web admin UI (`dansal-webmin`)** for browser-based management
- **Privileged Unix socket** for admin operations (no network exposure)

### Self-Hosted Focus
- **No SaaS**: Full control over data and deployment
- **Systemd integration**: Proper service management with template units
- **SQLite databases**: No external DB server required, easy backups

### Internationalization
- **12 built-in languages**: Breton (br), Catalan (ca), Czech (cs), German (de), English (en), Spanish (es), French (fr), Italian (it), Dutch (nl), Polish (pl), Portuguese (pt), Ukrainian (uk)

## 📖 Documentation

| Audience | Guide |
|---|---|
| Visitors & dance enthusiasts | [Visitor Guide](docs/guides/VISITOR_GUIDE.md) |
| Event organizers & users | [User Guide](docs/guides/USER_GUIDE.md) |
| System administrators | [Admin Guide](docs/guides/ADMIN_GUIDE.md) |
| Developers | [Developer Guide](docs/guides/DEVELOPER_GUIDE.md) |
| REST API reference | [API.md](docs/reference/API.md) |
| Fediverse developers & federating instances | [FEDERATION.md](FEDERATION.md) |
| All documentation, by audience | [docs/](docs/README.md) |

## 🔧 Quick Start

```bash
# 1. Build
go version   # must be 1.27+
make build

# 2. Set up a new instance (interactive — asks for ports, domain, SMTP, …)
sudo scripts/install-instance

# 3. Deploy
sudo make deploy INSTANCE=dev
```

See [Admin Guide](docs/guides/ADMIN_GUIDE.md) for full installation and configuration instructions.

## 📐 Architecture

![dansal architecture overview](docs/architecture.svg)

| Component | Binary | Default port |
|---|---|---|
| REST API | `dansal` | 8000 |
| Web frontend + ActivityPub | `dansal-web` | 8080 |
| Web admin UI | `dansal-webmin` | 8090 |
| Per-instance docs server (serves `wiki/`) | `dansal-doc` | 8070 |
| Admin CLI | `dansal_admin` | — |

`dansal` is the only component with real data. `dansal-web` and `dansal-webmin` are both clients of its REST API (`dansal-webmin` also uses a local Unix socket for privileged admin actions, and reads/writes `web.db` directly for runtime site settings); `dansal-doc` is fully standalone and never talks to `dansal` at all. nginx sits in front of everything as a reverse proxy and TLS terminator; every service binds to `127.0.0.1` only.

Two SQLite databases: `dansal`'s `calendar.db` (events, locations, organizations, musicians, users — the source of truth) and `dansal-web`'s own `web.db` (ActivityPub state, runtime site settings, caches). Uploaded images (events, organizations, musicians, venues) live under one shared directory tree, separate from `dansal-web`'s own tiny directory for instance branding (logo/banner/favicon).

Config: `/etc/dansal/<instance>/{config,web,webmin,doc}.yaml`

### Logs

Every service logs to journald. Each entry carries a priority that matches its level, so you can filter by severity:

```bash
journalctl -u dansal@dev -p err        # errors only
journalctl -u dansal@dev -p warning    # warnings and errors
```

Set `log_level` (`debug`, `info` (default), `warning` or `error`) at the top of `config.yaml`, `web.yaml`, `webmin.yaml` or `doc.yaml` to choose the minimum level written. See the [Admin Guide](docs/guides/ADMIN_GUIDE.md) for details.

## 📞 Support & Community

- **Bug reports & feature requests**: [GitHub Issues](https://github.com/ademant/dansal/issues)
- **Discussions**: [GitHub Discussions](https://github.com/ademant/dansal/discussions)

## 🤝 Contributing

Contributions are welcome — code, translations, and documentation alike. See [CONTRIBUTING.md](CONTRIBUTING.md) for guidelines.

## 📜 License

[MIT License](LICENSE) — Copyright © 2026 ademant and dansal contributors
