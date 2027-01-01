package main

import (
	"database/sql"
	"encoding/json"
	"fmt"
	"github.com/ademant/dansal/internal/logging"
	"io"
	"net/http"
	"net/url"
	"strings"
	"time"
)

var (
	suggestPreviewRateLimiter *RateLimiter
	suggestRateLimiter        *RateLimiter
)

// initSuggestRateLimiters sets up the anonymous suggestion limiters. limit is
// server.suggest_rate_limit and previewLimit is server.suggest_preview_rate_limit
// (both per client IP per 10 minutes).
func initSuggestRateLimiters(limit, previewLimit int) {
	suggestPreviewRateLimiter = NewRateLimiter(previewLimit, 10*time.Minute)
	suggestRateLimiter = NewRateLimiter(limit, 10*time.Minute)
}

type SuggestRequest struct {
	Title              string                  `json:"title"`
	Description        string                  `json:"description"`
	StartTime          string                  `json:"start_time"`
	EndTime            string                  `json:"end_time"`
	HasBall            bool                    `json:"has_ball"`
	HasWorkshop        bool                    `json:"has_workshop"`
	HasFestival        bool                    `json:"has_festival"`
	WorkshopDifficulty string                  `json:"workshop_difficulty,omitempty"`
	IsCancelled        bool                    `json:"is_cancelled"`
	Tags               []string                `json:"tags"`
	DanceIDs           []int                   `json:"dance_ids,omitempty"`
	URL                string                  `json:"url,omitempty"`
	Food               string                  `json:"food,omitempty"`
	Drink              string                  `json:"drink,omitempty"`
	Location           EventLocationRequest    `json:"location"`
	Email              string                  `json:"email"`
	SuggesterName      string                  `json:"suggester_name,omitempty"`
	Phone2             string                  `json:"phone2"` // honeypot
	Pricing            *Pricing                `json:"pricing,omitempty"`
	ContactName        string                  `json:"contact_name,omitempty"`
	ContactEmail       string                  `json:"contact_email,omitempty"`
	Musicians          []string                `json:"musicians,omitempty"`
	NoLiveMusic        bool                    `json:"no_live_music,omitempty"`
	Instructors        []string                `json:"instructors,omitempty"`
	Timetable          []TimetableEntryRequest `json:"timetable,omitempty"`
	// CloneOf (#2381): the manage token of the published event this
	// suggestion repeats on a new date (expired-link page).
	CloneOf string `json:"clone_of,omitempty"`
}

// SuggestResponse is the POST /api/v1/events/suggest response. Remaining/
// Limit (#1468) are pointers so they're omitted entirely (rather than sent
// as 0) when the per-address cap doesn't apply to this submission. Token is
// only present for an authenticated caller (#2379): an anonymous submitter gets
// the manage link by email alone, so holding it proves access to the mailbox.
type SuggestResponse struct {
	Token string `json:"token,omitempty"`
	// Remaining/Limit count venues (#2382): how many more venues this
	// address can suggest events for, and the cap.
	Remaining *int `json:"remaining,omitempty"`
	Limit     *int `json:"limit,omitempty"`
	// VenueRemaining/VenueLimit: further open suggestions at this
	// suggestion's venue, and the per-venue cap (#2382).
	VenueRemaining *int `json:"venue_remaining,omitempty"`
	VenueLimit     *int `json:"venue_limit,omitempty"`
}

// How a suggestion's manage token reached the submitter
// (events.suggestion_token_via, #2379). Empty = not handed out, or unknown
// (suggestions from before the column existed).
const (
	suggestionTokenViaEmail = "email" // only through the mail to the suggester's address
	suggestionTokenViaAPI   = "api"   // in the response to an authenticated caller
)

// findOrCreateMusicianID resolves a musician by name (case-insensitive),
// creating a new unreviewed record if no match exists. Used by the anonymous
// suggestion flow, which has no authenticated caller to attribute creation to.
func findOrCreateMusicianID(q querier, name string) (int, error) {
	name = strings.TrimSpace(name)
	if name == "" {
		return 0, nil
	}
	var id int
	err := q.QueryRow("SELECT id FROM musicians WHERE bandname = ? COLLATE NOCASE", name).Scan(&id)
	if err == nil {
		return id, nil
	}
	if err != sql.ErrNoRows {
		return 0, err
	}
	err = q.QueryRow("INSERT INTO musicians (bandname) VALUES (?) RETURNING id", name).Scan(&id)
	return id, err
}

