package main

import (
	"cmp"
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"github.com/ademant/dansal/internal/logging"
	"github.com/ademant/dansal/internal/strutil"
	"github.com/ademant/dansal/internal/weburl"
	"html"
	"io"
	"net"
	"net/http"
	"net/netip"
	"net/url"
	"strconv"
	"strings"
	"time"

	"github.com/ademant/dansal/internal/netutil"
)

// safeFedDial resolves the target host and rejects any address that resolves
// to a loopback, private, link-local, or otherwise non-routable IP to prevent SSRF.
func safeFedDial(ctx context.Context, network, addr string) (net.Conn, error) {
	host, port, err := net.SplitHostPort(addr)
	if err != nil {
		return nil, fmt.Errorf("safeFedDial: bad addr %q: %w", addr, err)
	}
	resolved, err := net.DefaultResolver.LookupHost(ctx, host)
	if err != nil {
		return nil, err
	}
	for _, a := range resolved {
		ip, err := netip.ParseAddr(a)
		if err != nil {
			return nil, fmt.Errorf("safeFedDial: parse IP %q: %w", a, err)
		}
		if ip.IsLoopback() || ip.IsPrivate() || ip.IsLinkLocalUnicast() ||
			ip.IsLinkLocalMulticast() || ip.IsUnspecified() || ip.IsMulticast() ||
			cgnat6598.Contains(ip) {
			return nil, fmt.Errorf("safeFedDial: %q resolves to non-routable IP %s", host, a)
		}
	}
	// Try every checked address in turn (#1432, same fix as the API's #1428):
	// dialing only resolved[0] — usually IPv6 — failed or hung on hosts with
	// a broken IPv6 route, including the inbox's sender-key fetches.
	ips := make([]net.IPAddr, 0, len(resolved))
	for _, a := range resolved {
		ips = append(ips, net.IPAddr{IP: net.ParseIP(a)})
	}
	return netutil.DialAddrsInTurn(ctx, network, port, ips, (&net.Dialer{}).DialContext)
}

// fedHTTPClient is used for all outbound ActivityPub requests.
// It enforces per-request timeouts and blocks private/loopback destinations.
var fedHTTPClient = &http.Client{
	Timeout: 30 * time.Second,
	Transport: &http.Transport{
		DialContext:           safeFedDial,
		TLSHandshakeTimeout:   10 * time.Second,
		ResponseHeaderTimeout: 10 * time.Second,
		MaxIdleConns:          50,
	},
}

var cgnat6598 = netip.MustParsePrefix("100.64.0.0/10")

// effectiveSlug returns the AP actor slug for an org: actor_name if set, else name-derived.
func effectiveSlug(org Organization) string {
	if org.ActorName != "" {
		return org.ActorName
	}
	return orgSlug(org.Name)
}

func orgSlug(name string) string { return strutil.OrgSlug(name) }

func actorURL(cfg *Config, slug string) string {
	return "https://" + cfg.Domain + "/org/" + slug
}

// actorKeyID returns the key id used to sign requests for an actor — the
// actor's canonical URL plus the "#main-key" fragment referenced by its
// publicKey document.
func actorKeyID(cfg *Config, slug string) string {
	return actorURL(cfg, slug) + "#main-key"
}

func actorFromOrg(cfg *Config, org Organization, actor *ActorRecord) Actor {
	base := actorURL(cfg, actor.OrgSlug)
	a := Actor{
		Context:                   APContext,
		Type:                      "Service",
		ID:                        base,
		Name:                      org.Name,
		Summary:                   strings.TrimSpace(markdownToAPHTML(org.Description)), // #2258: AS2 summary is HTML
		URL:                       base,
		PreferredUsername:         actor.OrgSlug,
		Inbox:                     base + "/inbox",
		Outbox:                    base + "/outbox",
		Followers:                 base + "/followers",
		Following:                 base + "/following",
		ManuallyApprovesFollowers: false,
		Discoverable:              true,
		Indexable:                 true,
		Endpoints: &APEndpoints{
			SharedInbox: "https://" + cfg.Domain + "/inbox",
			Tags:        "https://" + cfg.Domain + "/tags",
		},
		PublicKey: PublicKey{
			ID:           actorKeyID(cfg, actor.OrgSlug),
			Owner:        base,
			PublicKeyPem: actor.PublicKeyPEM,
		},
	}
	a.Attachment = orgProfileFields(org)
	if t, ok := parseTime(org.CreatedAt); ok {
		a.Published = t.UTC().Format(time.RFC3339)
	}
	// #2255: the avatar is always stored as JPEG; the banner is stored in
	// the server image format (usually AVIF), so the actor points at its
	// ?format=jpeg variant and declares image/jpeg honestly. The banner is
	// also the icon when there is no avatar.
	if org.ImageURL != "" {
		u, mime := orgBannerForAP(cfg, org)
		a.Image = &APDocument{Type: "Image", MediaType: mime, URL: u}
	}
	if org.AvatarURL != "" {
		a.Icon = &APDocument{Type: "Image", MediaType: "image/jpeg", URL: absoluteURL(cfg, org.AvatarURL)}
	} else if a.Image != nil {
		icon := *a.Image
		a.Icon = &icon
	}
	return a
}

// orgProfileFields lists the org's links as profile fields (#2258), shaped
// like Mastodon's own: the value is an HTML link, rel="me" so a Mastodon
// account linking back gets verified. Only usable addresses are listed.
func orgProfileFields(org Organization) []APPropertyValue {
	var out []APPropertyValue
	add := func(name, href, text string) {
		if href == "" || !strings.HasPrefix(href, "https://") && !strings.HasPrefix(href, "http://") {
			return
		}
		out = append(out, APPropertyValue{Type: "PropertyValue", Name: name, Value: fmt.Sprintf(
			`<a href="%s" rel="me nofollow noopener noreferrer" target="_blank">%s</a>`,
			html.EscapeString(href), html.EscapeString(text))})
	}
	if u := weburl.Display(org.Website); u != "" {
		add(cmp.Or(noteStrings()["org_website"], "Website"), u, displayHost(u))
	}
	if m := strings.TrimSpace(org.Mastodon); m != "" {
		add("Mastodon", mastodonURL(m), m)
	}
	if ig := strings.TrimPrefix(strings.TrimSpace(org.Instagram), "@"); ig != "" {
		add("Instagram", "https://instagram.com/"+url.PathEscape(ig), "@"+ig)
	}
	return out
}

// displayHost is a URL without scheme and trailing slash, as link text.
func displayHost(u string) string {
	s := strings.TrimPrefix(strings.TrimPrefix(u, "https://"), "http://")
	return strings.TrimSuffix(s, "/")
}

// orgImagesPath is the API path of the organisation banners.
const orgImagesPath = "/api/v1/org-images/"

// orgBannerForAP returns the banner URL and media type for an org actor. A
// banner served by the API gets its JPEG variant; any other URL keeps the
// media type the API reported (JPEG when unknown).
func orgBannerForAP(cfg *Config, org Organization) (string, string) {
	if strings.HasPrefix(org.ImageURL, orgImagesPath) {
		u := org.ImageURL
		if strings.Contains(u, "?") {
			u += "&format=jpeg"
		} else {
			u += "?format=jpeg"
		}
		return absoluteURL(cfg, u), "image/jpeg"
	}
	mime := org.ImageMediaType
	if mime == "" {
		mime = "image/jpeg"
	}
	return absoluteURL(cfg, org.ImageURL), mime
}

// absoluteURL prefixes a site-relative path with the instance origin.
func absoluteURL(cfg *Config, u string) string {
	if strings.HasPrefix(u, "/") {
		return "https://" + cfg.Domain + u
	}
	return u
}

