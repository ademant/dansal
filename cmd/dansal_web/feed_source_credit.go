package main

import (
	"html"
	"net/http"
)

// Import credit in exported feeds (#2151): every imported event carries its
// source and the page to check it on. The values come from the API
// (Event.SourceAttribution/SourceURL, filled by applySourceCredit for every
// imported event), so feeds, the event page and ActivityPub agree.

// sourceCreditText is the one-line credit for an imported event, e.g.
// "Source: Balfolk Hannover – https://example.org/event/1"; "" for events
// that were not imported.
func sourceCreditText(label string, e Event) string {
	if e.FetchSourceID == 0 || e.federated || e.SourceAttribution == "" {
		return ""
	}
	s := label + ": " + e.SourceAttribution
	if e.SourceURL != "" {
		s += " – " + e.SourceURL
	}
	return s
}

// appendCredit adds the credit as its own paragraph to text.
func appendCredit(text, credit string) string {
	switch {
	case credit == "":
		return text
	case text == "":
		return credit
	default:
		return text + "\n\n" + credit
	}
}

// feedCreditLabel is the localized "Source" label for r's language; "Source"
// without an I18n (tests).
func feedCreditLabel(i18n *I18n, r *http.Request) string {
	if i18n == nil {
		return "Source"
	}
	return i18n.Strings(i18n.detectLang(r)).T("evt_import_credit")
}

// creditExternalURL is JSON Feed's external_url for an imported event: the
// page its data comes from. "" for other events and when it equals the item
// URL already.
func creditExternalURL(e Event) string {
	if e.FetchSourceID == 0 || e.SourceURL == "" || e.SourceURL == e.URL {
		return ""
	}
	return e.SourceURL
}

// creditHTML wraps a credit line as its own escaped paragraph; "" for none.
func creditHTML(credit string) string {
	if credit == "" {
		return ""
	}
	return "<p>" + html.EscapeString(credit) + "</p>"
}
