package main

import (
	"encoding/json"
	"fmt"
	"net/http"
	"strings"
	"time"

	"github.com/ademant/dansal/internal/logging"
	"github.com/ademant/dansal/internal/webcommon"
)

// healthHandler serves GET /health — returns 200 OK with basic JSON.
func healthHandler() http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		w.Header().Set("Cache-Control", "no-store")
		fmt.Fprintf(w, `{"status":"ok","version":%q,"time":%q}`+"\n", Version, time.Now().UTC().Format(time.RFC3339))
	}
}

// securityTxtHandler serves /.well-known/security.txt per RFC 9116.
// Contact and Policy are read from site_settings (via siteCfg) first, with
// web.yaml as fallback. Returns 404 when neither source has a contact.
// Expires is a stable fixed date stored in site_settings; only when that
// value is missing does the handler fall back to now+1y (so existing
// installs that have never set the field still get a valid, if per-request,
// Expires rather than an RFC 9116 violation).
func securityTxtHandler(cfg *Config) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		contact := securityTxtContact(siteCfg.SecurityContact(), cfg.SecurityContact)
		if contact == "" {
			http.NotFound(w, r)
			return
		}

		policy := siteCfg.SecurityPolicy()
		if policy == "" {
			policy = cfg.SecurityPolicy
		}

		expires := siteCfg.SecurityExpires()
		if expires == "" {
			expires = time.Now().AddDate(1, 0, 0).UTC().Truncate(time.Second).Format(time.RFC3339)
		}

		w.Header().Set("Content-Type", "text/plain; charset=utf-8")
		w.Header().Set("Cache-Control", "public, max-age=86400")
		fmt.Fprintf(w, "Contact: %s\nExpires: %s\n", contact, expires)
		if policy != "" {
			fmt.Fprintf(w, "Policy: %s\n", policy)
		}
	}
}

// securityTxtContact picks the security.txt Contact (#2019): the webmin
// value, else the web.yaml one, each only if it is a valid RFC 9116 URI
// (webcommon.NormalizeSecurityContact). An invalid value is logged and
// skipped rather than published; with neither valid, security.txt is a 404.
func securityTxtContact(siteValue, configValue string) string {
	for _, c := range []struct{ src, v string }{{"site settings", siteValue}, {"web.yaml security_contact", configValue}} {
		if c.v == "" {
			continue
		}
		v, err := webcommon.NormalizeSecurityContact(c.v)
		if err != nil {
			logging.Warnf("security.txt: ignoring %s: %v", c.src, err)
			continue
		}
		return v
	}
	return ""
}

// hostMetaHandler serves /.well-known/host-meta in XML format per RFC 6415.
func hostMetaHandler(cfg *Config) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		base := cfg.publicBaseURL()
		w.Header().Set("Content-Type", `application/xrd+xml`)
		w.Header().Set("Cache-Control", "public, max-age=86400")
		fmt.Fprintf(w, `<?xml version="1.0" encoding="UTF-8"?>
<XRD xmlns="http://docs.oasis-open.org/ns/xri/xrd-1.0">
  <Link rel="lrdd" template="%s/.well-known/webfinger?resource={uri}"/>
</XRD>
`, base)
	}
}

// hostMetaJSONHandler serves /.well-known/host-meta.json — the JSON LRDD
// equivalent of hostMetaHandler's XRD document, expected by some Fediverse
// clients that prefer JSON discovery documents over XML (issue #947).
func hostMetaJSONHandler(cfg *Config) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		base := cfg.publicBaseURL()
		w.Header().Set("Content-Type", "application/json")
		w.Header().Set("Cache-Control", "public, max-age=86400")
		fmt.Fprintf(w, `{"links":[{"rel":"lrdd","type":"application/jrd+json","template":"%s/.well-known/webfinger?resource={uri}"}]}`+"\n", base)
	}
}

