package main

import (
	"database/sql"
	"errors"
	"fmt"
	"html"
	"html/template"
	"net/http"
	"regexp"
	"strconv"
	"strings"
	"time"

	"github.com/ademant/dansal/internal/logging"
)

type EventData struct {
	Event             Event
	DanceLinks        []DanceLink // #2230: dance styles with their public pages
	Org               *Organization
	OrgSlug           string
	TagMap            map[string]Tag
	ContactPosts      []ContactPost
	CanManageBoard    bool
	BoardPosted       bool
	BoardTelegramURL  string
	BoardContacted    bool
	BoardContactTgURL string
	BoardError        string
	BoardErrorMsg     string // detailed message from the API, when available (#973); falls back to BoardError's i18n key otherwise
	BoardErrorID      string // error_id to quote when reporting the problem (#985)
	BoardErrorField   string // #2217: the refused post field, marked in the form
	BoardErrorCode    string
	BookingOK         bool
	BookingError      string
	BookingErrorMsg   string
	BookingErrorID    string
	UserOrgs          []Organization
	// GeoToken (#1314) gates the public geocode-search proxy used by the
	// board-post form's location search — a stateless HMAC'd timestamp
	// (newFormToken/validGeoToken, formguard.go), distinct from the form's
	// one-time token: that one is consumed by the real board-post submission,
	// but a visitor can fire several location lookups first, so its token
	// must not be invalidated by being used.
	GeoToken string
	// FediBoosts/FediLikes (#2041): fediverse boosts and favourites of the
	// event's post; counts only.
	FediBoosts int
	FediLikes  int
	PrevEvent  *Event
	NextEvent  *Event
	// NextDate (#2228): the date to go to from a past event's page.
	NextDate *Event
	// Board session prefill (#1047): populated from dsw_board cookie when valid.
	BoardSessionEmail    string
	BoardSessionNickname string
	// SeriesImageURL and SeriesImageAIGenerated carry the series banner for OGImage,
	// JSON-LD fallback, and hero display when the event has no own image (#1072).
	SeriesImageURL         string
	SeriesImageAIGenerated bool
	// TimetableHistory (#1176) is the timetable's change journal, newest
	// first; empty when the event has no timetable or no saves yet.
	TimetableHistory []TimetableHistoryEntry
	// DefaultDescription (#1290) is the auto-composed description used when
	// Event.Description is empty — from the event's type (tags), its
	// dances' own descriptions, and its pricing. "" when Event.Description
	// is already set, or when nothing could be composed (untagged event, no
	// dances, no pricing). event.html uses this same value for both the
	// JSON-LD description and the visible "Description" section, so a
	// crawler and a human visitor always see identical text.
	DefaultDescription string
	// OrgUpcomingCount/VenueUpcomingCount/ShowOrgUpcoming/ShowVenueUpcoming
	// (#1469): "N upcoming events by this organiser/venue" hints shown on a
	// past event's page, visitors included. Only ever populated when the
	// event has actually ended (loadEventPageData skips the fetch
	// entirely otherwise). ShowVenueUpcoming is false when the venue's
	// upcoming events are exactly the organiser's.
	OrgUpcomingCount   int
	VenueUpcomingCount int
	ShowOrgUpcoming    bool
	ShowVenueUpcoming  bool
	// NoIndex (#1934): the event started more than staleEventMonths ago, so
	// the page carries noindex,follow (meta tag + X-Robots-Tag header).
	NoIndex bool
	// OrgFallback (#1936): city-level Place for the JSON-LD of an event
	// without a location; nil when not safe (see orgFallbackPlace).
	OrgFallback *OrgFallbackPlace
}

