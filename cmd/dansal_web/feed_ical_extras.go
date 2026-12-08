package main

import (
	"context"
	"fmt"
	"math"
	"slices"
	"strconv"
	"strings"
	"time"

	ics "github.com/arran4/golang-ical"
)

// RFC 7986 extras for the iCal output (#2042): IMAGE, COLOR, ORGANIZER per
// event; a scoped calendar name, description and time zone per feed. One
// builder for every event feed and the per-event .ics.

// icalBuilder carries what feedAddEventToCalendar needs besides the event.
type icalBuilder struct {
	domain string
	strs   I18nStrings
	orgs   map[int]Organization // for ORGANIZER; nil = none
}

func newICalBuilder(ctx context.Context, cfg *Config, client *DansalClient, strs I18nStrings) icalBuilder {
	b := icalBuilder{domain: cfg.Domain, strs: strs}
	if client != nil {
		if orgs, err := client.GetOrganizations(ctx); err == nil {
			b.orgs = make(map[int]Organization, len(orgs))
			for _, o := range orgs {
				b.orgs[o.ID] = o
			}
		}
	}
	return b
}

// icalSiteName is the instance's display name.
func icalSiteName(cfg *Config) string {
	if cfg.SiteName != "" {
		return cfg.SiteName
	}
	return cfg.Domain
}

// feedSetCalendarScope names and describes a feed: "<site> – <scope>",
// or just the site for the all-events feed.
func feedSetCalendarScope(cal *ics.Calendar, cfg *Config, strs I18nStrings, scope, tz string, newest time.Time) {
	name := icalSiteName(cfg)
	if scope != "" {
		name += " – " + scope
	}
	cal.SetName(name)
	desc := strs.TF("feed_cal_desc", name)
	if !newest.IsZero() {
		desc += "\n" + strs.T("last_updated_label") + ": " + newest.UTC().Format("2006-01-02 15:04")
	}
	cal.SetDescription(desc)
	cal.SetXWRCalDesc(desc)
	if tz != "" && tz != "Local" && tz != "UTC" {
		cal.SetXWRTimezone(tz)
	}
}

// icalImage returns the event's image URL and type: own image (JPEG
// variant), an approved fediverse photo (#2034), else the generated banner.
// Federated events have no banner of ours.
func icalImage(domain string, e Event) (string, string) {
	switch {
	case strings.HasPrefix(e.ImageURL, "https://"):
		return e.ImageURL, imageMediaType(e.ImageURL)
	case strings.HasPrefix(e.ImageURL, "/"):
		return "https://" + domain + e.ImageURL + "?format=jpeg", "image/jpeg"
	case e.RemoteImageURL != "":
		return e.RemoteImageURL, imageMediaType(e.RemoteImageURL)
	case e.ID > 0 && !e.federated:
		return fmt.Sprintf("https://%s/api/v1/event-banner/%d?format=jpeg", domain, e.ID), "image/jpeg"
	}
	return "", ""
}

func (b icalBuilder) addExtras(vevent *ics.VEvent, e Event) {
	if u, mt := icalImage(b.domain, e); u != "" {
		vevent.AddProperty(ics.ComponentProperty("IMAGE"), u,
			ics.WithValue("URI"),
			&ics.KeyValues{Key: "DISPLAY", Value: []string{"BADGE", "FULLSIZE"}},
			&ics.KeyValues{Key: "FMTTYPE", Value: []string{mt}})
	}
	if c := icalColor(e.Tags); c != "" {
		vevent.SetProperty(ics.ComponentProperty("COLOR"), c)
	}
	if e.OrganizationID != nil && !e.federated {
		if o, ok := b.orgs[*e.OrganizationID]; ok && o.Name != "" {
			// Name and public org page only; contact emails stay private.
			vevent.SetProperty(ics.ComponentPropertyOrganizer,
				fmt.Sprintf("https://%s/org/%s", b.domain, effectiveSlug(o)), ics.WithCN(o.Name))
		}
	}
}