// dntPolicyHandler serves /.well-known/dnt-policy.txt per EFF DNT spec.
func dntPolicyHandler() http.HandlerFunc {
	const policy = `DNT Policy for this service

This service respects the Do Not Track (DNT) signal and the
Global Privacy Control (Sec-GPC) signal.

When your browser sends DNT: 1 or Sec-GPC: 1:
- No analytics cookies are set
- No third-party tracking scripts are loaded
- Session data is not retained beyond the session

This service does not use third-party analytics, advertising
networks, or tracking pixels under any circumstances.

Session cookies (authentication, language preference) are
essential for service operation and are always minimal.

Contact the instance administrator for privacy inquiries.
`
	return func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "text/plain; charset=utf-8")
		w.Header().Set("Cache-Control", "public, max-age=86400")
		fmt.Fprint(w, policy)
	}
}

// robotsDisallowBlock lists paths crawlers only waste requests on (#1353):
// the JS lazy-load endpoints, search results/geocoding, parameterised
// /search?… URLs (nearby-hint links; their canonical, bare /search, stays
// crawlable), the map tile proxy, the login page, the POST-only board form
// URL, per-event .ics downloads (the /feed/ endpoints stay crawlable) and the
// private watchlist calendars (#2029). Wildcards and "$" are
// honoured by Google, Bing and the major AI crawlers; /events/N pages, the
// sitemap and /feed/ stay allowed.
const robotsDisallowBlock = "Disallow: /admin/\n" +
	"Disallow: /api/\n" +
	"Disallow: /events-more\n" +
	"Disallow: /events-past\n" +
	"Disallow: /search/\n" +
	"Disallow: /search?\n" +
	"Disallow: /tiles/\n" +
	"Disallow: /login\n" +
	"Disallow: /events/*/board\n" +
	"Disallow: /events/*.ics$\n" +
	"Disallow: /watchlist/feed/\n\n"

// robotsLangBots are SEO tools and AI training crawlers kept off the ?lang=
// language variants (#2133): each page links its 12 translations, which only
// search engines (they index each language) benefit from. AI search bots
// (OAI-SearchBot, PerplexityBot) are deliberately not listed.
// PetalBot and meta-webindexer (#2224) index for search, but ignore hreflang and
// crawl every page in all 12 languages; they keep the canonical pages.
// ClaudeBot (Anthropic training crawler) and Amzn-SearchBot fetched almost only
// ?lang= copies from the "*" group (#2290). Claude-SearchBot (3,445 of 3,447
// requests) and SERankingBacklinksBot (SEO tool, 1,392 of 1,974) did the same
// in Dec 2026 (#2386): the copies carry the bare canonical (#2226), so they
// gain nothing from them.
var robotsLangBots = []string{
	"SemrushBot", "AhrefsBot", "MJ12bot", "DataForSeoBot", "DotBot",
	"Amazonbot", "GPTBot", "CCBot", "Bytespider", "meta-externalagent",
	"PetalBot", "meta-webindexer", "ClaudeBot", "Amzn-SearchBot",
	"Claude-SearchBot", "SERankingBacklinksBot",
}

// robotsHomeFilterBots are kept off the home page's filter combinations
// (/?town=…&musician=…&type=…&when=…), a practically endless URL space:
// ElevenlabsCrawler made ~7,600 such requests in one week (#2386). "/" itself
// and every other page stay allowed.
var robotsHomeFilterBots = []string{"ElevenlabsCrawler"}

// robotsHomeFilterGroup is the named group for robotsHomeFilterBots; like
// robotsLangBotsGroup it repeats robotsDisallowBlock (a named group ignores
// "*", RFC 9309).
func robotsHomeFilterGroup() string {
	var b strings.Builder
	for _, ua := range robotsHomeFilterBots {
		b.WriteString("User-agent: " + ua + "\n")
	}
	b.WriteString(strings.TrimSuffix(robotsDisallowBlock, "\n"))
	b.WriteString("Disallow: /?\n\n")
	return b.String()
}

// robotsLangBotsGroup is the named group for robotsLangBots. A crawler that
// matches a named group ignores "User-agent: *" (RFC 9309), so it repeats
// robotsDisallowBlock before the ?lang= rules.
func robotsLangBotsGroup() string {
	var b strings.Builder
	for _, ua := range robotsLangBots {
		b.WriteString("User-agent: " + ua + "\n")
	}
	b.WriteString(strings.TrimSuffix(robotsDisallowBlock, "\n"))
	b.WriteString("Disallow: /*?lang=\nDisallow: /*&lang=\n\n")
	return b.String()
}