func federatedEventHandler(db *sql.DB) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		id, ok := intPathValueOr404(w, r, "id")
		if !ok {
			return
		}
		rows, err := db.QueryContext(r.Context(),
			"SELECT url FROM federated_events WHERE id = ? AND NOT EXISTS (SELECT 1 FROM remote_instances ri WHERE ri.blocked = 1 AND federated_events.actor_id LIKE 'https://' || ri.host || '/%')", id)
		if err != nil {
			http.NotFound(w, r)
			return
		}
		defer rows.Close()
		if !rows.Next() {
			http.NotFound(w, r)
			return
		}
		var eventURL string
		if err := rows.Scan(&eventURL); err != nil {
			logHTTPError(w, r, err, "could not read federated event URL", http.StatusInternalServerError)
			return
		}
		// Defense-in-depth (#1000): apObjectToFederatedEvent already drops
		// unsafe URLs at ingest, but re-validate here too in case a row was
		// written before that check existed.
		if eventURL == "" || validateAPURL(eventURL) != nil {
			http.NotFound(w, r)
			return
		}
		http.Redirect(w, r, eventURL, http.StatusFound)
	}
}

// legacyGancioRedirect 301s an unsupported Gancio-era URL pattern to target.
// dansal's IDs/slugs don't correspond 1:1 to Gancio's (different DB), so we
// can't resolve these to a specific equivalent page — a permanent redirect
// to the closest generic target still transfers SEO signal, unlike letting
// the request silently fall through to "/" with a 200 (issue #823).
func legacyGancioRedirect(target string) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		http.Redirect(w, r, target, http.StatusMovedPermanently)
	}
}

// legacyGancioGone is used for old Gancio routes whose identifiers belonged to
// a different database and therefore cannot be mapped reliably. A permanent
// redirect to the homepage is a crawler soft-404 and sends visitors somewhere
// unrelated; 410 lets both clients stop retrying the dead URL (#1433).
// Only /media/ still uses it; page routes go through legacyGoneHandler,
// which adds suggestions for browsers (#1661).
func legacyGancioGone(w http.ResponseWriter, r *http.Request) {
	htmlError(w, r, http.StatusGone)
}

