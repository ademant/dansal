package main

import (
	"encoding/json"
	"errors"
	"fmt"
	"github.com/ademant/dansal/internal/logging"
	"html/template"
	"io"
	"net/http"
	"net/url"
	"slices"
	"strconv"
	"strings"
)

type SuggestPageData struct {
	HintSMTP      bool // SMTP configured → show email verification hint
	PreviewEvents []PreviewEvent
	PreviewJSON   []string
	Error         string
	GroupedTags   []TagGroup
	FormToken     string
	// GeoToken (#1314) gates the public geocode-search proxy — a stateless
	// HMAC'd timestamp (newFormToken/validGeoToken, formguard.go), distinct
	// from FormToken above: that one is a one-time token consumed by the
	// real wizard submission, but this page's location-search widget can
	// fire several lookups before that submission happens, so its token
	// must not be invalidated by being used. Unlike FormToken it's set
	// unconditionally, including in ManageToken mode — the location search
	// widget works there too.
	GeoToken string
	Dances   []Dance
	// ManageToken/PrefillJSON/PrefillTags/PrefillDanceIDs are set when the
	// wizard is loaded via the #928 magic link (/events/suggest/manage/{token}),
	// pre-filling the same form instead of a separate simpler edit page.
	ManageToken       string
	ManageEventID     int // the event a manage link edits: blocked-Send reports name it (#2220)
	PrefillJSON       template.JS
	PrefillTags       map[string]bool // set of tags to pre-check in the template
	PrefillDanceIDs   map[int]bool    // set of dance IDs to pre-check in the template
	ExistingImageURL  string          // current event image URL, shown as preview in manage mode
	IsImportMode      bool            // true when returning from import: wizard is pre-filled
	ImportAllPrefills []string        // each imported event as wizPrefill JSON (for picker)
	// CanUploadImageNow is true when the submitter is logged in (#1050): the
	// image can be attached on the initial submit via the standing manage token
	// instead of only after email verification.
	CanUploadImageNow bool
	// IsNextSuggestion/HasLeftInfo/Left/Cap (#1468): set when the visitor
	// arrived via the done page's "suggest another event" button
	// (?next=1[&left=&cap=]). IsNextSuggestion triggers the sessionStorage
	// restore script (events_suggest.html); HasLeftInfo/Left/Cap show the
	// same remaining-count hint the done page showed, when it applied.
	IsNextSuggestion bool
	// NextBlank (#2381): ?next=blank — only the sender's email and name
	// carry over; otherwise ?next=1 carries everything but the date.
	NextBlank   bool
	HasLeftInfo bool
	Left        int
	Cap         int
	// CloneToken/CloneEmailOptional (#2381): the wizard was opened from an
	// expired manage link to suggest that event again on a new date. The
	// token goes back to the API as clone_of, which decides whether the
	// email may stay empty; CloneEmailOptional only drops the form's
	// required marker.
	CloneToken         string
	CloneEmailOptional bool
}

// SuggestLinkData is the page of a manage link that no longer opens the
// wizard (#2381): Expired (the event is over; offer a clone) or unknown.
type SuggestLinkData struct {
	Expired    bool
	EventTitle string
	CloneURL   string
}

type SuggestDoneData struct {
	NeedsReview bool
	// Dates (#2383): the number of dates sent together, 0 for one.
	Dates int

	// ImageUploadError (#1285): set when the suggestion itself went through
	// fine but the attached image could not be uploaded — the submission is
	// not in error, this is just a heads-up.
	ImageUploadError string

	// HasLeftInfo/Left/Cap (#1468): the per-address remaining-suggestion
	// count, carried from the API's SuggestEvent response through the
	// ?left=&cap= redirect params. HasLeftInfo is false when the API
	// omitted them (no email, or SMTP not configured) -- the "suggest
	// another event" button then shows with no hint, per #1468's spec for
	// "no left param".
	HasLeftInfo bool
	Left        int
	Cap         int
	// HasVenueInfo/VenueLeft (#2381/#2382): further open suggestions at the
	// same venue. The "same event" button stays enabled while the venue
	// has room, even with no venue places left.
	HasVenueInfo bool
	VenueLeft    int
}

// SameDisabled reports whether the "same event on another date" button is
// greyed out: no room at the venue, or (without venue info) no places.
func (d SuggestDoneData) SameDisabled() bool {
	if d.HasVenueInfo {
		return d.VenueLeft <= 0
	}
	return d.HasLeftInfo && d.Left <= 0
}

// BlankDisabled reports whether the "another event (blank)" button is
// greyed out: no venue places left.
func (d SuggestDoneData) BlankDisabled() bool { return d.HasLeftInfo && d.Left <= 0 }

type SuggestVerifiedData struct {
	Error string
}

// suggestCanUploadImage reports whether the current visitor may attach an image
// on the initial suggest submit (#1050): only authenticated users, since the
// anonymous flow has no verified identity to attribute the upload to. The image
// itself is always uploaded through the standing manage token, which is only
// returned in the API response the server can see.
func suggestCanUploadImage(r *http.Request) bool {
	return getSessionUser(r) != nil
}

// newSuggestPage returns the parts of the wizard page every render needs
// (#2380): without the dances or the email hint, an error page showed a form
// that could not be filled in properly. The tokens come from tmplData.
func newSuggestPage(r *http.Request, cfg *Config, client *DansalClient) SuggestPageData {
	dances, err := client.GetDances(r.Context())
	if err != nil {
		logging.Errorf("suggest: could not load dances: %v", err)
	}
	return SuggestPageData{
		HintSMTP:          cfg.SMTPHost != "" || cfg.SMTPSendmail != "",
		CanUploadImageNow: suggestCanUploadImage(r),
		Dances:            dances,
	}
}