// robotsTxtHandler serves /robots.txt.
//
// #1297: previously also emitted "Content-Signal: search=yes, ai-train=yes,
// use=full" — a Cloudflare-only proposal (Sept 2025) with no real adoption;
// Google's John Mueller confirmed in July 2026 that no crawler or LLM
// consumes it. Removed rather than replaced: every major AI crawler
// (OpenAI, Anthropic, Google, Meta, Perplexity, Common Crawl) already
// supports the standard Disallow/Sitemap directives below via their own
// user-agent tokens, which is the one mechanism here with confirmed,
// universal support — an equally-unadopted replacement (e.g. ai.txt, itself
// several competing non-endorsed drafts) would just repeat the same false
// sense of communicated permissions.
func robotsTxtHandler(cfg *Config) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		base := cfg.publicBaseURL()
		w.Header().Set("Content-Type", "text/plain; charset=utf-8")
		w.Header().Set("Cache-Control", "public, max-age=86400")
		if cfg.NoIndex || variantForRequest(r) != variantV1 {
			fmt.Fprintf(w, "%s%sUser-agent: *\n%s", robotsLangBotsGroup(), robotsHomeFilterGroup(), robotsDisallowBlock)
			return
		}
		fmt.Fprintf(w, "%s%sUser-agent: *\n%sSitemap: %s/sitemap.xml\n", robotsLangBotsGroup(), robotsHomeFilterGroup(), robotsDisallowBlock, base)
	}
}

// dntStatusHandler serves /.well-known/dnt with machine-readable compliance status.
func dntStatusHandler(cfg *Config) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		base := cfg.publicBaseURL()
		w.Header().Set("Content-Type", "application/json")
		w.Header().Set("Cache-Control", "public, max-age=86400")
		// "N" = does not track per W3C Tracking Preference Expression spec.
		fmt.Fprintf(w, `{"tracking":"N","compliance":["https://www.w3.org/TR/tracking-dnt/"],"policy":"%s/.well-known/dnt-policy.txt"}`+"\n", base)
	}
}

// llmsTxtHandler serves /llms.txt — a Markdown summary of the site for LLM
// tools, per the community llms.txt convention. #2005: the title is the same
// effective site name as the page titles and the WebSite structured data
// (webmin site_name first), and the main public landing pages are listed.
func llmsTxtHandler(cfg *Config) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		base := cfg.publicBaseURL()
		w.Header().Set("Content-Type", "text/markdown; charset=utf-8")
		w.Header().Set("Cache-Control", "public, max-age=86400")
		if variantForRequest(r) != variantV1 {
			fmt.Fprintf(w, `> Alternative view of %[1]s. Canonical pages and full LLM text live at %[1]s/llms.txt.`+"\n\n", base)
		}
		fmt.Fprintf(w, `# %[1]s

> A community calendar for bal-folk, fest-noz, and folk dance/music events,
> locations, and organizations.

## Pages

- [Events](%[2]s/): upcoming events with map and weekly/daily calendar views
- [Festivals](%[2]s/festivals): upcoming festivals
- [Cities](%[2]s/cities): events by town
- [Musicians](%[2]s/musicians): bands and musicians playing at the events
- [Organizations](%[2]s/organizations): organizers and their events
- [Help](%[2]s/help): how to use the calendar
- [Site map](%[2]s/sitemap.xml): full list of indexable pages

## Feeds

- [All upcoming events (iCal)](%[2]s/feed/events.ics)
- [All upcoming events (RSS)](%[2]s/feed/events.rss)
`, effectiveSiteName(cfg), base)
	}
}