// findOrCreateInstructorID mirrors findOrCreateMusicianID for instructors.
func findOrCreateInstructorID(q querier, name string) (int, error) {
	name = strings.TrimSpace(name)
	if name == "" {
		return 0, nil
	}
	var id int
	err := q.QueryRow("SELECT id FROM instructors WHERE name = ? COLLATE NOCASE", name).Scan(&id)
	if err == nil {
		return id, nil
	}
	if err != sql.ErrNoRows {
		return 0, err
	}
	err = q.QueryRow("INSERT INTO instructors (name) VALUES (?) RETURNING id", name).Scan(&id)
	return id, err
}

// POST /api/v1/events/suggest-preview — parse iCal or folkdance-JSON without
// auth or org_id requirement. Accepts either an uploaded file or a "url" form
// field to fetch server-side (via safeClient, which blocks private/loopback/
// link-local addresses to prevent SSRF); the rate limiter above bounds abuse
// of the latter.
func suggestPreviewHandler(w http.ResponseWriter, r *http.Request) {
	ip := getClientIP(r)
	if !suggestPreviewRateLimiter.Allow(ip) {
		http.Error(w, "rate limit exceeded", http.StatusTooManyRequests)
		return
	}
	w.Header().Set("Content-Type", "application/json")

	if err := r.ParseMultipartForm(10 << 20); err != nil {
		writeError(w, "invalid multipart form", http.StatusBadRequest)
		return
	}

	feedType := r.FormValue("type")
	src := FetchSource{Type: feedType}

	var body []byte
	if file, _, err := r.FormFile("file"); err == nil {
		defer file.Close()
		body, err = io.ReadAll(io.LimitReader(file, 10<<20))
		if err != nil {
			writeError(w, "read failed", http.StatusBadRequest)
			return
		}
	} else if rawURL := strings.TrimSpace(r.FormValue("url")); rawURL != "" {
		u, err := url.Parse(rawURL)
		if err != nil || (u.Scheme != "http" && u.Scheme != "https") || u.Host == "" {
			writeError(w, "invalid URL", http.StatusBadRequest)
			return
		}
		src.URL = rawURL
		if feedType == "" && strings.Contains(strings.ToLower(rawURL), ".json") {
			feedType = "json"
		}

		resp, err := getWithRetry(r.Context(), safeClient, rawURL, fetchTypeHeaders(feedType))
		if err != nil {
			writeError(w, "fetch failed", http.StatusBadGateway)
			return
		}
		defer resp.Body.Close()
		if resp.StatusCode < 200 || resp.StatusCode >= 300 {
			writeError(w, fmt.Sprintf("remote returned %d", resp.StatusCode), http.StatusBadGateway)
			return
		}
		body, err = io.ReadAll(io.LimitReader(resp.Body, 10<<20))
		if err != nil {
			writeError(w, "read failed", http.StatusBadGateway)
			return
		}
	} else {
		writeError(w, "file or url is required", http.StatusBadRequest)
		return
	}

	if feedType == "" {
		// #1417: a plain event page (pretix & co.) carries its event as
		// JSON-LD inside HTML — defaulting it to iCal made every such URL
		// fail to parse, in the import tab and for the wizard's date check.
		if looksLikeHTML(body) {
			feedType = "jsonld"
		} else {
			feedType = "ical"
		}
	}
	src.Type = feedType

	reqs, err := parseBodyToRequests(body, src, nil)
	if err != nil {
		writeError(w, err.Error(), http.StatusUnprocessableEntity)
		return
	}
	if reqs == nil {
		reqs = []EventCreateRequest{}
	}
	json.NewEncoder(w).Encode(reqs)
}