func suggestPageHandler(cfg *Config, tmpls *Templates, client *DansalClient, i18n *I18n) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		if !suggestAvailable(cfg) {
			http.NotFound(w, r)
			return
		}
		ip := getClientIP(r)
		if tokenThrottle.isBlocked(ip) {
			logging.Warnf("%s ip=%s path=/events/suggest", tokenBlock, ip)
			http.Error(w, i18n.T(r, "form_token_cap_error"), http.StatusTooManyRequests)
			return
		}
		applyEmailBackpressure(r.Context(), globalEmailSendRate, w)
		if r.Context().Err() != nil {
			return
		}
		tok := issueFormToken(ip)
		if tok == "" {
			http.Error(w, i18n.T(r, "form_token_cap_error"), http.StatusServiceUnavailable)
			return
		}
		tokenThrottle.record(ip)
		data := newSuggestPage(r, cfg, client)
		data.FormToken = tok
		// #1468: "suggest another event" lands here with ?next=1, optionally
		// carrying the same remaining-count hint shown on the done page
		// (left/cap — small, non-identifying integers, unlike the manage
		// token, so passing them in the URL doesn't repeat that mistake).
		// The actual form-field prefill comes from sessionStorage client-side
		// (events_suggest.html), not from here — nothing else server-side
		// needs to change for ?next=1 itself.
		if next := r.URL.Query().Get("next"); next == "1" || next == "blank" {
			data.IsNextSuggestion = true
			data.NextBlank = next == "blank"
			if left, err := strconv.Atoi(r.URL.Query().Get("left")); err == nil {
				if cap, err2 := strconv.Atoi(r.URL.Query().Get("cap")); err2 == nil {
					data.HasLeftInfo = true
					data.Left = left
					data.Cap = cap
				}
			}
		}
		title := i18n.T(r, "suggest_event_title")
		renderTemplate(w, tmpls.suggestEvent, tmplData(r, cfg, i18n, title, data))
	}
}

func suggestPreviewHandler(cfg *Config, tmpls *Templates, client *DansalClient, i18n *I18n) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		if !suggestAvailable(cfg) {
			http.NotFound(w, r)
			return
		}
		ip := getClientIP(r)
		key := ip + "|" + r.UserAgent()
		if publicThrottle.isBlocked(key) {
			logging.Warnf("%s ip=%s path=%s", publicBlock, ip, r.URL.Path)
			title := i18n.T(r, "suggest_event_title")
			data := newSuggestPage(r, cfg, client)
			data.Error = i18n.T(r, "suggest_error_rate_limit")
			renderTemplate(w, tmpls.suggestEvent, tmplData(r, cfg, i18n, title, data))
			return
		}
		publicThrottle.record(key)

		events, err := client.SuggestEventPreview(r.Context(), r.Body, r.Header.Get("Content-Type"))
		if err != nil {
			title := i18n.T(r, "suggest_event_title")
			data := newSuggestPage(r, cfg, client)
			data.Error = i18n.T(r, "suggest_error_parse")
			renderTemplate(w, tmpls.suggestEvent, tmplData(r, cfg, i18n, title, data))
			return
		}

		// Convert each parsed event to wizPrefill format for the wizard.
		prefills := make([]wizPrefill, len(events))
		for i, e := range events {
			pf := wizPrefill{
				Title:       e.Title,
				Description: e.Description,
				URL:         e.URL,
				StartTime:   e.StartTime,
				EndTime:     e.EndTime,
				Tags:        e.Tags,
				Location:    e.Location.Location,
				Town:        e.Location.Town,
				Country:     e.Location.Country,
				Address:     e.Location.Address,
				Zipcode:     e.Location.Zipcode,
				Pricing:     e.Pricing,
			}
			if e.Location.Latitude != nil {
				pf.Lat = strconv.FormatFloat(*e.Location.Latitude, 'f', 7, 64)
			}
			if e.Location.Longitude != nil {
				pf.Lon = strconv.FormatFloat(*e.Location.Longitude, 'f', 7, 64)
			}
			prefills[i] = pf
		}

		importAllPrefills := make([]string, len(prefills))
		for i, pf := range prefills {
			if b, err := json.Marshal(pf); err == nil {
				importAllPrefills[i] = string(b)
			} else {
				logging.Errorf("could not marshal import prefill: %v", err)
			}
		}

		var prefillJSON template.JS
		prefillTags := make(map[string]bool)
		if len(prefills) > 0 {
			if b, err := json.Marshal(prefills[0]); err == nil {
				prefillJSON = template.JS(b)
			} else {
				logging.Errorf("could not marshal prefill JSON: %v", err)
			}
			for _, t := range prefills[0].Tags {
				prefillTags[t] = true
			}
		}

		title := i18n.T(r, "suggest_event_title")
		data := newSuggestPage(r, cfg, client)
		data.PreviewEvents = events
		data.IsImportMode = true
		data.PrefillJSON = prefillJSON
		data.PrefillTags = prefillTags
		data.ImportAllPrefills = importAllPrefills
		renderTemplate(w, tmpls.suggestEvent, tmplData(r, cfg, i18n, title, data))
	}
}

// trimmedNonEmpty trims each string in vals and drops any that become empty.
func trimmedNonEmpty(vals []string) []string {
	out := make([]string, 0, len(vals))
	for _, v := range vals {
		if v = strings.TrimSpace(v); v != "" {
			out = append(out, v)
		}
	}
	return out
}