// icalColor maps the colour of the event's first home-page tag (vocabulary
// order) to the nearest CSS colour name; "" when none is close.
func icalColor(tags []string) string {
	for _, t := range loadTagVocab() {
		if t.Emoji == "" || t.Color == "" || !slices.Contains(tags, t.Slug) {
			continue
		}
		return nearestCSSColor(t.Color)
	}
	return ""
}

// cssColors is a subset of the CSS3 named colours, enough to name a tag
// colour roughly; COLOR (RFC 7986) takes a name, not hex.
var cssColors = []struct {
	name    string
	r, g, b int
}{
	{"black", 0, 0, 0}, {"dimgray", 105, 105, 105}, {"gray", 128, 128, 128}, {"silver", 192, 192, 192},
	{"white", 255, 255, 255}, {"maroon", 128, 0, 0}, {"darkred", 139, 0, 0}, {"firebrick", 178, 34, 34},
	{"crimson", 220, 20, 60}, {"red", 255, 0, 0}, {"tomato", 255, 99, 71}, {"coral", 255, 127, 80},
	{"salmon", 250, 128, 114}, {"orangered", 255, 69, 0}, {"darkorange", 255, 140, 0}, {"orange", 255, 165, 0},
	{"goldenrod", 218, 165, 32}, {"gold", 255, 215, 0}, {"yellow", 255, 255, 0}, {"khaki", 240, 230, 140},
	{"olive", 128, 128, 0}, {"olivedrab", 107, 142, 35}, {"yellowgreen", 154, 205, 50}, {"lime", 0, 255, 0},
	{"limegreen", 50, 205, 50}, {"lightgreen", 144, 238, 144}, {"green", 0, 128, 0}, {"forestgreen", 34, 139, 34},
	{"darkgreen", 0, 100, 0}, {"seagreen", 46, 139, 87}, {"mediumseagreen", 60, 179, 113}, {"teal", 0, 128, 128},
	{"darkcyan", 0, 139, 139}, {"lightseagreen", 32, 178, 170}, {"turquoise", 64, 224, 208}, {"cyan", 0, 255, 255},
	{"skyblue", 135, 206, 235}, {"deepskyblue", 0, 191, 255}, {"steelblue", 70, 130, 180}, {"dodgerblue", 30, 144, 255},
	{"royalblue", 65, 105, 225}, {"blue", 0, 0, 255}, {"mediumblue", 0, 0, 205}, {"navy", 0, 0, 128},
	{"slateblue", 106, 90, 205}, {"indigo", 75, 0, 130}, {"purple", 128, 0, 128}, {"darkviolet", 148, 0, 211},
	{"mediumorchid", 186, 85, 211}, {"orchid", 218, 112, 214}, {"violet", 238, 130, 238}, {"magenta", 255, 0, 255},
	{"deeppink", 255, 20, 147}, {"hotpink", 255, 105, 180}, {"pink", 255, 192, 203}, {"brown", 165, 42, 42},
	{"sienna", 160, 82, 45}, {"chocolate", 210, 105, 30}, {"peru", 205, 133, 63}, {"tan", 210, 180, 140},
}

// nearestCSSColor names a #rgb/#rrggbb colour; "" when unparseable or no
// listed name is reasonably close.
func nearestCSSColor(hex string) string {
	h := strings.TrimPrefix(strings.TrimSpace(hex), "#")
	if len(h) == 3 {
		h = string([]byte{h[0], h[0], h[1], h[1], h[2], h[2]})
	}
	if len(h) != 6 {
		return ""
	}
	v, err := strconv.ParseUint(h, 16, 32)
	if err != nil {
		return ""
	}
	r, g, b := int(v>>16), int(v>>8&0xff), int(v&0xff)
	best, bestD := "", math.MaxFloat64
	for _, c := range cssColors {
		dr, dg, db := float64(r-c.r), float64(g-c.g), float64(b-c.b)
		if d := math.Sqrt(dr*dr + dg*dg + db*db); d < bestD {
			best, bestD = c.name, d
		}
	}
	if bestD > 60 {
		return ""
	}
	return best
}