func eventHandler(cfg *Config, db *sql.DB, tmpls *Templates, client *DansalClient, i18n *I18n) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		idStr := r.PathValue("id")
		// #1457: some crawlers resolve the geo: navigation link (event.html)
		// as if it were relative, requesting /events/geo:lat,lon -- a 410
		// drains their retry queue faster than a plain 404 would.
		if strings.HasPrefix(idStr, "geo:") {
			htmlError(w, r, http.StatusGone)
			return
		}
		id, err := strconv.Atoi(idStr)
		if err != nil {
			http.NotFound(w, r)
			return
		}

		// #1471: the common case of a fan-out burst (~1000 fediverse
		// instances fetching the same just-federated object within 1-2
		// minutes) is served from the coalesced+cached fast path before
		// ever touching fetchEventWithFallback below — concurrent misses
		// for the same id share one GetEvent/GetOrganization/Note-build via
		// singleflight. "Not cacheable" covers only the rare edge cases
		// (an ID that was never allocated, possibly redirected elsewhere;
		// a genuine upstream error) — those fall through to the unchanged
		// logic below, which also now populates the cache so a repeat of
		// the same edge case within the TTL is cheap too.
		if negotiateAP(w, r) {
			if entry, cacheable := getAPEventResponse(cfg, client, id); cacheable {
				serveAPEventEntry(w, r, entry)
				return
			}
		}

		event, err := fetchEventWithFallback(r, client, id)
		if err != nil {
			if errors.Is(err, errNotFound) || errors.Is(err, errExpired) {
				// AP clients don't follow 301 for object IDs — respond with
				// 410 + Tombstone for confirmed-gone events; 404 for IDs that
				// were never allocated (above the high-water mark).
				if isAPRequest(r) && errors.Is(err, errExpired) {
					entry := buildAPTombstoneEntry(cfg, id)
					apEventCache.Store(id, entry)
					serveAPEventEntry(w, r, entry)
					return
				}
				if redir, rerr := client.GetEntityRedirect(r.Context(), "event", id); rerr == nil {
					http.Redirect(w, r, fmt.Sprintf("/events/%d", redir.NewID), http.StatusMovedPermanently)
					return
				}
				if errors.Is(err, errExpired) {
					htmlError(w, r, http.StatusGone)
				} else {
					http.NotFound(w, r)
				}
			} else {
				logHTTPError(w, r, err, "could not load event", http.StatusBadGateway)
			}
			return
		}

		// ActivityPub: serve the event as a Note when requested by an AP client.
		// Conditional GET is safe here — AP JSON carries no CSP nonce.
		if isAPRequest(r) {
			entry := buildAPNoteEntry(r.Context(), cfg, client, event)
			apEventCache.Store(id, entry)
			serveAPEventEntry(w, r, entry)
			return
		}

		su := getSessionUser(r)

		epd := loadEventPageData(r, client, event, su)
		canManage := eventCanManage(su, event, epd.members)

		// One-time flash (#985): the redirect after a board/booking form
		// submission carries only an opaque ?msg=<token>; flashTake reads and
		// deletes the payload in one shot, so reopening the same URL later
		// (bookmark, history, a shared link) renders a clean page instead of
		// the banner forever.
		flash := flashTake(r.URL.Query().Get("msg"))

		lang := i18n.detectLang(r)
		pageTitle := eventPageTitle(event, lang)

		// Board session prefill (#1047): fetch email/nickname from dsw_board cookie.
		var bsEmail, bsNickname string
		if bsToken := getBoardSessionToken(r); bsToken != "" && getSessionUser(r) == nil {
			if info, err := client.GetBoardSessionMe(r.Context(), bsToken); err == nil {
				bsEmail = info.Email
				bsNickname = info.Nickname
			}
		}

		// #1290: only composed when the event has no description of its
		// own — loadEventPageData already skipped fetching danceDescByName
		// in that same case, so this is a pure computation, no extra I/O.
		var defaultDesc string
		if event.Description == "" {
			defaultDesc = defaultEventDescription(i18n.Strings(lang), lang, event, epd.danceDescByName)
		}

		noIndex := eventIsStale(event, time.Now())
		fediBoosts, fediLikes := eventReactionCounts(db, event.ID)                        // #2041
		evDances := danceLinks(r.Context(), client, i18n.Strings(lang), event.DanceNames) // #2230
		td := tmplData(r, cfg, i18n, pageTitle, EventData{
			Event:                  event,
			DanceLinks:             evDances,
			Org:                    epd.org,
			OrgSlug:                epd.slug,
			TagMap:                 epd.tagMap,
			ContactPosts:           epd.posts,
			CanManageBoard:         canManage,
			BoardPosted:            flash.BoardPosted,
			DefaultDescription:     defaultDesc,
			BoardTelegramURL:       flash.BoardTelegramURL,
			BoardContacted:         flash.BoardContacted,
			BoardContactTgURL:      flash.BoardContactTgURL,
			BoardError:             flash.BoardError,
			BoardErrorMsg:          flash.BoardErrorMsg,
			BoardErrorID:           flash.BoardErrorID,
			BoardErrorField:        flash.BoardErrorField,
			BoardErrorCode:         flash.BoardErrorCode,
			BookingOK:              flash.BookingOK,
			BookingError:           flash.BookingError,
			BookingErrorMsg:        flash.BookingErrorMsg,
			BookingErrorID:         flash.BookingErrorID,
			UserOrgs:               epd.userOrgs,
			GeoToken:               newFormToken(),
			PrevEvent:              epd.prevEvent,
			FediBoosts:             fediBoosts,
			FediLikes:              fediLikes,
			NextEvent:              epd.nextEvent,
			NextDate:               epd.nextDate,
			BoardSessionEmail:      bsEmail,
			BoardSessionNickname:   bsNickname,
			SeriesImageURL:         epd.seriesImageURL,
			SeriesImageAIGenerated: epd.seriesImageAIGenerated,
			TimetableHistory:       epd.timetableHistory,
			OrgUpcomingCount:       epd.orgUpcomingCount,
			VenueUpcomingCount:     epd.venueUpcomingCount,
			ShowOrgUpcoming:        epd.showOrgUpcoming,
			ShowVenueUpcoming:      epd.showVenueUpcoming,
			NoIndex:                noIndex,
			OrgFallback: orgFallbackPlace(event, epd.org, func() ([]Location, error) {
				locs, err := client.GetLocations(r.Context())
				if err != nil {
					logging.Errorf("event %d: locations for the JSON-LD title guard: %v", event.ID, err)
				}
				return locs, err
			}),
		})
		if noIndex && !cfg.NoIndex { // instance-wide noindex,nofollow (#1940) wins
			w.Header().Set("X-Robots-Tag", "noindex, follow")
		}
		// OGImage: use JPEG variant so WhatsApp/Facebook/some messengers can
		// render it (#1721). Without an own image the generated banner is used
		// (#1897): series or org banner, else a plain per-event canvas.
		ogImg := event.ImageURL
		switch {
		case ogImg != "":
			ogImg += "?format=jpeg"
		case event.RemoteImageURL != "": // #2034: absolute, as is
			ogImg = event.RemoteImageURL
			if event.RemoteImageAlt != "" {
				td.OGImageAlt = event.RemoteImageAlt
			}
		default:
			ogImg = fmt.Sprintf("/api/v1/event-banner/%d?format=jpeg", event.ID)
		}
		if td.OGImageAlt == "" {
			td.OGImageAlt = event.Title
		}
		td.OGType = "article"
		td.OGLocale = ogLocale(lang)
		// #2227: a short description gets the dance styles and a generic tail.
		evStrs := i18n.Strings(lang)
		var evStyles []string
		for _, d := range evDances {
			evStyles = append(evStyles, d.Name)
		}
		renderPage(w, cfg, tmpls.page(r, "event"), td, padDescription(eventMetaDesc(event, epd.posts, lang), strings.Join(evStyles, ", "), evStrs.T("seo_tail_event")), ogImg)
	}
}