// relayActorFromRecord returns the synthetic, instance-wide ActivityPub actor.
// Keeping this separate from the HTTP handler also lets profile updates deliver
// exactly the same representation that a remote server fetches from /org/relay.
func relayActorFromRecord(cfg *Config, actor *ActorRecord) Actor {
	base := actorURL(cfg, cfg.RelayActorName)
	displayName := cfg.RelayDisplayName
	if displayName == "" {
		displayName = cfg.RelayActorName + "@" + cfg.Domain
	}
	a := Actor{
		Context: APContext,
		Type:    "Application",
		ID:      base,
		Name:    displayName,
		Summary: cfg.RelaySummary,
		// #2262: the relay stands for the whole instance, so its HTML
		// representation is the instance's home page. Org actors point
		// url at their own /org/{slug} page.
		URL:                       "https://" + cfg.Domain,
		PreferredUsername:         cfg.RelayActorName,
		Inbox:                     base + "/inbox",
		Outbox:                    base + "/outbox",
		Followers:                 base + "/followers",
		ManuallyApprovesFollowers: false,
		Discoverable:              true,
		Indexable:                 true,
		Endpoints:                 &APEndpoints{SharedInbox: "https://" + cfg.Domain + "/inbox"},
		AlsoKnownAs:               cfg.RelayAlsoKnownAs,
		PublicKey: PublicKey{
			ID:           actorKeyID(cfg, cfg.RelayActorName),
			Owner:        base,
			PublicKeyPem: actor.PublicKeyPEM,
		},
	}
	if u, m := relayAssetURL(cfg, "relay-avatar", "/relay-icon", cfg.RelayIconURL); u != "" {
		a.Icon = &APDocument{Type: "Image", MediaType: m, URL: u}
	}
	if u, m := relayAssetURL(cfg, "relay-banner", "/relay-banner", cfg.RelayImageURL); u != "" {
		a.Image = &APDocument{Type: "Image", MediaType: m, URL: u}
	}
	return a
}

// isAPRequest reports whether the request negotiates an ActivityPub JSON
// representation. application/activity+json is the canonical AP type;
// application/ld+json is also accepted because some fediverse clients send it
// when following AP actors. Note the dual use of this media type: the same
// string labels the SEO JSON-LD blocks embedded in HTML pages, which are only
// ever served inside text/html and never standalone. Keep this function
// AP-only — if standalone machine-readable JSON-LD endpoints are ever added,
// give them their own path/media-type handling rather than widening this
// branch (issue #1062).
//
// #2252: the header is parsed as media ranges with quality values; type and
// subtype compare case-insensitively. The AP form is chosen when an AP type
// has q > 0 and at least the q of HTML (text/html, application/xhtml+xml,
// text/*, */*). Wildcards alone never select AP. On a tie AP wins, as before.
func isAPRequest(r *http.Request) bool {
	if variantForRequest(r) != variantV1 {
		return false
	}
	apQ, htmlQ := acceptQualities(r.Header.Values("Accept"))
	return apQ > 0 && apQ >= htmlQ
}

// acceptQualities returns the highest q given to an ActivityPub media type
// and to an HTML-capable range in the Accept header values.
func acceptQualities(values []string) (apQ, htmlQ float64) {
	for _, v := range values {
		for _, rng := range strings.Split(v, ",") {
			params := strings.Split(rng, ";")
			mt := strings.ToLower(strings.TrimSpace(params[0]))
			if mt == "" {
				continue
			}
			q := 1.0
			for _, p := range params[1:] {
				k, val, ok := strings.Cut(strings.TrimSpace(p), "=")
				if !ok || !strings.EqualFold(strings.TrimSpace(k), "q") {
					continue
				}
				f, err := strconv.ParseFloat(strings.TrimSpace(val), 64)
				if err != nil || f < 0 {
					f = 0
				}
				q = min(f, 1)
			}
			switch mt {
			case "application/activity+json", "application/ld+json":
				apQ = max(apQ, q)
			case "text/html", "application/xhtml+xml", "text/*", "*/*":
				htmlQ = max(htmlQ, q)
			}
		}
	}
	return apQ, htmlQ
}

// negotiateAP is isAPRequest for a route that serves both an ActivityPub and
// an HTML representation at the same URL: it adds "Vary: Accept" first, so a
// shared cache keeps the two apart (#2251). Call it once per request, before
// any response header is written.
func negotiateAP(w http.ResponseWriter, r *http.Request) bool {
	addVary(w.Header(), "Accept")
	if variantForRequest(r) != variantV1 {
		return false
	}
	return isAPRequest(r)
}

// addVary adds field to the Vary header unless it is already listed.
func addVary(h http.Header, field string) {
	for _, v := range h.Values("Vary") {
		for _, f := range strings.Split(v, ",") {
			if strings.EqualFold(strings.TrimSpace(f), field) {
				return
			}
		}
	}
	h.Add("Vary", field)
}

// discoveryHeaders sets the headers shared by the public discovery documents
// (WebFinger, NodeInfo): any origin may read them (RFC 7033 §5 requires this
// for WebFinger, #2250; #2248 for NodeInfo) and, when maxAge > 0, they may be
// cached. Set before the status is written, so error answers carry them too.
func discoveryHeaders(w http.ResponseWriter, maxAge int) {
	w.Header().Set("Access-Control-Allow-Origin", "*")
	if maxAge > 0 {
		w.Header().Set("Cache-Control", fmt.Sprintf("public, max-age=%d", maxAge))
	}
}

// inboxMethodNotAllowed answers a GET (or HEAD) on an inbox: the resource
// exists but only takes POST (#2259).
func inboxMethodNotAllowed(w http.ResponseWriter, r *http.Request) {
	w.Header().Set("Allow", "POST")
	writeJSONError(w, r, http.StatusMethodNotAllowed, "inbox accepts POST only")
}

// nodeinfoMaxAge is the NodeInfo cache lifetime (#2248): usage counts may lag
// by this much.
const nodeinfoMaxAge = 1800

func writeJSON(w http.ResponseWriter, status int, v any) {
	w.Header().Set("Content-Type", "application/activity+json")
	w.WriteHeader(status)
	json.NewEncoder(w).Encode(v)
}

func actorsListHandler(cfg *Config, db *sql.DB) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		slugs, err := listOrgActorSlugs(db)
		if err != nil {
			writeJSONError(w, r, http.StatusInternalServerError, "database error")
			return
		}
		type entry struct {
			Handle string `json:"handle"`
			URL    string `json:"url"`
		}
		result := make([]entry, 0, len(slugs))
		for _, slug := range slugs {
			result = append(result, entry{
				Handle: "@" + slug + "@" + cfg.Domain,
				URL:    actorURL(cfg, slug),
			})
		}
		writeJSONResponse(w, http.StatusOK, result)
	}
}

// webfingerSlug extracts the actor slug from a WebFinger resource query,
// accepting both "acct:user@domain" and the actor's canonical "https://"
// URL (as returned by actorURL). RFC 7033 permits either form, and real
// Fediverse servers commonly look up actors they already know by URL, not
// just by acct: handle (issue #830). notFound distinguishes a
// well-formed-but-unresolvable resource (404) from an unsupported format
// (400).
func webfingerSlug(cfg *Config, resource string) (slug string, notFound, ok bool) {
	if strings.HasPrefix(resource, "acct:") {
		account := strings.TrimPrefix(resource, "acct:")
		parts := strings.SplitN(account, "@", 2)
		if len(parts) != 2 || !strings.EqualFold(parts[1], cfg.Domain) || parts[0] == "" {
			return "", true, false
		}
		return parts[0], false, true
	}
	orgPrefix := actorURL(cfg, "")
	if len(resource) >= len(orgPrefix) && strings.EqualFold(resource[:len(orgPrefix)], orgPrefix) {
		slug := resource[len(orgPrefix):]
		if slug == "" {
			return "", true, false
		}
		return slug, false, true
	}
	return "", false, false
}