// suggestError re-renders the suggest form with an error message. Shared by
// the throttle, pending, captcha, link, and submit-failure paths — each used
// to repeat the same 8-line template block.
// suggestError re-renders the wizard with the error message and (#1467)
// everything the visitor already entered, read back from the just-rejected
// POST's own r.Form — every suggestSubmitHandler rejection path (pending
// lock, captcha, links, rate limit, the API call itself) calls this after
// guardFormSubmit has parsed the form, so r.Form is always populated here.
func suggestError(w http.ResponseWriter, r *http.Request, cfg *Config, tmpls *Templates, client *DansalClient, i18n *I18n, errMsg string) {
	data := newSuggestPage(r, cfg, client)
	data.Error = errMsg
	// #2381: a rejected clone stays a clone. The API decides about the
	// email again; the marker only follows the last answer.
	data.CloneToken = r.FormValue("clone_of")
	data.CloneEmailOptional = data.CloneToken != "" && r.FormValue("clone_email_optional") == "1"
	renderSuggestInput(w, r, cfg, tmpls, i18n, data)
}

// renderSuggestInput renders the wizard with what the visitor entered, read
// back from the just-rejected POST; r's form must be parsed.
func renderSuggestInput(w http.ResponseWriter, r *http.Request, cfg *Config, tmpls *Templates, i18n *I18n, data SuggestPageData) {
	pf := wizPrefillFromForm(r)
	prefillJSON := template.JS("{}")
	if b, merr := json.Marshal(pf); merr == nil {
		prefillJSON = template.JS(b)
	} else {
		logging.Errorf("could not marshal error-prefill JSON: %v", merr)
	}
	prefillTags := make(map[string]bool)
	for _, t := range pf.Tags {
		prefillTags[t] = true
	}
	prefillDanceIDs := make(map[int]bool)
	for _, id := range pf.DanceIDs {
		prefillDanceIDs[id] = true
	}

	title := i18n.T(r, "suggest_event_title")
	data.PrefillJSON = prefillJSON
	data.PrefillTags = prefillTags
	data.PrefillDanceIDs = prefillDanceIDs
	renderTemplate(w, tmpls.suggestEvent, tmplData(r, cfg, i18n, title, data))
}