func eventAssignOrgHandler(cfg *Config, client *DansalClient) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		su := getSessionUser(r)
		if su == nil {
			http.Redirect(w, r, "/login", http.StatusSeeOther)
			return
		}
		id, ok := intPathValueOr404(w, r, "id")
		if !ok {
			return
		}
		if err := r.ParseForm(); err != nil {
			logHTTPError(w, r, err, "bad request", http.StatusBadRequest)
			return
		}
		orgID, err := strconv.Atoi(r.FormValue("org_id"))
		if err != nil || orgID == 0 {
			logHTTPError(w, r, err, "invalid org_id", http.StatusBadRequest)
			return
		}
		token := getSessionToken(r)
		members, err := client.GetOrganizationMembers(r.Context(), orgID, token)
		if err != nil {
			logHTTPError(w, r, err, "forbidden", http.StatusForbidden)
			return
		}
		isMember := false
		for _, m := range members {
			if m.UserID == su.ID {
				isMember = true
				break
			}
		}
		if !isMember {
			logHTTPError(w, r, nil, "forbidden", http.StatusForbidden)
			return
		}
		if err := client.AssignEventOrg(r.Context(), id, orgID, token); err != nil {
			logHTTPError(w, r, err, "assign failed", http.StatusBadGateway)
			return
		}
		http.Redirect(w, r, fmt.Sprintf("/events/%d", id), http.StatusSeeOther)
	}
}

