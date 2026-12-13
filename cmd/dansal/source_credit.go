package main

import (
	"net/url"
	"strconv"
	"strings"
)

// Import credit (#2151): every imported event names its source and links to
// a page where a visitor can check the data. One rule for every output — the
// event page, JSON-LD, ICS/RSS/Atom/JSON Feed, ActivityPub and the API JSON
// all read Event.SourceAttribution/SourceURL as filled here.

// calendarHosts serve feeds, not pages a visitor could read; their site root
// is no useful "check on the original page" link and their host name no
// useful credit.
var calendarHosts = map[string]bool{
	"calendar.google.com":      true,
	"outlook.office365.com":    true,
	"outlook.live.com":         true,
	"p01-calendars.icloud.com": true,
}

func isCalendarHost(host string) bool {
	return calendarHosts[host] || strings.HasSuffix(host, ".icloud.com")
}

// sourceHost is the host of a fetch source URL without "www.", "" when
// unparsable.
func sourceHost(raw string) string {
	u, err := url.Parse(strings.TrimSpace(raw))
	if err != nil || u.Host == "" {
		return ""
	}
	return strings.TrimPrefix(strings.ToLower(u.Hostname()), "www.")
}

// defaultSourceAttribution is the credit a source gets when its attribution
// was never filled in: the linked organization's name, else the host of its
// URL (not for calendar hosts).
func defaultSourceAttribution(srcURL, orgName string) string {
	if orgName = strings.TrimSpace(orgName); orgName != "" {
		return orgName
	}
	if h := sourceHost(srcURL); h != "" && !isCalendarHost(h) {
		return h
	}
	return ""
}

// applySourceCredit fills the credit of an imported event from raw, the
// eventListSelect column "fs.url \x1f source org name \x1f source org website
// \x1f last_fetched_at" ("" for events without a source).
//
//   - SourceAttribution: fetch_sources.attribution, else the source's
//     organization, else the host of the source URL.
//   - SourceURL: the event's own URL (its original page), else the source's
//     terms_url, else the organization's website, else the site root of the
//     source URL (not for calendar hosts).
func applySourceCredit(e *Event, raw string) {
	if e.FetchSourceID == 0 || raw == "" {
		return
	}
	parts := strings.Split(raw, "\x1f")
	for len(parts) < 4 {
		parts = append(parts, "")
	}
	srcURL, orgName, orgSite, fetched := parts[0], parts[1], parts[2], parts[3]
	if strings.TrimSpace(e.SourceAttribution) == "" {
		e.SourceAttribution = defaultSourceAttribution(srcURL, orgName)
	}
	if e.SourceAttribution == "" {
		e.SourceAttribution = sourceHost(srcURL) // calendar host: better than nothing
	}
	switch {
	case isWebURL(e.URL):
		e.SourceURL = e.URL
	case isWebURL(e.SourceTermsURL):
		e.SourceURL = e.SourceTermsURL
	case isWebURL(orgSite):
		e.SourceURL = orgSite
	default:
		if u, err := url.Parse(srcURL); err == nil && u.Host != "" && !isCalendarHost(strings.ToLower(u.Hostname())) &&
			(u.Scheme == "http" || u.Scheme == "https") {
			e.SourceURL = u.Scheme + "://" + u.Host + "/"
		}
	}
	if n, err := strconv.ParseInt(fetched, 10, 64); err == nil && n > 0 {
		e.SourceSyncedAt = epochToLocal(n)
	}
}

// isWebURL reports whether s is an absolute http(s) URL.
func isWebURL(s string) bool {
	u, err := url.Parse(strings.TrimSpace(s))
	return err == nil && u.Host != "" && (u.Scheme == "http" || u.Scheme == "https")
}