// POST /api/v1/events/suggest — submit an anonymous event suggestion.
func suggestHandler(w http.ResponseWriter, r *http.Request) {
	ip := getClientIP(r)
	if !suggestRateLimiter.Allow(ip) {
		http.Error(w, "rate limit exceeded", http.StatusTooManyRequests)
		return
	}

	// Before the body is read: a signed API-key request is verified over it.
	authenticated := callerIsAuthenticated(r)

	body, ok := readBodyOrError(w, r)
	if !ok {
		return
	}

	var req SuggestRequest
	if err := json.Unmarshal(body, &req); err != nil {
		writeError(w, "invalid JSON", http.StatusBadRequest)
		return
	}
	if req.NoLiveMusic && len(req.Musicians) > 0 {
		writeError(w, errNoLiveMusicWithMusicians.Error(), http.StatusBadRequest)
		return
	}

	// Honeypot: silently accept without saving.
	if req.Phone2 != "" {
		w.WriteHeader(http.StatusAccepted)
		return
	}

	if req.Title == "" || req.StartTime == "" {
		writeError(w, "title and start_time are required", http.StatusBadRequest)
		return
	}

	smtpConfigured := smtpEnabled()
	// #2381: a clone from an expired link may skip the email.
	cloneOfID, cloneOK := suggestCloneSource(db, req.CloneOf)
	skipEmail := cloneOK && cloneSkipsEmail(db, cloneOfID, time.Now())
	if smtpConfigured && req.Email == "" && !skipEmail {
		writeError(w, "email is required", http.StatusBadRequest)
		return
	}
	// #1468/#2382: the per-address cap is checked after the insert, once the
	// venue is known (loadSuggestBuckets below).
	capApplies := smtpConfigured && req.Email != ""
	if capApplies {
		if !isValidEmail(req.Email) {
			writeError(w, "invalid email address", http.StatusBadRequest)
			return
		}
		if looksLikeGmailDotSpam(req.Email) {
			writeError(w, "invalid email address", http.StatusUnprocessableEntity)
			return
		}
	}

	if containsLink(req.Title) || containsLink(req.Description) {
		writeError(w, "links are not allowed in title or description", http.StatusBadRequest)
		return
	}
	// #1447, compliance G10: anonymous, unauthenticated free text — the
	// containsLink check above already ran on the raw text (catching a URL
	// whether it's plain text or sitting inside an href attribute), so
	// sanitizing afterward only affects what gets stored.
	req.Title = decodeHTMLEntities(sanitizeFeedHTML(req.Title))
	req.Description = decodeHTMLEntities(sanitizeFeedHTML(req.Description))

	startTime, err := parseTimeToUnix(req.StartTime)
	if err != nil {
		writeError(w, "invalid start_time: "+err.Error(), http.StatusBadRequest)
		return
	}
	// #1411: a suggested event is, by definition, something that hasn't
	// happened yet -- unlike admin/publisher writes and feed imports (which
	// legitimately backfill past events), nobody anonymously suggests an
	// event that already occurred. Catches e.g. a day/month swap in the
	// suggest wizard's free-text date field landing months in the past,
	// which client-side validation alone can't be trusted to prevent.
	if startTime < startOfTodayUnix() {
		writeError(w, "start_time must not be in the past", http.StatusBadRequest)
		return
	}
	endTime := startTime + 3600
	if req.EndTime != "" {
		if et, err2 := parseTimeToUnix(req.EndTime); err2 == nil {
			endTime = et
		}
	}

	// Derive has_ball/workshop/festival from tags (and vice versa) so both
	// sources of truth stay in sync before writing to the DB.
	{
		w := EventWriteRequest{
			HasBall: req.HasBall, HasWorkshop: req.HasWorkshop, HasFestival: req.HasFestival,
			Tags: req.Tags,
		}
		syncEventTypeTags(&w)
		req.HasBall, req.HasWorkshop, req.HasFestival, req.Tags = w.HasBall, w.HasWorkshop, w.HasFestival, w.Tags
	}

	// #2379: "api" wins when both apply — the mailbox proves nothing then.
	sendManageMail := smtpConfigured && req.Email != ""
	tokenVia := ""
	if authenticated {
		tokenVia = suggestionTokenViaAPI
	} else if sendManageMail {
		tokenVia = suggestionTokenViaEmail
	}

	tx, err := db.Begin()
	if err != nil {
		writeError(w, "db error", http.StatusInternalServerError)
		return
	}
	defer tx.Rollback()

	locID, locCreated, err := ensureLocationCreated(tx, req.Location)
	if err != nil {
		writeError(w, "location: "+err.Error(), http.StatusBadRequest)
		return
	}
	// #2204: a venue this suggestion created is flagged for the approval form.
	var suggestedLocArg any
	if locCreated {
		suggestedLocArg = locID
	}

	// Every suggestion gets a standing manage token (#1050): anonymous
	// submitters receive it via the edit-link email when SMTP is configured,
	// while an authenticated submitter uses the token returned in the response
	// to attach an event image right away through the token-gated image endpoint.
	suggestionToken, err := generateToken(32)
	if err != nil {
		writeError(w, "internal error", http.StatusInternalServerError)
		return
	}

	var tokenArg any
	var tokenExpiryArg any
	// #1272: email confirmation is no longer a gate on anything — the
	// honeypot + IP rate limiting have proven sufficient anti-abuse on their
	// own, so every suggestion is admin-visible immediately regardless of
	// whether (or whether ever) the submitter opens the email. The token
	// remains a standing edit-access link (#928), just no longer tied to a
	// "confirm" step first.
	emailVerified := true
	tokenArg = suggestionToken
	// Token is a standing edit link valid until 3 days after the event ends.
	// No 30-day cap: events scheduled far in advance keep a valid manage link
	// throughout their run-up period.
	tokenExpiryArg = time.Unix(endTime, 0).UTC().Add(3 * 24 * time.Hour).Unix()

	var pricingArg any
	if req.Pricing != nil {
		if b, err := json.Marshal(req.Pricing); err == nil {
			pricingArg = string(b)
		}
	}

	req.Timetable = dropBlankTimetableRows(req.Timetable)
	if err := validateTimetableRequests(req.Timetable); err != nil {
		writeError(w, "timetable: "+err.Error(), http.StatusBadRequest)
		return
	}

	// The location step is optional in the suggest wizard (no `required` on
	// its city input) — ensureLocation's "no location given" sentinel is 0,
	// which must be bound as SQL NULL rather than the literal integer 0:
	// events.location_id is nullable but still FOREIGN KEY REFERENCES
	// locations(id), and no location row has id=0. insertEvent/updateEvent
	// (events.go) already follow this locID!=0-means-nil pattern; this path
	// had drifted from it.
	var locIDArg any
	if locID != 0 {
		locIDArg = locID
	}
	var cloneOfArg any
	if cloneOK {
		cloneOfArg = cloneOfID
	}

	var eventID int64
	var shortCode string
	var insertErr error
	for range 5 {
		shortCode, insertErr = generateShortCode()
		if insertErr != nil {
			break
		}
		var res sql.Result
		res, insertErr = tx.Exec(
			`INSERT INTO events
			 (title, description, start_time, end_time, location_id,
			  has_ball, has_workshop, has_festival, is_cancelled, no_live_music, workshop_difficulty,
			  is_published, url, food, drink, pricing, contact_name, contact_email,
			  suggester_email, suggester_name, suggestion_token, suggestion_token_expires_at, email_verified, short_code,
			  suggested_location_id, suggestion_token_via, clone_of_id)
			 VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, 0, ?, ?, ?, jsonb(?), ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?)`,
			req.Title, req.Description, startTime, endTime, locIDArg,
			req.HasBall, req.HasWorkshop, req.HasFestival, req.IsCancelled, boolToInt(req.NoLiveMusic), req.WorkshopDifficulty,
			urlVal(req.URL), req.Food, req.Drink, pricingArg, req.ContactName, req.ContactEmail,
			req.Email, req.SuggesterName, tokenArg, tokenExpiryArg, emailVerified, shortCode,
			suggestedLocArg, tokenVia, cloneOfArg,
		)
		if insertErr == nil {
			eventID, _ = res.LastInsertId()
			break
		}
		if !strings.Contains(insertErr.Error(), "short_code") {
			break
		}
	}
	if insertErr != nil {
		writeError(w, "db error: "+insertErr.Error(), http.StatusInternalServerError)
		return
	}
	// #2365: the geohash cell the duplicate check and the venue buckets
	// compare (it was never set for suggestions).
	syncEventLocationGeohash(tx, int(eventID))

	// #1272/#2382: protects a third party's address from having garbage
	// suggestions attributed to it: the address's unpublished suggestions
	// may span max_open_tokens_per_address venues, with at most
	// max_open_suggestions_per_venue at each. A refusal returns before the
	// commit, so a venue this suggestion created is rolled back with it.
	var buckets suggestBuckets
	if capApplies {
		b, err := loadSuggestBuckets(tx, req.Email, int(eventID))
		if err != nil {
			writeInternalError(w, err)
			return
		}
		if code, msg := b.refusal(config.Server.MaxOpenTokensPerAddress, config.Server.MaxOpenSuggestionsPerVenue); code != "" {
			writeErrorCode(w, code, msg, http.StatusTooManyRequests)
			return
		}
		buckets = b
	}
	syncEventTags(tx, int(eventID), req.Tags)
	for _, danceID := range req.DanceIDs {
		insertJunctionRow(tx, "event_dances", "event_id", "dance_id", eventID, danceID)
	}

	musicianIDs := make([]int, 0, len(req.Musicians))
	for _, name := range req.Musicians {
		if id, err := findOrCreateMusicianID(tx, name); err == nil && id > 0 {
			musicianIDs = append(musicianIDs, id)
		}
	}
	if err := batchInsertPairs(tx, "event_musicians", "event_id", "musician_id", int(eventID), musicianIDs); err != nil {
		writeError(w, "db error: "+err.Error(), http.StatusInternalServerError)
		return
	}

	instructorIDs := make([]int, 0, len(req.Instructors))
	for _, name := range req.Instructors {
		if id, err := findOrCreateInstructorID(tx, name); err == nil && id > 0 {
			instructorIDs = append(instructorIDs, id)
		}
	}
	if err := batchInsertPairs(tx, "event_instructors", "event_id", "instructor_id", int(eventID), instructorIDs); err != nil {
		writeError(w, "db error: "+err.Error(), http.StatusInternalServerError)
		return
	}

	for _, ttReq := range req.Timetable {
		if _, err := insertEntry(tx, int(eventID), ttReq); err != nil {
			writeError(w, "timetable: "+err.Error(), http.StatusInternalServerError)
			return
		}
	}
	// #2365: flag a possibly already listed event.
	flagSimilarSuggestion(tx, int(eventID))

	if err := tx.Commit(); err != nil {
		writeError(w, "db error", http.StatusInternalServerError)
		return
	}

	// #1272: one path for everyone now — send the edit-link mail (when SMTP
	// is configured) and notify admins immediately, rather than delaying the
	// admin alert until a since-removed confirm step.
	if sendManageMail {
		base := buildBaseURL(r)
		manageURL := base + "/events/suggest/manage/" + suggestionToken
		subject := "Your event suggestion"
		if req.Title != "" {
			subject = fmt.Sprintf("Your event suggestion: %s", req.Title)
		}
		go func() {
			msg := fmt.Sprintf(
				"Thank you for suggesting an event! Your submission has been received and is now waiting for review.\n\n"+
					"Use this link to review or edit it at any time:\n\n%s\n",
				manageURL,
			)
			if _, err := SendEmail(req.Email, subject, msg, false); err != nil {
				logging.Errorf("suggest: send manage email: %v", err)
			}
		}()
	}
	go notifyAdminsSuggestion(req.Title, req.StartTime)

	// Return the standing manage token only to an authenticated submitter, who
	// can attach an event image right away (#1050). Everyone else receives it
	// via the edit-link email only (#2379).
	var resp SuggestResponse
	if authenticated {
		resp.Token = suggestionToken
	}
	// #1468: "remaining" (and the cap itself, "limit") are only meaningful
	// when the per-address cap actually applies -- omitted otherwise (no
	// email, or SMTP not configured) so the done page shows no hint at all
	// rather than a nonsensical one.
	if capApplies {
		limit := config.Server.MaxOpenTokensPerAddress
		remaining := max(limit-buckets.Count, 0)
		resp.Remaining = &remaining
		resp.Limit = &limit
		if perVenue := config.Server.MaxOpenSuggestionsPerVenue; perVenue > 0 {
			left := max(perVenue-buckets.InBucket, 0)
			resp.VenueRemaining = &left
			resp.VenueLimit = &perVenue
		}
	}
	writeJSONStatus(w, http.StatusAccepted, resp)
}