func webfingerHandler(cfg *Config, db *sql.DB, client *DansalClient) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		discoveryHeaders(w, 0)
		resource := r.URL.Query().Get("resource")
		if resource == "" {
			writeJSONError(w, r, http.StatusBadRequest, "resource parameter required")
			return
		}
		slug, notFound, ok := webfingerSlug(cfg, resource)
		if notFound {
			writeJSONError(w, r, http.StatusNotFound, "user not found")
			return
		}
		if !ok {
			writeJSONError(w, r, http.StatusBadRequest, "unsupported resource format")
			return
		}
		// Some Fediverse clients probe common local-part conventions (e.g.
		// admin@domain, info@domain) even without being told they exist.
		// WebfingerAliases lets an admin route those to a real actor slug
		// instead of a 404 (issue #947).
		if target := webfingerAlias(cfg, slug); target != "" {
			slug = target
		}
		// #2253: the localpart matches case-insensitively; the answer names
		// the canonical slug.
		if canon, ok := foldActorSlug(r.Context(), cfg, db, client, slug); ok {
			slug = canon
		} else if client != nil {
			if tagMap, err := client.GetTagMap(r.Context()); err == nil {
				if _, isTag := tagMap[strings.ToLower(slug)]; isTag {
					slug = strings.ToLower(slug)
				}
			}
		}
		actor, err := getActorBySlug(db, slug)
		if err == sql.ErrNoRows {
			if slug == "relay" {
				writeJSONError(w, r, http.StatusNotFound, "user not found")
				return
			}
			org, found, err := client.OrgBySlug(r.Context(), slug)
			if err != nil {
				writeJSONError(w, r, http.StatusInternalServerError, "upstream error")
				return
			}
			if found {
				actor, err = ensureActor(db, org.ID, slug)
				if err != nil {
					writeJSONError(w, r, http.StatusInternalServerError, "actor init error")
					return
				}
			}
			if actor == nil {
				// Not an org actor — check if it's a tag (#959): acct:bal-folk@domain.
				tagMap, tagErr := client.GetTagMap(r.Context())
				if tagErr == nil {
					if tag, ok := tagMap[slug]; ok {
						tagURL := "https://" + cfg.Domain + "/tags/" + tag.Slug
						wf := WebFinger{
							Subject: "acct:" + tag.Slug + "@" + cfg.Domain,
							Aliases: []string{tagURL},
							Links: []WebFingerLink{
								{Rel: "self", Type: "application/activity+json", Href: tagURL},
								{Rel: "http://webfinger.net/rel/profile-page", Type: "text/html", Href: tagURL},
							},
						}
						w.Header().Set("Content-Type", "application/jrd+json")
						json.NewEncoder(w).Encode(wf)
						return
					}
				}
				writeJSONError(w, r, http.StatusNotFound, "user not found")
				return
			}
		} else if err != nil {
			writeJSONError(w, r, http.StatusInternalServerError, err.Error())
			return
		}

		base := actorURL(cfg, actor.OrgSlug)
		var aliases []string
		var links []WebFingerLink
		// During relay migration: the primary self link must be the old actor URL
		// so Mastodon's WebFinger loopback check passes when verifying the Move.
		// After migration, remove relay_also_known_as from config to restore normal order.
		if actor.OrgID == 0 && len(cfg.RelayAlsoKnownAs) > 0 {
			for _, oldURL := range cfg.RelayAlsoKnownAs {
				links = append(links, WebFingerLink{Rel: "self", Type: "application/activity+json", Href: oldURL})
				aliases = append(aliases, oldURL)
			}
			links = append(links, WebFingerLink{Rel: "self", Type: "application/activity+json", Href: base})
			aliases = append(aliases, base)
		} else {
			aliases = []string{base}
			// Advertise the HTML page so clients can show an "Open original"
			// button (issue #1056): the org page, or for the relay, which has
			// no page of its own, the home page its url names (#2254, #2262).
			profile := base
			if actor.OrgID == 0 {
				profile = "https://" + cfg.Domain + "/"
			}
			links = []WebFingerLink{
				{Rel: "self", Type: "application/activity+json", Href: base},
				{Rel: "http://webfinger.net/rel/profile-page", Type: "text/html", Href: profile},
			}
		}
		wf := WebFinger{
			Subject: "acct:" + actor.OrgSlug + "@" + cfg.Domain,
			Aliases: aliases,
			Links:   links,
		}
		w.Header().Set("Content-Type", "application/jrd+json")
		json.NewEncoder(w).Encode(wf)
	}
}

// webfingerAlias returns the configured alias target for a localpart,
// matched case-insensitively (#2253), or "".
func webfingerAlias(cfg *Config, slug string) string {
	if t := cfg.WebfingerAliases[slug]; t != "" {
		return t
	}
	for k, t := range cfg.WebfingerAliases {
		if strings.EqualFold(k, slug) && t != "" {
			return t
		}
	}
	return ""
}

// foldActorSlug finds the actor slug (relay, existing actor row, or live
// org) that equals slug ignoring ASCII case (#2253). An exact match wins;
// ok is false when nothing matches. client may be nil (tests).
func foldActorSlug(ctx context.Context, cfg *Config, db *sql.DB, client *DansalClient, slug string) (string, bool) {
	if slug == "" {
		return "", false
	}
	var canon string
	if err := db.QueryRow("SELECT org_slug FROM actors WHERE org_slug = ?", slug).Scan(&canon); err == nil {
		return canon, true
	}
	if client != nil {
		if _, found, err := client.OrgBySlug(ctx, slug); err == nil && found {
			return slug, true
		}
	}
	if cfg.RelayActorName != "" && strings.EqualFold(slug, cfg.RelayActorName) {
		return cfg.RelayActorName, true
	}
	// Should two slugs differ only in case, the oldest actor wins.
	if err := db.QueryRow("SELECT org_slug FROM actors WHERE org_slug = ? COLLATE NOCASE ORDER BY id LIMIT 1", slug).Scan(&canon); err == nil {
		return canon, true
	}
	if client != nil {
		if orgs, err := client.GetOrganizations(ctx); err == nil {
			for _, o := range orgs {
				if s := effectiveSlug(o); strings.EqualFold(s, slug) {
					return s, true
				}
			}
		}
	}
	return "", false
}

func nodeinfoIndexHandler(cfg *Config) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		discoveryHeaders(w, nodeinfoMaxAge)
		base := "https://" + cfg.Domain
		links := []map[string]string{
			{
				"rel":  "http://nodeinfo.diaspora.software/ns/schema/2.0",
				"href": base + "/nodeinfo/2.0",
			},
			{
				"rel":  "http://nodeinfo.diaspora.software/ns/schema/2.1",
				"href": base + "/nodeinfo/2.1",
			},
		}
		// FEP-2677 (#1521): advertise the relay/Application actor from the
		// NodeInfo index too, same as Gancio does for its instance actor, so
		// remote servers can discover it without a WebFinger lookup. Gated on
		// RelayActorName like the relay actor/routes themselves (frontend.go).
		if cfg.RelayActorName != "" {
			links = append(links, map[string]string{
				"rel":  "https://www.w3.org/ns/activitystreams#Application",
				"href": actorURL(cfg, cfg.RelayActorName),
			})
		}
		resp := map[string]any{"links": links}
		writeJSONResponse(w, http.StatusOK, resp)
	}
}

func buildNodeInfo(cfg *Config, schemaVersion string, info DansalInfo) NodeInfo {
	repo := cfg.NodeInfoRepository
	if repo == "" {
		repo = "https://github.com/ademant/dansal"
	}
	// software.homepage is the homepage of the software, not of this
	// instance (#2245); nodeinfo_homepage still overrides it.
	homepage := cfg.NodeInfoHomepage
	if homepage == "" {
		homepage = repo
	}
	ni := NodeInfo{
		Version: schemaVersion,
		Software: NodeInfoSoftware{
			Name:       "dansal",
			Version:    nodeinfoVersion(Version),
			Repository: repo,
			Homepage:   homepage,
		},
		Protocols:         []string{"activitypub"},
		Services:          NodeInfoServices{Inbound: []string{}, Outbound: []string{"atom1.0", "rss2.0"}},
		OpenRegistrations: false,
		Usage: NodeInfoUsage{
			LocalPosts:    info.PublishedEvents,
			LocalComments: info.BoardEntries,
		},
	}
	ni.Usage.Users.Total = info.TotalUsers
	ni.Usage.Users.ActiveMonth = info.ActiveUsersMonth
	ni.Usage.Users.ActiveHalfyear = info.ActiveUsersHalfyear
	// #2017: metadata is required by both schemas; it is a free-form object,
	// so description and maintainer go into both versions.
	ni.Metadata = &NodeInfoMetadata{NodeName: nodeinfoNodeName(cfg), NodeDescription: cfg.NodeInfoDescription}
	if cfg.NodeInfoMaintainerName != "" || cfg.NodeInfoMaintainerEmail != "" {
		ni.Metadata.Maintainer = &NodeInfoMaintainer{
			Name:  cfg.NodeInfoMaintainerName,
			Email: cfg.NodeInfoMaintainerEmail,
		}
	}
	if schemaVersion == "2.0" {
		// #2017: software.repository/homepage were added in 2.1; the 2.0
		// schema rejects additional properties on software.
		ni.Software.Repository, ni.Software.Homepage = "", ""
	}
	return ni
}