func suggestSubmitHandler(cfg *Config, tmpls *Templates, client *DansalClient, i18n *I18n) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		if !suggestAvailable(cfg) {
			http.NotFound(w, r)
			return
		}
		ip := getClientIP(r)
		// #1467: parsed before the rate-limit check (rather than leaving it
		// to guardFormSubmit, below) so every rejection path -- including
		// this one -- has r.Form available for suggestError's prefill.
		// Calling ParseForm again inside guardFormSubmit is a harmless no-op
		// once it has already succeeded once. A logged-in visitor's form is
		// multipart (the image, #1050), which ParseForm leaves unread: the
		// token was missing and the send dropped (found with #2383).
		parse := r.ParseForm
		if strings.HasPrefix(r.Header.Get("Content-Type"), "multipart/form-data") {
			parse = func() error { return parseMultipartWithLimit(w, r, maxEventImageMultipartSize) }
		}
		if err := parse(); err != nil {
			logFormReject(r, "PARSE_ERROR", ip, err)
			http.Error(w, "bad request", http.StatusBadRequest)
			return
		}
		key := ip + "|" + r.UserAgent()
		if publicThrottle.isBlocked(key) {
			logging.Warnf("%s ip=%s path=%s", publicBlock, ip, r.URL.Path)
			suggestError(w, r, cfg, tmpls, client, i18n, i18n.T(r, "suggest_error_rate_limit"))
			return
		}

		switch guardFormSubmit(w, r, cfg, ip) {
		case formGuardParseError:
			http.Error(w, "bad request", http.StatusBadRequest)
			return
		case formGuardHoneypot, formGuardBadToken:
			w.WriteHeader(http.StatusAccepted)
			return
		}

		title := r.FormValue("dansal_title")
		startTime := r.FormValue("start_time")
		location := r.FormValue("location")
		// #1467: scoped to this specific event (normalized title + start
		// time + location) rather than a bare "suggest" literal -- the old
		// scope blocked ANY further suggestion from the same visitor for the
		// whole form-token window, not just a resend of the same one.
		pendingScope := suggestPendingScope(title, startTime, location)

		if hasPendingSubmission(ip, r.UserAgent(), pendingScope) {
			logFormReject(r, "PENDING_SUBMISSION", ip, nil)
			suggestError(w, r, cfg, tmpls, client, i18n, i18n.T(r, "suggest_error_pending"))
			return
		}

		description := r.FormValue("description")

		if strings.Contains(title, "http://") || strings.Contains(title, "https://") ||
			strings.Contains(description, "http://") || strings.Contains(description, "https://") {
			suggestError(w, r, cfg, tmpls, client, i18n, i18n.T(r, "suggest_error_links"))
			return
		}

		tags := r.Form["dansal_tags"]
		musicians := peopleFromForm(r, "dansal_musicians")
		instructors := peopleFromForm(r, "dansal_instructors")

		req := SuggestEventReq{
			Title:       title,
			Description: description,
			StartTime:   startTime,
			EndTime:     r.FormValue("end_time"),
			HasBall:     slices.Contains(tags, "bal-folk"),
			HasWorkshop: slices.Contains(tags, "dance-workshop") || slices.Contains(tags, "musician-workshop"),
			HasFestival: slices.Contains(tags, "festival"),
			Tags:        tags,
			DanceIDs:    danceIDsFromForm(r),
			URL:         r.FormValue("url"),
			Food:        formRadio(r, "food"),
			Drink:       formRadio(r, "drink"),
			Location: PreviewLoc{
				Location:  location,
				Town:      r.FormValue("town"),
				Country:   r.FormValue("country"),
				Address:   r.FormValue("address"),
				Zipcode:   r.FormValue("zipcode"),
				Latitude:  parseLatLng(r.FormValue("lat")),
				Longitude: parseLatLng(r.FormValue("lon")),
				OsmID:     parseOsmID(r.FormValue("osm_id")),
				OsmType:   r.FormValue("osm_type"),
			},
			Email:         r.FormValue("email"),
			SuggesterName: strings.TrimSpace(r.FormValue("suggester_name")),
			Phone2:        r.FormValue("dansal_phone2"),
			CloneOf:       r.FormValue("clone_of"),
			Pricing:       pricingFromForm(r),
			ContactName:   strings.TrimSpace(r.FormValue("contact_name")),
			ContactEmail:  strings.TrimSpace(r.FormValue("contact_email")),
			Musicians:     musicians,
			NoLiveMusic:   r.FormValue("dansal_no_live_music") == "1",
			Instructors:   instructors,
			Timetable:     timetableFromForm(r),
		}
		// #2383: further dates make one send of several dates.
		if extra := extraDatesFromForm(r); len(extra) > 0 {
			req.Dates = append([]SuggestDateReq{{StartTime: req.StartTime, EndTime: req.EndTime}}, extra...)
		}

		publicThrottle.record(key)
		setPendingSubmission(ip, r.UserAgent(), pendingScope, stdFormMaxAge(cfg))
		globalEmailSendRate.record()

		result, err := client.SuggestEvent(r.Context(), req, cfg.requestBaseURL(r), getBoardSessionToken(r), getSessionToken(r))
		if err != nil {
			clearPendingSubmission(ip, r.UserAgent(), pendingScope)
			logging.Errorf("dansal-web: suggest submit failed ip_hash=%s err=%v", hashIP(ip), err)
			// #1780: say why when the API rate-limited the submission, instead of
			// the generic failure message (the tests and visitors both need it).
			msgKey := "suggest_error_submit"
			var ae *apiHTTPError
			var vd *SuggestVenueDatesError
			if errors.As(err, &vd) {
				// #2383: a send of several dates over the venue's limit.
				suggestError(w, r, cfg, tmpls, client, i18n, i18n.Strings(i18n.detectLang(r)).TF("suggest_error_venue_dates", vd.VenueRemaining))
				return
			}
			if errors.As(err, &ae) && ae.StatusCode == http.StatusBadRequest && strings.HasPrefix(ae.Field, "dates[") {
				// #2383: the API names the refused date.
				suggestError(w, r, cfg, tmpls, client, i18n, i18n.Strings(i18n.detectLang(r)).TF("suggest_error_date_n", refusedDateLabel(r, cfg, i18n, req.Dates, ae.Field)))
				return
			}
			if errors.As(err, &ae) && ae.StatusCode == http.StatusTooManyRequests {
				// #2382: the per-address venue cap and the per-venue cap
				// say what to do instead.
				switch ae.ErrorCode {
				case "suggest_too_many_venues":
					msgKey = "suggest_error_too_many_venues"
				case "suggest_venue_full":
					msgKey = "suggest_error_venue_full"
				default:
					msgKey = "suggest_error_rate_limit"
				}
			}
			suggestError(w, r, cfg, tmpls, client, i18n, i18n.T(r, msgKey))
			return
		}
		token := result.Token

		// #1050: an authenticated submitter attaches the image right away via
		// the standing manage token returned by the suggest API. The
		// suggestion itself already went through, so an upload failure rides
		// along as a flash (#1285) rather than blocking the redirect.
		var flash FlashMsg
		if suggestCanUploadImage(r) {
			if file, header, ferr := r.FormFile("image"); ferr == nil {
				defer file.Close()
				if token == "" {
					// #2379: the API no longer accepts the session (expired),
					// so it kept the token back; say the image is missing.
					flash = imageUploadErrorFlash("image", errors.New("no manage token"))
				} else if data, rerr := io.ReadAll(file); rerr == nil {
					upload := client.UploadSuggestManageImage
					if len(result.Tokens) > 1 {
						upload = client.UploadSuggestGroupImage // #2383: once for every date
					}
					if uerr := upload(r.Context(), token, data, header.Filename); uerr != nil {
						logging.Errorf("suggest: upload image: %v", uerr)
						flash = imageUploadErrorFlash("image", uerr)
					}
				}
			}
		}

		// #1468: thread the per-address remaining count through so the done
		// page can offer a sized "suggest another event" hint/button. Both
		// are omitted together when the cap doesn't apply (no email, or
		// SMTP not configured) -- the done page then shows no hint at all.
		doneURL := "/events/suggest/done"
		if result.Remaining != nil && result.Limit != nil {
			doneURL += fmt.Sprintf("?left=%d&cap=%d", *result.Remaining, *result.Limit)
			if result.VenueRemaining != nil {
				doneURL += fmt.Sprintf("&vleft=%d", *result.VenueRemaining) // #2381
			}
		}
		if result.Count > 1 { // #2383: "12 dates sent"
			sep := "?"
			if strings.Contains(doneURL, "?") {
				sep = "&"
			}
			doneURL += fmt.Sprintf("%sn=%d", sep, result.Count)
		}

		if flash.ImageUploadError != "" {
			flashRedirect(w, r, doneURL, newErrorID(), flash)
			return
		}
		http.Redirect(w, r, doneURL, http.StatusSeeOther)
	}
}