func impressumHandler(cfg *Config, tmpls *Templates, i18n *I18n) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		lang := i18n.detectLang(r)
		var body template.HTML
		// #1464: shares LegalMarkdownTextHTML's GFM-enabled renderer with
		// privacy/terms instead of duplicating a goldmark.Convert call here.
		if text := siteCfg.ImpressumText(lang); text != "" {
			body = LegalMarkdownTextHTML("impressum", text)
		} else if md := LegalMarkdownHTML(cfg.LegalDir, "impressum"); md != "" {
			body = md
		} else {
			body = cfg.pagesContent.ImpressumHTML(lang)
		}
		if body == "" {
			http.NotFound(w, r)
			return
		}
		title := i18n.T(r, "nav_impressum")
		renderTemplate(w, tmpls.impressum, tmplData(r, cfg, i18n, title, body))
	}
}

// guideHandler serves the newcomer guide (#2006): Markdown written and
// reviewed by the instance's editors in webmin (site_settings guide_<lang>),
// so every instance — balfolk or another dance community — writes its own.
// No shipped default: without text the page is a 404 and not linked. The
// title is the text's first "# " heading, the description its first
// paragraph. A language without its own text shows the fallback text. The
// canonical is the bare path, except for a text in another language than
// the default, which is a page of its own (#2226).
func guideHandler(cfg *Config, tmpls *Templates, i18n *I18n) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		lang := i18n.detectLang(r)
		text, textLang := siteCfg.LegalPageTextLang("guide", lang)
		if text == "" {
			http.NotFound(w, r)
			return
		}
		title, desc := guideTitleAndDescription(text)
		if title == "" {
			title = i18n.T(r, "nav_guide")
		}
		td := tmplData(r, cfg, i18n, title, LegalMarkdownTextHTML("guide", text))
		td.MetaDescription = metaDesc(desc, metaDescMaxLen)
		// #2226: one indexed version; only a guide text in another language
		// than the default is a page of its own.
		if textLang != i18n.DefaultLang {
			td.CanonicalURL += "?lang=" + textLang
		}
		renderTemplate(w, tmpls.impressum, td)
	}
}

// guideTitleAndDescription takes the first level-1 heading and the first
// plain paragraph of a Markdown text, with inline markup removed.
func guideTitleAndDescription(md string) (title, desc string) {
	plain := strings.NewReplacer("**", "", "__", "", "*", "", "`", "").Replace
	for _, block := range strings.Split(strings.ReplaceAll(md, "\r\n", "\n"), "\n\n") {
		block = strings.TrimSpace(block)
		switch {
		case block == "":
		case strings.HasPrefix(block, "# "):
			if title == "" {
				title = plain(strings.TrimSpace(strings.TrimPrefix(strings.SplitN(block, "\n", 2)[0], "# ")))
			}
		case strings.HasPrefix(block, "#"), strings.HasPrefix(block, "-"), strings.HasPrefix(block, "* "),
			strings.HasPrefix(block, ">"), strings.HasPrefix(block, "|"), strings.HasPrefix(block, "1."):
		default:
			if desc == "" {
				desc = plain(mdLinkRe.ReplaceAllString(strings.Join(strings.Fields(block), " "), "$1"))
			}
		}
		if title != "" && desc != "" {
			break
		}
	}
	return title, desc
}

var mdLinkRe = regexp.MustCompile(`\[([^\]]*)\]\([^)]*\)`)

func legalPageHandler(cfg *Config, tmpls *Templates, i18n *I18n, file, titleKey string) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		body := LegalMarkdownTextHTML(file, siteCfg.LegalPageText(file, i18n.detectLang(r)))
		if body == "" {
			body = LegalMarkdownHTML(cfg.LegalDir, file)
		}
		if body == "" {
			http.NotFound(w, r)
			return
		}
		// #2220: what the product itself sends, below the operator's text.
		if file == "privacy" {
			body += template.HTML(`<p class="legal-tech-note">` + html.EscapeString(i18n.T(r, "privacy_form_blocked")) + `</p>`)
		}
		title := i18n.T(r, titleKey)
		renderTemplate(w, tmpls.impressum, tmplData(r, cfg, i18n, title, body))
	}
}