// nodeinfoVersion strips one leading "v" from the build version (#2249), so
// tools comparing versions as semver read "1.8.9" / "1.8.8-56-gd1d24073".
// Only NodeInfo does this; the footer and --version keep the tag.
func nodeinfoVersion(v string) string {
	return strings.TrimPrefix(v, "v")
}

// nodeinfoNodeName is the instance name for metadata.nodeName (#2246): the
// site name from site_settings, else web.yaml site_name. The domain fallback
// of effectiveSiteName is not a name, so it is left out.
func nodeinfoNodeName(cfg *Config) string {
	if siteCfg != nil {
		if v := siteCfg.SiteName(); v != "" {
			return v
		}
	}
	return cfg.SiteName
}

func nodeinfoHandler(cfg *Config, client *DansalClient, schemaVersion string) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		info, err := client.GetServiceInfo(r.Context())
		if err != nil {
			logging.Errorf("nodeinfo: could not load service info: %v", err)
		}
		ni := buildNodeInfo(cfg, schemaVersion, info)
		discoveryHeaders(w, nodeinfoMaxAge)
		w.Header().Set("Content-Type", `application/json; profile="http://nodeinfo.diaspora.software/ns/schema/`+schemaVersion+`#"`)
		json.NewEncoder(w).Encode(ni)
	}
}

// outboxPageSize is the ActivityPub outbox page size. The underlying API is
// asked for exactly one page at a time (via offset), so the outbox never has
// to hold the full event history in memory (#1055).
const outboxPageSize = 100

func outboxHandler(cfg *Config, db *sql.DB, client *DansalClient) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		slug := r.PathValue("name")
		actor, err := getActorBySlug(db, slug)
		if err == sql.ErrNoRows {
			writeJSONError(w, r, http.StatusNotFound, "actor not found")
			return
		} else if err != nil {
			writeJSONError(w, r, http.StatusInternalServerError, err.Error())
			return
		}

		// #1471: coalesced + cached — see ap_cache.go. requireAPSignature
		// (this route's own middleware, main.go) already ran before this
		// handler body on every request regardless of cache hit/miss, so
		// authorized-fetch verification is unaffected.
		pageParam := r.URL.Query().Get("page")
		offsetParam := r.URL.Query().Get("offset")
		entry, ok := getAPOutboxResponse(cfg, client, actor, slug, pageParam, offsetParam)
		if !ok {
			logHTTPError(w, r, nil, "could not load outbox events", http.StatusBadGateway)
			return
		}
		serveAPEventEntry(w, r, entry)
	}
}

func followersHandler(cfg *Config, db *sql.DB) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		slug := r.PathValue("name")
		actor, err := getActorBySlug(db, slug)
		if err == sql.ErrNoRows {
			writeJSONError(w, r, http.StatusNotFound, "actor not found")
			return
		} else if err != nil {
			writeJSONError(w, r, http.StatusInternalServerError, err.Error())
			return
		}

		fs, err := listFollowers(db, actor.OrgID)
		if err != nil {
			writeJSONError(w, r, http.StatusInternalServerError, err.Error())
			return
		}

		uris := make([]string, len(fs))
		for i, f := range fs {
			uris[i] = f.ActorURI
		}

		base := actorURL(cfg, slug)
		col := OrderedCollection{
			Context:    APContext,
			Type:       "OrderedCollection",
			ID:         base + "/followers",
			TotalItems: len(uris),
			Items:      uris,
		}
		writeJSON(w, http.StatusOK, col)
	}
}

// followingHandler serves an org actor's following collection (#2024): the
// accounts it follows as event sources, accepted follows only.
func followingHandler(cfg *Config, db *sql.DB) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		slug := r.PathValue("name")
		actor, err := getActorBySlug(db, slug)
		if err == sql.ErrNoRows {
			writeJSONError(w, r, http.StatusNotFound, "actor not found")
			return
		} else if err != nil {
			writeJSONError(w, r, http.StatusInternalServerError, err.Error())
			return
		}
		uris := []string{}
		for _, f := range acceptedFollowLinks(db, actor.ID) {
			uris = append(uris, f.URL)
		}
		writeJSON(w, http.StatusOK, OrderedCollection{
			Context:    APContext,
			Type:       "OrderedCollection",
			ID:         actorURL(cfg, slug) + "/following",
			TotalItems: len(uris),
			Items:      uris,
		})
	}
}

func inboxHandler(cfg *Config, db *sql.DB, client *DansalClient) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		slug := r.PathValue("name")
		actor, err := getActorBySlug(db, slug)
		if err == sql.ErrNoRows {
			writeJSONError(w, r, http.StatusNotFound, "actor not found")
			return
		} else if err != nil {
			writeJSONError(w, r, http.StatusInternalServerError, err.Error())
			return
		}

		raw, ok := readInboxActivity(w, r)
		if !ok {
			return
		}
		processInboxActivity(w, r, cfg, db, client, actor, raw)
	}
}

func sharedInboxHandler(cfg *Config, db *sql.DB, client *DansalClient) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		raw, ok := readInboxActivity(w, r)
		if !ok {
			return
		}
		actor := resolveSharedInboxActor(cfg, db, raw)
		if actor == nil {
			w.WriteHeader(http.StatusAccepted)
			return
		}
		processInboxActivity(w, r, cfg, db, client, actor, raw)
	}
}

// readInboxActivity reads and validates an inbox POST: it decodes the bounded
// body, requires a non-empty actor field (#999), and verifies the HTTP
// signature before any processing. On failure it writes the error response
// and returns ok=false.
func readInboxActivity(w http.ResponseWriter, r *http.Request) (raw map[string]any, ok bool) {
	body, err := io.ReadAll(io.LimitReader(r.Body, maxInboundJSONBody))
	if err != nil {
		writeJSONError(w, r, http.StatusBadRequest, "read error")
		return nil, false
	}
	if err := json.Unmarshal(body, &raw); err != nil {
		writeJSONError(w, r, http.StatusBadRequest, "invalid JSON")
		return nil, false
	}
	actorField, _ := raw["actor"].(string)
	if actorField == "" {
		writeJSONError(w, r, http.StatusBadRequest, "missing actor")
		return nil, false
	}
	actType, _ := raw["type"].(string)
	selfDelete := actType == "Delete" && apObjectID(raw["object"]) == actorField
	// #2296: a deleted account's self-Delete goes to every server it ever
	// reached. If we keep nothing about the actor there is nothing to delete,
	// so acknowledge it without the key fetch (often a timeout against the
	// big instances) and without processing; a forged one is harmless.
	if selfDelete && !isKnownActor(actorField) {
		logging.Debugf("inbox: acked self-Delete from unknown actor %s", actorField)
		w.WriteHeader(http.StatusAccepted)
		return nil, false
	}
	if err := verifyInboxRequest(r.Context(), fedHTTPClient, r, body, actorField); err != nil {
		// Special case per SWICG/Mastodon guidance: when the actor's key
		// endpoint returns 410 Gone and the activity is a self-directed
		// Delete{actor}, treat this as confirmed deletion rather than an auth
		// failure. The 410 is itself the signal that the actor is gone, so
		// full signature verification is intentionally skipped here.
		// #2008: only the actor's own key being gone confirms its deletion.
		var gone errActorGone
		if selfDelete && errors.As(err, &gone) && isActorOwnKey(gone.keyID, actorField) {
			logging.Debugf("inbox: accepting self-Delete from gone actor %s", actorField)
			return raw, true
		}
		// #1662: suspended accounts' final self-Delete arrives from actors
		// whose server refuses (401/403) or no longer serves (404) the key.
		// That's weaker evidence than 410 and the request stays unverified,
		// so acknowledge it to stop the sender's retries but don't process it.
		var refused errKeyRefused
		if selfDelete && errors.As(err, &refused) {
			logging.Debugf("inbox: acked unverifiable self-Delete from %s: %v", actorField, err)
			w.WriteHeader(http.StatusAccepted)
			return nil, false
		}
		logging.Warnf("inbox: verification failed for %s (type=%s self=%t): %v", actorField, actType, selfDelete, err)
		// RFC 9110 §15.5.2: a 401 names its challenge (#2259); nginx sends
		// the same for an unsigned POST to the shared inbox (#2260).
		w.Header().Set("WWW-Authenticate", fmt.Sprintf(`Signature realm=%q, headers="(request-target) host date digest"`, r.Host))
		writeJSONError(w, r, http.StatusUnauthorized, "signature verification failed")
		return nil, false
	}
	// #2031: a blocked server is refused right after verification, which
	// also refuses its Follows.
	if isURLBlocked(actorField) {
		logging.Debugf("inbox: %s refused: host blocked", actorField)
		writeJSONError(w, r, http.StatusForbidden, "blocked")
		return nil, false
	}
	noteHostSeen(actorField)
	return raw, true
}