// POST /api/v1/events/suggest/verify ({"token": …} or Bearer) — legacy
// confirmation endpoint; GET …/verify/{token} is a deprecated alias (#1968).
// #1272 stopped sending new suggestions through a confirm step (every new
// suggestion is inserted with email_verified already true), so this only
// still matters for suggestion_token values from emails sent before that
// change went out; visiting it is harmless either way. The token itself is
// not destroyed (#928): it's a standing edit-access link, mirroring
// contact_posts.manage_token.
func suggestVerifyHandler(w http.ResponseWriter, r *http.Request) {
	token := pathOrBodyToken(r)
	if token == "" {
		writeError(w, "token required", http.StatusBadRequest)
		return
	}

	var eventID int
	var expiresAtStr string
	err := db.QueryRow("SELECT id, COALESCE(suggestion_token_expires_at,0) FROM events WHERE suggestion_token = ?", token).Scan(&eventID, &expiresAtStr)
	if err == sql.ErrNoRows {
		writeError(w, "token not found", http.StatusNotFound)
		return
	} else if err != nil {
		writeError(w, "db error", http.StatusInternalServerError)
		return
	}
	if exp, err := parseTokenExpiration(expiresAtStr); err == nil && time.Now().UTC().After(exp) {
		writeError(w, "token expired", http.StatusGone)
		return
	}

	// #1151: the verify token is a standing link that's never destroyed, so a
	// suggester can revisit it long after the event was already verified (or
	// published). Only notify admins on the genuine first verification —
	// otherwise every repeat visit re-fires a "new suggestion" alert for an
	// event that isn't new anymore, sending admins hunting for a suggestion
	// that doesn't exist.
	var alreadyVerified bool
	if err := db.QueryRow(`SELECT email_verified FROM events WHERE id = ?`, eventID).Scan(&alreadyVerified); err != nil {
		writeError(w, "db error", http.StatusInternalServerError)
		return
	}

	if _, err := db.Exec(`UPDATE events SET email_verified = 1 WHERE id = ?`, eventID); err != nil {
		writeError(w, "db error", http.StatusInternalServerError)
		return
	}

	if !alreadyVerified {
		go notifyAdminsSuggestion("", "")
	}
	w.WriteHeader(http.StatusOK)
}

