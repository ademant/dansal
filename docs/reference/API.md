# dansal API Reference

REST API served by the `dansal` binary. All endpoints are under the base URL configured as `server.base_url` in `config.yaml`.

**Endpoint reference: [`cmd/dansal/openapi.yaml`](../../cmd/dansal/openapi.yaml)** (OpenAPI 3.1, also served by every instance at `GET /api/v1/openapi.yaml`). It lists every route with its parameters, request/response schemas, auth requirement and status codes, and a test (`TestOpenAPICoversEveryRoute`) fails the build when a route is added or removed without updating it (#1970). Load it into any OpenAPI tool (Swagger UI, Redoc, client generators). This document explains the concepts — authentication flows, roles, pagination, caching, deduplication, webhooks — and its route lists are overviews; where they disagree with the spec, the spec wins.

For the `dansal_web` frontend's own routes (public pages, feeds, `/embed/*` widgets, **OSM tile proxy**), see [WEB.md](WEB.md).

## Table of Contents

- [Base URL](#base-url)
- [Browser access (CORS)](#browser-access-cors)
- [Authentication](#authentication)
- [Roles and Permissions](#roles-and-permissions)
- [Content Negotiation](#content-negotiation)
- [Pagination](#pagination)
- [Caching and Conditional Requests](#caching-and-conditional-requests)
- [Info and Health](#info-and-health)
- [Vocabulary](#vocabulary)
- [Errors](#errors)
- [Authentication Endpoints](#authentication-endpoints)
- [Sessions](#sessions)
- [Users](#users)
- [Publishers](#publishers)
- [Dashboard](#dashboard)
- [Registration](#registration)
- [WebAuthn Credentials](#webauthn-credentials)
- [OIDC / SSO](#oidc--sso)
- [TOTP](#totp)
- [API Keys](#api-keys)
- [Publisher Webhooks](#publisher-webhooks)
- [Organizations](#organizations)
- [Locations](#locations)
- [Musicians and Instructors](#musicians-and-instructors)
- [Tags and Dances](#tags-and-dances)
- [Events](#events)
- [Event Series](#event-series)
- [Timetable](#timetable)
- [Images](#images)
- [Fetch Sources](#fetch-sources)
- [Contact Posts](#contact-posts)
- [Bookings](#bookings)
- [Anonymous Event Suggestions](#anonymous-event-suggestions)
- [Invites](#invites)
- [Telegram Webhook](#telegram-webhook)
- [Entity Redirects](#entity-redirects)
- [Deprecated routes](#deprecated-routes)
- [Status Codes](#status-codes)

## Base URL

```
http://localhost:8000
```

Production example:
```
https://api.dansal.example.com
```

## Browser access (CORS)

Every response carries `Access-Control-Allow-Origin`. When `server.allowed_origins` in `config.yaml` is set, a request's `Origin` is echoed back only if it matches an entry (an entry `*` allows any origin); otherwise no `Access-Control-Allow-Origin` header is sent. When the list is not set, the origin of `server.base_url` is sent. When `allowed_origins` and `base_url` are **both** unset, CORS is blocked for all origins — the server logs a warning at startup and sends no `Access-Control-Allow-Origin` header (#1856; the previously-vulnerable fallback to `*` was removed). Responses with a specific origin add `Vary: Origin`.

Preflight (`OPTIONS` with `Access-Control-Request-Method`) is answered directly with `204`:

- `Access-Control-Allow-Methods: GET, POST, PUT, PATCH, DELETE, OPTIONS`
- `Access-Control-Allow-Headers: Content-Type, Authorization, X-User-Role, X-User-ID`
- `Access-Control-Max-Age: 86400`

A bare `OPTIONS` request without that header is not a preflight and reaches the normal route, so the write-endpoint schema responders in [Discovering request body shape](#discovering-request-body-shape-options) still work.

## Authentication

Protected endpoints require a bearer token:

```http
Authorization: Bearer <token-or-api-key>
```

Tokens are issued by:
- `POST /api/v1/login` (email + password)
- `POST /api/v1/login/magic/consume` (magic link)
- WebAuthn login (`POST /api/v1/auth/webauthn/login/finish`)
- OIDC/SSO login or invite redemption (`POST /api/v1/oidc/callback`) — see [OIDC / SSO](#oidc--sso)
- `POST /api/v1/cert-login` (mTLS client certificate)

**API keys:** Begin with `ak_`. Created via `POST /api/v1/apikeys`. Optional expiration via `expires_at`; no scopes.

**Session tokens:** Expire after `server.token_expiration_hours` (default: 24 hours).

**Public endpoints** return published data only. Authenticated requests may return additional fields (e.g., unpublished events for the owner's organization).

## Roles and Permissions

| Role | Permissions |
|------|-------------|
| `admin` | Full access; bypasses organization membership checks |
| `publisher` | Read + create/publish events within allowed organizations |
| `user` | Read + write for their own organizations only |

There are exactly three roles. Unauthenticated access is equivalent to read-only on published data.

## Content Negotiation

Several GET endpoints support alternative output formats via the `Accept` header:

| `Accept` Header | Format |
|-----------------|--------|
| `application/json` | JSON (default) |
| `text/calendar` | iCalendar (RFC 5545) — events endpoints |
| `application/atom+xml` | Atom feed (RFC 4287) — events, musicians, locations, organizations |
| `application/geo+json` | GeoJSON (RFC 7946) — locations endpoint |

```bash
# Get events as iCalendar
curl -H "Accept: text/calendar" http://localhost:8000/api/v1/events

# Get locations as GeoJSON
curl -H "Accept: application/geo+json" http://localhost:8000/api/v1/locations
```

## Errors

An error answer is JSON with `error` (a readable message) and, where a client can react to it, `error_code`. When the refusal is about one property of the request body, the answer also names it in `field` (the API property name, #2217), so a form can mark that input:

```json
{ "error": "start_time is required", "error_code": "required", "field": "start_time" }
```

`error_code` with a `field` is one of `required` (missing or empty), `invalid` (wrong format or value), `duplicate` (already used by another record, usually `409`) or `reserved` (a name the server keeps for itself, `409`). Events (`title`, `start_time`, `end_time`), organizations (`name`, `actor_name`), locations, musicians, instructors, dances, series, collections, contact posts and feed suggestions use it.

An unparseable `end_time` and an `organization_ids` entry that names no organization answer `400`; nothing of the request is stored then, as an update is one transaction.

## Fields only for signed-in callers

Who edited or suggested a record is left out of answers to requests without a login (#2437): `updated_by` (locations, musicians, organizations, instructors, timetable entries), and on events `changed_by`, `suggester_email`, `suggester_name`, `pending_edit_json`, `pending_edit_submitted_at`. These answers carry `Vary: Authorization`.

## Pagination

Every list endpoint that returns a row set potentially larger than a handful of entries supports the same `limit`/`offset` pair and reports the total matching row count via a response header, rather than each endpoint inventing its own convention:

- `limit=N` — max results per page (default 100, max 1000)
- `offset=N` — number of matching rows to skip

The response includes an `X-Total-Count` header: the total number of rows the filters would match **before** `limit`/`offset` is applied, so a client can compute page count without a separate `COUNT(*)` request.

```bash
curl -D- "http://localhost:8000/api/v1/events?limit=20&offset=40" | grep -i X-Total-Count
```

This applies to: `GET /api/v1/events`, `/api/v1/locations`, `/api/v1/instructors`, `/api/v1/musicians`, `/api/v1/organizations`, `/api/v1/users`, `/api/v1/apikeys`, `/api/v1/feeds`, `/api/v1/feeds/suggestions`, `/api/v1/series`, `/api/v1/invites`, `/api/v1/events/{id}/bookings`, `/api/v1/contact-posts`, and `/api/v1/events/{id}/contact-posts`.

A handful of admin-only list endpoints over small, inherently bounded datasets are deliberately **not** paginated and always return every row: `GET /api/v1/pending-registrations`, `/api/v1/pending-invites`, `/api/v1/dances`, and `/api/v1/publishers/{id}/webhooks` (capped at 5 per publisher regardless).

## Caching and Conditional Requests

Events, Locations, and Organizations support conditional requests via weak `ETag`s (`W3`/RFC 7232-style, formatted as `"<value>"`) so a client can avoid re-downloading unchanged data and avoid clobbering a concurrent edit.

**Reads — `ETag` + `If-None-Match`:**
- `GET /api/v1/events/{id}`, `/api/v1/locations/{id}`, `/api/v1/organizations/{id}` each emit an `ETag` derived from the resource's own last-changed timestamp. Send it back as `If-None-Match` on a later `GET`; an unchanged resource returns `304 Not Modified` with an empty body.
- `GET /api/v1/events` (list) additionally emits an `ETag` on the **authenticated** (role/org-scoped) branch — i.e. whenever the caller is an admin, user, or publisher — derived from the matching row count plus the newest `changed_at` among rows the filters+caller's role would return. This is what lets an integration like wp-dansal's org-scoped pull sync (`?organization_id=...`, run on a poll timer) send `If-None-Match` and get `304` instead of the full payload when nothing in its own org has changed. It's marked `Cache-Control: private, no-cache` (never shared/cached by an intermediary) since the same URL returns different data to different callers. The public (anonymous) branch of the same endpoint has its own, separately-cached whole-table fingerprint instead (`Cache-Control: public, max-age=60`). That public fingerprint covers all events with everything a list shows of them (venues, organizations, musicians, series, board posts, images, #2421) and the next moment an event starts or ends or a board post expires; it ignores the query, so it is the same for every URL (except `?collection=`, which gets none): a `304` on one page means nothing in the lists changed, and a client holding all pages (dansal-web's full future list for the embeds and `/agenda`, #2168) can revalidate them with one request for the first page. Neither list ETag is emitted for `Accept: text/calendar` (iCalendar has its own freshness semantics via `source_last_modified`).

**Writes — `If-Match` + `412`:** `PUT`/`PATCH` on a single event, location, or organization accept an optional `If-Match` header carrying the ETag you last read. If the resource has changed since (a different caller's write landed in between), the request is rejected with `412 Precondition Failed` instead of silently overwriting the newer data — optimistic concurrency, opt-in only. Omitting `If-Match` preserves today's last-write-wins behavior. `If-Match: *` always passes (asserts "the resource must still exist", not "must be unchanged").

```bash
# Conditional GET
curl -D- -H "If-None-Match: \"1732000000\"" http://localhost:8000/api/v1/events/42

# Optimistic-concurrency write
curl -X PATCH -H "Authorization: Bearer $TOKEN" \
  -H "Content-Type: application/merge-patch+json" \
  -H "If-Match: \"1732000000\"" \
  -d '{"title":"New title"}' \
  http://localhost:8000/api/v1/events/42
# → 412 Precondition Failed if the event changed since ETag "1732000000" was read
```

## Info and Health

```
GET /api/v1/info
GET /api/v1/health
GET /api/v1/openapi.yaml
GET /.well-known/jwks.json
```

All are public. `/api/v1/info` returns server version and build metadata. `/api/v1/health` checks the database: it returns 200 with `"db":"ok"` when a pool connection answers `SELECT 1`, and 503 with `"status":"error"` and the reason otherwise. The systemd watchdog uses the same check. `/api/v1/openapi.yaml` is the OpenAPI 3.1 endpoint reference (`application/yaml`, cacheable for one hour). `/.well-known/jwks.json` publishes the public key invite links are signed with (#769): invite-link tokens are ES256 JWTs, so a client (e.g. the WordPress plugin) can verify authenticity, expiry and audience before ever hitting the redemption endpoint. Cacheable for one hour.

## Vocabulary

```
GET /api/v1/vocabulary
```

Public. Returns enumerable field values for building dynamic UIs, keyed by field name. Most keys are arrays of `{"slug": ..., "label_key": ...}` — `slug` is the value stored on the record, `label_key` is the i18n key dansal's own admin UI uses to render it (clients may translate `label_key` themselves or fall back to `slug`):

- `food` — `sold`, `potluck`, `none`
- `drink` — `alcohol`, `soft`, `none`
- `floor_condition` — `parquet`, `stone`, `tiles`, `grass`, `sand`, `pavement`
- `parking` (locations only) — `none`, `free`, `paid`
- `workshop_difficulties` — `beginner`, `advanced`, `profi`
- `pricing_types` — `free`, `donation`, `single`, `multiple`
- `contact_post_types` — `ride_offer`, `ride_request`, `sleep_offer`, `sleep_request`, `ticket_offer`, `ticket_request`, `lost_item`, `found_item`
- `timetable_entry_types` — `bal`, `workshop`
- `price_labels` — suggested labels (`normal`, `reduced`, `presale`, `member`, `supporter`) for a `pricing.type = "multiple"` entry's `label` field. **Suggestions only** — `Price.Label` remains free text with no server-side validation against this list, since organizations have tiers this fixed set can't cover.
- `attributes`, `osm_types` — plain string arrays (no `label_key`, self-explanatory).

**Empty string (`""`) semantics** for `food`, `drink`, `floor_condition`, `parking`:
- `floor_condition` on an **event**: inherit from the venue's own `floor_condition`.
- All other fields, and `floor_condition`/`parking` on a **location**: not set.

`food`, `drink`, `floor_condition` (events and locations) and `parking` (locations) are validated server-side on write — `POST`/`PUT`/`PATCH` with a value outside the vocabulary (and not `""`) returns `400 Bad Request`.

### Discovering request body shape: `OPTIONS`

For write endpoints where the accepted JSON body isn't obvious from field names alone, send an `OPTIONS` request to the same path as the `POST`/`PUT`/`PATCH` endpoint to get a JSON schema of expected fields:

```
OPTIONS /api/v1/events
OPTIONS /api/v1/events/{id}
OPTIONS /api/v1/locations
OPTIONS /api/v1/locations/{id}
OPTIONS /api/v1/musicians
OPTIONS /api/v1/musicians/{id}
OPTIONS /api/v1/instructors
OPTIONS /api/v1/instructors/{id}
OPTIONS /api/v1/feeds
OPTIONS /api/v1/feeds/{id}
OPTIONS /api/v1/events/{id}/contact-posts
OPTIONS /api/v1/contact-posts/{id}
OPTIONS /api/v1/events/{id}/location
OPTIONS /api/v1/events/{id}/organization
OPTIONS /api/v1/events/{id}/duplicate-resolve
```

Public — no auth required, since this describes shape, not data. Response shape:

```json
{
  "fields": {
    "title": {"type": "string", "required": true},
    "food": {"type": "string", "enum": ["sold", "potluck", "none"]},
    "musicians": {"type": "array", "items": "number"},
    "pricing": {"type": "object"}
  }
}
```

`required` is true when the field has no JSON `omitempty` tag. `enum` is present only on fields with a closed vocabulary. Not available for users, organizations, API keys, or publishers — those are account/credential-provisioning endpoints that stay admin-driven rather than a self-service integration target.

**Registry.** The schema-discoverable routes are one declarative table, `writeSchemaRoutes` in `cmd/dansal/schema.go` (path, accepted write methods, Go request type); `registerSchemaRoutes` serves the `OPTIONS` responder for every entry. It is the single list of what's discoverable — and could feed an OpenAPI emitter later, although none is planned (see #1383's scope decision: `API.md` stays the reference of record).

**Enforcement.** `TestWriteRoutesHaveSchemaDiscovery` in `cmd/dansal/schema_coverage_test.go`: each registered `POST`/`PUT`/`PATCH` path must either have a registry entry (whose methods must match the registered ones) or a documented entry in `writeSchemaExemptions` in that file (see the map's comments for the per-family reasons). It also fails on stale or redundant exemptions and on `OPTIONS` routes registered by hand outside the registry, so a new write route without schema discovery fails the build unless it is deliberately exempted.

**HEAD** is served on every GET route: the Go `http.ServeMux` matches a `GET /path` pattern for HEAD too and suppresses the body (`TestHeadMatchesEveryGetRoute`); the `.ics` feed paths, which are dispatched by hand because the mux can't express `{id}.ics`, accept HEAD as well (`TestICSRouterServesHead`).

## Authentication Endpoints

### Login

```
POST /api/v1/login
GET  /api/v1/login      (form-based, used by dansal-web)
```

**Request:**
```json
{
  "email": "user@example.com",
  "password": "your_password"
}
```

The `username` field is accepted as an alias for `email` for backward compatibility. You may also log in with `display_name` when the account has a password.

**Response:**
```json
{
  "token": "<token>",
  "expires_at": "<RFC3339>",
  "role": "user"
}
```

### Logout

```
DELETE /api/v1/login
```

Authentication required. Revokes the current session token. Returns `204 No Content`.

### Magic Link

```
POST /api/v1/login/magic
```

Request body: `{ "email": "user@example.com" }`. Sends a one-time login link to the address if it exists. Always returns `204 No Content`, also for an unknown address and for a request within `server.magic_login_rate_secs` of the last one (which is ignored); `429` is the per-IP `server.login_rate_limit`.

```
POST /api/v1/login/magic/consume
```

Request body: `{ "token": "…" }` (or `Authorization: Bearer <token>`). Consumes the magic link and returns a session token (same format as login).

**Emailed one-time links (#1968).** Every emailed single-use link (magic login, email verification, registration, contact request, booking, board-session renew, legacy suggestion confirm) points at the web frontend, whose `GET` only renders a confirmation page with a button; the token is consumed by that page's `POST`, which calls the API's `POST` form with the token in the body. Mail-security scanners (Safe Links, Proofpoint, …) prefetch every link in a mail, so a consuming `GET` let them burn tokens — and take magic-login sessions. The old consuming `GET …/{token}` routes still work but are deprecated (`Deprecation` + `Link: rel="successor-version"` headers) and will be removed.

### Certificate Login

```
POST /api/v1/cert-login
```

Used by dansal-webmin for mTLS client certificate authentication.

## Sessions

```
GET    /api/v1/sessions
DELETE /api/v1/sessions/{id}
```

Authentication required. List or revoke active sessions for the current user.

## Users

```
GET    /api/v1/users              # admin only; paginated, see Pagination
GET    /api/v1/users/{id}         # any authenticated caller; only the account owner gets full PII
PUT    /api/v1/users/{id}         # admin or self (see restrictions below)
GET    /api/v1/users/{id}/organizations   # admin or self
POST   /api/v1/users/{id}/verify  # admin: send verification email
POST   /api/v1/users/{id}/magic-link   # admin: generate magic link for user
POST   /api/v1/users/{id}/telegram/message  # admin: send Telegram message to user
```

### The caller's own account: `/api/v1/me`

Everything that acts on the authenticated caller lives under one prefix (#1381):

```
GET    /api/v1/me                              # own profile
GET    /api/v1/me/stats                        # own event-authorship counts
GET    /api/v1/me/export                       # GDPR Art. 15/20 self-service data export
DELETE /api/v1/me                              # delete own account (not available to admin accounts)
POST   /api/v1/me/password                     # change own password (empty new_password removes it; see OIDC / SSO)
POST   /api/v1/me/magic-link                   # magic login link for yourself
GET    /api/v1/me/oidc-identities              # linked SSO identities (see OIDC / SSO)
DELETE /api/v1/me/oidc-identities/{id}
GET    /api/v1/me/webauthn/credentials         # passkeys (see WebAuthn Credentials)
DELETE /api/v1/me/webauthn/credentials/{id}
POST   /api/v1/me/webauthn/register/begin
POST   /api/v1/me/webauthn/register/finish
GET    /api/v1/me/totp/setup                   # TOTP (see TOTP)
POST   /api/v1/me/totp/confirm
DELETE /api/v1/me/totp
```

The older spellings `/users/me`, `/user/…` and `/auth/totp` still work but are deprecated — see [Deprecated routes](#deprecated-routes).

**`GET /api/v1/me/export`** (GDPR Art. 15/20, #1479, authenticated): returns every row across every table with a foreign key to the caller's `users(id)`, including the caller's own account row, as one JSON document. Fields that are hashed/secret server-side (password hash, second factors) are redacted.

There is no user-creation or admin-driven password-reset endpoint, and no `DELETE /api/v1/users/{id}` for deleting another account — account lifecycle (creation, email/role changes by an admin, password resets, full deletion) is CLI-only (`dansal_admin`) or handled through the registration/invite flow. This is intentional (#613): the REST API only exposes self-service actions plus a few narrowly-scoped admin actions (verify, magic-link, Telegram message).

**`GET /api/v1/users` / `GET /api/v1/users/{id}` response shape:** callers who are not the account owner (or, for the list endpoint, not admin) receive a public subset only (`id`, `display_name`, `role`, `description`, `website`, `created_at` — no email, telegram handle, or verification flags).

**`user_metadata`:** All user records have an optional `user_metadata` JSON field (string containing a JSON object). For publisher accounts it stores client information set during [connect-link redemption](#connect-link-bootstrap-recommended-setup-flow) (e.g. `{"client_name":"wp-dansal @ example.com","client_url":"https://example.com"}`). The field is returned as part of the full user object for the account owner and admin; it is stripped from public/list responses.

**Update user request (`PUT`) — restrictions:**
```json
{
  "email": "new@example.com",
  "display_name": "Alice D.",
  "telegram_handle": "@alice",
  "role": "user"
}
```
- `email`: only the account owner may change their own email (clears `email_verified`); admins cannot change another user's email via this endpoint.
- `role`: only admin may set this field; publisher accounts can never change role.
- All other fields: owner or admin.

## Publishers

Publishers are service accounts (`role=publisher`) with no email/password/passkeys, authenticated purely via API key — the identity an external integration (e.g. the [wp-dansal](https://github.com/ademant/wp-dansal) WordPress plugin) uses to post events under an organization.

```
POST   /api/v1/publishers                        # create a publisher + API key atomically (admin/user)
POST   /api/v1/publishers/token                  # exchange an API key for a short-lived, IP-pinned session token
POST   /api/v1/publishers/{id}/regenerate-key     # rotate a publisher's API key (raw key, manual copy-paste)
POST   /api/v1/publishers/{id}/reconnect-invite   # mint a self-redeemable reconnect link (see below)
DELETE /api/v1/publishers/{id}                    # delete a publisher account
```

Admin may act on any publisher. A `user`-role caller may create a publisher for any organization they belong to, and may regenerate/delete/reconnect a publisher only if it shares at least one organization with the caller.

**Create request:**
```json
{
  "name": "Venue Feed Bot",
  "org_id": 7,
  "expires_at": "2027-01-01T00:00:00Z"
}
```

`expires_at` is optional (RFC3339) — omit it for a non-expiring key.

**Create response (`201`, API key shown only here):**
```json
{
  "user_id": 42,
  "name": "Venue Feed Bot",
  "key_id": 5,
  "api_key": "ak_...",
  "org_id": 7,
  "expires_at": "2027-01-01T00:00:00Z"
}
```

`regenerate-key` accepts an optional `{"expires_at": "..."}` body (same RFC3339 format) and returns `{"key_id": ..., "api_key": "ak_...", "expires_at": "..."}`, invalidating all previous keys for that publisher. The raw key is returned for manual copy-paste into the integration's settings — for a self-redeemable link instead, see `reconnect-invite` below.

Keys are stored hashed (SHA-256), never in plaintext — the raw value is only ever visible in the create/regenerate response.

**Token exchange (`POST /api/v1/publishers/token`):** authenticate with `Authorization: Bearer <api_key>` as usual; the response is a short-lived session token pinned to the caller's IP address:

```json
{
  "token": "...",
  "expires_at": "2026-07-03T01:00:00Z"
}
```

Default lifetime is `server.publisher_token_expiration_hours` (1 hour). Use the returned `token` as the bearer credential for subsequent requests instead of the API key itself — it's rejected if presented from any IP other than the one it was minted from, so a leaked token is useless off-network. Re-calling this endpoint (from a new IP, or just to refresh) immediately invalidates any previously-issued pinned token for that publisher. Restricted to `role=publisher` callers — admin/user accounts already have ordinary login and gain nothing from IP-pinning on a session that may legitimately move across networks.

### Connect-link bootstrap (recommended setup flow)

Instead of manually creating a publisher and copying the numeric org ID into a plugin's settings, org members can generate a single-use connect link from the `/admin/users` page. The link encodes a publisher invite that the plugin redeems in one call to receive all the credentials it needs.

```
POST /api/v1/invites/{token}/publisher
```

Public (no `Authorization` header required — the token is the credential). The `{token}` is the value from a `role=publisher` invite link; see [Invites](#invites) for how to generate one.

**Request body (all fields optional):**
```json
{
  "name": "wp-dansal @ example.com",
  "user_metadata": {
    "client_name": "wp-dansal @ example.com",
    "client_url": "https://example.com"
  }
}
```

`user_metadata` is a free-form JSON object stored on the publisher's user record and shown in the admin user list. Integrations should include at minimum `client_name` and, if applicable, `client_url` — this lets admins identify which external site each publisher account belongs to. Any JSON object is accepted; unknown keys are preserved and ignored by dansal.

**Response (`201`):**
```json
{
  "api_key": "ak_...",
  "user_id": 42,
  "org_id": 7,
  "org_name": "Bal Folk Berlin",
  "org_slug": "balfolkberlin",
  "base_url": "https://api.balfolk.jetzt",
  "expires_at": "2027-01-01T00:00:00Z"
}
```

The token is consumed on first use (single-use) and expires after `server.invite_publisher_expiry_minutes`. The `api_key` is shown only in this response — store it securely. `expires_at` is present only when the new key was actually given an expiry (invite-created keys have none by default) — record it if present so the integration can proactively renew via `POST /api/v1/apikeys/renew` (see [API Keys](#api-keys)) instead of only discovering an expiry via a failed request.

**End-to-end flow for a WordPress plugin:**

1. Org member opens `/admin/users` → clicks **Connect link** next to the org's publisher row (or creates a new one)
2. The page shows a one-time URL like `https://api.balfolk.jetzt/api/v1/invites/abc123/publisher`
3. Admin pastes the URL into the plugin's settings page
4. Plugin POSTs to the URL with `{"user_metadata": {"client_name": "wp-dansal @ example.com", "client_url": "https://example.com"}}`
5. Plugin stores the returned `api_key`, `org_id`, and `base_url` — setup complete, no manual ID lookup needed

**Reconnecting an existing publisher (`POST /api/v1/publishers/{id}/reconnect-invite`):** for when a publisher's key has already fully expired (past the renewal grace window below) and the original connect flow can't run again without creating a duplicate account. Authenticated (admin, or a caller sharing an org with the publisher) — this is what mints the link; redeeming the resulting token is still the same public `POST /api/v1/invites/{token}/publisher` call above. Response:

```json
{
  "token": "...",
  "redeem_url": "https://api.balfolk.jetzt/api/v1/invites/abc123/publisher",
  "expires_at": "2026-07-03T01:00:00Z"
}
```

Redeeming this token **rotates the target publisher's existing key in place** — old key invalidated, same `user_id`/`org_id`, no new account or org-membership row — instead of creating a new publisher, but the request/response shape at redemption time is identical to a fresh connect link, so the integration's redemption code needs no changes to handle it. On `/admin/users`, this is what the **Reconnect link** button on an existing publisher row generates.

### Building a third-party integration on a publisher account

This is the intended shape for any external integration that authenticates as a publisher.

1. **One key, one org, no OAuth.** Each publisher API key is scoped to exactly one `org_id` at creation time and never changes org. Store the key as the connection's rarely-used credential-exchange secret — rather than sending it on every request, call `POST /api/v1/publishers/token` to mint a short-lived IP-pinned session token (above) and use that for actual API calls. If the integration's IP changes, its pinned token simply stops validating; re-exchange the API key from the new IP for a fresh one. If the API key itself was created with an `expires_at`, call `POST /api/v1/apikeys/renew` (see [API Keys](#api-keys)) shortly before it expires — `POST /api/v1/apikeys/renew` also tolerates a short grace window past `expires_at` (`server.api_key_renew_grace_hours`, default 6h), so a renewal attempt that lands slightly late due to the integration's own polling cadence can still succeed; past that window a human has to reissue the key via `regenerate-key` or a reconnect link.
2. **Location sync — check before creating:**
   - `GET /api/v1/locations?osm_id=<id>&osm_type=<type>` — exact match
   - `GET /api/v1/locations?lat=<lat>&lng=<lng>&radius=<km>` — proximity match (adds `distance_km` to results)
   - If a match exists but isn't yet linked to the org: `PUT /api/v1/locations/{id}/organizations/{org_id}` (no body; publishers may only link orgs they belong to)
   - Otherwise: `POST /api/v1/locations` with `organization_ids: [<org_id>]`
   - Once assigned, `PATCH /api/v1/locations/{id}` edits it like any other org member
3. **Event sync — create or update, never duplicate:** `POST /api/v1/events` to create; `PATCH /api/v1/events/{id}` to update. The integration should persist the returned event `id` locally (e.g. WordPress post meta) so subsequent saves `PATCH` instead of `POST`. Publishers may only edit events they created themselves (`created_by_id`).
4. **Reading back for display:** `GET /api/v1/events?organization_id=<org_id>` returns the org's own events (published and, for the publisher's own org, unpublished) for embedding on the third-party site.

## Dashboard

```
GET    /api/v1/dashboard/attention
```

Authentication required (admin or user role). Returns scoped counts of items needing review, used to drive "needs attention" hints on the dansal-web dashboard:

```json
{
  "pending_registrations": 2,
  "pending_event_suggestions": 5,
  "possible_duplicates": 1
}
```

Admins get instance-wide counts. `user`-role callers get counts scoped to their organization(s), including events at locations linked to their org via `location_organizations` (covers shared venues).

## Registration

Self-registration creates a **pending registration** that an admin must approve. There is no instant account creation via the API.

```
POST   /api/v1/register                         # submit registration request
GET    /api/v1/register/status/{id}             # check pending status
POST   /api/v1/register/resend/{token}          # resend verification email
DELETE /api/v1/register/{token}                 # cancel a pending registration
POST   /api/v1/register/verify/email            # confirm email address ({"token"} body; GET …/{token} deprecated, #1968)

POST   /api/v1/register/passkey/begin           # passkey-based registration begin
POST   /api/v1/register/passkey/finish          # passkey-based registration finish
POST   /api/v1/register/password                # password-track registration (after email verification)

GET    /api/v1/pending-registrations            # admin: list pending
GET    /api/v1/pending-registrations/count      # admin: count pending
POST   /api/v1/pending-registrations/{id}/approve  # admin: approve
DELETE /api/v1/pending-registrations/{id}       # admin: reject
```

**Choosing an auth method during registration (#1223):** after the email address is verified, the account's first authentication method is attached in a second call — either the WebAuthn pair above (`begin`/`finish`) or `POST /api/v1/register/password` with `{"pending_id": N, "verification_token": "...", "password": "...", "display_name": "optional"}`. Both create the disabled placeholder user bound to the pending registration and notify admins for the approval step; the account stays unusable until a pending registration is approved. Wrong token → `404`, expired → `410`, email not yet verified or an auth method already set → `409`; a too-weak password answers `422` with the reason.

A registration's email/telegram verification token is valid for **7 days** from submission (`POST /api/v1/register/verify/email` after that returns expired). To limit spam, at most `max_open_tokens_per_address` (default 5) unverified pending registrations may be open for the same email address at once — further submissions to that address return `429` until one is verified or expires.

**Invite-based registration** (bypasses pending queue): see [Invites](#invites) for the full endpoint list. For human accounts use `POST /api/v1/invites/{token}`; for publisher service accounts use `POST /api/v1/invites/{token}/publisher`.

**Email verification** (after registration or email change):
```
POST   /api/v1/verify          # {"token": …} body or Bearer; GET /api/v1/verify/{token} is deprecated (#1968)
```

## WebAuthn Credentials

```
GET    /api/v1/me/webauthn/credentials            # list credentials for current user
POST   /api/v1/me/webauthn/register/begin         # begin adding a new passkey
POST   /api/v1/me/webauthn/register/finish        # complete adding a new passkey
DELETE /api/v1/me/webauthn/credentials/{id}       # remove a passkey

POST   /api/v1/auth/webauthn/login/begin          # begin passkey login (discoverable or with email)
POST   /api/v1/auth/webauthn/login/finish         # complete passkey login → returns session token or totp_required
POST   /api/v1/auth/webauthn/totp-challenge       # complete TOTP second factor after passkey login
```

All credential management endpoints require authentication. Login endpoints are public.

**Login answers (#2384):** `login/begin` with an `email` answers the same for every identifier — one without a usable passkey gets a placeholder credential ID, and `login/finish` then answers the generic `401`. After a valid assertion `login/finish` can refuse with `403` and `error_code` `account_disabled` (disabled or not approved yet) or `passkey_uv_required`: admin accounts need a passkey with PIN or biometrics, whatever `server.webauthn_user_verification` says. A passkey whose signature counter does not increase is refused. Both steps count against `server.login_rate_limit` (`429`, `too_many_attempts`); `login/begin` without an `email` has six times that limit.

**Passkey login with TOTP:** when a user has both a passkey and TOTP enrolled, `login/finish` returns `200` with `{"totp_required": true, "pending_token": "..."}` instead of a session token. The client must then POST to `totp-challenge`:

```json
POST /api/v1/auth/webauthn/totp-challenge
{ "pending_token": "...", "totp_code": "123456" }
```

On success returns the same session token response as a normal login. The `pending_token` is single-use, expires after 5 minutes, and is invalid outside this endpoint.

## OIDC / SSO

```
GET    /api/v1/oidc/providers            # public: list enabled providers (?org_id=N); admin/user: management view
POST   /api/v1/oidc/providers            # admin: any provider; user: org-scoped only; publisher: none
DELETE /api/v1/oidc/providers/{id}       # admin: any provider; user: org-scoped only; publisher: none

POST   /api/v1/oidc/start                # begin login/invite-redemption flow
POST   /api/v1/oidc/callback             # complete the flow

POST   /api/v1/oidc/link-start                  # auth required: link a provider to the current account
GET    /api/v1/me/oidc-identities               # auth required: list caller's linked identities
DELETE /api/v1/me/oidc-identities/{id}          # auth required: unlink one
```

External SSO login and account-linking (#1095, #1096, #1097). Two provider `kind`s share the same registry:
- `oidc` (default) — spec-compliant OpenID Connect: discovery document + JWKS-verified ID token. Works with any real OIDC IdP (Google, Microsoft/Entra ID, GitLab, Discord's `openid` scope, self-hosted Keycloak, etc.).
- `mastodon` — Mastodon's plain OAuth2 API, chosen for its frictionless self-service client registration (`POST /api/v1/apps` on the instance — instant, no admin review). No discovery document or ID token; identity is instead resolved by calling `GET /api/v1/accounts/verify_credentials` on the instance with the access token.

Both kinds ultimately produce a stable `(issuer, subject)` pair stored in `user_identities` — everything downstream (invite redemption, login, linking, unlinking, the self-lockout guard) is identical regardless of which protocol produced it. For `oidc`, `issuer`/`subject` are the ID token's `iss`/`sub` claims; for `mastodon`, `issuer` is the instance base URL and `subject` is the account's stable numeric ID (never the `@username`, which can change).

**Zero-PII by design:** dansal only ever requests the minimal `openid`/`read:accounts` scope — no email or display name is collected from the provider, even when redeeming an invite through it. An account created via invite+SSO has `email=NULL`, `display_name=NULL`, and `password_hash=''`, the same shape already used for zero-PII passkey invite redemption.

### Provider registry

**`GET /api/v1/oidc/providers?org_id=N`** — public; returns enabled providers only (never `client_secret`). With no `org_id`, only instance-wide (`org_id: null`) providers; with `org_id`, instance-wide plus that org's own providers. A caller authenticated as admin gets every row instead, including disabled and org-scoped ones — used to populate `/admin/oidc-providers`. A caller authenticated as `user` and passing `?scope=mine` gets every row (enabled or not) for orgs they belong to, but never instance-wide rows — same page, org-scoped management view (#1099).

**`POST /api/v1/oidc/providers`** — admin: any provider, instance-wide or org-scoped. `user`: only an org-scoped provider (`org_id` required) for an org they're a member of — a missing `org_id` or an org they don't belong to returns `403`. `publisher`: `403`.
```json
{
  "kind": "oidc",
  "issuer_url": "https://accounts.example.com",
  "client_id": "...",
  "client_secret": "...",
  "display_name": "Example SSO",
  "org_id": 7,
  "enabled": true
}
```
`kind` is `"oidc"` (default) or `"mastodon"`. `org_id` omitted/null makes the provider instance-wide (admin only). On create, dansal validates the provider is reachable before accepting it: for `oidc` it runs OIDC discovery against `issuer_url`; for `mastodon` it calls `GET {issuer_url}/api/v1/instance`. A bad, private or unreachable URL returns `400` immediately rather than accepting a provider that would fail on every login attempt.

**Mastodon self-service app auto-registration (#1098):** for `kind: "mastodon"`, `client_id`/`client_secret` may both be omitted — dansal then registers a real OAuth app on the instance itself via `POST {issuer_url}/api/v1/apps` (no login/admin approval needed on Mastodon's side) and fills in the returned credentials automatically. It tries registering both the login/invite and account-linking callback URLs together first; if the instance rejects multiple `redirect_uris`, it retries with just the login/invite one and returns the provider with `"link_enabled": false` — `/settings`'s "Link" button is hidden for that provider rather than sending users into a redirect the instance will reject. If self-service registration fails entirely, the request returns `400` and the caller should retry with `client_id`/`client_secret` supplied manually (obtained however the admin prefers).

**`DELETE /api/v1/oidc/providers/{id}`** — admin: any provider. `user`: only a provider whose `org_id` is an org they're a member of (instance-wide or another org's provider returns `403`). `publisher`: `403`.

### Login / invite redemption flow

A two-step authorization-code+PKCE flow, mirroring the shape of the WebAuthn ceremony endpoints above.

**`POST /api/v1/oidc/start`**
```json
{
  "provider_id": 3,
  "redirect_uri": "https://your-app.example.com/oidc/3/callback",
  "invite_token": "..."
}
```
`invite_token` is optional — omit it for a plain returning-user login (the identity must already be linked, via a prior invite redemption or `link-start` below). Returns:
```json
{ "flow_id": "...", "authorize_url": "https://accounts.example.com/authorize?..." }
```
Redirect the browser to `authorize_url`. `flow_id` must be round-tripped to `callback` — store it, e.g., in a short-lived cookie scoped to the callback path.

**`POST /api/v1/oidc/callback`**
```json
{ "flow_id": "...", "provider_id": 3, "code": "...", "state": "..." }
```
`provider_id` is the provider whose callback URL the browser came back to; it must be the one the flow was started with, otherwise `400`. `code`/`state` come from the provider's redirect back to your `redirect_uri`. On success:
- If the flow carried an `invite_token`: creates a new zero-PII account and returns `201` with a session token (`{"token":...,"expires_at":...,"user_id":...,"email":"","role":"user"}` — the same flat shape as WebAuthn login).
- Otherwise: looks up the already-linked `(issuer, subject)` and returns `200` with a session token, or `404` if no account is linked to this identity yet.

An identity belongs to the provider it was linked or registered through (`user_identities.provider_id`). It also signs in through an instance-wide provider with the same issuer, but never through another organization's one.

Both endpoints are public but rate-limited per client IP, same limiter as password login.

### Linking/unlinking SSO on an existing account

**`POST /api/v1/oidc/link-start`** — authenticated. Same request/response shape as `POST /api/v1/oidc/start` (returns `{flow_id, authorize_url}`), but for a user who already has a password or passkey account and wants to add SSO as an additional login method — the flow is bound to the caller's own `user_id` instead of an invite token. Complete it the same way, via `POST /api/v1/oidc/callback` with the returned `flow_id`; on success it attaches the identity to the caller's account and returns `201` with `{"status":"linked"}` — no new session is issued, since the caller is already logged in. Returns `409` if that `(issuer, subject)` is already linked to a *different* account — one external identity links to exactly one dansal account.

**`GET /api/v1/me/oidc-identities`** — authenticated. Lists the caller's own linked identities:
```json
[{ "id": 12, "issuer_url": "https://accounts.example.com", "display_name": "Example SSO", "linked_at": "2026-08-13 10:00:00" }]
```

**`DELETE /api/v1/me/oidc-identities/{id}`** — authenticated. Unlinks one. `{id}` is the value from the list response above, not a provider ID. Rejected with `409` if it's the caller's last login method — the same self-lockout guard also applies to deleting a passkey (`DELETE /api/v1/me/webauthn/credentials/{id}`) and to clearing a password (below): all three require at least one other login method (password, passkey, or a linked identity) to remain.

Unlinking an identity, deleting a passkey and changing or removing the password end all other sessions of the account; the current one stays (#2384).

**Removing a password:** `POST /api/v1/me/password` (see [Users](#users)) accepts an empty `new_password` to mean "remove my password entirely" — allowed only when a passkey or linked identity remains, guarded the same way.

## TOTP

```
GET    /api/v1/me/totp/setup    # generate TOTP QR code / secret
POST   /api/v1/me/totp/confirm  # confirm and enable TOTP
DELETE /api/v1/me/totp          # disable TOTP
```

Authentication required.

## API Keys

```
GET    /api/v1/apikeys                         # paginated, see Pagination
POST   /api/v1/apikeys
DELETE /api/v1/apikeys/{id}
DELETE /api/v1/apikeys/current                 # self-revoke; see below
POST   /api/v1/apikeys/renew                   # self-service rotation; see below
POST   /api/v1/apikeys/rotate-signing-secret   # request-signing secret rotation; see below
```

Authentication required (except `current`, `renew`, and `rotate-signing-secret`, which authenticate via the key itself).

**Create request:**
```json
{
  "name": "My Integration",
  "expires_at": "2027-01-01T00:00:00Z"
}
```

Needs a signed-in session: an API key, or a publisher token made from one, cannot create keys (`403`, #2384).

`expires_at` is optional (RFC3339). There are no scopes — the key carries the same permissions as the user who created it.

The full key value (prefix `ak_`) is returned only once, at creation — keys are stored hashed (SHA-256) and cannot be retrieved again afterward.

Admins can also create keys for other users by passing `"user_id": <id>`.

**Self-revoke (`DELETE /api/v1/apikeys/current`):** for a headless integration (e.g. wp-dansal on uninstall/disconnect) to retire its own key without admin credentials, instead of leaving an orphaned live key behind. Send the key to be revoked as the bearer token:

```http
DELETE /api/v1/apikeys/current
Authorization: Bearer ak_<key-to-revoke>
```

`204 No Content` on success (the key is deleted immediately); `401` if the key is already invalid/deleted. Deliberately scoped to "current" (implicit from the auth header) rather than `DELETE /api/v1/apikeys/{id}`, so a key can only ever revoke itself, never a sibling key.

**Renewal (`POST /api/v1/apikeys/renew`):** for a headless integration (e.g. a publisher key held by a WordPress plugin) to rotate its own key without an admin/user session. Send the current key itself as the bearer token:

```http
POST /api/v1/apikeys/renew
Authorization: Bearer ak_<current-key>
```

Only keys with a non-null `expires_at` can be renewed — a key with no expiry returns `400`. A key past its `expires_at` can still be renewed within a grace window (`server.api_key_renew_grace_hours`, default 6h) to tolerate a client's own polling cadence landing slightly late; beyond that window it returns `401` and a human must reissue the key (via `regenerate-key`, or for a publisher, a reconnect link — see [Publishers](#publishers)). On success, the old key is invalidated immediately and a new key is returned with the same lifetime duration as the original, counted from now:

```json
{
  "key_id": 6,
  "api_key": "ak_...",
  "expires_at": "2026-08-01T00:00:00Z"
}
```

### Request Signing (opt-in, #1366)

Binds each authenticated write to a client-held secret so a leaked Bearer token alone can't be replayed — defense in depth on top of the token itself, not a replacement for it. Off by default at two independent levels: `server.signing.enabled` (process-wide) and each key's own `require_signature` flag, so nothing changes for an existing integration until it explicitly opts in.

**Getting a secret:** when `server.signing.enabled` is `true`, a fresh `signing_secret` (64 hex chars) is included — once — in the response of whatever call issues a publisher's API key: publisher-invite redemption (`POST /api/v1/invites/{token}/publisher`), its reconnect variant, and `POST /api/v1/publishers/{id}/regenerate-key`. It is stored encrypted at rest; only its owner ever sees the plaintext, and only at issuance. A key's `require_signature` flag itself is not yet exposed through a public toggle endpoint — it starts at `0` (not enforced) even after a secret is issued, so a client can start signing before enforcement is turned on for that key.

**Signing a request:** compute

```
HMAC-SHA256(secret, canonical_payload)
```

where `canonical_payload` is five `\n`-joined (real newline) lines:

```
<HTTP method, uppercase>
<request path, plus "?" + a canonical query string if there is one>
<timestamp: seconds since epoch, ASCII decimal>
<sha256(request body) hex, lowercase; empty string if no body>
<nonce: 32 hex chars from a CSPRNG>
```

The canonical query string is the request's query parameters parsed, then rebuilt via alphabetical-by-key (then by value) sorting with standard percent-encoding — i.e. Go's `url.Values.Encode()`, or in PHP, `ksort()` followed by RFC3986-mode `http_build_query()`. Build it this way rather than reusing whatever order the request happened to send — the server always recomputes the canonical form from parsed values, so the client never has to guess the server's literal wire bytes.

Send the result as three headers:

```http
X-Wpd-Timestamp: 1732000000
X-Wpd-Nonce: 5f3759df1eab8a3f0c9b1a2b3c4d5e6f
X-Wpd-Signature: 2c1743a391305fbf...
```

```bash
curl -X PATCH https://dansal.example/api/v1/events/42 \
  -H "Authorization: Bearer ak_..." \
  -H "Content-Type: application/merge-patch+json" \
  -H "X-Wpd-Timestamp: 1732000000" \
  -H "X-Wpd-Nonce: 5f3759df1eab8a3f0c9b1a2b3c4d5e6f" \
  -H "X-Wpd-Signature: 2c1743a391305fbf..." \
  -d '{"title":"New title"}'
```

**Server-side checks, in order:** all three headers present → timestamp within `server.signing.max_skew_seconds` (default 300) of now → nonce not already seen for this key within that window (in-memory only; a multi-instance deployment would need shared state, not yet supported) → recomputed HMAC matches, constant-time. Any failure is `401 Unauthorized`. A key with `require_signature=0` ignores these headers entirely (quiet no-op) even if a client sends them.

**Scope:** applies only to authenticated writes (`POST`/`PATCH`/`PUT`/`DELETE`) made by a **publisher**-role API key. Session-token (browser admin UI) requests are never affected. `GET` requests and `POST /api/v1/publishers/token` (the pre-auth exchange, performed by an org member/admin on the publisher's behalf) are explicitly exempt.

**Rotating the secret (`POST /api/v1/apikeys/rotate-signing-secret`):** authenticates via the key itself, same shape as `renew`. Returns a brand-new `signing_secret` and immediately stops accepting the old one — this is a hard swap, not a grace-window dual-secret handoff, so update the stored secret before the next signed request.

```http
POST /api/v1/apikeys/rotate-signing-secret
Authorization: Bearer ak_<current-key>
```

Renewing the key itself (`POST /api/v1/apikeys/renew`) carries the existing `signing_secret`/`require_signature` over to the rotated row — a routine expiry renewal never silently turns signature enforcement off.

## Publisher Webhooks

Push-based reverse sync (#1370): a publisher registers an HTTPS URL and dansal POSTs a small signed notification when events of the publisher's organizations change, so a client (e.g. wp-dansal) can re-fetch just that event within seconds instead of waiting for its next poll. Off by default: `server.webhooks.enabled` (subscriptions can still be created and tested while it's off, so an admin can pre-configure before enabling).

```
GET    /api/v1/publishers/{id}/webhooks
POST   /api/v1/publishers/{id}/webhooks
PATCH  /api/v1/publishers/{id}/webhooks/{webhook_id}        # merge-patch
DELETE /api/v1/publishers/{id}/webhooks/{webhook_id}
POST   /api/v1/publishers/{id}/webhooks/{webhook_id}/test
```

The caller must be that publisher, or an admin. At most 5 subscriptions per publisher.

**Create:** `{"url": "https://...", "event_types": "event.publish,event.cancel"}`. `event_types` is a CSV of `event.create`, `event.update`, `event.publish`, `event.cancel`, `event.delete`, or `*` (default, all). The URL must be `https`, carry no credentials, and not resolve to a private/loopback/link-local address (re-checked at every delivery, and redirects are never followed). Creating requires the publisher to already have a [signing secret](#request-signing-opt-in-1366) — deliveries are signed with it — and, when the producer is enabled, immediately sends a `ping` so the client can verify its signature handling. `PATCH` can change `url`, `event_types` and `active`; setting `active` back to `true` resets the failure counters.

**Which events:** those whose `organization_id` is an organization the publisher belongs to. Events without an organization notify nobody.

**Payload** (a pointer, never the resource — re-fetch `GET /api/v1/events/{resource_id}`):

```json
{
  "event": "event.update",
  "resource": "event",
  "resource_id": 42,
  "action": "update",
  "changed_at": "2026-09-24T14:22:31Z",
  "organization_id": 7,
  "changed_by_user_id": 12,
  "delivery_id": "9f2c...",
  "emitted_at": "2026-09-24T14:22:31Z"
}
```

`changed_by_user_id` is the account whose action caused the change (absent for feed imports), so a client can skip the echo of its own write. `delivery_id` is stable across retries for idempotent handling. The test/create ping is `{"event": "ping", "delivery_id": "...", "emitted_at": "..."}`.

**Signature:** identical to [request signing](#request-signing-opt-in-1366) — `X-Wpd-Timestamp`, `X-Wpd-Nonce`, `X-Wpd-Signature`, HMAC-SHA256 over `POST` / subscriber path plus canonical (sorted) query / timestamp / sha256(body) / nonce, keyed with the publisher's signing secret. The query is part of the signed path, so subscriber URLs like `/?rest_route=/wpd/v1/webhook` verify correctly.

**Delivery:** fire-and-forget from a background goroutine, `server.webhooks.timeout_seconds` (default 10) per attempt. A non-2xx or timeout increments `consecutive_failures`, then retries after 30 s, 5 min, 30 min (`retry_backoff_seconds`); at `disable_after_failures` (default 4) the subscription is set `active=false` with `last_error` recorded, and stays off until re-enabled via `PATCH`. A 2xx resets the counters and sets `last_delivery_at`. There is no persistent queue: a dansal restart mid-retry drops that delivery — clients keep their pull fallback for gap recovery.

**Test (`.../test`):** one synchronous `ping`, returning `{"ok": true|false, "http_status": N, "error": "..."}`. Works while the producer is disabled and doesn't touch the failure counters.

## Organizations

```
GET    /api/v1/organizations              # paginated, see Pagination
GET    /api/v1/organizations/{id}
POST   /api/v1/organizations              # auth required
PUT    /api/v1/organizations/{id}         # member or admin — full replace
PATCH  /api/v1/organizations/{id}         # member or admin — partial merge
DELETE /api/v1/organizations/{id}         # admin only
GET    /api/v1/organizations/stats
GET    /api/v1/organizations/{id}/members
POST   /api/v1/organizations/{id}/members
DELETE /api/v1/organizations/{id}/members/{user_id}
GET    /api/v1/organizations/members?org_ids=1,2,3   # bulk membership lookup for several orgs
GET    /api/v1/organizations/check-actor-name  # check ActivityPub actor name availability
GET    /api/v1/organizations/{id}/merge-preview  # admin: preview which fields conflict when merging {id} into another org
POST   /api/v1/organizations/merge               # admin: merge two organizations into one
```

List and get are public. Create/update/delete require authentication. `GET /api/v1/organizations/members` requires authentication; non-admin callers only get results for orgs they belong to (others are silently omitted).

**Media links (#1361).** Organizations and locations (including rooms) carry the same `media` list as musicians (see [Musicians](#musicians-and-instructors): same shape, validation and limits). It is returned on `GET /api/v1/organizations/{id}` and `GET /api/v1/locations/{id}` and on create/update/patch responses, but not in list results or the Atom feed. `POST`, `PUT` and `PATCH` accept `media`: present replaces the whole list (`[]` clears it), omitted leaves it untouched — so an old client doing a `PUT` without the field never wipes the links. Invalid links reject the whole request with `400` before anything is written. Deleting an organization or location deletes its links (a location's rooms' links too); merging locations moves the deleted location's links to the survivor, skipping URLs it already has, up to the 20-link cap.

**Page address (#2218).** An organization's public page is `/org/{slug}`, where the slug is its `actor_name` if set, else derived from `name` (lowercase, accents removed, other characters → `-`). Two organizations may not share it: create, rename or a new `actor_name` that would give the same slug as another organization (e.g. a name differing only in case or punctuation) is refused with `409`, `error_code: duplicate` and `field` `name` (or `actor_name`). A name that yields no slug at all is `400` `invalid`; `actor_name: "relay"` is `409` `reserved`. Collisions already in the database are logged at API startup (`organizations: slug collision …`) for an admin to rename.

`PUT` replaces every editable field with the body's values. `PATCH` requires `Content-Type: application/merge-patch+json` (RFC 7396) and only changes fields present in the body. In both, `name`/`actor_name` may only be changed by admins — a non-admin org member's `name`/`actor_name` value in the body is silently ignored rather than rejected, matching the pre-existing `PUT` behavior. A `PATCH` request with any other `Content-Type` is rejected with `415 Unsupported Media Type`. There is no `OPTIONS` schema-discovery endpoint for organizations, matching the exclusion for users/apikeys/publishers (see Vocabulary section) — organization management is meant to stay inside dansal rather than become an external self-service surface.

**Merging duplicate organizations (admin only).** `GET /api/v1/organizations/{id}/merge-preview?merge_id=N` compares the two orgs and returns `{"keep": {...}, "merge": {...}, "fields": [{"field", "keep", "merge", "newer", "choice"}]}` — one entry per merging-relevant field, where non-conflicting fields are pre-decided via `choice` (`keep`/`merge`, defaulting to whichever side isn't empty, conflicts are left empty for the caller) and `newer` names the side with the more recent change. `POST /api/v1/organizations/merge` executes it with `{"keep_id": N, "merge_id": M, "choices": {"<field>": "keep"|"merge"}}`: every conflicting field must have an explicit choice (`400` listing the missing ones); events, series, feed sources, invites, OIDC providers, and pending registrations/suggestions are repointed to the survivor, memberships and location links move too (rows that would duplicate an existing membership/link are skipped), and the loser is deleted. A resulting name/actor-name clash with a *third* organisation answers `409`.

## Locations

```
GET    /api/v1/locations              # paginated, see Pagination
GET    /api/v1/locations/{id}
POST   /api/v1/locations              # auth required
PUT    /api/v1/locations/{id}         # auth required — full replace
PATCH  /api/v1/locations/{id}         # auth required — partial merge
DELETE /api/v1/locations/{id}         # auth required
POST   /api/v1/locations/merge        # admin: merge duplicate locations
POST   /api/v1/locations/bulk-assign-org                  # {"ids": [...], "organization_id": N|null}; null (admin) clears all orgs
PUT    /api/v1/locations/{id}/organizations/{org_id}      # link to an org (locations can have several); admin/user/publisher (member of that org)
DELETE /api/v1/locations/{id}/organizations/{org_id}      # unlink; admin/user (member of that org)
GET    /api/v1/locations/event-counts # auth required
GET    /api/v1/locations/cities       # public — towns with an upcoming event, for dansal-web's /cities and /city/{slug}

GET    /api/v1/locations/{id}/children            # list a location's rooms (child locations)
POST   /api/v1/locations/{id}/children            # auth required — create a room under this location
```

List and get are public. Locations support `Accept: application/geo+json` on the list endpoint.

**`PUT` vs `PATCH`:** `PUT` replaces the entire location — send the complete object; any field omitted from the body is cleared to its zero value. `PATCH` requires `Content-Type: application/merge-patch+json` (RFC 7396) and only changes fields present in the body — an omitted key leaves the existing value unchanged, an explicit `""` clears a plain text field. Array/map fields (`organization_ids`, `attributes`, `aliases`) are replaced wholesale when present in a `PATCH` body, never merged element-by-element. A `PATCH` request with any other `Content-Type` is rejected with `415 Unsupported Media Type`.

Locations accept and return `media` too — see the organizations section above for the semantics (#1361).

**Rooms are child locations.** A room (e.g. "Grand Hall", "Studio 2") is a normal `locations` row with `parent_id` set to its building's location `id` — not a separate entity type. This means a room automatically gets everything a location already has: its own `organization_ids` (a room can be assigned to a different org than its building), `aliases`, its own `/location/{id}` page, and its own event dedup. A location can only be a parent OR a child, never both — `parent_id` must reference a top-level location (one with `parent_id: null`); a room cannot itself have children.

A room's `address`/`zipcode`/`town`/`country`/`latitude`/`longitude` are **inherited from its parent at read time**, not copied at creation — leave them unset when creating a room. This keeps a room's address in sync automatically if the building's address is later corrected, rather than drifting out of sync with a stale copy. Only fields that legitimately vary per room — `floor_condition`, `no_street_shoes`, `attributes`, `notes_md`, `capacity`, `size_sqm` — are set directly on the child.

`capacity` (integer, max people) and `size_sqm` (integer, floor area in m²) are optional, purely informational fields available on any location (building or room) — there is no enforcement (no booking/capacity checks), just a display hint for organizers picking a venue or room. Like the other per-room fields above, they are never inherited from a parent.

`GET /api/v1/locations` and `GET /api/v1/locations/{id}` embed a top-level location's rooms as `"children": [...]` (full `Location` objects, omitted when there are none) — `GET .../children` returns the same list on its own. `POST .../children` accepts `name` (required), `floor_condition`, `no_street_shoes`, `attributes`, `capacity`, `size_sqm`; the caller must be an admin or a member of one of the parent location's organizations. To delete a room, `DELETE /api/v1/locations/{id}` on the room's own `id` — no separate sub-resource endpoint, since a room is just a location.

An event's `location_id` points directly at whichever level was chosen — the building, or a specific room within it — there is no separate `room_id` field. Deleting a room whose `id` is referenced by existing events requires `?reassign_to=` like any other location delete (see `DELETE /api/v1/locations/{id}` above).

**`GET /api/v1/locations/event-counts`** returns `{"location_id": count}` for every location with at least one event. The count is **future events only** (`end_time` in the future, any publish status) — it intentionally matches the location dashboard's default (future-only) view rather than the location's lifetime event total.

**Site plan (#877).** A top-level location can have a site-plan image (floor plan/map showing where its rooms are), with each room positioned on it via `plan_x`/`plan_y` (floats 0–1, percentage position on the *parent's* site-plan image — only meaningful on a room, set via the standard `PATCH /api/v1/locations/{id}` merge-patch with just those two fields). The image itself uses a separate small endpoint group, mirroring the org/musician image pattern:

```
POST   /api/v1/locations/{id}/site-plan     # multipart upload, field name "image"; 400 if {id} is itself a room
DELETE /api/v1/locations/{id}/site-plan
GET    /api/v1/location-images/{id}         # serves the image; public, no auth
```

`Location.site_plan_url` is set (to `/api/v1/location-images/{id}`) when a top-level location has an uploaded site-plan image; omitted otherwise. Same auth rules as editing the location itself (admin or member of one of its organizations).

```json
POST /api/v1/locations/42/children
{ "name": "Grand Hall", "floor_condition": "parquet" }
```

**`attributes` (map of string → bool, tri-state):** free-form venue attributes, e.g. `{"wheelchair": true, "toilet": false}`. Key *absent* means unspecified/unknown (not "no") — a venue can be wheelchair-accessible without that ever having been explicitly recorded; only an explicit `true`/`false` asserts a known fact. The dansal-web admin UI's known keys are `wheelchair`, `hearing_loop`, `visual_support`, `bar`, `kitchen`, `toilet`, but the API itself doesn't validate against a fixed key list — any string key is accepted and stored.

**Query parameters for GET /api/v1/locations:**
- `name=` — substring match on location name
- `town=` — substring match on town
- `country=` — comma-separated 2-letter country codes
- `org_id=` — only locations assigned to this org
- `osm_id=` + `osm_type=` — exact match on OSM place (both required together; used to check for an existing location before creating a duplicate)
- `lat=` + `lng=` + `radius=` (km) — proximity search; adds `distance_km` to each result
- `bbox=minLng,minLat,maxLng,maxLat` — bounding-box search
- `with_event_counts=true` — adds future/past published event counts per location

**`GET /api/v1/locations/cities`** — public. Lists every town with at least one geo-tagged location (`latitude`/`longitude` set) and at least one published, still-upcoming event — the dataset behind dansal-web's `/cities` directory and `/city/{slug}` hub pages (see [WEB.md](WEB.md)). Each entry: `town`, `slug` (matches dansal-web's own `{slug}` routing, both derived from the same `townSlug()` logic), `location_count`, `event_count` (future published events only, same convention as `GET /api/v1/locations/event-counts` above), and an averaged `latitude`/`longitude` across the town's locations for map placement. Also `next_event_start` (RFC 3339, the soonest upcoming event), `org_count` (organisations with a geo-tagged location in the town) and `single_org_id` (set only when `org_count` is 1). `?include_inactive=true` drops the upcoming-event requirement and lists every town with a geo-tagged location (#1588). A town drops out of the default list entirely once its last upcoming event passes — there is no separate flag for "was listed before"; a client wanting a stable directory of towns regardless of current events should use `GET /api/v1/locations` and derive it from `town` itself instead.

**Conflict on create/update (`409`).** `POST /api/v1/locations`, `PUT /api/v1/locations/{id}`, and `PATCH /api/v1/locations/{id}` reject a write that would duplicate an existing **top-level** location (one with `parent_id: null` — a room's own coordinates are always inherited from its parent, so this never applies to a room) in either of two ways, both returning `409` with the same body shape:

```json
{ "error": "location already exists", "existing_id": 42 }
```

- Same `osm_id` + `osm_type` as an existing location (see the query-parameter note above for checking this proactively before writing).
- Same geohash-7 cell (~±76m) as an existing location's coordinates — i.e. `latitude`/`longitude` round to the same ~150m×150m cell as one already on file. This is deliberately exact-cell matching, not a wider proximity radius: two venues a few hundred meters apart are unaffected, only an effective coordinate duplicate is rejected.

Either check is skipped when the location being written has `parent_id` set (a room), and (on update) excludes the location's own current row, so re-saving a location's own unchanged coordinates never conflicts with itself.

## Musicians and Instructors

```
GET    /api/v1/musicians              # paginated, see Pagination
GET    /api/v1/musicians/{id}
POST   /api/v1/musicians              # auth required
PUT    /api/v1/musicians/{id}         # auth required — full replace
PATCH  /api/v1/musicians/{id}         # auth required — partial merge
DELETE /api/v1/musicians/{id}         # auth required
GET    /api/v1/musicians/{id}/merge-preview?merge_id=N   # admin: per-field comparison
POST   /api/v1/musicians/{id}/merge   # admin: {"merge_id": N, "choices": {...}} — fold N into {id}

GET    /api/v1/instructors            # paginated, see Pagination
GET    /api/v1/instructors/{id}
GET    /api/v1/events/{id}/instructors
POST   /api/v1/instructors            # auth required
PUT    /api/v1/instructors/{id}       # auth required — full replace
PATCH  /api/v1/instructors/{id}       # auth required — partial merge
DELETE /api/v1/instructors/{id}       # auth required
PUT    /api/v1/events/{id}/instructors  # set instructors for an event
```

Musicians are performers linked to events; instructors are teachers linked to workshop slots. Both have an `email` field (contact address, shown admin-only on the public dansal-web profile pages) — note this is a frontend display decision only: the API itself returns `email` to any caller, public or authenticated, on both the single and list endpoints.

`PATCH` requires `Content-Type: application/merge-patch+json` (RFC 7396) and only changes fields present in the body — an omitted key leaves the existing value unchanged, an explicit `""` clears a plain text field. A `PATCH` request with any other `Content-Type` is rejected with `415 Unsupported Media Type`. Instructor edit permissions are unchanged between `PUT` and `PATCH`: admins may edit any instructor, other users only ones they created.

**Media links (#1360).** A musician can carry a list of external links, returned as `media: [{"kind","title","url"}]` on `GET /api/v1/musicians/{id}` (not in list results) and on create/update responses. `POST` and `PUT` accept the same `media` array: when present it replaces the whole list (array order = display order, `[]` clears it); when omitted the stored list is left untouched, so clients that don't know the field never wipe it. `kind` is `video`, `audio`, `image` or `other` (default `other`); each `url` must be an absolute `https://` URL without credentials (max 2048 chars), `title` is optional (max 120), and at most 20 links are allowed — anything else is rejected with `400` and nothing is changed. The links are stored and shown as plain links only; dansal never embeds or fetches them.

**Picture gallery (#1362).** A musician can have a gallery of uploaded pictures, returned as `gallery: [{"id","caption","ai_generated","url","thumb_url"}]` plus `gallery_max` (the configured limit) on `GET /api/v1/musicians/{id}` only. The endpoints (role admin or user, like the musician image) are listed under [Images](#images). Uploads go through the regular image pipeline (resized to the configured maximum, re-encoded as AVIF/JPEG — which drops EXIF/GPS metadata — plus a square thumbnail served with `?thumb=sq`). At most `server.gallery_max_images` pictures (default 8) per musician; an upload beyond that is rejected with `409`. Deleting a musician deletes its gallery.

**Name variants (#2202).** `aliases: ["…"]` lists other spellings of the name ("Foo and Bar" for "Foo & Bar"). They are returned in list and single results and used only for matching: the suggest form's people search treats an exact variant as known, imports and the event form's musician picker find the musician by them, and `name=` searches them. `POST`/`PUT`/`PATCH` accept `aliases` with the same rule as `media`: present replaces the list (`[]` clears it), omitted leaves it. Variants are trimmed, case-insensitive duplicates and the musician's own name are dropped; at most 50, each up to 200 characters (else `400`). Renaming a musician to one of its variants removes that variant.

**Merge (#2202).** `POST /api/v1/musicians/{id}/merge` folds the musician `merge_id` into `{id}` and deletes it, like the organisation merge: event links (without duplicate pairs), timetable entries, series, media links, gallery and variants move over; both names become variants of the survivor. Fields where both sides hold different values need a choice (`"keep"` or `"merge"`, also `image` when both have a picture) — a missing one returns `422` with `missing: [...]`; `GET …/merge-preview` lists the differing fields with the automatic choice where none is needed. The avatar is taken over only when the survivor has none.

**Query parameters for GET /api/v1/musicians:**
- `name=` — substring match on bandname or a name variant
- `organization_id=N` — musicians linked to events of this org
- `country=` — filter by country code
- `mbid=` — MusicBrainz ID exact match
- `wikidata_id=` — Wikidata ID exact match
- `discogs_id=` — Discogs ID exact match
- `with_event_counts=true` — adds `future_event_count` and `past_event_count` to each result

**Query parameters for GET /api/v1/instructors:**
- `name=` — substring match on name
- `organization_id=N` — instructors linked to (published) events of this org
- `with_event_counts=true` — adds `future_event_count` and `past_event_count` to each result

## Tags and Dances

```
GET    /api/v1/tags
GET    /api/v1/dances
POST   /api/v1/dances       # admin only
PUT    /api/v1/dances/{id}  # admin only — full replace (name + description)
DELETE /api/v1/dances/{id}  # admin only

GET    /api/v1/category-aliases          # public — feed category → tag mappings
POST   /api/v1/category-aliases          # admin/user — upsert one mapping
DELETE /api/v1/category-aliases?category=...  # admin/user
```

Both list endpoints are public. Tags have three categories: `format`, `level`, `type`. See the vocabulary endpoint for valid slugs. A dance's `description` (#1290) is a free-text field, admin-editable via `/admin/dances`, used to build a default event description when the event itself has none. Each dance also carries `slug` (#2230: the public page `/dances/{slug}`, made from the name on create — the id is appended on a clash — and kept on rename), `event_count` (published, non-cancelled events) and `upcoming_count` (of those, not yet ended); a style with `event_count` 0 has no public page. The list ETag follows the dances and events tables plus a one-minute time bucket, since the upcoming count changes with the clock.

**Category aliases (#1840).** Feed `CATEGORIES` values that don't map cleanly to a tag (e.g. a venue's `Concert` being wanted as `bal-folk`) can be mapped with a `category_aliases` row: `POST /api/v1/category-aliases` accepts `{"category": "...", "tag_slug": "..."}` (the tag must be a known slug, `400` otherwise) and upserts it — one mapping per category string, so re-POSTing the same category replaces its tag. It applies on the *next* import; existing events are not retroactively retagged. `GET` returns every mapping as `[{"category","tag_slug"}]`; `DELETE ?category=...` removes one. Admin/user only, publishers refused (`403`) — the same write policy as fetch sources themselves.

## Collections

```
GET    /api/v1/collections               # public; ?home=true: only show_on_home, in sort_order
GET    /api/v1/collections/{slug|id}     # public
POST   /api/v1/collections               # admin only
POST   /api/v1/collections/preview       # admin only — body is a filter, answers {count, events[≤25]}
PUT    /api/v1/collections/{id}          # admin only — full replace
DELETE /api/v1/collections/{id}          # admin only
```

A collection (#2043) is a named, saved event view with its own page `/c/{slug}`, feeds (`/c/{slug}.ics`, `.rss`, `.json`), embed (`/embed/collection/{slug}`) and screen display (`/display?collection={slug}`). Body: `{"slug", "name", "description", "filter", "show_on_home", "sort_order"}`. The slug is 2–64 lowercase letters, digits and hyphens with at least one letter, and unique (`409` otherwise). Every list answer carries `upcoming_count`, the published events not yet over that match.

`filter` — all set conditions must hold:

| Field | Meaning |
|---|---|
| `tags_any` / `tags_none` | at least one of / none of these tag slugs (validated against the vocabulary) |
| `orgs_any` / `orgs_none` | organisation ids; `orgs_none` keeps events without an organisation |
| `locations_any` | venue ids; a building includes its rooms |
| `sources_any` | fetch source ids (feeds, fediverse accounts) |
| `lat` + `lon` + `radius_km` | circle, at most 500 km; `town` is only the label shown in the admin form. Rooms use their building's coordinates |
| `bbox` | `[min_lon, min_lat, max_lon, max_lat]` |
| `countries` / `regions` | ISO country codes / region names (case-insensitive), inherited from the building for rooms |
| `max_days_ahead` | only events starting within that many days (0 = no limit, max 730) |
| `include_federated` | dansal-web adds matching federated events (matched only by tags and time window) |

`GET /api/v1/events?collection={slug}` applies a collection's filter on top of every other parameter (`404` for an unknown collection). This is the only place the filter is evaluated — page, feeds, embed, display and preview all call it. The radius is checked exactly after the query, so like `lat`/`lon`/`radius_km`, `X-Total-Count` counts the bounding box. Such requests skip the whole-table `ETag`, since editing a collection changes the result without touching any event.

## Events

```
GET    /api/v1/events
GET    /api/v1/events/{id}
POST   /api/v1/events             # auth required
PUT    /api/v1/events/{id}        # auth required — full replace
PATCH  /api/v1/events/{id}        # auth required — partial update (merge patch)
DELETE /api/v1/events/{id}        # auth required
POST   /api/v1/events/{id}/publish
POST   /api/v1/events/{id}/cancel
POST   /api/v1/events/{id}/clone            # admin/user: duplicate an event, optionally into another org
POST   /api/v1/events/{id}/enrich           # admin, or publisher in the event's org: attach musicians/pricing from an external lookup (403 other org, 404 unknown event)
POST   /api/v1/events/{id}/remove-from-series  # admin/user (member of the event's org)
POST   /api/v1/events/{id}/recheck-source   # admin/org member: re-fetch and merge the event's import source
POST   /api/v1/events/{id}/decline          # admin/org member: decline an unpublished suggestion (reason required)
GET    /api/v1/events/{id}/duplicate-check  # admin: run the 5-tier duplicate check for one event
POST   /api/v1/events/{id}/duplicate-resolve # admin: clear a duplicate-review flag ("accept" or "resolved")
GET    /api/v1/events/{id}/venue-check  # admin/org member: is the venue new from the suggestion; existing venues it may be (?q=, ?lat=&lon=)
POST   /api/v1/events/{id}/venue-check  # admin/org member: {"use_location_id": N} merges the new venue into N (name kept as alias), or {"keep": true}
GET    /api/v1/events/nearby-counts         # public: event counts per radius ring around a point
POST   /api/v1/events/preview               # admin/user: preview-parse a feed without saving (multipart form)
POST   /api/v1/events/bulk-set-attributes   # admin/user: bulk-apply org/tags/dances/musicians/instructors/amenities to event IDs
POST   /api/v1/events/bulk-set-location     # admin/user: bulk-reassign event IDs to a location
POST   /api/v1/events/bulk-set-time         # admin/user: bulk-update start/end time-of-day for event IDs
POST   /api/v1/events/bulk-assign-org       # admin/user/publisher: {"ids": [...], "organization_id": N|null} — see below

PUT    /api/v1/events/{id}/location                    # set the event's (primary) location
DELETE /api/v1/events/{id}/location                     # clear the event's location
PUT    /api/v1/events/{id}/locations/{location_id}      # assign an additional location to the event
DELETE /api/v1/events/{id}/locations/{location_id}      # remove one of the event's non-primary locations
PUT    /api/v1/events/{id}/locations/{location_id}/primary   # promote an assigned location to primary
PUT    /api/v1/events/{id}/organization                 # set the event's organization ({"organization_id": N}); also claims an orphaned event
DELETE /api/v1/events/{id}/organization                 # clear the event's organization
PUT    /api/v1/events/{id}/musicians/{musician_id}      # add one musician
DELETE /api/v1/events/{id}/musicians/{musician_id}      # remove one musician
PUT    /api/v1/events/{id}/instructors/{instructor_id}  # add one instructor
DELETE /api/v1/events/{id}/instructors/{instructor_id}  # remove one instructor
PUT    /api/v1/events/{id}/dances/{dance_id}            # add one dance
DELETE /api/v1/events/{id}/dances/{dance_id}            # remove one dance
```

A room is just a [location](#locations) with `parent_id` set — to assign an event to a specific room rather than the whole venue, set `Event.location_id` directly to the room's `id` instead of the building's. There is no separate `room_id` field.

**Relationship sub-resources:** the eleven endpoints above are additive, REST-idiomatic alternatives to embedding `location_id`/`organization_id`/`musicians[]`/`instructors[]`/`dances[]` in the event write body — they don't replace that behavior. In particular, `PUT`/`DELETE .../location` and `.../organization` are the way to *clear* those two nullable references via the API: `PATCH`'s merge-patch semantics can't distinguish "omitted" from "explicitly cleared" for a plain `*int` field (see the `PUT` vs `PATCH` note below), so clearing `location_id`/`organization_id` requires either a full `PUT` on the event or one of these `DELETE` sub-resource calls. All of them require the caller to be an admin or an org member of the event (same check as `PATCH`/`PUT` on the event itself); setting `.../organization` additionally requires membership in the *target* organization — except that an event with no organization yet can be claimed by any member of the target organization (publishers included; this replaced `POST .../assign-org`, #1380). `musicians`/`instructors`/`dances` sub-resource calls are single-item add/remove on top of the existing whole-list `PUT /api/v1/events/{id}/instructors` and the `musicians`/`dances` arrays in the event write body — adding an already-linked ID, or removing one that isn't linked, is a no-op (`204`), not an error.

**Multiple locations per event.** An event can be held at more than one venue (e.g. a festival whose workshop and ball happen in different buildings): locations are additionally tracked in a per-event list via the three `.../locations/{location_id}` sub-resources above. `Event.location_id` stays the **primary** location; `PUT .../locations/{location_id}` assigns an additional one (and promotes it to primary automatically while no primary is set), `PUT .../primary` promotes an already-assigned one, and `DELETE` removes one — refused with `409` for the primary; promote another first. `GET /api/v1/events/{id}` returns every assigned location, primary included, as `locations: [...]` alongside the plain `location_id`. The multi-location endpoints follow the same admin/org-member checks as the other relationship sub-resources.

**`bulk-set-time` request:** adjusts the time-of-day component of `start_time` and/or `end_time` for multiple events while keeping their dates. Times are in `"HH:MM"` format (Berlin timezone). At least one of `start_time` or `end_time` is required; omit the other to leave it unchanged. Events where the caller is not an org member are silently skipped (admins may affect all events). Returns `204`.

```json
{ "ids": [1, 2, 3], "start_time": "19:00", "end_time": "23:00" }
```

**`PUT` vs `PATCH`:** `PUT` replaces the entire event — send the complete object; any field omitted from the body is cleared to its zero value, and `location` may be a full nested object (find-or-create by name/address). `PATCH` requires `Content-Type: application/merge-patch+json` (RFC 7396) and only changes fields present in the body — an omitted key leaves the existing value unchanged, an explicit `""` clears a plain text field. Array fields (`tags`, `musicians`, `instructors`, `dances`) are replaced wholesale when present in a `PATCH` body, never merged element-by-element; `has_ball`/`has_workshop`/`has_festival` *(deprecated — use `tags` instead; see below)* still auto-derive their associated tags for backward compatibility whenever either the booleans or `tags` are part of the patch. `PATCH` has no nested `location` object — repoint an event at an existing location via `location_id`, or use `PUT` to also create/update the location itself. A `PATCH` request with any other `Content-Type` is rejected with `415 Unsupported Media Type`.

> **Deprecated: `has_ball`, `has_workshop`, `has_festival` (tracked in issue #871).** These boolean convenience fields predate the tag system and remain accepted on write for backward compatibility, but `tags` is the authoritative field on both read and write. Prefer tags for new integrations:
> - `has_ball=true` → `"tags": ["bal-folk"]` or `"tags": ["fest-noz"]`
> - `has_workshop=true` → `"tags": ["workshop"]`, `"dance-workshop"`, `"musician-workshop"`, or `"music-course"`
> - `has_festival=true` → `"tags": ["festival"]`
>
> The `type=ball,workshop,festival` query filter is deprecated for the same reason — use `tag=bal-folk`, `tag=workshop`, `tag=festival`, etc. instead. Both the booleans and the `type` filter continue to work but will be removed in a future release.

**Query parameters for GET /api/v1/events:**

Time range (all timestamps are Unix epoch integers):
- `include_past=true` — include events whose `end_time` is in the past (default: future only)
- `start_time_after=N` — events whose `start_time > N`
- `start_time_before=N` — events whose `start_time < N`
- `end_time_after=N` — events whose `end_time > N`
- `end_time_before=N` — events whose `end_time < N`

Content filters:
- `title=` — substring match on title
- `description=` — substring match on description
- `type=ball,workshop,festival` — comma-separated; matches events with any of the named types *(deprecated — use `tag=bal-folk`, `tag=workshop`, `tag=festival`, etc.)*
- `tag=` — filter by tag slug (single value)
- `dance=` — filter by dance name
- `dance_id=N` — filter by dance ID
- `difficulty=` — workshop difficulty level
- `pricing=free` — free events only
- `is_cancelled=1` — only cancelled events
- `no_live_music` (#1612): a per-event flag on create, PUT, PATCH and suggest. `true` means recorded music (DJ or practice), and is refused with 400 when the event also lists musicians. The event list returns it as `no_live_music`. Events with neither musicians nor the flag have unknown music. The flag is not a list filter.
- `musician_id=N` — events featuring this musician
- `instructor_id=N` — events featuring this instructor
- `event_musician_id=N` — events whose own musician list contains N; timetable-only performers do not match. Repeat or comma-separate to match any of several (OR), up to 10. Used by the admin maintenance view (#1584)
- `event_instructor_id=N` — as `event_musician_id`, for instructors
- `has_source=1` — events with any feed source recorded (`source` is non-empty); `source=` remains an exact match
- `country=` — comma-separated ISO 3166-1 alpha-2 codes

Location filters:
- `location=` — substring match on location name
- `location_id=N` — exact location
- `lat=` + `lon=` + `radius_km=` — proximity search (bounding-box approximation)
- `bbox=minLng,minLat,maxLng,maxLat` — bounding-box geo filter
- `geohash=` — geohash prefix filter

Attachments:
- `with_musicians=true` / `with_instructors=true` — attach each event's musicians / instructors (id and name for instructors, #2105) in one batch query each

Structural filters:
- `organization_id=N` — filter by organization; repeatable (`organization_id=1&organization_id=2`) or comma-separated (`organization_id=1,2`) to match any of several, capped at 10 values per request
- `series_id=N` — filter by event series
- `source=` — filter by import source URL (admin/user only)
- `created_after=` — created at or after this datetime string
- `wheelchair=1` — wheelchair-accessible events
- `bookable=1` — events with booking enabled

Auth-only filters:
- `is_published=true|false` — filter by publish status (admin/user/publisher); publishers can only list their org's unpublished events
- `include_past=true` — available to all callers but only authenticated callers can combine it with `is_published=false`

Supports `limit`/`offset` and `X-Total-Count` like every other list endpoint — see [Pagination](#pagination). `?order=desc` flips to newest-first (default is oldest-first); useful for "most recent N past events" on a venue page, where ascending + limit would give the *oldest* N instead.

List and get are public for published events. Authenticated users see their organization's draft events too.

Events support `Accept: text/calendar` for iCalendar and `Accept: application/atom+xml` for Atom output on both list and get endpoints.

**Create/update request fields include:**
```json
{
  "title": "Summer Ball",
  "start_time": "2026-06-20T19:00:00Z",
  "end_time": "2026-06-21T02:00:00Z",
  "location_id": 42,
  "organization_id": 7,
  "tags": ["bal-folk", "beginners"],
  "musicians": [1, 2],
  "booking_url": "https://tickets.example.com"
}
```

IDs are integers throughout the API, not strings.

**`title`/`description` (and other free-text fields — `location`/address fields, musician/instructor names, organization names) must be plain text, not HTML.** dansal stores and displays these fields verbatim; it never HTML-decodes them on write. A client that runs a value through an HTML-rendering filter before sending it — e.g. WordPress's `get_the_title()`, which HTML-entity-encodes typographic characters (`'` → `&#8217;`, `–` → `&#8211;`) for safe display in a web page — will produce a literal, garbled `&#8217;`/`&#8211;` in the field once dansal stores and re-escapes it for its own HTML output. Send the raw, unfiltered text (e.g. WordPress's raw `post_title`, not the `the_title`-filtered value).

**`bulk-assign-org` request (#1380):** sets the organization of several events at once; `"organization_id": null` clears it (admin only). Non-admins must belong to the target organization; events whose current organization they don't belong to are silently skipped (an event without an organization can be claimed). Returns `204`.

```json
{ "ids": [1, 2, 3], "organization_id": 7 }
```

**`recheck-source` (#1112):** events created from a one-off iCal/JSON URL via the import-preview flow don't get the automatic change-detection that standing fetch sources get on every poll cycle. `POST /api/v1/events/{id}/recheck-source` re-fetches the URL the event was originally imported from (`events.source`) and merges any changes with the same parse/dedup/merge machinery as the recurring importer — without creating a fetch-source row. The publish state is never touched: a recheck never (un)publishes an event a human set. Admin or a member of the event's organization; `400` when the event has no source URL, `502` when the fetch/merge fails. Returns `{"outcome": "..."}` describing what happened.

**`decline` (#1442, DSA Art. 17):** deletes an event that is still an unpublished suggestion and emails the suggester the admin's statement of reasons — body: `{"reason": "..."}` (required, `400` without one; `409` if the event is already published, in which case normal deletion applies instead). Distinct from `DELETE /api/v1/events/{id}`: same admin/org-member authorization, but reasons are mandatory and notice is sent. No notice goes out when the suggestion has no contact address (Art. 17(2)).

**Duplicate review (`duplicate-check` / `duplicate-resolve`, admin only).** `GET /api/v1/events/{id}/duplicate-check` runs the 5-tier check on one event and returns the result — whether it is flagged for review, its partner event, and the collision reasons. `POST /api/v1/events/{id}/duplicate-resolve` clears the pair's review flag: `{"mode": "accept"}` asserts they are genuinely different events; `{"mode": "resolved"}` clears only if the pair no longer collides (e.g. the date/room was fixed by hand in the meantime) and otherwise answers `409` with the remaining check result. Fixing an event with a normal `PATCH`/`PUT` also auto-clears the flag once the collision is gone (#1427), so this endpoint is really for the admin review queue.

**`nearby-counts` (#1436):** `GET /api/v1/events/nearby-counts?lat=&lon=&from=&to=` counts published, non-cancelled events starting in the `[from, to]` date window (ISO `YYYY-MM-DD`, both required) around a point, cumulatively for each radius in 10/50/100/200/500 km:

```json
{ "radii_km": [10, 50, 100, 200, 500], "counts": {"10": 0, "50": 4, "100": 12, "200": 30, "500": 87} }
```

Always public and published-only, regardless of caller — there is no authenticated "see my org's drafts" mode here. `to` earlier than `from` is `400`. Used to offer "no events here, but N within X km" instead of a dead end on a venue page whose season is over; the radius list deliberately matches the search page's own radius options.

### Syndication

```
GET    /api/v1/events/{id}/syndication      # per-platform push status of this event
POST   /api/v1/events/{id}/syndication      # push the event to one platform: {"target": "eventbrite" | "social-dance-today"}
GET    /api/v1/organizations/{id}/syndication   # the organization's platform settings (secrets redacted to has_token / has_key)
PUT    /api/v1/organizations/{id}/syndication   # set them
```

`POST .../syndication` (#1379) is open to admins and to members of the event's organization. The target must be enabled in the organization's syndication settings (`422` otherwise); an unknown `target` is `400`. The push runs in the background: the response is `{"status": "pending"}` and the outcome appears in `GET .../syndication`. The platform is a body value rather than part of the path, so a new platform adds no route; the old per-platform routes remain as [deprecated aliases](#deprecated-routes).

## Event Series

```
GET    /api/v1/series                  # paginated, see Pagination
GET    /api/v1/series/{id}
POST   /api/v1/series
PUT    /api/v1/series/{id}
DELETE /api/v1/series/{id}
POST   /api/v1/series/{id}/add-date
POST   /api/v1/series/{id}/descriptions
POST   /api/v1/series/{id}/assign-events
POST   /api/v1/series/{id}/apply-to-events
POST   /api/v1/series/{id}/token/regenerate
POST   /api/v1/series/{id}/token/revoke
GET    /api/v1/series/{id}/events           # list events belonging to this series
PUT    /api/v1/series/{id}/events/{event_id}    # add one event to the series
DELETE /api/v1/series/{id}/events/{event_id}    # remove one event from the series
GET    /api/v1/series-by-token/{token}
PATCH  /api/v1/series-by-token/{token}/events/{eventID}
```

Authentication required (except `GET /api/v1/series-by-token/{token}` and the PATCH for external organizer access).

**Ownership:** a series is owned by exactly one of `organization_id`, `musician_id`, or `instructor_id` (all nullable `int`, mutually exclusive in practice though not enforced as such). Musician/instructor ownership exists for teachers or performers who run their own recurring event (e.g. an independent dance course, or a musician booking their own gigs) without going through an organization. Non-admin callers must own whichever of the three fields is present on the request — `POST`/`PUT` independently validates every non-nil owner field (org membership via `isOrgMember`, musician/instructor ownership via `created_by_id`), and at least one owner field is required for non-admin callers. Admins may set/change any of the three. `GET /api/v1/series` accepts `org_id=`, `musician_id=`, or `instructor_id=` to filter by owner; non-admin callers additionally always see series they own via any of the three regardless of these filters. Events generated by `add-date`/series creation are tagged into `event_musicians`/`event_instructors` (in addition to the event's own `organization_id`) when the series has that owner type, so they show up in the owning musician's/instructor's event list.

The `.../events/{event_id}` pair is the single-item counterpart to `assign-events`/`remove-from-series` (#727): `PUT` adds one event to the series (rejecting, with `409 Conflict`, an event whose `organization_id` doesn't match the series' organization — `assign-events` instead skips mismatches silently when bulk-assigning); `DELETE` removes one event, equivalent to `POST /api/v1/events/{id}/remove-from-series` but addressed from the series side.

**`POST /api/v1/series/{id}/apply-to-events`** propagates the series' header fields (organization, default location) and template defaults (tags, URL, pricing, food/drink, musicians, instructors — everything but timetable entries) to all events already assigned to the series. Timetables are intentionally skipped: they are created once at occurrence-creation time, and adding them again would duplicate rows. When the series has a musician set and an event carries the `no_live_music` flag (#1612), that event is skipped — `?dry_run=true` returns `{"conflicts": [event ids]}` without writing anything, `?conflict=overwrite` clears the flag and applies anyway. Same authorization as any other series write.

**Cadence (`cadence`, string, optional):** a single free-text, human-readable description of how often the series recurs (e.g. `"every 2nd + 4th Thursday, except holidays"`), shown to visitors on the event page and the org page's recurring-events list. Disclosure-only — there is no RRULE engine and it never generates occurrences; instances are still created/edited/cancelled individually via `add-date`/`assign-events`/deleting an event. It's denormalized onto every `GET /api/v1/events` response for that series as `series_cadence` (empty string when unset or the event has no series), so clients don't need a separate series lookup to display it.

## Timetable

```
POST   /api/v1/events/{id}/timetable                # append entries to the existing timetable
PUT    /api/v1/events/{id}/timetable                # replace the entire timetable
DELETE /api/v1/events/{id}/timetable                # remove all entries
GET    /api/v1/events/{id}/timetable/history        # recent full-snapshot journal entries, newest first

PUT    /api/v1/events/{id}/timetable/{entry_id}     # update one entry (optimistic concurrency)
DELETE /api/v1/events/{id}/timetable/{entry_id}     # remove one entry
```

Authentication required (admin or a member of the event's organization) except `GET .../history`, which is public for a published, email-verified event. Multi-slot workshop/festival schedules.

**Bulk vs. per-entry:** `POST`/`PUT`/`DELETE` on the bare `.../timetable` path operate on the whole timetable at once — `PUT` in particular deletes every row and re-inserts the request body, so two people saving concurrently silently clobber each other with no way to detect it. The per-entry `{entry_id}` endpoints (#1270) exist for exactly that case: several organizers editing one event's schedule at the same time.

**Per-entry versioning and conflicts:** every entry carries a `version` (starts at `1`) alongside `updated_at`/`updated_by`, which are only set once an entry has been through a per-entry `PUT` — an entry that has only ever been touched by the bulk endpoints keeps `updated_at`/`updated_by` empty. `PUT /api/v1/events/{id}/timetable/{entry_id}` requires the request body to include the `version` last read for that entry (same fields as the bulk request shape, e.g. `{"start_time":"...", "end_time":"...", "title":"...", "version":2}`); if the entry's current version doesn't match, the request is rejected with `409 Conflict` and the entry is left untouched — read it again to get the current version and data before retrying. A successful update bumps `version` by 1. `DELETE .../timetable/{entry_id}` does not check a version — it just removes that one row, leaving the rest of the timetable as-is.

Both per-entry endpoints journal a full-timetable snapshot to `GET .../timetable/history` after every change, same as the bulk endpoints — a granular edit doesn't get its own diff format, just a normal snapshot row recorded more often.

## Images

Uploading or deleting an image addresses its owner: `/api/v1/{owners}/{id}/image` or `.../avatar` (#1384). The URL an image is *served* from is separate and stays stable: the `image_url`/`avatar_url` fields in the owner's JSON point to it, and it is published in places dansal can't update (ActivityPub actors on other servers, OpenGraph, JSON-LD), so those GET paths are permanent.

```
# upload (multipart/form-data, field "image") / delete — auth required
POST|DELETE /api/v1/events/{id}/image                # admin, or user/publisher in the event's org
POST|DELETE /api/v1/musicians/{id}/image             # admin, user
POST|DELETE /api/v1/organizations/{id}/image         # admin, or user in the org
POST|DELETE /api/v1/series/{id}/image                # admin, or user in the series' org
POST|DELETE /api/v1/locations/{id}/site-plan         # location write access

# served from (public)
GET    /api/v1/images/{event_id}
GET    /api/v1/event-banner/{event_id}
GET    /api/v1/events/{id}/social/{post|story}.jpg          # ?lang=; published events only (#2036)
GET    /api/v1/organizations/{id}/social/{post|story}.jpg   # ?count=1..5 (post) / 1..8 (story), ?lang= (#2036), ?theme=light|dark, ?qr=website; with an org member's/admin token ?qr_url=, ?more_text= (#2101)
GET    /api/v1/musician-images/{id}
GET    /api/v1/org-images/{id}
GET    /api/v1/series-images/{id}
GET    /api/v1/location-images/{id}       # a location's site-plan image

# musician gallery (#1362)
GET    /api/v1/gallery-images/{id}               # a gallery picture; ?thumb=sq for the square thumbnail
POST   /api/v1/musicians/{id}/gallery-images     # add a picture (multipart: image, caption, ai_generated); 201 with the picture, 409 when full
PUT    /api/v1/musicians/{id}/gallery            # {"items":[{"id","caption","ai_generated"}]}: order, captions, AI flags; pictures left out are deleted
DELETE /api/v1/musicians/{id}/gallery/{gid}      # delete one picture
```

Images are stored as AVIF (or JPEG fallback) and resized on upload to fit within 1024×1024 pixels. Served directly via `http.ServeFile`. The pre-#1384 upload/delete paths (`POST`/`DELETE` on the GET paths above) still work as [deprecated aliases](#deprecated-routes).

**Generated event banner (#1082, #1083).** When an event has no image of its own, `GET /api/v1/event-banner/{event_id}` serves a generated JPEG fallback so `og:image`/JSON-LD never points at nothing: the series' or organization's banner, resized to 768px wide, with the event's date/time (series tier) or title/date-time/location (org tier) overlaid. Generated on first request and cached to disk like every other image; `404` when the event has no series/org banner to derive one from, so callers fall back to the plain org/website banner. Public, and one of the image paths exempt from CORS origin checks so scrapers may hotlink it directly (`Cross-Origin-Resource-Policy: cross-origin`).

**Social-media images (#2036).** Ready-to-post JPEGs, no editor: `post.jpg` is 1080×1350 (4:5), `story.jpg` 1080×1920 (9:16). The event image shows the picture (event → series → org image, else the brand colour), title (wrapped, ellipsis after 3 or 4 lines; the picture shrinks first), time, venue and town, tag badges in their `tags.color`, a red "cancelled" band, an "AI image" label when the picture is AI-generated, the org logo (avatar, else org image), the site domain and a QR code to the event page. The org image lists the org's next published events that haven't ended (date block, title, place) under its logo and name, with a QR code to `/org/{slug}`. Where the events are is grouped by building, a room counting as its parent (#2094): all in one building and one room (or no rooms) puts the venue name and address into the footer instead of "more at", with no place line per row; one building with several rooms does the same and names each row's room (short name, else name); several buildings give each row the building's short name (else name) · town and keep the generic footer. Since #2106 both images name the musicians and instructors ("Music: A, B + 2 more", "Workshop: C"; words, as the bundled fonts have no emoji); org rows put them on a line under "time · place" (#2101: "19:00–23:00", the start alone without an end, "19:00 – Su 06.12." over several days). With an org image the org image becomes a full-width banner header instead of logo and name (the logo is then only the avatar). `?theme=light` draws it white with dark text, for printing (default `dark`). Link options (#2101): `?qr=website` points the QR code and footer line at the org's stored `website`; `?qr_url=` (absolute http/https URL, else 400) makes the QR code encode exactly that URL and `?more_text=` (≤ 80 characters) replaces the footer domain — both only for an admin or a member of that org (Bearer token, e.g. wp-dansal) and silently ignored for anyone else, so nobody renders this instance's poster pointing elsewhere; such a response is `Cache-Control: private` and cached in its own file. The dashboard form offers theme and `qr=website`. The brand colour is the event's first home-page tag colour (orgs have no accent colour yet). Texts drawn into the image (`social_*`, `tg_weekdays` in `email_i18n.yaml`) follow `?lang=`. Generated on demand into `{images_dir}/social/`, named by a hash of everything drawn, so an edit produces a new file and the older sibling is removed; sent as `Content-Disposition: attachment` with a readable file name, `ETag` = that hash. Drawing helpers are shared with the event banner (`image_draw.go`); the QR code is rendered in Go (`github.com/skip2/go-qrcode`), no external service.

### Avatars

A smaller, separate image slot from the main image above — square, JPEG, served with a longer cache lifetime. Org avatar upload/delete is allowed for an admin or a member of that org; musician/instructor avatar upload/delete is admin-only (there's no "musician/instructor member" concept to check against).

```
POST|DELETE /api/v1/organizations/{id}/avatar   # auth required (admin or org member)
POST|DELETE /api/v1/musicians/{id}/avatar       # auth required (admin only)
POST|DELETE /api/v1/instructors/{id}/avatar     # auth required (admin only)

GET    /api/v1/org-avatars/{id}
GET    /api/v1/musician-avatars/{id}
GET    /api/v1/instructor-avatars/{id}
```

### Upload errors

Every `POST` above shares the same validation, in this order: `413` if the file exceeds `server.max_body_bytes` (default 1MB — see [Request body size limit](#request-body-size-limit)), `400` for a missing/unreadable `image` field, `415 Unsupported Media Type` ("File is not an image") if the upload doesn't decode as a valid image format.

See also [Contact Posts](#contact-posts) for `contact-post-images`, a fourth image type scoped to a board post rather than to an event/musician/org/series/location.

## Fetch Sources

```
GET    /api/v1/feeds                  # paginated, see Pagination
GET    /api/v1/feeds/{id}
POST   /api/v1/feeds
PATCH  /api/v1/feeds/{id}
DELETE /api/v1/feeds/{id}
POST   /api/v1/feeds/{id}/fetch       # start a single fetch as a background job (202)
GET    /api/v1/feeds/{id}/fetch/{job} # poll that job
POST   /api/v1/feeds/{id}/robots-ack  # admin/org member: accept the feed's robots.txt restriction
POST   /api/v1/feeds/bulk-fetch       # trigger fetch for multiple IDs
POST   /api/v1/feeds/bulk-delete
POST   /api/v1/feeds/bulk-assign-org

POST   /api/v1/feeds/suggest-preview  # public: preview a visitor's feed suggestion
POST   /api/v1/feeds/suggest          # public: submit it
GET    /api/v1/feeds/suggestions                 # pending suggestions (admin, or member of the suggested org); paginated, see Pagination
POST   /api/v1/feeds/suggestions/{id}/approve
POST   /api/v1/feeds/suggestions/{id}/reject
```

Authentication required except where marked public. Fetch sources are iCal/JSON/RSS feeds imported automatically by the `dansal-fetch` timer.

**`fetch_interval_hours` (#2395):** 1–168 (default 1); the scheduled fetch takes the source at most that often, `POST /api/v1/feeds/{id}/fetch` ignores it. Out of range → `400` with `field: "fetch_interval_hours"`.

**Type `sitemap-ical` (#2391).** `url` is a sitemap, `sitemap_path` (required for this type, an absolute path prefix such as `/Veranstaltung/`; `400` with `field: "sitemap_path"` otherwise) selects the event pages, each of which carries an iCal export (EventPrime). `POST /api/v1/events/preview` accepts the same `sitemap_path` form field for this type and crawls the pages without writing.

**Running a fetch is a background job (#1709).** `POST /api/v1/feeds/{id}/fetch` starts the import on the server and answers `202 Accepted` at once with the job, and a `Location` header pointing at `GET /api/v1/feeds/{id}/fetch/{job}`:

```json
{"job_id": 17, "source_id": 3, "state": "running", "started_at": "2026-10-29T08:00:00Z"}
```

Poll the job until `state` is no longer `running`. It is `ok` with a `result` (`events`, `new`, `updated`, `unchanged`, `failed`, and `timezone_fallback`/`unparsed` when non-zero), or `error` with `error` and, where a client must react to it, `error_code` (`robots_not_acknowledged`, when the feed is refused until an admin accepts its robots.txt restriction). A job keeps running even if the request that started it is cancelled. Only one run per source is active: a second `POST` while one is running returns that job instead of starting another. Finished jobs stay readable for 10 minutes, and a restart of the server drops them. Only the admin or an organisation member of the source can start or read a job; publishers are refused.

**Robots.txt gating (#1545).** The refusal is signalled up front too: `GET /api/v1/feeds/{id}` carries the restricting rule as `robots_rule` on the source row. A feed refused on robots grounds is fetched on manual action only, never automatically, until it's accepted.

**`POST /api/v1/feeds/{id}/robots-ack` (#1545):** an admin or a member of the source's organization accepts that robots.txt restricts this feed, which is what clears the refusal. Body `{"robots_ack_reason": "..."}` records who accepted, when, why and against which rule; the response is the updated source (unchanged, `200`, when robots.txt doesn't restrict the feed). Publishers are refused.

**Note:** until #1384 this collection was `/api/v1/fetchurl` (and `/api/v1/fetchurl-suggestions`); those paths still work as [deprecated aliases](#deprecated-routes).

**`category_filter` (array of strings, optional, iCal sources only):** when set, only VEVENTs whose `CATEGORIES` intersect the filter (case-insensitively) are imported — an empty/unset filter imports everything, same as before. Useful for a shared feed that mixes multiple event types (e.g. import only `CATEGORIES:Balfolk` entries from a venue's general events calendar) without needing separate title-keyword heuristics.

## Contact Posts

```
GET    /api/v1/contact-posts                    # all posts (auth required); paginated, see Pagination
GET    /api/v1/events/{id}/contact-posts        # posts for one event (public); paginated, see Pagination
POST   /api/v1/events/{id}/contact-posts        # create post (public, verification required)
GET    /api/v1/contact-posts/manage/{token}     # get post by management token
PUT    /api/v1/contact-posts/{id}               # full replace (management token)
PATCH  /api/v1/contact-posts/{id}               # partial merge (management token)
DELETE /api/v1/contact-posts/{id}               # delete (admin)
DELETE /api/v1/contact-posts/token/{token}      # delete by management token
POST   /api/v1/contact-posts/{id}/contact       # contact the poster (public)
POST   /api/v1/contact-posts/resend-manage      # public: re-deliver manage URLs by email
POST   /api/v1/contact-requests/verify          # verify a contact request ({"token"} body; GET …/{token} deprecated, #1968)

GET    /api/v1/contact-post-images/{img_id}          # serve one image (public)
POST   /api/v1/contact-posts/{id}/images             # attach an image (multipart/form-data, field "image"; ?token={manage_token})
DELETE /api/v1/contact-posts/{id}/images/{img_id}    # remove one image (?token={manage_token})
```

Public posts require email or Telegram verification before appearing.

**Authorization for `PUT`/`PATCH` is different from every other resource in this API**: board posts have no user account backing them, so instead of `auth()`/Bearer, both are gated by the `?token={manage_token}` query parameter issued at creation time (the same token used by `DELETE .../token/{token}`) — an admin Bearer token does not grant access to these two endpoints. `PUT` (`Content-Type: application/json`) replaces `type`, `city`, `persons`, `message`, `nickname` wholesale — any field omitted from the body is cleared to its zero value. `PATCH` requires `Content-Type: application/merge-patch+json` (RFC 7396, 415 otherwise) and only changes fields present in the body. Neither endpoint can change `email`/`telegram`, which stay fixed to the value used at creation for verification purposes.

**Images** are gated by the same `?token={manage_token}` model, only supported for `lost_item`/`found_item` posts (`400` otherwise), capped at 5 per post (`409` past the cap), and follow the same upload validation as every other image endpoint — see [Upload errors](#upload-errors) under Images.

**`POST /api/v1/contact-posts/resend-manage`:** public, body `{"email": "..."}`. Sends one email listing the manage URLs of all of that address's live, email-verified posts. Always returns `200` — enumeration resistance means the response carries no hint whether any posts exist for the address. The links are new; earlier manage links of these posts stop working, since only hashes are stored.

### Board Sessions

Board posts belong to no account, so dansal-web's edit/delete UI for already-verified posters is backed by a separate, long-lived **board session** token — sent as an `X-Board-Session` header by the board pages, not as a Bearer token, and entirely separate from user sessions:

```
POST   /api/v1/board-sessions                # create from a post's manage_token (public)
GET    /api/v1/board-sessions/me             # who am I posted as: {"email","nickname","expires_at"}
DELETE /api/v1/board-sessions/me             # log the board session out
POST   /api/v1/board-sessions/renew-request  # public: email a one-time renew link
POST   /api/v1/board-sessions/renew          # consume the renew token → new session (public; body or Bearer, #1382)
GET    /api/v1/board-sessions/renew/{token}  # deprecated alias of the POST (#1968)
```

`POST` with `{"manage_token": "..."}` (the token from a live, email-verified post) opens a session. Sessions slide for 30 days on every use, capped at 90 days absolute from creation. The renew link is the same pattern as booking verification: the emailed URL *is* the credential, so the token path form stays; the token is single-use, expires after 30 minutes, and a `renew-request` body is always answered `200` regardless of whether the address has any live posts.

## Bookings

```
POST   /api/v1/events/{id}/bookings         # create booking (public)
POST   /api/v1/bookings/verify              # verify booking (token as body/bearer, not in the URL)
GET    /api/v1/bookings/verify/{token}      # deprecated alias of the POST (#1968)
GET    /api/v1/events/{id}/bookings         # list bookings for event (auth required); paginated, see Pagination
PATCH  /api/v1/bookings/{id}/status         # update status (auth required)
GET    /api/v1/bookings/checkin/{qr_token}  # check in via QR code (auth required)
DELETE /api/v1/bookings/{id}                # auth required
```

Both verify forms consume the same single-use token: the `GET` path form exists because the token arrives as an emailed click-through link (the URL *is* the credential there), the `POST` form (token in the body or as `Authorization: Bearer <token>`, #1382) lets an app-driven caller avoid winding up in access logs and `Referer` headers. On success the booking is confirmed and a QR token for check-in is issued.

## Anonymous Event Suggestions

```
POST   /api/v1/events/suggest-preview          # preview a suggestion before submitting
POST   /api/v1/events/suggest                  # submit a suggestion
POST   /api/v1/events/suggest/verify           # legacy confirmation ({"token"} body; GET …/{token} deprecated, #1968 — see below)
GET    /api/v1/events/suggest/manage/{token}   # read a suggestion back, token-gated (#928)
PATCH  /api/v1/events/suggest/manage/{token}   # edit it, token-gated (#928)
POST   /api/v1/events/suggest/manage/{token}/image  # attach an image, token-gated (multipart)
```

Public. Suggestions are visible to admins for review immediately on submit — routed via Telegram, Matrix, or email (configured in `web.yaml`) — regardless of whether the submitter's email address is ever confirmed. `#1272` retired email confirmation as a gate: the honeypot field and IP rate limiting on `/api/v1/events/suggest` have proven sufficient anti-abuse on their own. The submitter's email now serves only to deliver a standing edit link (`/events/suggest/manage/{token}`), which they can also use to attach an image or amend details later. `POST /api/v1/events/suggest/verify` (and its deprecated `GET …/{token}` alias) still exists purely to handle any confirmation links from before this change; nothing new points at it. The preview endpoint validates the suggestion and resolves the location without saving anything.

**Expired links and clones (#2381).** An expired manage link of a published event makes `GET .../manage/{token}` answer `410` (`error_code` `token_expired`) with `clone`: the event's public fields (title, description, website, tags, dance IDs, venue, musician and instructor names; never its dates, suggester or contact) and `email_optional`. The web page offers "suggest it again on a new date" (the wizard pre-filled without date and sender) and "a completely new event"; an unknown token, or an expired one of an unpublished event, answers `404`. `POST /api/v1/events/suggest` with `clone_of` set to that token records the source (`events.clone_of_id`) and may leave `email` empty when the link went to the suggester by email (`suggestion_token_via = email`; links from before that column need the email), the event ended at most `suggest_clone_months` (config.yaml, default 12) ago, and no other clone of it arrived in the last 24 h. Without an email there is no manage link and no status mail, and the per-address cap does not apply. The clone is unpublished and reviewed like any suggestion.

**Several dates in one suggestion (#2383).** `dates: [{start_time, end_time}]` (at most 52) replaces `start_time`/`end_time`: one unpublished event per date, all stored in one transaction and grouped by `events.suggestion_group_id` (the first event's id; exposed as `suggestion_group_id` on the event). No recurrence rule: exactly the listed dates. Every date gets the past-date check, the duplicate flag (#2365) and its own manage token; dates closer than 3 h to each other are refused. A refusal names the date (`field` `dates[i].start_time`) and stores nothing. The send counts once for `suggest_rate_limit`; for the per-venue limit every date counts, and a send over it answers `429 suggest_venue_full` with `venue_remaining` (the dates still allowed). One mail to the suggester lists each date with its link, one notice goes to the admins. The response has `count`, and for authenticated callers `tokens` (every date's, in date order); `POST .../manage/{token}/image?group=1` gives the upload to the group's other unpublished dates. A timetable's `entry_date` moves with each date. The review page lists a group as one block with "publish all" (dates with an open venue check or duplicate review stay back, #2366).

**Open suggestions per address (#2382).** With SMTP configured and an email given, one address's unpublished suggestions may span at most `max_open_tokens_per_address` venues (config.yaml, default 5), with at most `max_open_suggestions_per_venue` (default 24) at each. Suggestions in the same building (a room counts as its building) or in the same geohash cell share a venue; all suggestions without a venue share one. So a year of dates at one venue uses one place, and further dates at a venue that already has an open suggestion are always allowed as far as the venue cap goes. Once every suggestion at a venue is reviewed (published), its place is free again. Over a cap the API answers `429` with `error_code` `suggest_too_many_venues` or `suggest_venue_full` and stores nothing, not even a venue the suggestion would have created. The `202` response carries `remaining`/`limit` (venues) and `venue_remaining`/`venue_limit` (suggestions at this venue); all four are omitted when the cap doesn't apply. Registrations, bookings, board posts and feed suggestions still count items against `max_open_tokens_per_address`.

**Open venue check on lists (#2221).** Every event carries `venue_unchecked: true` (omitted otherwise) while it is unpublished and still points at the venue its suggestion created, with no other event or room using that venue — the same rule as `GET .../venue-check`'s `new_venue`. The admin event list uses it for the suggestions' fill indicator without one venue-check call per row.

**Self-service editing via the manage token (#928).** Every suggestion has a manage token, valid until three days after the event's end date. It is emailed to the submitter as an edit link; `POST /api/v1/events/suggest` returns it as `token` only to an authenticated caller (session token or API key, optional on this public route), never to an anonymous one, so holding the link proves access to the mailbox (#2379). Invalid credentials count as anonymous. `events.suggestion_token_via` records `email` or `api` (empty: not handed out, or created before the column existed). `GET .../manage/{token}` returns the event's current data (including musicians/instructors/timetable) for pre-filling the wizard; `PATCH` applies the same body shape as a new suggestion. Before the event is published the patch is applied directly; after publication only near-cosmetic fields (`title`, `description`, `start_time`, `end_time`) can still be applied directly, and titles/descriptions containing a URL are diverted into review too — everything else lands in `pending_edit_json` for admin/org review via `POST /api/v1/events/{id}/pending-edit/approve` / `.../pending-edit/reject` (same authorization as editing the event; approve applies the stored fields, reject discards them; `404` when nothing is pending). A moved-into-the-past `start_time` is rejected (`400`, error code `start_time_past`) unless the event was already on that day.

## Invites

```
GET    /api/v1/invites                          # list own invites; admin sees all; paginated, see Pagination
POST   /api/v1/invites                          # create invite (admin or org member)
DELETE /api/v1/invites/{token}                  # revoke unused invite (creator or admin)
GET    /api/v1/invites/{token}                  # get invite info (public — for registration page)
POST   /api/v1/invites/{token}                  # redeem invite — register a human user account
POST   /api/v1/invites/{token}/publisher        # redeem invite — create a publisher service account
POST   /api/v1/invites/{token}/webauthn/begin   # passkey invite registration begin
POST   /api/v1/invites/{token}/webauthn/finish  # passkey invite registration finish
GET    /api/v1/pending-invites                  # list sent invites that haven't been used
POST   /api/v1/pending-invites/{id}/resend
```

**Create request:**
```json
{
  "type": "link",
  "role": "user",
  "org_id": 7
}
```

`type` is `"link"` (default) or `"qr"` (short-lived, for in-person QR scanning). `role` may be `"user"` (default) or `"publisher"` — admin invites are created via the sysadmin-only CLI/socket path, never through this endpoint. `org_id` is required; non-admin callers must belong to the specified org.

**Redemption for human users (`POST /api/v1/invites/{token}`):** creates a `role=user` account with optional email/password/passkey. See [Registration](#registration).

**Redemption for publisher accounts (`POST /api/v1/invites/{token}/publisher`):** creates a `role=publisher` service account + API key atomically, with optional `user_metadata`. See [Connect-link bootstrap](#connect-link-bootstrap-recommended-setup-flow) in the Publishers section for the full flow and response shape. An invite minted via `POST /api/v1/publishers/{id}/reconnect-invite` instead redeems through this same endpoint but rotates that existing publisher's key in place rather than creating a new account — see the same section.

## Telegram Webhook

```
POST /telegram/webhook
```

Public (Telegram calls directly). Optional validation via `telegram_webhook_secret` in `web.yaml`.

## Entity Redirects

When a public resource is merged or hard-deleted, dansal records a durable forwarding row so old public IDs stay resolvable:

```
GET  /api/v1/redirects/{entity}/{id}   # resolve an old ID (public)
POST /api/v1/entity-redirects           # set or update one (admin)
```

`{entity}` is `event` or `location`. The `GET` follows the chain (up to 16 hops) and returns `{"entity","old_id","new_id"}` with the live survivor; a missing mapping is a plain `404`, `410 Gone` marks the resource as deleted rather than redirected (hard-deleted events leave this tombstone, `new_id=0`), and a redirect loop is `409`. These rows are created automatically by location merges and event deletion; `POST /api/v1/entity-redirects` (admin, body `{"entity","old_id","new_id"}`) exists so an admin can also point an old ID at a chosen survivor by hand — the target must exist (`400` otherwise). `dansal-web` uses the `GET` to permanently redirect old `/events/{id}` and `/location/{id}` page URLs after a merge.

## Deprecated routes

These routes still work but have a canonical replacement (phase-22: #1379, #1380, #1381; phase-23: #1384). Every response from one of them carries a `Deprecation` header (RFC 9745, `@1790899200` = 2026-10-02) and a `Link: <…>; rel="successor-version"` header naming the replacement for that very request. They are scheduled for removal with the next major API version.

| Deprecated | Use instead |
|---|---|
| `POST /api/v1/events/{id}/syndicate/eventbrite` | `POST /api/v1/events/{id}/syndication` `{"target": "eventbrite"}` |
| `POST /api/v1/events/{id}/syndicate/social-dance-today` | `POST /api/v1/events/{id}/syndication` `{"target": "social-dance-today"}` |
| `POST /api/v1/events/{id}/assign-org` `{"org_id": N}` | `PUT /api/v1/events/{id}/organization` `{"organization_id": N}` |
| `POST /api/v1/locations/{id}/assign-org` `{"organization_id": N}` | `PUT /api/v1/locations/{id}/organizations/{N}` |
| `POST /api/v1/locations/unassign-org` `{"location_id": L, "organization_id": N}` | `DELETE /api/v1/locations/{L}/organizations/{N}` |
| `DELETE /api/v1/users/me` | `DELETE /api/v1/me` |
| `POST /api/v1/users/me/magic-link` | `POST /api/v1/me/magic-link` |
| `POST /api/v1/user/password` | `POST /api/v1/me/password` |
| `GET`/`DELETE /api/v1/user/oidc-identities[/{id}]` | `/api/v1/me/oidc-identities[/{id}]` |
| `GET`/`DELETE /api/v1/user/webauthn/credentials[/{id}]` | `/api/v1/me/webauthn/credentials[/{id}]` |
| `POST /api/v1/user/webauthn/register/{begin,finish}` | `POST /api/v1/me/webauthn/register/{begin,finish}` |
| `GET /api/v1/auth/totp/setup`, `POST /api/v1/auth/totp/confirm`, `DELETE /api/v1/auth/totp` | `/api/v1/me/totp/setup`, `/api/v1/me/totp/confirm`, `/api/v1/me/totp` |
| `/api/v1/fetchurl[/…]` | `/api/v1/feeds[/…]` |
| `/api/v1/fetchurl-suggestions[/{id}/approve\|reject]` | `/api/v1/feeds/suggestions[/{id}/approve\|reject]` |
| `POST`/`DELETE /api/v1/images/{event_id}` | `POST`/`DELETE /api/v1/events/{id}/image` |
| `POST`/`DELETE /api/v1/org-images/{id}`, `/org-avatars/{id}` | `POST`/`DELETE /api/v1/organizations/{id}/image`, `/avatar` |
| `POST`/`DELETE /api/v1/musician-images/{id}`, `/musician-avatars/{id}` | `POST`/`DELETE /api/v1/musicians/{id}/image`, `/avatar` |
| `POST`/`DELETE /api/v1/instructor-avatars/{id}` | `POST`/`DELETE /api/v1/instructors/{id}/avatar` |
| `POST`/`DELETE /api/v1/series-images/{id}` | `POST`/`DELETE /api/v1/series/{id}/image` |

`/api/v1/users/{id}` (an admin acting on another account) and `/api/v1/auth/webauthn/login/*` (the login ceremony, before there is a caller) are not affected, and neither are the `GET` image URLs (see [Images](#images)).

## Status Codes

| Code | Meaning |
|------|---------|
| 200 | OK |
| 201 | Created |
| 202 | Accepted |
| 204 | No content |
| 400 | Bad request or invalid input |
| 401 | Missing or invalid credentials |
| 403 | Forbidden (e.g., account disabled, insufficient role) |
| 404 | Not found |
| 409 | Conflict (e.g., duplicate display name) |
| 410 | Gone or expired token |
| 413 | Request entity too large |
| 415 | Unsupported media type (wrong `Content-Type` on a `PATCH`, or a file upload that isn't a valid image) |
| 429 | Rate limit exceeded |
| 500 | Internal server error |

### Request body size limit

All request bodies are capped at `server.max_body_bytes` (default 1MB). Exceeding it returns `413` with a message suggesting the payload be reduced.

For bulk-create endpoints that accept a JSON array (`POST /api/v1/events`, `/locations`, `/musicians` — see their sections below), this 1MB cap is the practical constraint on batch size, not server processing time: a benchmark of event insertion against the production schema showed ~800 events/sec, so the 1MB body limit is reached (roughly 1,000–2,000 events for typical payloads, more for minimal ones) well before any request-processing timeout would be. **Recommended safe batch size: up to ~1,000 items per request** for typical payloads; split larger imports into multiple requests rather than relying on a single very large array.

**Load testing.** The ~800 events/sec figure above is an in-process benchmark (`make bench`). It doesn't include HTTP or concurrent writers. The k6 scripts in [`stress/`](../../stress/README.md) (`make stress`) measure the read path and concurrent `POST /api/v1/events` against a scratch instance. No measured HTTP throughput or safe concurrency limit is recorded here yet; add it from a baseline run on the target hardware.

## Usage Examples

### Login and create an event

```bash
# Login
TOKEN=$(curl -s -X POST \
  -H "Content-Type: application/json" \
  -d '{"email":"alice@example.com","password":"secret"}' \
  http://localhost:8000/api/v1/login | jq -r '.token')

# Create an event
curl -X POST \
  -H "Authorization: Bearer $TOKEN" \
  -H "Content-Type: application/json" \
  -d '{"title":"Summer Ball","start_time":"2026-06-20T19:00:00Z","end_time":"2026-06-21T02:00:00Z","location_id":42,"organization_id":7}' \
  http://localhost:8000/api/v1/events

# Publish it
curl -X POST \
  -H "Authorization: Bearer $TOKEN" \
  http://localhost:8000/api/v1/events/123/publish
```

### Get events as iCalendar

```bash
curl -H "Accept: text/calendar" http://localhost:8000/api/v1/events > events.ics
```

### Get locations as GeoJSON

```bash
curl -H "Accept: application/geo+json" http://localhost:8000/api/v1/locations
```

---

**Found an issue?** Report bugs on [GitHub Issues](https://github.com/ademant/dansal/issues)