func suggestDoneHandler(cfg *Config, tmpls *Templates, i18n *I18n) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		title := i18n.T(r, "suggest_done_title")
		flash := flashTake(r.URL.Query().Get("msg"))
		data := SuggestDoneData{
			NeedsReview:      r.URL.Query().Get("review") == "1",
			ImageUploadError: flash.ImageUploadError,
		}
		if left, err := strconv.Atoi(r.URL.Query().Get("left")); err == nil {
			if cap, err2 := strconv.Atoi(r.URL.Query().Get("cap")); err2 == nil {
				data.HasLeftInfo = true
				data.Left = left
				data.Cap = cap
			}
		}
		if vleft, err := strconv.Atoi(r.URL.Query().Get("vleft")); err == nil && data.HasLeftInfo {
			data.HasVenueInfo = true
			data.VenueLeft = vleft
		}
		if n, err := strconv.Atoi(r.URL.Query().Get("n")); err == nil && n > 1 {
			data.Dates = n
		}
		renderTemplate(w, tmpls.suggestDone, tmplData(r, cfg, i18n, title, data))
	}
}

// wizPrefill is the JSON shape embedded into the page for the wizard's
// client-side prefill script (#928 magic-link edit).
type wizPrefill struct {
	Title        string              `json:"title"`
	Description  string              `json:"description"`
	URL          string              `json:"url"`
	StartTime    string              `json:"start_time"`
	EndTime      string              `json:"end_time"`
	Tags         []string            `json:"tags"`
	DanceIDs     []int               `json:"dance_ids,omitempty"`
	Location     string              `json:"location"`
	Town         string              `json:"town"`
	Country      string              `json:"country"`
	Address      string              `json:"address"`
	Zipcode      string              `json:"zipcode"`
	Lat          string              `json:"lat,omitempty"`
	Lon          string              `json:"lon,omitempty"`
	Food         string              `json:"food"`
	Drink        string              `json:"drink"`
	Pricing      *Pricing            `json:"pricing,omitempty"`
	ContactName  string              `json:"contact_name"`
	ContactEmail string              `json:"contact_email"`
	Musicians    []string            `json:"musicians"`
	NoLiveMusic  bool                `json:"no_live_music,omitempty"`
	Instructors  []string            `json:"instructors"`
	Timetable    []TimetableEntryReq `json:"timetable,omitempty"`
	// Email/SuggesterName (#1467) are only populated by wizPrefillFromForm,
	// for re-rendering a rejected submission with what the visitor already
	// entered — the manage-link/import prefills above never need these,
	// since neither edits someone else's own submitter identity.
	Email         string `json:"email,omitempty"`
	SuggesterName string `json:"suggester_name,omitempty"`
	// ExtraDates (#2383): the further dates of a rejected send.
	ExtraDates []SuggestDateReq `json:"extra_dates,omitempty"`
}

// danceIDsFromForm parses the wizard's dance_ids[] checkboxes.
func danceIDsFromForm(r *http.Request) []int {
	var danceIDs []int
	for _, s := range r.Form["dance_ids"] {
		if id, err := strconv.Atoi(s); err == nil {
			danceIDs = append(danceIDs, id)
		}
	}
	return danceIDs
}

// pricingFromForm parses the wizard's pricing_type/pricing_amount/
// pricing_currency/pl_label/pl_amount fields. Shared by suggestSubmitHandler
// (building the API request) and wizPrefillFromForm (#1467, re-rendering a
// rejected submission).
func pricingFromForm(r *http.Request) *Pricing {
	pt := r.FormValue("pricing_type")
	if pt == "" || pt == "none" {
		return nil
	}
	p := &Pricing{Type: pt}
	switch pt {
	case "single", "donation":
		if amt := r.FormValue("pricing_amount"); amt != "" {
			if f, err := strconv.ParseFloat(amt, 64); err == nil {
				p.Amount = f
			}
		}
		p.Currency = strings.TrimSpace(r.FormValue("pricing_currency"))
	case "multiple":
		labels := r.Form["pl_label"]
		amounts := r.Form["pl_amount"]
		for i, lbl := range labels {
			lbl = strings.TrimSpace(lbl)
			if lbl == "" {
				continue
			}
			var amt float64
			if i < len(amounts) {
				if f, err := strconv.ParseFloat(strings.TrimSpace(amounts[i]), 64); err == nil {
					amt = f
				}
			}
			p.Prices = append(p.Prices, Price{Label: lbl, Amount: amt})
		}
		if len(p.Prices) == 0 {
			return nil
		}
	}
	return p
}

// timetableFromForm parses the wizard's tt_start/tt_end/tt_title/tt_desc/
// tt_room/tt_type row fields. Shared by suggestSubmitHandler (building the
// API request) and wizPrefillFromForm (#1467, re-rendering a rejected
// submission).
func timetableFromForm(r *http.Request) []TimetableEntryReq {
	starts := r.Form["tt_start"]
	ends := r.Form["tt_end"]
	titles := r.Form["tt_title"]
	descs := r.Form["tt_desc"]
	rooms := r.Form["tt_room"]
	ttTypes := r.Form["tt_type"]
	var timetable []TimetableEntryReq
	for i, s := range starts {
		s = strings.TrimSpace(s)
		if i >= len(titles) {
			break
		}
		t := strings.TrimSpace(titles[i])
		if s == "" && t == "" {
			continue
		}
		entry := TimetableEntryReq{StartTime: s, Title: t}
		if i < len(ends) {
			entry.EndTime = strings.TrimSpace(ends[i])
		}
		if i < len(descs) {
			entry.Description = strings.TrimSpace(descs[i])
		}
		if i < len(rooms) {
			entry.Room = strings.TrimSpace(rooms[i])
		}
		if i < len(ttTypes) {
			entry.EntryType = ttTypes[i]
		}
		timetable = append(timetable, entry)
	}
	return timetable
}