// notifyAdminsDuplicateReview notifies admins that two events were flagged as
// a possible duplicate pair needing manual merge review.
func notifyAdminsDuplicateReview(title string) {
	msg := fmt.Sprintf("Possible duplicate event detected: %q — review and merge if needed in the admin panel (Events, \"flagged\" filter).", title)
	forEachAdmin(func(id int, email, chatID, matrixID string, matrixVerified bool) {
		notifyUser(chatID, matrixID, matrixVerified, email, "Possible duplicate event", msg)
	})
}

// notifyAdminsSuggestion sends a notification to admin users via every
// channel they have configured (Telegram, Matrix), or email as a fallback.
func notifyAdminsSuggestion(title, startTime string) {
	msg := "A new event suggestion is waiting for review."
	if title != "" {
		msg = fmt.Sprintf("New event suggestion: %q (%s) — review it.", title, startTime)
	}
	forEachAdmin(func(id int, email, chatID, matrixID string, matrixVerified bool) {
		notifyUser(chatID, matrixID, matrixVerified, email, "New event suggestion", msg+" — "+adminReviewLink(id, "/admin/events?unpublished=1&include_past=1"))
	})
}

// startOfTodayUnix is midnight today in the instance timezone — "the past"
// for suggested events means before this, so an event later today (even if
// already started) still counts as current (#1411, #1413).
func startOfTodayUnix() int64 {
	now := time.Now().In(instanceTimezone)
	return time.Date(now.Year(), now.Month(), now.Day(), 0, 0, 0, 0, instanceTimezone).Unix()
}

// sameLocalDay reports whether two unix timestamps fall on the same calendar
// day in the instance timezone.
func sameLocalDay(a, b int64) bool {
	ta, tb := time.Unix(a, 0).In(instanceTimezone), time.Unix(b, 0).In(instanceTimezone)
	return ta.Year() == tb.Year() && ta.YearDay() == tb.YearDay()
}

// looksLikeHTML reports whether body is an HTML document rather than a feed:
// an HTML doctype/root element near the start, or an ld+json block anywhere
// in the first 256 KiB (#1417).
func looksLikeHTML(body []byte) bool {
	head := strings.ToLower(string(body[:min(len(body), 1024)]))
	head = strings.TrimSpace(strings.TrimPrefix(head, "\ufeff"))
	if strings.HasPrefix(head, "<!doctype html") || strings.Contains(head, "<html") {
		return true
	}
	return strings.Contains(strings.ToLower(string(body[:min(len(body), 256<<10)])), "application/ld+json")
}