// manifestHandler serves /manifest.json, a minimal PWA web app manifest.
func manifestHandler(cfg *Config) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		siteName := cfg.SiteName
		if siteName == "" {
			siteName = "dansal"
		}
		w.Header().Set("Content-Type", "application/manifest+json")
		w.Header().Set("Cache-Control", "public, max-age=86400")
		// #1589: scope, display override, lang, PNG icons and shortcuts. The
		// shortcut names are English, as the manifest is not localised.
		body := fmt.Sprintf(`{
  "name": %q,
  "short_name": %q,
  "id": "/",
  "start_url": "/",
  "scope": "/",
  "display": "standalone",
  "display_override": ["standalone", "minimal-ui"],
  "orientation": "any",
  "lang": "de",
  "theme_color": "#1a6eb5",
  "background_color": "#fafafa",
  "icons": [
    {
      "src": "/favicon.svg",
      "type": "image/svg+xml",
      "sizes": "any",
      "purpose": "any"
    },
    {
      "src": "/icon-192.png",
      "type": "image/png",
      "sizes": "192x192",
      "purpose": "any"
    },
    {
      "src": "/icon-512.png",
      "type": "image/png",
      "sizes": "512x512",
      "purpose": "any"
    }
  ],
  "shortcuts": [
    {"name": "Agenda", "url": "/agenda"},
    {"name": "Search", "url": "/search"},
    {"name": "Watchlist", "url": "/watchlist"}
  ]
}
`, siteName, siteName)
		// #2000: re-checks after the day are a 304.
		writeWithETag(w, r, []byte(body))
	}
}

// opensearchHandler serves /opensearch.xml, an OpenSearch description
// document letting browsers register the site's event search as a custom
// address-bar search provider.
func opensearchHandler(cfg *Config) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		base := cfg.publicBaseURL()
		siteName := cfg.SiteName
		if siteName == "" {
			siteName = "dansal"
		}
		w.Header().Set("Content-Type", "application/opensearchdescription+xml")
		w.Header().Set("Cache-Control", "public, max-age=86400")
		fmt.Fprintf(w, `<?xml version="1.0" encoding="UTF-8"?>
<OpenSearchDescription xmlns="http://a9.com/-/spec/opensearch/1.1/">
  <ShortName>%s</ShortName>
  <Description>Search %s events by town</Description>
  <InputEncoding>UTF-8</InputEncoding>
  <Url type="text/html" template="%s/?town={searchTerms}"/>
  <Image height="16" width="16" type="image/svg+xml">%s/favicon.svg</Image>
</OpenSearchDescription>
`, siteName, siteName, base, base)
	}
}

// redirectHandler answers with a fixed redirect. Used for /security.txt
// (legacy root location, RFC 9116 §3 → 301 to /.well-known/security.txt) and
// /.well-known/change-password (W3C "well-known URL for changing passwords"
// → 302 to /settings) (#1836).
func redirectHandler(target string, code int) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		http.Redirect(w, r, target, code)
	}
}

// passkeyEndpointsHandler serves /.well-known/passkey-endpoints (W3C passkey
// endpoints draft): tells password managers where users enroll and manage
// passkeys. Both live on /settings (#1836).
func passkeyEndpointsHandler(cfg *Config) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		settings := cfg.publicBaseURL() + "/settings"
		w.Header().Set("Content-Type", "application/json")
		w.Header().Set("Cache-Control", "public, max-age=86400")
		fmt.Fprintf(w, `{"enroll":%q,"manage":%q}`+"\n", settings, settings)
	}
}

// webauthnRelatedOriginsHandler serves /.well-known/webauthn on the main
// domain (#2333, WebAuthn Related Origin Requests): the origins that may
// use passkeys whose RP ID is this domain — the main domain and the
// ui_variants domains with login. 404 on a second domain: the browser only
// asks the RP ID's own host.
func webauthnRelatedOriginsHandler(cfg *Config) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		if _, second := cfg.UIVariants[normalizeHost(r.Host)]; second || variantForRequest(r) != variantV1 {
			http.NotFound(w, r)
			return
		}
		w.Header().Set("Content-Type", "application/json")
		w.Header().Set("Cache-Control", "public, max-age=3600")
		json.NewEncoder(w).Encode(map[string][]string{"origins": cfg.webauthnOrigins()})
	}
}

// trafficAdviceHandler serves /.well-known/traffic-advice for Chrome's
// private prefetch proxy: allows prefetching of all pages linked from
// Google results (#1836).
func trafficAdviceHandler() http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/trafficadvice+json")
		w.Header().Set("Cache-Control", "public, max-age=86400")
		fmt.Fprint(w, `[{"user_agent":"prefetch-proxy","fraction":1.0}]`+"\n")
	}
}