// wizPrefillFromForm rebuilds a wizPrefill from the submitted form (#1467):
// used by suggestError so a rejected submission (pending lock, captcha,
// links, rate limit, or the API itself) re-renders with everything the
// visitor already entered, instead of a blank wizard.
func wizPrefillFromForm(r *http.Request) wizPrefill {
	return wizPrefill{
		Title:         r.FormValue("dansal_title"),
		Description:   r.FormValue("description"),
		URL:           r.FormValue("url"),
		StartTime:     r.FormValue("start_time"),
		EndTime:       r.FormValue("end_time"),
		Tags:          r.Form["dansal_tags"],
		DanceIDs:      danceIDsFromForm(r),
		Location:      r.FormValue("location"),
		Town:          r.FormValue("town"),
		Country:       r.FormValue("country"),
		Address:       r.FormValue("address"),
		Zipcode:       r.FormValue("zipcode"),
		Lat:           r.FormValue("lat"),
		Lon:           r.FormValue("lon"),
		Food:          formRadio(r, "food"),
		Drink:         formRadio(r, "drink"),
		Pricing:       pricingFromForm(r),
		ContactName:   strings.TrimSpace(r.FormValue("contact_name")),
		ContactEmail:  strings.TrimSpace(r.FormValue("contact_email")),
		Musicians:     peopleFromForm(r, "dansal_musicians"),
		NoLiveMusic:   r.FormValue("dansal_no_live_music") == "1",
		Instructors:   peopleFromForm(r, "dansal_instructors"),
		Timetable:     timetableFromForm(r),
		Email:         r.FormValue("email"),
		SuggesterName: strings.TrimSpace(r.FormValue("suggester_name")),
		ExtraDates:    extraDatesFromForm(r),
	}
}

// extraDatesFromForm reads the wizard's further dates (#2383): the rows'
// extra_start/extra_end pairs, empty rows skipped.
func extraDatesFromForm(r *http.Request) []SuggestDateReq {
	starts, ends := r.Form["extra_start"], r.Form["extra_end"]
	var out []SuggestDateReq
	for i, s := range starts {
		s = strings.TrimSpace(s)
		if s == "" {
			continue
		}
		d := SuggestDateReq{StartTime: s}
		if i < len(ends) {
			d.EndTime = strings.TrimSpace(ends[i])
		}
		out = append(out, d)
	}
	return out
}

// refusedDateLabel is the date the API refused (field "dates[i].start_time"),
// in the site's date format; the index if it can't be read.
func refusedDateLabel(r *http.Request, cfg *Config, i18n *I18n, dates []SuggestDateReq, field string) string {
	idx := strings.TrimSuffix(strings.TrimPrefix(field, "dates["), "].start_time")
	i, err := strconv.Atoi(idx)
	if err != nil || i < 0 || i >= len(dates) {
		return idx
	}
	formatDate := tmplFuncsTime["formatDate"].(func(...string) string)
	return formatDate(i18n.detectLang(r), siteCfg.DateFormat(), dates[i].StartTime)
}