// resolveSharedInboxActor determines the target local actor for an activity
// delivered to the shared inbox. Falls back to the relay actor for activities
// (like Accept) that don't name a specific local target.
func resolveSharedInboxActor(cfg *Config, db *sql.DB, raw map[string]any) *ActorRecord {
	prefix := "https://" + cfg.Domain + "/org/"
	activityType, _ := raw["type"].(string)

	var targetURL string
	switch activityType {
	case "Follow":
		targetURL, _ = raw["object"].(string)
	case "Undo":
		if obj, ok := raw["object"].(map[string]any); ok {
			targetURL = apObjectID(obj["object"])
		}
	}

	if strings.HasPrefix(targetURL, prefix) {
		slug := strings.SplitN(strings.TrimPrefix(targetURL, prefix), "/", 2)[0]
		if actor, err := getActorBySlug(db, slug); err == nil {
			return actor
		}
	}

	// Fallback: relay actor handles Accept and unroutable activities.
	actor, err := getActorBySlug(db, cfg.RelayActorName)
	if err != nil {
		return nil
	}
	return actor
}

// apObjectID extracts the id from an AP object field that may be either a
// bare URI string or an object map.
func apObjectID(v any) string {
	switch obj := v.(type) {
	case string:
		return obj
	case map[string]any:
		id, _ := obj["id"].(string)
		return id
	}
	return ""
}

// handleFollowActivity processes an inbound Follow for an org or tag actor:
// resolve the follower's inbox, persist the follow, then mail the signed
// Accept in a goroutine so the HTTP handler returns immediately.
// addFollower persists the relationship; sendAccept performs the actual POST.
func handleFollowActivity(w http.ResponseWriter, r *http.Request, client *DansalClient, actorField string, addFollower func(inboxURL string) error, sendAccept func(inboxURL string)) {
	inboxURL, err := resolveInboxURL(r.Context(), client, actorField)
	if err != nil {
		logging.Errorf("inbox: resolve actor %s: %v", actorField, err)
		inboxURL = ""
	}
	if inboxURL == "" {
		writeJSONError(w, r, http.StatusBadRequest, "could not resolve actor inbox")
		return
	}
	if err := addFollower(inboxURL); err != nil {
		writeJSONError(w, r, http.StatusInternalServerError, err.Error())
		return
	}
	go sendAccept(inboxURL)
	w.WriteHeader(http.StatusAccepted)
}

// handleUndoActivity processes an inbound Undo{Follow}, removing the follow
// recorded by the undo's actor (falling back to the embedded Follow object's
// actor field). Shared by org and tag inboxes.
func handleUndoActivity(w http.ResponseWriter, r *http.Request, raw map[string]any, actorField string, removeFollower func(actorURI string) error) {
	obj, _ := raw["object"].(map[string]any)
	if obj == nil {
		writeJSONError(w, r, http.StatusBadRequest, "missing object")
		return
	}
	objType, _ := obj["type"].(string)
	if objType != "Follow" {
		// Undo{Like}, Undo{Announce}, …: nothing of ours to undo (#1949).
		w.WriteHeader(http.StatusAccepted)
		return
	}
	undoActor := actorField
	if undoActor == "" {
		undoActor, _ = obj["actor"].(string)
	}
	if undoActor == "" {
		writeJSONError(w, r, http.StatusBadRequest, "missing actor")
		return
	}
	if err := removeFollower(undoActor); err != nil {
		writeJSONError(w, r, http.StatusInternalServerError, err.Error())
		return
	}
	w.WriteHeader(http.StatusAccepted)
}

func processInboxActivity(w http.ResponseWriter, r *http.Request, cfg *Config, db *sql.DB, client *DansalClient, actor *ActorRecord, raw map[string]any) {
	activityType, _ := raw["type"].(string)
	actorField, _ := raw["actor"].(string)

	// Signature verification happened in readInboxActivity, which also
	// rejected empty actor fields (#999) before any processing.

	// #2041: boosts and favourites of our events (counts only).
	reactCtx := context.Background()
	if r != nil { // tests pass none
		reactCtx = r.Context()
	}
	if handleReactionActivity(reactCtx, cfg, db, client, actorField, raw) {
		w.WriteHeader(http.StatusAccepted)
		return
	}

	// #2034: a followed account's photo post with an event hashtag.
	if handleRemoteImageActivity(cfg, db, actorField, raw) {
		w.WriteHeader(http.StatusAccepted)
		return
	}

	// #2024: a followed account that is an activitypub fetch source goes to
	// the import pipeline instead of federated_events. An admin chose to
	// follow it, so relay_mode (#2010) doesn't apply.
	switch activityType {
	case "Create", "Update", "Announce", "Delete":
		if src, ok := apSourceFor(cfg, actorField); ok && apObjectID(raw["object"]) != actorField {
			handleAPSourceActivity(w, cfg, db, client, src, raw)
			return
		}
	}

	switch activityType {
	case "Follow":
		handleFollowActivity(w, r, client, actorField,
			func(inboxURL string) error { return addFollower(db, actor.OrgID, actorField, inboxURL) },
			func(inboxURL string) { sendAccept(cfg, actor, raw, actorField, inboxURL) },
		)

	case "Undo":
		handleUndoActivity(w, r, raw, actorField,
			func(undoActor string) error { return removeFollower(db, actor.OrgID, undoActor) },
		)

	case "Accept":
		// Accept{Follow}: update our outbound follow state to accepted.
		if followActivityID := apObjectID(raw["object"]); followActivityID != "" {
			if err := updateFollowStateByActivityID(db, followActivityID, "accepted"); err != nil {
				logging.Errorf("inbox Accept: update follow state for %s: %v", followActivityID, err)
			} else {
				backfillAfterAccept(cfg, db, fedHTTPClient, followActivityID) // #2025
			}
		}
		w.WriteHeader(http.StatusAccepted)

	case "Reject":
		// Reject{Follow} (#1949): the remote refused our outbound follow.
		// Matched by our Follow's id, so a Reject of anything else is a no-op.
		if followActivityID := apObjectID(raw["object"]); followActivityID != "" {
			if err := updateFollowStateByActivityID(db, followActivityID, "rejected"); err != nil {
				logging.Errorf("inbox Reject: update follow state for %s: %v", followActivityID, err)
			}
		}
		w.WriteHeader(http.StatusAccepted)

	case "Create", "Announce":
		if !acceptsInboundEventsFrom(cfg, db, actorField) { // #2010
			w.WriteHeader(http.StatusAccepted)
			return
		}
		eventObj := extractAPEventObject(raw)
		if eventObj == nil {
			w.WriteHeader(http.StatusAccepted)
			return
		}
		fe := apObjectToFederatedEvent(eventObj, actorField)
		if fe.APID == "" {
			w.WriteHeader(http.StatusAccepted)
			return
		}
		if err := upsertFederatedEvent(db, fe); err != nil {
			logging.Errorf("inbox: upsert federated event %s: %v", fe.APID, err)
		}
		w.WriteHeader(http.StatusAccepted)

	case "Update":
		if !acceptsInboundEventsFrom(cfg, db, actorField) { // #2010
			w.WriteHeader(http.StatusAccepted)
			return
		}
		obj, _ := raw["object"].(map[string]any)
		if obj == nil {
			w.WriteHeader(http.StatusAccepted)
			return
		}
		if t, _ := obj["type"].(string); t != "Event" {
			w.WriteHeader(http.StatusAccepted)
			return
		}
		fe := apObjectToFederatedEvent(obj, actorField)
		if fe.APID == "" {
			w.WriteHeader(http.StatusAccepted)
			return
		}
		// Only allow updates from the actor that originally created the event.
		if storedActor, err := getFederatedEventActor(db, fe.APID); err == nil {
			if storedActor != actorField {
				logging.Warnf("inbox: Update rejected for %s: actor %q not owner (owner: %q)", fe.APID, actorField, storedActor)
				w.WriteHeader(http.StatusAccepted)
				return
			}
		} else if err != sql.ErrNoRows {
			logging.Errorf("inbox: check event actor for %s: %v", fe.APID, err)
		}
		if err := upsertFederatedEvent(db, fe); err != nil {
			logging.Errorf("inbox: update federated event %s: %v", fe.APID, err)
		}
		w.WriteHeader(http.StatusAccepted)

	case "Delete":
		apID := apObjectID(raw["object"])
		if apID != "" && apID == actorField {
			handleActorSelfDelete(db, actorField)
			w.WriteHeader(http.StatusAccepted)
			return
		}
		if apID != "" {
			// Only allow deletion by the actor that created the event.
			if storedActor, err := getFederatedEventActor(db, apID); err == nil {
				if storedActor != actorField {
					logging.Warnf("inbox: Delete rejected for %s: actor %q not owner (owner: %q)", apID, actorField, storedActor)
					w.WriteHeader(http.StatusAccepted)
					return
				}
				if err := deleteFederatedEvent(db, apID); err != nil {
					logging.Errorf("inbox: delete federated event %s: %v", apID, err)
				}
			} else if err != sql.ErrNoRows {
				logging.Errorf("inbox: check event actor for delete %s: %v", apID, err)
			}
			// ErrNoRows: event not in DB, nothing to do.
		}
		w.WriteHeader(http.StatusAccepted)

	case "Move":
		// A followed account moved (#1949). Re-following the target is a
		// separate decision; for now just leave a trace.
		logging.Infof("inbox: %s moved to %s", actorField, apObjectID(raw["target"]))
		w.WriteHeader(http.StatusAccepted)

	case "":
		writeJSONError(w, r, http.StatusBadRequest, "missing activity type")

	default:
		// Like, Update{Person}, Block, Flag, Add, Remove, …: nothing to do,
		// but a 4xx would be logged as a failed delivery by the sender (#1949).
		w.WriteHeader(http.StatusAccepted)
	}
}

