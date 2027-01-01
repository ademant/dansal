# Federation

This document describes how dansal federates, following
[FEP-67ff](https://codeberg.org/fediverse/fep/src/branch/main/fep/67ff/fep-67ff.md).
It is written for developers of other fediverse software and for
administrators of instances that exchange data with dansal.

dansal is a calendar for folk-dance events. Its ActivityPub server is the
web tier (`dansal-web`); every instance runs on one domain, written as
`example.org` below.

## Supported protocols and standards

- [ActivityPub](https://www.w3.org/TR/activitypub/), server-to-server only
  (no client-to-server API)
- [WebFinger](https://datatracker.ietf.org/doc/html/rfc7033)
- [NodeInfo](https://nodeinfo.diaspora.software/) 2.0 and 2.1
- HTTP Signatures:
  - outgoing: [draft-cavage-http-signatures](https://datatracker.ietf.org/doc/html/draft-cavage-http-signatures-12),
    `rsa-sha256`, covering `(request-target) host date digest` on POST and
    `(request-target) host date` on GET
  - incoming: draft-cavage (`rsa-sha256`) **and**
    [RFC 9421](https://datatracker.ietf.org/doc/html/rfc9421)
    (`rsa-v1_5-sha256`, also assumed when `alg` is absent, and `rsa-pss-sha512`)

## Supported FEPs

- [FEP-67ff](https://codeberg.org/fediverse/fep/src/branch/main/fep/67ff/fep-67ff.md): this file
- [FEP-2677](https://codeberg.org/fediverse/fep/src/branch/main/fep/2677/fep-2677.md):
  the instance's `Application` actor is linked from `/.well-known/nodeinfo`
- [FEP-8a8e](https://codeberg.org/fediverse/fep/src/branch/main/fep/8a8e/fep-8a8e.md):
  the shape of `Event` objects, sent to recipients that understand them
  (see [Note or Event](#note-or-event)) and read from incoming events
- [FEP-0ea0](https://codeberg.org/fediverse/fep/src/branch/main/fep/0ea0/fep-0ea0.md):
  ticket/payment links as `Link` attachments on `Event` objects
- [FEP-8b32](https://codeberg.org/fediverse/fep/src/branch/main/fep/8b32/fep-8b32.md)
  object integrity proofs are **accepted but neither verified nor produced**.
  They never count as authentication; only HTTP Signatures do.
  Linked Data Signatures (`RsaSignature2017`) are ignored.

## Actors

| Actor | `type` | URL | WebFinger |
|---|---|---|---|
| Organization (one per organizer) | `Service` | `https://example.org/org/{slug}` | `acct:{slug}@example.org` |
| Instance relay | `Application` | `https://example.org/org/relay` (name configurable) | linked from NodeInfo (FEP-2677) |
| Tag (one per tag, e.g. `bal-folk`) | `OrderedCollection` with `inbox` and `followers` | `https://example.org/tags/{slug}` | `acct:{slug}@example.org` |

All actors live on the instance's main domain. An instance can also serve a
second domain with another web design (`ui_variants`); that domain has no
fediverse identity: WebFinger, NodeInfo, host-meta, actors, inboxes, outboxes
and Event objects answer 404 there, and its pages never return ActivityPub
JSON. Use the main domain's URLs.

- **Organizations** publish their own events. They have `inbox`, `outbox`
  (event Notes, 100 per page), `followers` and `following` (the accounts the
  organization follows as event sources). Follows are accepted
  automatically (`manuallyApprovesFollowers: false`). Each has an RSA key at
  `{actor}#main-key`. The organizer in an `Event` object is given as
  `{"type": "Group", "id": <organization actor>}`.
- **The relay** boosts (`Announce`) every organization's events, unless an
  organization opted out, so following it gives the whole calendar. It
  also signs the instance's own requests (key fetches, `Accept`s sent on
  behalf of tags).
- **Tags** can be followed like accounts. They have no key pair; their
  `Accept`s are signed by the relay. Followers receive each new event with
  that tag as a `Create`.

WebFinger also resolves an actor's `https://` URL as `resource`. The actor
document is public (an org's and a tag's alike); `outbox`, `followers`,
`following`, a tag's collection page (`?page=true`) and followers, and the
`Event` objects require a signed GET while authorized fetch is on
(the default, `authorized_fetch` in `web.yaml`). WebFinger and NodeInfo are
always unsigned. An unsigned or badly signed GET gets `401` with
`WWW-Authenticate: Signature realm="example.org", headers="(request-target) host date"`;
RFC 9421 signatures are accepted as well.

URLs that serve both an ActivityPub and an HTML representation (actors,
`/events/{id}`, `/tags`, `/tags/{slug}`) choose by `Accept` and send
`Vary: Accept`. The ActivityPub form is served when
`application/activity+json` or `application/ld+json` (any case, any
profile) has a quality above 0 and at least that of `text/html`
(`application/xhtml+xml`, `text/*`, `*/*`); `*/*` alone gets HTML.

The relay's `url` is the instance's home page: it stands for the whole
instance. An organization's `url` is its `/org/{slug}` page.

An organization's `icon` is its avatar (JPEG), or its banner when it has no
avatar; `image` is the banner. A banner is linked as its JPEG variant
(`?format=jpeg`, `mediaType: image/jpeg`), as event images are.

An organization's `summary` is its description rendered as HTML. Its
website, Mastodon and Instagram links are profile fields (`attachment`,
`PropertyValue`, the value an HTML link with `rel="me"`), and `published`
is when it was created. When a saved organization changes its actor
document, its followers get an `Update` of the actor.

Example (organization with a description, a website and a Mastodon link):

```json
{
  "@context": [
    "https://www.w3.org/ns/activitystreams",
    "https://w3id.org/security/v1",
    "{ … Mastodon and schema.org terms, incl. PropertyValue … }"
  ],
  "type": "Service",
  "id": "https://example.org/org/folk-koeln",
  "name": "Folk Köln",
  "summary": "<p>Bal folk in Köln.</p>\n<p>Every <strong>second Friday</strong>.</p>",
  "url": "https://example.org/org/folk-koeln",
  "preferredUsername": "folk-koeln",
  "inbox": "https://example.org/org/folk-koeln/inbox",
  "outbox": "https://example.org/org/folk-koeln/outbox",
  "followers": "https://example.org/org/folk-koeln/followers",
  "following": "https://example.org/org/folk-koeln/following",
  "manuallyApprovesFollowers": false,
  "discoverable": true,
  "indexable": true,
  "endpoints": {
    "sharedInbox": "https://example.org/inbox",
    "tags": "https://example.org/tags"
  },
  "icon": {
    "type": "Image",
    "mediaType": "image/jpeg",
    "url": "https://example.org/api/v1/org-avatars/7"
  },
  "publicKey": {
    "id": "https://example.org/org/folk-koeln#main-key",
    "owner": "https://example.org/org/folk-koeln",
    "publicKeyPem": "-----BEGIN PUBLIC KEY-----\n…\n-----END PUBLIC KEY-----\n"
  },
  "attachment": [
    {
      "type": "PropertyValue",
      "name": "Website",
      "value": "<a href=\"https://folk-koeln.example\" rel=\"me nofollow noopener noreferrer\" target=\"_blank\">folk-koeln.example</a>"
    },
    {
      "type": "PropertyValue",
      "name": "Mastodon",
      "value": "<a href=\"https://social.example/@folkkoeln\" rel=\"me nofollow noopener noreferrer\" target=\"_blank\">@folkkoeln@social.example</a>"
    }
  ],
  "published": "2024-05-01T10:00:00Z"
}
```

WebFinger matches the account and the domain case-insensitively
(`acct:Folksaar@…` = `acct:folksaar@…`) and answers with the canonical
name; `/org/{name}` in another case redirects (301) to the canonical URL.
The relay's `profile-page` is the instance's home page.

The shared inbox is `https://example.org/inbox`; every organization also
has `{actor}/inbox`, every tag `{tag}/inbox`. Inboxes take `POST` only; a
`GET` gets `405` with `Allow: POST`. A POST that is unsigned or fails
verification gets `401` with a JSON body (`error`, `error_id`) and
`WWW-Authenticate: Signature realm="example.org", headers="(request-target) host date digest"`.

## NodeInfo

`/.well-known/nodeinfo` links `/nodeinfo/2.0`, `/nodeinfo/2.1` and the relay
actor. Example (2.1, an empty instance):

```json
{
  "version": "2.1",
  "software": {
    "name": "dansal",
    "version": "dev",
    "repository": "https://github.com/ademant/dansal",
    "homepage": "https://github.com/ademant/dansal"
  },
  "protocols": [
    "activitypub"
  ],
  "services": {
    "inbound": [],
    "outbound": [
      "atom1.0",
      "rss2.0"
    ]
  },
  "usage": {
    "users": {
      "total": 0,
      "activeMonth": 0,
      "activeHalfyear": 0
    },
    "localPosts": 0,
    "localComments": 0
  },
  "openRegistrations": false,
  "metadata": {
    "nodeName": "Example Calendar"
  }
}
```

`usage.users.activeMonth` / `activeHalfyear` count accounts active within
the last 30 / 180 days. `services.outbound` names the feed formats the
calendar is published in (Atom per tag, RSS); `inbound` is empty.
`software.version` is the release without the leading `v` (`1.8.9`; an
untagged build `1.8.8-56-gd1d24073`). `software.homepage` is the software's
homepage (the repository unless `nodeinfo_homepage` is set), not the
instance. `metadata.nodeName` is the instance's site name; `metadata` also
carries an optional description and maintainer set by the admin.

The discovery document and both NodeInfo documents are sent with
`Access-Control-Allow-Origin: *` and `Cache-Control: public, max-age=1800`
(counts may lag by 30 minutes). WebFinger answers, errors included, carry
`Access-Control-Allow-Origin: *` too.

## Outgoing activities

| Activity | When | Actor | Addressing |
|---|---|---|---|
| `Create` | an event is published | its organization | `to` Public, `cc` the organization's followers |
| `Update` | a published event changes, or is cancelled | its organization | same |
| `Delete` (`Tombstone`) | an event is deleted or unpublished | its organization | same |
| `Move` | an event moves to another organization | the old organization | `object` the event, `target` the new organization; to the old followers. The new organization then sends a `Create` |
| `Move` | an organization's actor is renamed | the old actor | to its followers |
| `Announce` | an event is published and starts within the notice period | the relay | `to` Public, `cc` the relay's followers |
| `Create` | an event is published and starts within the notice period | the organization | to the followers of each of the event's tags |
| `Accept` / `Reject` | a `Follow` arrives | the followed actor (tags: the relay) | the follower |
| `Follow` / `Undo` | an admin follows an account as an event source | an organization | the followed account |

Events are federated when they are published; nothing is sent for events
published before an actor was followed (no backfill to new followers).

**Timing.** An organization's followers get the `Create` when the event is
published, whatever its start date. The relay `Announce` and the tag
followers' `Create` wait until the event starts within the instance's notice
period (default 60 days, `ap_announce_days`). Each audience (an
organization's followers, the relay's, the tag followers) gets at most 3 new
events per delivery poll (default every 5 minutes), earliest start first.
Events that have already started, and cancelled events not yet sent, are
not announced.

**Changes, cancellations and deletions.** Every 5 minutes dansal compares
each delivered, not-yet-over event with what it last sent (a hash of the
Note text, the image and the Event object, ignoring timestamps). A change
sends an `Update` with the full object; a cancellation is an `Update` whose
text starts with a cancellation notice (and `ical:status: CANCELLED` in the
Event form); an event that was deleted or unpublished gets a `Delete`; an
event moved to another organization gets a `Move`. Once an event is over it
is no longer tracked. At most 50 such actions are sent per run.

**Retries.** Deliveries that fail are retried up to 8 times, after 5 min,
15 min, 1 h, 4 h and then daily.

### Note or Event

Every push is built in two forms:

- a **`Note`** (id `https://example.org/events/{id}`), readable by
  microblogging software: title link, date, venue, description, hashtags,
  and the venue as a `location` `Place` with address and coordinates
  (none for online-only events);
- an **`Event`** (FEP-8a8e, id `https://example.org/events/{id}/ap-event`),
  with start/end time and time zone, a `Place` with address and
  coordinates, offers (prices) and a payment link (FEP-0ea0), the
  attendance mode, and Mobilizon's `joinMode: external` /
  `externalParticipationUrl`.

The venue's name is its short name when it has one (a room:
"Room — Building"); the full address is only in the `PostalAddress`. Both
forms declare their language: the Note a `contentMap`, the Event a
`nameMap` and `contentMap`, keyed by the instance language (the language
the Note text is written in; events carry no language of their own).

A recipient gets the `Event` form when its server's NodeInfo
`software.name` is in the instance's `ap_event_software` list or its inbox
host is in `ap_event_hosts`; everyone else gets the `Note`. Both lists are
empty by default, so a default instance sends Notes only. The relay's
`Announce` to Event recipients has the Event's IRI as `object` (not an
embedded object). The outbox always lists Notes. The `Event` object can be
fetched at its id (signed GET).

Events imported from another calendar (an iCal/RSS/JSON feed or another
fediverse account) name their source in both forms: the content ends with a
paragraph `ℹ️ Source: <a href="…">Name</a>` (label in the instance
language) linking to the page where the data can be checked, and the
`Event` gets that page as a `Link` attachment with `rel: "via"` when it is
not already the object's `url`. The `url` of both forms is the event's
original page when the feed supplied one.

### Hashtags

Every Note and Event carries:

- one `Hashtag` per tag of the event, derived from the tag slug in
  CamelCase without hyphens (`bal-folk` → `#BalFolk`; Mastodon does not
  allow hyphens), plus extra hashtags an instance configures per tag; the
  `href` is the tag actor; at most 8 per event, deduplicated
  case-insensitively;
- one event hashtag `#<prefix>_<short code>` (prefix `dansal` by default,
  `event_hashtag_prefix`), outside that limit, whose `href` is the event
  page. A photo post with this hashtag from an account the instance
  follows is offered to an admin as the event's picture.

### Example: Create with a Note

Produced by the real builders for a sample event:

```json
{
  "@context": [
    "https://www.w3.org/ns/activitystreams",
    "https://w3id.org/security/v1",
    {
      "Hashtag": "as:Hashtag",
      "PostalAddress": "sc:PostalAddress",
      "PropertyValue": "sc:PropertyValue",
      "addressCountry": "sc:addressCountry",
      "addressLocality": "sc:addressLocality",
      "addressRegion": "sc:addressRegion",
      "discoverable": "toot:discoverable",
      "indexable": "toot:indexable",
      "manuallyApprovesFollowers": "as:manuallyApprovesFollowers",
      "postalCode": "sc:postalCode",
      "sc": "http://schema.org#",
      "streetAddress": "sc:streetAddress",
      "toot": "http://joinmastodon.org/ns#",
      "value": "sc:value"
    }
  ],
  "type": "Create",
  "id": "https://example.org/events/42/activity",
  "actor": "https://example.org/org/folk-koeln",
  "object": {
    "type": "Note",
    "id": "https://example.org/events/42",
    "attributedTo": "https://example.org/org/folk-koeln",
    "content": "<p><a href=\"https://example.org/events/42\">Bal folk with Duo Example</a></p><p>📅 13.03.2027 20:00–23:30</p><p>📍 Kulturhaus, Köln</p><p>An evening of <strong>bal folk</strong> with live music.</p>\n<p><a href=\"https://example.org/tags/bal-folk\" class=\"mention hashtag\" rel=\"tag\">#<span>BalFolk</span></a> <a href=\"https://example.org/tags/beginners\" class=\"mention hashtag\" rel=\"tag\">#<span>Beginners</span></a> <a href=\"https://example.org/events/42\" class=\"mention hashtag\" rel=\"tag\">#<span>dansal_a1b2c3d4</span></a></p>",
    "contentMap": {
      "en": "<p><a href=\"https://example.org/events/42\">Bal folk with Duo Example</a></p><p>📅 13.03.2027 20:00–23:30</p><p>📍 Kulturhaus, Köln</p><p>An evening of <strong>bal folk</strong> with live music.</p>\n<p><a href=\"https://example.org/tags/bal-folk\" class=\"mention hashtag\" rel=\"tag\">#<span>BalFolk</span></a> <a href=\"https://example.org/tags/beginners\" class=\"mention hashtag\" rel=\"tag\">#<span>Beginners</span></a> <a href=\"https://example.org/events/42\" class=\"mention hashtag\" rel=\"tag\">#<span>dansal_a1b2c3d4</span></a></p>"
    },
    "published": "2027-02-01T10:00:00Z",
    "updated": "2027-02-01T10:00:00Z",
    "to": [
      "https://www.w3.org/ns/activitystreams#Public"
    ],
    "cc": [
      "https://example.org/org/folk-koeln/followers"
    ],
    "url": "https://example.org/events/42",
    "tag": [
      {
        "type": "Hashtag",
        "name": "#BalFolk",
        "href": "https://example.org/tags/bal-folk"
      },
      {
        "type": "Hashtag",
        "name": "#Beginners",
        "href": "https://example.org/tags/beginners"
      },
      {
        "type": "Hashtag",
        "name": "#dansal_a1b2c3d4",
        "href": "https://example.org/events/42"
      }
    ],
    "location": {
      "type": "Place",
      "name": "Kulturhaus",
      "latitude": 50.94,
      "longitude": 6.96,
      "address": {
        "type": "PostalAddress",
        "streetAddress": "Hauptstraße 1",
        "postalCode": "50667",
        "addressLocality": "Köln",
        "addressCountry": "Deutschland"
      }
    }
  },
  "to": [
    "https://www.w3.org/ns/activitystreams#Public"
  ],
  "cc": [
    "https://example.org/org/folk-koeln/followers"
  ]
}
```

An event image, when there is one, is an `Image` attachment.

### Example: Create with an Event

Same event; the long `@context` is shortened here:

```json
{
  "@context": [
    "https://www.w3.org/ns/activitystreams",
    "https://w3id.org/security/v1",
    "{ … Mobilizon, PeerTube, schema.org and Mastodon terms … }"
  ],
  "type": "Create",
  "id": "https://example.org/events/42/ap-event/create",
  "actor": "https://example.org/org/folk-koeln",
  "object": {
    "type": "Event",
    "id": "https://example.org/events/42/ap-event",
    "name": "Bal folk with Duo Example",
    "nameMap": {
      "en": "Bal folk with Duo Example"
    },
    "content": "<p>An evening of <strong>bal folk</strong> with live music.</p>\n",
    "contentMap": {
      "en": "<p>An evening of <strong>bal folk</strong> with live music.</p>\n"
    },
    "mediaType": "text/html",
    "startTime": "2027-03-13T20:00:00+01:00",
    "endTime": "2027-03-13T23:30:00+01:00",
    "published": "2027-02-01T10:00:00Z",
    "updated": "2027-02-01T10:00:00Z",
    "attributedTo": "https://example.org/org/folk-koeln",
    "organizer": {
      "id": "https://example.org/org/folk-koeln",
      "type": "Group"
    },
    "to": [
      "https://www.w3.org/ns/activitystreams#Public"
    ],
    "cc": [
      "https://example.org/org/folk-koeln/followers"
    ],
    "location": {
      "type": "Place",
      "name": "Kulturhaus",
      "latitude": 50.94,
      "longitude": 6.96,
      "address": {
        "type": "PostalAddress",
        "streetAddress": "Hauptstraße 1",
        "postalCode": "50667",
        "addressLocality": "Köln",
        "addressCountry": "Deutschland"
      }
    },
    "url": "https://example.org/events/42",
    "tag": [
      {
        "type": "Hashtag",
        "name": "#BalFolk",
        "href": "https://example.org/tags/bal-folk"
      },
      {
        "type": "Hashtag",
        "name": "#Beginners",
        "href": "https://example.org/tags/beginners"
      },
      {
        "type": "Hashtag",
        "name": "#dansal_a1b2c3d4",
        "href": "https://example.org/events/42"
      }
    ],
    "joinMode": "external",
    "externalParticipationUrl": "https://example.org/events/42",
    "ical:status": "CONFIRMED",
    "category": "PARTY",
    "draft": false,
    "commentsEnabled": false,
    "repliesModerationOption": "closed"
  },
  "to": [
    "https://www.w3.org/ns/activitystreams#Public"
  ],
  "cc": [
    "https://example.org/org/folk-koeln/followers"
  ]
}
```

## Incoming activities

| Activity | Handling |
|---|---|
| `Follow` | of an organization, the relay or a tag: accepted, the follower is stored (blocked servers are refused) |
| `Undo` `Follow` | follower removed |
| `Accept` / `Reject` `Follow` | updates the state of a follow the instance sent; after an `Accept`, the followed account's outbox is read once to fill in its upcoming events |
| `Create` / `Announce` of an `Event` (also `Announce` of a `Create`) | stored as a federated event and shown in the calendar, subject to the relay policy below |
| `Update` of an `Event` | applied only when sent by the actor that created it |
| `Delete` of an `Event` | applied only when sent by the actor that created it |
| `Delete` of the sending actor itself | everything stored about that actor is removed |
| `Like`, `Announce` of one of our events | counted (boosts/favourites shown on the event) |
| `Create` of a `Note` with an image and an event hashtag, from a followed account | offered to an admin as the event's picture; nothing is downloaded |
| `Move` | logged only |
| anything else (`Block`, `Flag`, `Add`, `Remove`, `Update` of a `Person`, …) | acknowledged with `202` and ignored |

Accounts an admin follows **as event sources** (e.g. a Mobilizon group or a
Gancio instance) are different: their `Create`/`Update`/`Delete`/`Announce`
go into the regular import pipeline (with deduplication and, if
configured, review before publishing) instead of the federated-events list.

**Relay policy.** In `relay_mode: broadcast` incoming events are not
stored at all; in `bidirectional` only those from accounts a local actor
follows. An organization can opt out of the relay (`relay_opt_out`): its
events then go only to its own followers, neither boosted by the relay nor
sent to tag followers.

**Authentication.** Every inbox POST must carry a valid HTTP Signature
covering the method, the target, host/date (or the RFC 9421 equivalents)
and the body digest (`Digest` for draft-cavage, `Content-Digest` for RFC
9421, compared with the received body). The signature authenticates the
activity's `actor` only if the `keyId` is on the actor's origin (same scheme
and host) **and** the key document's `owner` is that actor. `Date` /
`created` must be within ±12 hours. There is no replay cache; handlers are
idempotent per activity and object id. A self-`Delete` whose key fetch
returns `410 Gone` is processed only when the `keyId` is the actor's own key
(`{actor}#…` or `{actor}/…`); if the key fetch is refused (401/403/404)
the self-`Delete` is acknowledged but not processed. A self-`Delete` from
an actor the server keeps nothing about (no follow in either direction, no
stored event or reaction) is acknowledged with `202` without verification
or a key fetch: there is nothing to delete.

Admins can block servers; a blocked server's requests are refused with
`403` after verification, and nothing is delivered to it.

## Limits

- Inbox request body: at most 1 MiB.
- Fetched remote documents (actors, keys, WebFinger, outboxes): at most 512 KiB.
- Key fetch while verifying an inbox request: 5 s timeout, so the sender
  is not kept waiting; actors that are gone (404/410) are cached as such,
  and servers refusing our signed key fetch (401/403) for 1 hour.
- Outgoing requests: 30 s overall, 10 s for TLS and for the response headers.
- Outgoing requests are never made to private, loopback or link-local addresses.
- No backfill on follow (see above); the outbox is paged (100 per page).
- At most 3 new events per audience per delivery poll (see Timing above).

## Contact

Federation issues: open an issue at
<https://github.com/ademant/dansal/issues>. Security problems: use the contact in the instance's
`/.well-known/security.txt`.