func suggestManagePageHandler(cfg *Config, tmpls *Templates, client *DansalClient, i18n *I18n) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		if !suggestAvailable(cfg) {
			http.NotFound(w, r)
			return
		}
		token := r.PathValue("token")
		ev, err := client.GetSuggestManageEvent(r.Context(), token)
		if err != nil {
			// #2381: never the empty wizard. An expired link of a published
			// event offers to suggest it again; anything else is invalid.
			var exp *SuggestExpiredError
			if errors.As(err, &exp) {
				if r.URL.Query().Get("clone") == "1" {
					renderSuggestClone(w, r, cfg, tmpls, client, i18n, token, exp)
					return
				}
				w.Header().Set("Content-Type", "text/html; charset=utf-8")
				w.WriteHeader(http.StatusGone)
				renderTemplate(w, tmpls.suggestLink, tmplData(r, cfg, i18n, i18n.T(r, "suggest_link_expired_title"), SuggestLinkData{
					Expired: true, EventTitle: exp.Clone.Title, CloneURL: "/events/suggest/manage/" + url.PathEscape(token) + "?clone=1",
				}))
				return
			}
			if !errors.Is(err, errNotFound) && !errors.Is(err, errExpired) {
				logging.Errorf("suggest manage page: %v", err)
			}
			w.Header().Set("Content-Type", "text/html; charset=utf-8")
			w.WriteHeader(http.StatusNotFound)
			renderTemplate(w, tmpls.suggestLink, tmplData(r, cfg, i18n, i18n.T(r, "suggest_link_invalid_title"), SuggestLinkData{}))
			return
		}

		data := newSuggestPage(r, cfg, client)

		// Build a name→ID map so we can pre-check dance checkboxes both
		// server-side (PrefillDanceIDs) and via the JS wizard (pf.DanceIDs).
		// The event API only returns dance names; the form uses IDs.
		prefillDanceIDs := make(map[int]bool)
		if len(ev.DanceNames) > 0 {
			nameToID := make(map[string]int, len(data.Dances))
			for _, d := range data.Dances {
				nameToID[d.Name] = d.ID
			}
			for _, name := range ev.DanceNames {
				if id, ok := nameToID[name]; ok {
					prefillDanceIDs[id] = true
				}
			}
		}

		pf := wizPrefill{
			Title: ev.Title, Description: ev.Description, URL: ev.URL,
			StartTime: ev.StartTime, EndTime: ev.EndTime, Tags: ev.Tags,
			Food: ev.Food, Drink: ev.Drink, Pricing: ev.Pricing,
			ContactName: ev.ContactName, ContactEmail: ev.ContactEmail,
		}
		if ev.Location != nil {
			pf.Location = ev.Location.Location
			pf.Town = ev.Location.Town
			pf.Country = ev.Location.Country
			pf.Address = ev.Location.Address
			pf.Zipcode = ev.Location.Zipcode
		}
		for _, m := range ev.Musicians {
			pf.Musicians = append(pf.Musicians, m.Bandname)
		}
		for _, ins := range ev.Instructors {
			pf.Instructors = append(pf.Instructors, ins.Name)
		}
		for _, te := range ev.Timetable {
			pf.Timetable = append(pf.Timetable, TimetableEntryReq{
				StartTime:   te.StartTime,
				EndTime:     te.EndTime,
				Title:       te.Title,
				Description: te.Description,
				Room:        te.Room,
				EntryType:   te.EntryType,
			})
		}
		for id := range prefillDanceIDs {
			pf.DanceIDs = append(pf.DanceIDs, id)
		}
		b, err := json.Marshal(pf)
		if err != nil {
			logging.Errorf("could not marshal manage prefill: %v", err)
			b = []byte("{}")
		}
		prefillTags := make(map[string]bool, len(pf.Tags))
		for _, t := range pf.Tags {
			prefillTags[t] = true
		}

		title := i18n.T(r, "suggest_event_title")
		data.ManageToken = token
		data.ManageEventID = ev.ID
		data.PrefillJSON = template.JS(b)
		data.PrefillTags = prefillTags
		data.PrefillDanceIDs = prefillDanceIDs
		data.ExistingImageURL = ev.ImageURL
		renderTemplate(w, tmpls.suggestEvent, tmplData(r, cfg, i18n, title, data))
	}
}

// renderSuggestClone opens the wizard pre-filled with an expired link's
// event, date and time empty, sender empty (#2381).
func renderSuggestClone(w http.ResponseWriter, r *http.Request, cfg *Config, tmpls *Templates, client *DansalClient, i18n *I18n, token string, exp *SuggestExpiredError) {
	c := exp.Clone
	data := newSuggestPage(r, cfg, client)
	data.CloneToken = token
	data.CloneEmailOptional = exp.EmailOptional
	pf := wizPrefill{Title: c.Title, Description: c.Description, URL: c.URL, Tags: c.Tags,
		DanceIDs: c.DanceIDs, Musicians: c.Musicians, Instructors: c.Instructors}
	if l := c.Location; l != nil {
		pf.Location, pf.Town, pf.Country, pf.Address, pf.Zipcode = l.Location, l.Town, l.Country, l.Address, l.Zipcode
		if l.Latitude != nil && l.Longitude != nil {
			pf.Lat = strconv.FormatFloat(*l.Latitude, 'f', -1, 64)
			pf.Lon = strconv.FormatFloat(*l.Longitude, 'f', -1, 64)
		}
	}
	b, err := json.Marshal(pf)
	if err != nil {
		b = []byte("{}")
	}
	data.PrefillJSON = template.JS(b)
	data.PrefillTags = map[string]bool{}
	for _, t := range pf.Tags {
		data.PrefillTags[t] = true
	}
	data.PrefillDanceIDs = map[int]bool{}
	for _, id := range pf.DanceIDs {
		data.PrefillDanceIDs[id] = true
	}
	w.Header().Set("Cache-Control", "no-store")
	renderTemplate(w, tmpls.suggestEvent, tmplData(r, cfg, i18n, i18n.T(r, "suggest_event_title"), data))
}