// handleActorSelfDelete processes a verified Delete{actor} whose object is the
// sending actor itself: the account is gone, so drop everything we keep about
// it. Shared by the org/shared inbox and the tag inbox.
func handleActorSelfDelete(db *sql.DB, actorURI string) {
	n, err := removeRemoteActor(db, actorURI)
	if err != nil {
		logging.Errorf("inbox: remove deleted actor %s: %v", actorURI, err)
		return
	}
	if n > 0 {
		logging.Infof("inbox: deleted actor %s removed (%d rows)", actorURI, n)
	}
}

// extractAPEventObject unwraps a Create{Event} or Announce{Create{Event}} activity
// and returns the inner Event AP object, or nil if the structure is not recognised.
func extractAPEventObject(raw map[string]any) map[string]any {
	obj, _ := raw["object"].(map[string]any)
	if obj == nil {
		return nil
	}
	switch t, _ := obj["type"].(string); t {
	case "Event":
		return obj
	case "Create":
		inner, _ := obj["object"].(map[string]any)
		if inner != nil {
			if t2, _ := inner["type"].(string); t2 == "Event" {
				return inner
			}
		}
	}
	return nil
}

func apObjectToFederatedEvent(obj map[string]any, actorID string) FederatedEvent {
	apID, _ := obj["id"].(string)
	name, _ := obj["name"].(string)
	startTime, _ := obj["startTime"].(string)
	endTime, _ := obj["endTime"].(string)
	eventURL, _ := obj["url"].(string)

	description, _ := obj["content"].(string)
	if description == "" {
		description, _ = obj["summary"].(string)
	}

	var locationName string
	if loc, ok := obj["location"].(map[string]any); ok {
		locationName, _ = loc["name"].(string)
	}

	var imageURL string
	if attachments, ok := obj["attachment"].([]any); ok {
		for _, a := range attachments {
			att, ok := a.(map[string]any)
			if !ok {
				continue
			}
			mt, _ := att["mediaType"].(string)
			if strings.HasPrefix(mt, "image/") {
				imageURL, _ = att["url"].(string)
				break
			}
		}
	}

	var tags []string
	if tagList, ok := obj["tag"].([]any); ok {
		for _, t := range tagList {
			tag, ok := t.(map[string]any)
			if !ok {
				continue
			}
			if tp, _ := tag["type"].(string); tp == "Hashtag" {
				if n, _ := tag["name"].(string); n != "" {
					tags = append(tags, strings.TrimPrefix(n, "#"))
				}
			}
		}
	}

	// The event URL is rendered as an outbound redirect target
	// (federatedEventHandler) and must not be trusted unvalidated — a
	// crafted activity could otherwise plant an open-redirect link on our
	// own domain (#1000). Drop it rather than rejecting the whole activity.
	if eventURL != "" && validateAPURL(eventURL) != nil {
		eventURL = ""
	}

	rawBytes, _ := json.Marshal(obj)
	return FederatedEvent{
		APID:         apID,
		ActorID:      actorID,
		Name:         name,
		StartTime:    startTime,
		EndTime:      endTime,
		URL:          eventURL,
		LocationName: locationName,
		Description:  description,
		ImageURL:     imageURL,
		Tags:         tags,
		RawJSON:      string(rawBytes),
		ReceivedAt:   time.Now().Unix(),
	}
}

// validateAPURL returns an error if rawURL is not a safe, routable https URL.
// It blocks non-https schemes, empty hosts, and known local/internal hostnames.
// DNS-level blocking is handled by safeFedDial at connect time.
func validateAPURL(rawURL string) error {
	u, err := url.Parse(rawURL)
	if err != nil || u.Scheme != "https" || u.Host == "" {
		return fmt.Errorf("ActivityPub URL must be https with a non-empty host: %q", rawURL)
	}
	host := strings.ToLower(u.Hostname())
	if host == "localhost" || host == "local" ||
		strings.HasSuffix(host, ".local") || strings.HasSuffix(host, ".localhost") ||
		strings.HasSuffix(host, ".internal") || strings.HasSuffix(host, ".lan") {
		return fmt.Errorf("ActivityPub URL targets a local hostname: %q", rawURL)
	}
	return nil
}

func resolveInboxURL(ctx context.Context, _ *DansalClient, actorURI string) (string, error) {
	if err := validateAPURL(actorURI); err != nil {
		return "", err
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, actorURI, nil)
	if err != nil {
		return "", err
	}
	req.Header.Set("Accept", "application/activity+json")
	resp, err := fedHTTPClient.Do(req)
	if err != nil {
		return "", err
	}
	defer resp.Body.Close()
	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		return "", fmt.Errorf("actor fetch returned HTTP %d", resp.StatusCode)
	}
	var actor map[string]any
	if err := json.NewDecoder(io.LimitReader(resp.Body, maxRemoteJSONBody)).Decode(&actor); err != nil {
		return "", err
	}
	inbox, _ := actor["inbox"].(string)
	if err := validateAPURL(inbox); err != nil {
		return "", fmt.Errorf("actor inbox URL invalid: %w", err)
	}
	return inbox, nil
}

func sendAccept(cfg *Config, actor *ActorRecord, followActivity map[string]any, followerURI, inboxURL string) {
	base := actorURL(cfg, actor.OrgSlug)
	accept := Activity{
		Context: APContext,
		Type:    "Accept",
		ID:      base + "#accept-" + strconv.FormatInt(time.Now().UnixNano(), 36),
		Actor:   base,
		Object:  followActivity,
		To:      []string{followerURI},
	}
	body, err := json.Marshal(accept)
	if err != nil {
		logging.Errorf("sendAccept marshal: %v", err)
		return
	}
	ctx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
	defer cancel()
	if err := postToInbox(ctx, inboxURL, actorKeyID(cfg, actor.OrgSlug), actor.PrivateKeyPEM, body); err != nil {
		logging.Errorf("sendAccept post: %v", err)
	}
}

// buildAPEvent is the Event-object form of an event (#2022), pushed to
// event platforms instead of the Note. Its id is /events/{id}/ap-event, so
// it never collides with the Note (/events/{id}) Mastodon already holds.
func buildAPEvent(cfg *Config, slug string, e Event) APEvent {
	base := actorURL(cfg, slug)
	eventID := apEventObjectID(cfg, e.ID)
	pageURL := fmt.Sprintf("https://%s/events/%d", cfg.Domain, e.ID)

	var published string
	if t, ok := parseTime(e.CreatedAt); ok {
		published = t.UTC().Format(time.RFC3339)
	}

	eventURL := e.URL
	if eventURL == "" {
		eventURL = pageURL
	}

	var updated string
	if t, ok := parseTime(e.ChangedAt); ok {
		updated = t.UTC().Format(time.RFC3339)
	} else {
		updated = published
	}

	apEvent := APEvent{
		Type:         "Event",
		ID:           eventID,
		Name:         e.Title,
		NameMap:      langMap(e.Title),
		Content:      apEventContent(e.Description) + noteSourceCredit(noteStrings(), e), // #2151
		MediaType:    "text/html",
		StartTime:    apEventTime(e.StartTime),
		EndTime:      apEventTime(e.EndTime),
		Timezone:     apTimezoneName(),
		Published:    published,
		Updated:      updated,
		AttributedTo: base,
		To:           []string{"https://www.w3.org/ns/activitystreams#Public"},
		CC:           []string{base + "/followers"},
		URL:          eventURL,
		Organizer:    map[string]string{"type": "Group", "id": base},
	}
	// #2151: the page an imported event's data comes from, when it is not
	// already the object's url.
	if e.FetchSourceID != 0 && e.SourceURL != "" && e.SourceURL != eventURL {
		apEvent.Attachment = append(apEvent.Attachment,
			APLink{Type: "Link", Rel: "via", Href: e.SourceURL, MediaType: "text/html", Name: e.SourceAttribution})
	}
	if place := apPlace(e.Location); place != nil {
		apEvent.Location = place
	}
	// #2044: online part. An online-only event has no place at all.
	if onlineAttendance(e.AttendanceMode) {
		virtual := &APVirtualLocation{Type: "VirtualLocation", URL: e.OnlineURL}
		apEvent.EventAttendanceMode = attendanceSchema(e.AttendanceMode)
		switch {
		case e.AttendanceMode == "online" || apEvent.Location == nil:
			apEvent.Location = virtual
		default:
			apEvent.Location = []any{apEvent.Location, virtual}
		}
	}
	// #1942: hashtag names without hyphens (Mastodon rejects #bal-folk),
	// plus the tags' synonym hashtags.
	apEvent.Tag = append(apEvent.Tag, apHashtags(cfg, e.Tags)...)
	if h, ok := apEventHashtag(cfg, e); ok { // #2034, outside the topic cap
		apEvent.Tag = append(apEvent.Tag, h)
	}
	if doc, ok := apEventImage(cfg, e); ok {
		apEvent.Attachment = append(apEvent.Attachment, doc)
	}
	addAPEventPlatformFields(cfg, &apEvent, e, pageURL)
	apEvent.ContentMap = langMap(apEvent.Content)
	return apEvent
}

// apPlace is the venue as an AS2 Place (Event object and Note, #2265): the
// public venue name (#2256), coordinates, and the full address as a
// PostalAddress. nil without a location.
func apPlace(l *Location) *APPlace {
	if l == nil {
		return nil
	}
	name := cmp.Or(l.PublicName(), l.Town)
	if name == "" {
		return nil
	}
	place := &APPlace{Type: "Place", Name: name, Latitude: l.Latitude, Longitude: l.Longitude}
	if l.Address != "" || l.Zipcode != "" || l.Town != "" || l.Country != "" {
		place.Address = &APPostalAddress{
			Type:            "PostalAddress",
			StreetAddress:   l.Address,
			PostalCode:      l.Zipcode,
			AddressLocality: l.Town,
			AddressCountry:  l.Country,
		}
	}
	return place
}

// apImageURL returns the event image URL as an absolute https URL pointing at
// the JPEG variant (?format=jpeg). The canonical /api/v1/images/{id} URL serves
// Content-Type: image/avif, so declaring image/jpeg while linking there is both
// a spec violation and breaks Mastodon previews; the format parameter returns a
// genuine image/jpeg response (#1054).
func apImageURL(cfg *Config, imageURL string) string {
	if imageURL == "" {
		return ""
	}
	if imageURL[0] == '/' {
		imageURL = "https://" + cfg.Domain + imageURL
	}
	if strings.Contains(imageURL, "?") {
		return imageURL + "&format=jpeg"
	}
	return imageURL + "?format=jpeg"
}

// buildNoteContent renders a human-readable HTML summary of an event for
// inclusion as the Note content, so Mastodon and other Note-only clients can
// display event posts in timelines and profile pages.
func buildNoteContent(cfg *Config, e Event) string {
	eventURL := e.URL
	if eventURL == "" {
		eventURL = fmt.Sprintf("https://%s/events/%d", cfg.Domain, e.ID)
	}
	str := noteStrings()
	var b strings.Builder
	// #2032: cancelled / postponed banner first.
	b.WriteString(noteStatusBanner(str, e))
	fmt.Fprintf(&b, `<p><a href="%s">%s</a></p>`, html.EscapeString(eventURL), html.EscapeString(e.Title))
	if e.StartTime != "" {
		if t, err := time.Parse(time.RFC3339, e.StartTime); err == nil {
			fmt.Fprintf(&b, "<p>📅 %s", t.Format("02.01.2006 15:04"))
			if e.EndTime != "" {
				if te, err := time.Parse(time.RFC3339, e.EndTime); err == nil {
					if t.Year() == te.Year() && t.Month() == te.Month() && t.Day() == te.Day() {
						fmt.Fprintf(&b, "–%s", te.Format("15:04"))
					} else {
						fmt.Fprintf(&b, " – %s", te.Format("02.01.2006 15:04"))
					}
				}
			}
			b.WriteString("</p>")
		}
	}
	if l := e.Location; l != nil && e.AttendanceMode != "online" {
		if label := l.PublicLabel(); label != "" { // #2256
			fmt.Fprintf(&b, "<p>📍 %s</p>", html.EscapeString(label))
		}
	}
	// #2044: the online part, with its link when there is one.
	if onlineAttendance(e.AttendanceMode) {
		label := "🌐 Online"
		if e.AttendanceMode == "mixed" {
			label = "🏠+🌐 Hybrid"
		}
		if e.OnlineURL != "" {
			fmt.Fprintf(&b, `<p>%s: <a href="%s" rel="nofollow noopener noreferrer" target="_blank">%s</a></p>`,
				label, html.EscapeString(e.OnlineURL), html.EscapeString(e.OnlineURL))
		} else {
			fmt.Fprintf(&b, "<p>%s</p>", label)
		}
	}
	// #2032: admission and ticket link.
	b.WriteString(noteAdmission(str, e))
	b.WriteString(noteTicketLink(str, cfg, e))
	b.WriteString(markdownToAPHTML(e.Description))
	b.WriteString(noteSourceCredit(str, e)) // #2151
	// #1942: the same hashtags as the Hashtag objects, inline as links —
	// Mastodon renders and indexes these.
	hs := eventHashtags(e.Tags)
	eh, hasEH := apEventHashtag(cfg, e)
	if len(hs) > 0 || hasEH {
		b.WriteString("<p>")
		for i, h := range hs {
			if i > 0 {
				b.WriteByte(' ')
			}
			fmt.Fprintf(&b, `<a href="https://%s/tags/%s" class="mention hashtag" rel="tag">#<span>%s</span></a>`,
				cfg.Domain, html.EscapeString(h.Slug), html.EscapeString(h.Name))
		}
		// #2034: the event's own hashtag, for photos posted about it.
		if hasEH {
			if len(hs) > 0 {
				b.WriteByte(' ')
			}
			fmt.Fprintf(&b, `<a href="%s" class="mention hashtag" rel="tag">#<span>%s</span></a>`,
				html.EscapeString(eh.Href), html.EscapeString(strings.TrimPrefix(eh.Name, "#")))
		}
		b.WriteString("</p>")
	}
	return b.String()
}