func suggestManageSubmitHandler(cfg *Config, tmpls *Templates, client *DansalClient, i18n *I18n) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		if !suggestAvailable(cfg) {
			http.NotFound(w, r)
			return
		}
		token := r.PathValue("token")
		if err := parseMultipartWithLimit(w, r, maxEventImageMultipartSize); err != nil {
			http.Error(w, "bad request", multipartErrStatus(err))
			return
		}
		if r.FormValue("dansal_phone2") != "" {
			w.WriteHeader(http.StatusAccepted)
			return
		}

		tags := r.Form["dansal_tags"]
		var danceIDs []int
		for _, s := range r.Form["dance_ids"] {
			if id, err := strconv.Atoi(s); err == nil {
				danceIDs = append(danceIDs, id)
			}
		}
		musicians := peopleFromForm(r, "dansal_musicians")
		instructors := peopleFromForm(r, "dansal_instructors")

		starts := r.Form["tt_start"]
		ends := r.Form["tt_end"]
		ttTitles := r.Form["tt_title"]
		descs := r.Form["tt_desc"]
		rooms := r.Form["tt_room"]
		ttTypes := r.Form["tt_type"]
		var timetable []TimetableEntryReq
		for i, s := range starts {
			s = strings.TrimSpace(s)
			if i >= len(ttTitles) {
				break
			}
			t := strings.TrimSpace(ttTitles[i])
			if s == "" && t == "" {
				continue
			}
			entry := TimetableEntryReq{StartTime: s, Title: t}
			if i < len(ends) {
				entry.EndTime = strings.TrimSpace(ends[i])
			}
			if i < len(descs) {
				entry.Description = strings.TrimSpace(descs[i])
			}
			if i < len(rooms) {
				entry.Room = strings.TrimSpace(rooms[i])
			}
			if i < len(ttTypes) {
				entry.EntryType = ttTypes[i]
			}
			timetable = append(timetable, entry)
		}

		var pricing *Pricing
		if pt := r.FormValue("pricing_type"); pt != "" && pt != "none" {
			p := &Pricing{Type: pt}
			switch pt {
			case "single", "donation":
				if amt := r.FormValue("pricing_amount"); amt != "" {
					if f, err2 := strconv.ParseFloat(amt, 64); err2 == nil {
						p.Amount = f
					}
				}
				p.Currency = strings.TrimSpace(r.FormValue("pricing_currency"))
			case "multiple":
				for i, lbl := range r.Form["pl_label"] {
					lbl = strings.TrimSpace(lbl)
					if lbl == "" {
						continue
					}
					var amt float64
					if i < len(r.Form["pl_amount"]) {
						if f, err2 := strconv.ParseFloat(strings.TrimSpace(r.Form["pl_amount"][i]), 64); err2 == nil {
							amt = f
						}
					}
					p.Prices = append(p.Prices, Price{Label: lbl, Amount: amt})
				}
				if len(p.Prices) == 0 {
					p = nil
				}
			}
			pricing = p
		}

		req := SuggestEventReq{
			Title:       r.FormValue("dansal_title"),
			Description: r.FormValue("description"),
			StartTime:   r.FormValue("start_time"),
			EndTime:     r.FormValue("end_time"),
			HasBall:     slices.Contains(tags, "bal-folk"),
			HasWorkshop: slices.Contains(tags, "dance-workshop") || slices.Contains(tags, "musician-workshop"),
			HasFestival: slices.Contains(tags, "festival"),
			Tags:        tags,
			DanceIDs:    danceIDs,
			URL:         r.FormValue("url"),
			Food:        formRadio(r, "food"),
			Drink:       formRadio(r, "drink"),
			Pricing:     pricing,
			Location: PreviewLoc{
				Location: r.FormValue("location"),
				Town:     r.FormValue("town"),
				Country:  r.FormValue("country"),
				Address:  r.FormValue("address"),
				Zipcode:  r.FormValue("zipcode"),
				// #1414: the manage link uses the same venue picker, so carry
				// the picked position/OSM identity like the initial submit does.
				Latitude:  parseLatLng(r.FormValue("lat")),
				Longitude: parseLatLng(r.FormValue("lon")),
				OsmID:     parseOsmID(r.FormValue("osm_id")),
				OsmType:   r.FormValue("osm_type"),
			},
			ContactName:  strings.TrimSpace(r.FormValue("contact_name")),
			ContactEmail: strings.TrimSpace(r.FormValue("contact_email")),
			Musicians:    musicians,
			NoLiveMusic:  r.FormValue("dansal_no_live_music") == "1",
			Instructors:  instructors,
			Timetable:    timetable,
		}

		needsReview, err := client.PatchSuggestManageEvent(r.Context(), token, req)
		if err != nil {
			logging.Errorf("dansal-web: suggest manage patch failed ip_hash=%s err=%v", hashIP(getClientIP(r)), err)
			errKey := "suggest_error_submit"
			if ae, ok := errors.AsType[*apiHTTPError](err); ok && ae.ErrorCode == "start_time_past" {
				errKey = "suggest_date_past" // #1413
			}
			// #2380: keep the visitor's changes; the page used to come back
			// blank and without a geocoder token.
			data := newSuggestPage(r, cfg, client)
			data.Error = i18n.T(r, errKey)
			data.ManageToken = token
			if ev, evErr := client.GetSuggestManageEvent(r.Context(), token); evErr == nil {
				data.ManageEventID = ev.ID
				data.ExistingImageURL = ev.ImageURL
			}
			renderSuggestInput(w, r, cfg, tmpls, i18n, data)
			return
		}
		var flash FlashMsg
		if file, header, ferr := r.FormFile("image"); ferr == nil {
			defer file.Close()
			if data, rerr := io.ReadAll(file); rerr == nil {
				if uerr := client.UploadSuggestManageImage(r.Context(), token, data, header.Filename); uerr != nil {
					logging.Errorf("suggest manage: upload image: %v", uerr)
					flash = imageUploadErrorFlash("image", uerr)
				}
			}
		}
		dest := "/events/suggest/done"
		if needsReview {
			dest += "?review=1"
		}
		if flash.ImageUploadError != "" {
			flashRedirect(w, r, dest, newErrorID(), flash)
			return
		}
		http.Redirect(w, r, dest, http.StatusSeeOther)
	}
}

func suggestVerifyHandler(cfg *Config, tmpls *Templates, client *DansalClient, i18n *I18n) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		token := r.PathValue("token")
		errKey := ""
		if err := client.VerifySuggestion(r.Context(), token); err != nil {
			errKey = "suggest_error_token"
		}
		title := i18n.T(r, "suggest_verified_title")
		renderTemplate(w, tmpls.suggestVerified, tmplData(r, cfg, i18n, title, SuggestVerifiedData{Error: errKey}))
	}
}