func buildNoteFromEvent(cfg *Config, slug string, e Event) APNote {
	base := actorURL(cfg, slug)
	eventID := fmt.Sprintf("https://%s/events/%d", cfg.Domain, e.ID)
	eventURL := e.URL
	if eventURL == "" {
		eventURL = eventID
	}
	var published, updated string
	if t, ok := parseTime(e.CreatedAt); ok {
		published = t.UTC().Format(time.RFC3339)
	}
	if t, ok := parseTime(e.ChangedAt); ok {
		updated = t.UTC().Format(time.RFC3339)
	} else {
		updated = published
	}
	content := buildNoteContent(cfg, e)
	note := APNote{
		Type:         "Note",
		ID:           eventID,
		AttributedTo: base,
		Content:      content,
		ContentMap:   langMap(content),
		Published:    published,
		Updated:      updated,
		To:           []string{"https://www.w3.org/ns/activitystreams#Public"},
		CC:           []string{base + "/followers"},
		URL:          eventURL,
	}
	note.Tag = append(note.Tag, apHashtags(cfg, e.Tags)...) // #1942
	if h, ok := apEventHashtag(cfg, e); ok {                // #2034, outside the topic cap
		note.Tag = append(note.Tag, h)
	}
	if doc, ok := apEventImage(cfg, e); ok {
		note.Attachment = []APDocument{doc}
	}
	if e.AttendanceMode != "online" {
		note.Location = apPlace(e.Location) // #2265
	}
	return note
}

func buildCreateActivity(cfg *Config, slug string, e Event) Activity {
	base := actorURL(cfg, slug)
	eventID := fmt.Sprintf("https://%s/events/%d", cfg.Domain, e.ID)
	return Activity{
		Type:   "Create",
		ID:     eventID + "/activity",
		Actor:  base,
		Object: buildNoteFromEvent(cfg, slug, e),
		To:     []string{"https://www.w3.org/ns/activitystreams#Public"},
		CC:     []string{base + "/followers"},
	}
}

func buildUpdateActivity(cfg *Config, slug string, e Event) Activity {
	base := actorURL(cfg, slug)
	eventID := fmt.Sprintf("https://%s/events/%d", cfg.Domain, e.ID)
	note := buildNoteFromEvent(cfg, slug, e)
	note.Updated = time.Now().UTC().Format(time.RFC3339)
	return Activity{
		Type:   "Update",
		ID:     fmt.Sprintf("%s/activities/update-%d", eventID, time.Now().UnixNano()),
		Actor:  base,
		Object: note,
		To:     []string{"https://www.w3.org/ns/activitystreams#Public"},
		CC:     []string{base + "/followers"},
	}
}

func buildDeleteActivity(cfg *Config, slug string, eventID int) Activity {
	base := actorURL(cfg, slug)
	apEventID := fmt.Sprintf("https://%s/events/%d", cfg.Domain, eventID)
	return Activity{
		Type:   "Delete",
		ID:     apEventID + "/activities/delete",
		Actor:  base,
		Object: APTombstone{Type: "Tombstone", ID: apEventID},
		To:     []string{"https://www.w3.org/ns/activitystreams#Public"},
		CC:     []string{base + "/followers"},
	}
}

// resolveActorFromInput resolves a webfinger address (@user@host) or AP URL to
// the canonical AP actor URL and its inbox URL.
func resolveActorFromInput(ctx context.Context, _ *http.Client, input string) (apID, inboxURL string, err error) {
	input = strings.TrimSpace(input)
	if strings.HasPrefix(input, "@") {
		parts := strings.SplitN(strings.TrimPrefix(input, "@"), "@", 2)
		if len(parts) != 2 || parts[0] == "" || parts[1] == "" {
			return "", "", fmt.Errorf("invalid webfinger address")
		}
		resource := "acct:" + parts[0] + "@" + parts[1]
		wfURL := "https://" + parts[1] + "/.well-known/webfinger?resource=" + url.QueryEscape(resource)
		if err := validateAPURL(wfURL); err != nil {
			return "", "", fmt.Errorf("invalid webfinger domain: %w", err)
		}
		req, err := http.NewRequestWithContext(ctx, http.MethodGet, wfURL, nil)
		if err != nil {
			return "", "", err
		}
		req.Header.Set("Accept", "application/json")
		resp, err := fedHTTPClient.Do(req)
		if err != nil {
			return "", "", err
		}
		defer resp.Body.Close()
		if resp.StatusCode < 200 || resp.StatusCode >= 300 {
			return "", "", fmt.Errorf("webfinger returned HTTP %d", resp.StatusCode)
		}
		var wf struct {
			Links []struct {
				Rel  string `json:"rel"`
				Type string `json:"type"`
				Href string `json:"href"`
			} `json:"links"`
		}
		if err := json.NewDecoder(io.LimitReader(resp.Body, maxRemoteJSONBody)).Decode(&wf); err != nil {
			return "", "", err
		}
		for _, l := range wf.Links {
			if l.Rel == "self" && l.Href != "" {
				apID = l.Href
				break
			}
		}
		if apID == "" {
			return "", "", fmt.Errorf("no self link in webfinger response")
		}
	} else if strings.HasPrefix(input, "https://") {
		apID = input
	} else {
		return "", "", fmt.Errorf("expected @user@host or https:// URL")
	}

	if err := validateAPURL(apID); err != nil {
		return "", "", fmt.Errorf("invalid actor URL: %w", err)
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, apID, nil)
	if err != nil {
		return "", "", err
	}
	req.Header.Set("Accept", "application/activity+json")
	resp, err := fedHTTPClient.Do(req)
	if err != nil {
		return "", "", err
	}
	defer resp.Body.Close()
	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		return "", "", fmt.Errorf("actor fetch returned HTTP %d", resp.StatusCode)
	}
	var actor map[string]any
	if err := json.NewDecoder(io.LimitReader(resp.Body, maxRemoteJSONBody)).Decode(&actor); err != nil {
		return "", "", err
	}
	inboxURL, _ = actor["inbox"].(string)
	if inboxURL == "" {
		return "", "", fmt.Errorf("no inbox in actor response")
	}
	if err := validateAPURL(inboxURL); err != nil {
		return "", "", fmt.Errorf("actor inbox URL invalid: %w", err)
	}
	return apID, inboxURL, nil
}

func sendFollowActivity(cfg *Config, actor *ActorRecord, followeeAPID, followeeInbox string) (followActivityID string, err error) {
	base := actorURL(cfg, actor.OrgSlug)
	followActivityID = base + "/activities/follow-" + strconv.FormatInt(time.Now().UnixNano(), 36)
	follow := Activity{
		Context: APContext,
		Type:    "Follow",
		ID:      followActivityID,
		Actor:   base,
		Object:  followeeAPID,
	}
	body, err := json.Marshal(follow)
	if err != nil {
		return "", err
	}
	ctx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
	defer cancel()
	if err := postToInbox(ctx, followeeInbox, actorKeyID(cfg, actor.OrgSlug), actor.PrivateKeyPEM, body); err != nil {
		return "", err
	}
	return followActivityID, nil
}

func sendUndoFollow(cfg *Config, actor *ActorRecord, followeeAPID, followeeInbox, followActivityID string) error {
	base := actorURL(cfg, actor.OrgSlug)
	undo := Activity{
		Context: APContext,
		Type:    "Undo",
		ID:      base + "/activities/undo-" + strconv.FormatInt(time.Now().UnixNano(), 36),
		Actor:   base,
		Object: Activity{
			Type:   "Follow",
			ID:     followActivityID,
			Actor:  base,
			Object: followeeAPID,
		},
	}
	body, err := json.Marshal(undo)
	if err != nil {
		return err
	}
	ctx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
	defer cancel()
	return postToInbox(ctx, followeeInbox, actorKeyID(cfg, actor.OrgSlug), actor.PrivateKeyPEM, body)
}

// legacyGancioInboxHandler accepts and discards deliveries to Gancio's old
// inbox URLs (#1432).
func legacyGancioInboxHandler(w http.ResponseWriter, r *http.Request) {
	io.Copy(io.Discard, io.LimitReader(r.Body, maxRemoteJSONBody))
	w.WriteHeader(http.StatusAccepted)
}
