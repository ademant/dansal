package main

import (
	"encoding/json"
	"fmt"
	"github.com/ademant/dansal/internal/logging"
	"net/http"
	"strconv"
	"strings"
	"time"
)

type Booking struct {
	ID        int    `json:"id"`
	EventID   int    `json:"event_id"`
	Name      string `json:"name"`
	Email     string `json:"email,omitempty"`
	Persons   int    `json:"persons"`
	Message   string `json:"message,omitempty"`
	Status    string `json:"status"`
	QRToken   string `json:"qr_token,omitempty"`
	CreatedAt string `json:"created_at"`
}

const bookingCols = "id, event_id, name, email, persons, COALESCE(message,''), status, COALESCE(qr_token,''), created_at"

func scanBooking(row interface{ Scan(...any) error }) (Booking, error) {
	var b Booking
	err := row.Scan(&b.ID, &b.EventID, &b.Name, &b.Email, &b.Persons, &b.Message, &b.Status, &b.QRToken, &b.CreatedAt)
	return b, err
}

// updateEventAvailability recalculates events.availability from approved/checked_in booking counts.
// Skipped when tickets_total is 0 (no capacity configured).
func updateEventAvailability(eventID int) {
	var ticketsTotal int
	if err := db.QueryRow("SELECT COALESCE(tickets_total,0) FROM events WHERE id=?", eventID).Scan(&ticketsTotal); err != nil || ticketsTotal <= 0 {
		return
	}
	var approvedCount int
	db.QueryRow(
		"SELECT COUNT(*) FROM bookings WHERE event_id=? AND status IN ('approved','checked_in')",
		eventID,
	).Scan(&approvedCount)

	var avail string
	switch {
	case approvedCount >= ticketsTotal:
		avail = "sold_out"
	case approvedCount*2 >= ticketsTotal:
		avail = "limited"
	}
	db.Exec("UPDATE events SET availability=? WHERE id=?", avail, eventID)
	logging.Infof("bookings: event %d availability → %q (%d/%d)", eventID, avail, approvedCount, ticketsTotal)
}

// bookingVerifyExpiry returns now + VerificationExpiryHours.
func bookingVerifyExpiry() time.Time {
	h := config.Server.VerificationExpiryHours
	if h <= 0 {
		h = 24
	}
	return time.Now().UTC().Add(time.Duration(h) * time.Hour)
}

// bookingFallbackSpan is the window used when an event has no usable end time,
// so a ticket without a schedule is still bounded rather than open-ended.
const bookingFallbackSpan = 6 * time.Hour

// checkinOpensBefore / checkinClosesAfter resolve the configurable margins
// around the event. A negative configured value disables that side of the
// window; the zero case cannot reach here because loadConfig replaces it with
// the default.
func checkinOpensBefore() time.Duration {
	return time.Duration(config.Server.CheckinOpensBeforeMinutes) * time.Minute
}

func checkinClosesAfter() time.Duration {
	return time.Duration(config.Server.CheckinClosesAfterMinutes) * time.Minute
}

// checkinExpiryFromTimes is the pure calculation bookingCheckinExpiry runs
// once it has start_time/end_time in hand — factored out so
// bookingCheckinWindow can reuse it against a single query (#1398).
func checkinExpiryFromTimes(startStr, endStr string) time.Time {
	parse := func(s string) (time.Time, bool) {
		ts, err := strconv.ParseInt(strings.TrimSpace(s), 10, 64)
		if err != nil {
			return time.Time{}, false
		}
		return time.Unix(ts, 0).UTC(), true
	}
	grace := checkinClosesAfter()
	if grace < 0 {
		// Configured as unbounded; a ticket with no schedule still gets a
		// finite life rather than no limit at all.
		if end, ok := parse(endStr); ok {
			return end.Add(bookingFallbackSpan)
		}
		return time.Now().UTC().Add(bookingFallbackSpan)
	}
	end, endOK := parse(endStr)
	if !endOK {
		if start, ok := parse(startStr); ok {
			return start.Add(bookingFallbackSpan).Add(grace)
		}
		return time.Now().UTC().Add(bookingFallbackSpan)
	}
	return end.Add(grace)
}

// bookingCheckinExpiry returns the instant after which the QR code for
// eventID stops working, derived from the event's own start and end times. A
// missing or unparseable time falls back to start+bookingFallbackSpan, which
// still bounds the credential rather than leaving it open-ended.
func bookingCheckinExpiry(eventID int) time.Time {
	var startStr, endStr string
	if err := db.QueryRow("SELECT start_time, end_time FROM events WHERE id=?", eventID).Scan(&startStr, &endStr); err != nil {
		return time.Now().UTC().Add(bookingFallbackSpan)
	}
	return checkinExpiryFromTimes(startStr, endStr)
}

// checkinOpensFromStart is the pure calculation bookingCheckinOpens runs once
// it has start_time in hand — factored out so bookingCheckinWindow can reuse
// it against a single query (#1398).
func checkinOpensFromStart(startStr string) time.Time {
	if checkinOpensBefore() < 0 {
		return time.Time{}
	}
	ts, err := strconv.ParseInt(strings.TrimSpace(startStr), 10, 64)
	if err != nil {
		return time.Time{}
	}
	return time.Unix(ts, 0).UTC().Add(-checkinOpensBefore())
}

// bookingCheckinOpens returns the instant before which the QR code for eventID
// may not be scanned yet, so a ticket cannot be checked in days ahead.
func bookingCheckinOpens(eventID int) time.Time {
	var startStr string
	if err := db.QueryRow("SELECT start_time FROM events WHERE id=?", eventID).Scan(&startStr); err != nil {
		return time.Time{}
	}
	return checkinOpensFromStart(startStr)
}

// bookingCheckinWindow returns both check-in window edges from a single
// query, for callers (checkinBooking) that need both — every QR scan at the
// door used to run bookingCheckinExpiry and bookingCheckinOpens back to back,
// each re-fetching the same events row separately (#1398).
func bookingCheckinWindow(eventID int) (opens, expires time.Time) {
	var startStr, endStr string
	if err := db.QueryRow("SELECT start_time, end_time FROM events WHERE id=?", eventID).Scan(&startStr, &endStr); err != nil {
		return time.Time{}, time.Now().UTC().Add(bookingFallbackSpan)
	}
	return checkinOpensFromStart(startStr), checkinExpiryFromTimes(startStr, endStr)
}

// bookingLongExpiry returns the event's end_time + 90 days (for confirmed
// bookings). This is the retention deadline for the booking row and the
// deadline for its email verification link; it deliberately says nothing about
// when the QR code may be scanned — see bookingCheckinExpiry.
func bookingLongExpiry(eventID int) time.Time {
	// #1440: this is also the retention horizon the hourly sweep uses to
	// delete the booking (name/email/message) once it's past — keep both
	// in sync via config.Server.DataRetentionDays rather than a literal.
	days := 90
	if config != nil && config.Server.DataRetentionDays > 0 {
		days = config.Server.DataRetentionDays
	}
	retention := time.Duration(days) * 24 * time.Hour
	var endTimeStr string
	if err := db.QueryRow("SELECT end_time FROM events WHERE id=?", eventID).Scan(&endTimeStr); err == nil {
		if ts, err := strconv.ParseInt(strings.TrimSpace(endTimeStr), 10, 64); err == nil {
			return time.Unix(ts, 0).UTC().Add(retention)
		}
	}
	return time.Now().UTC().Add(retention)
}

// bookingAuthCheck fetches the event_id for a booking and verifies the caller
// is admin or org member. Returns (eventID, ok).
func bookingAuthCheck(w http.ResponseWriter, bookingID, callerID int, callerRole string) (int, bool) {
	var eventID int
	err := db.QueryRow("SELECT event_id FROM bookings WHERE id=?", bookingID).Scan(&eventID)
	if !rowOr404(w, err, "booking not found") {
		return 0, false
	}
	if callerRole != RoleAdmin && !isOrgMemberOfEvent(callerID, eventID) {
		writeError(w, "forbidden", http.StatusForbidden)
		return 0, false
	}
	return eventID, true
}

// GET /api/v1/events/{id}/bookings
// Requires auth. Org member or admin only.
func listBookings(w http.ResponseWriter, r *http.Request) {
	callerID, callerRole := callerFromRequest(r)

	eventID, ok := requireIntPathValue(w, r, "id", "invalid event id")
	if !ok {
		return
	}
	if callerRole != RoleAdmin && !isOrgMemberOfEvent(callerID, eventID) {
		writeError(w, "forbidden", http.StatusForbidden)
		return
	}

	query := "SELECT " + bookingCols + " FROM bookings WHERE event_id=?"
	args := []any{eventID}
	writeTotalCountHeader(w, query, args)
	applyListPagination(r, "created_at ASC", &query, &args)

	rows, err := db.Query(query, args...)
	if err != nil {
		writeInternalError(w, err)
		return
	}
	defer rows.Close()

	out := []Booking{}
	for rows.Next() {
		b, err := scanBooking(rows)
		if err != nil {
			writeInternalError(w, err)
			return
		}
		out = append(out, b)
	}
	writeJSON(w, out)
}

// POST /api/v1/events/{id}/bookings
// Public. Creates a pending booking and sends an email verification link.
func createBooking(w http.ResponseWriter, r *http.Request) {
	eventID, ok := requireIntPathValue(w, r, "id", "invalid event id")
	if !ok {
		return
	}

	// Check event exists and booking is enabled.
	var bookingEnabled int
	err := db.QueryRow("SELECT COALESCE(booking_enabled,0) FROM events WHERE id=?", eventID).Scan(&bookingEnabled)
	if !rowOr404(w, err, "event not found") {
		return
	}
	if bookingEnabled == 0 {
		writeError(w, "booking is not enabled for this event", http.StatusForbidden)
		return
	}

	var req struct {
		Name    string `json:"name"`
		Email   string `json:"email"`
		Persons int    `json:"persons"`
		Message string `json:"message"`
	}
	if !decodeJSONBody(w, r, &req) {
		return
	}
	req.Name = strings.TrimSpace(req.Name)
	req.Email = strings.TrimSpace(req.Email)
	req.Message = strings.TrimSpace(req.Message)
	if req.Name == "" || req.Email == "" {
		writeError(w, "name and email are required", http.StatusBadRequest)
		return
	}
	if !isValidEmail(req.Email) {
		writeError(w, "invalid email address", http.StatusBadRequest)
		return
	}
	if looksLikeGmailDotSpam(req.Email) {
		writeError(w, "invalid email address", http.StatusUnprocessableEntity)
		return
	}
	{
		var open int
		db.QueryRow(
			"SELECT COUNT(*) FROM bookings WHERE LOWER(email)=LOWER(?) AND status='pending' AND expires_at>strftime('%s','now')",
			req.Email,
		).Scan(&open)
		if open >= config.Server.MaxOpenTokensPerAddress {
			writeError(w, "Too many pending verifications for this address. Please complete or expire existing ones first.", http.StatusTooManyRequests)
			return
		}
	}
	if req.Persons < 1 {
		req.Persons = 1
	}

	verifyToken, err := generateVerificationToken()
	if err != nil {
		writeError(w, "failed to generate token", http.StatusInternalServerError)
		return
	}

	expiresAt := bookingVerifyExpiry()

	lang := bookingLangFromRequest(r)

	result, err := db.Exec(
		`INSERT INTO bookings (event_id, name, email, persons, message, verify_token, expires_at, lang)
		 VALUES (?, ?, ?, ?, ?, ?, ?, ?)`,
		eventID, req.Name, req.Email, req.Persons, req.Message, sha256Hex(verifyToken), expiresAt.Unix(), lang,
	)
	if err != nil {
		writeError(w, "failed to create booking", http.StatusInternalServerError)
		return
	}
	id, _ := result.LastInsertId()

	s := bookingMailStringsFor(lang)
	base := buildBaseURL(r)
	// The web confirmation page, not the API: a GET there only renders a
	// button, so a mail scanner's prefetch can't consume the token (#1968).
	verifyURL := base + "/bookings/verify/" + verifyToken
	verifyBody := fmt.Sprintf(s.VerifyBody, req.Name, verifyURL, config.Server.VerificationExpiryHours)
	cfg := config.SMTP
	go func() {
		if _, err := sendEmailWithConfig(cfg, req.Email, s.VerifySubject, verifyBody, false); err != nil {
			logging.Errorf("bookings: verify email failed for booking %d: %v", id, err)
		}
	}()

	writeJSONStatus(w, http.StatusCreated, map[string]any{
		"id":      id,
		"message": "A confirmation email has been sent. Your booking will be registered once verified.",
	})
}

// POST /api/v1/bookings/verify   (Authorization: Bearer <token> or {"token": …})
// Public. Marks the booking as confirmed and generates a QR token.
//
// GET /api/v1/bookings/verify/{token} is a deprecated alias (#1968). The
// emailed link now points at dansal_web's /bookings/verify/{token}, whose GET
// only renders a confirm button, so a mail scanner's prefetch no longer
// consumes the token; the page's POST lands here with the token in the body,
// which also keeps it out of API access logs (#1382).
func verifyBooking(w http.ResponseWriter, r *http.Request) {
	noStoreTokenResponse(w)

	token := pathOrBodyToken(r)
	if token == "" {
		writeError(w, "token required", http.StatusBadRequest)
		return
	}

	var id, eventID int
	var expiresAt, name, email, lang string
	err := db.QueryRow(
		"SELECT id, event_id, expires_at, name, email, COALESCE(lang,'') FROM bookings WHERE verify_token=? AND status='pending'", sha256Hex(token),
	).Scan(&id, &eventID, &expiresAt, &name, &email, &lang)
	if !rowOr404(w, err, "invalid or already used verification link") {
		return
	}

	exp, err := parseTokenExpiration(expiresAt)
	if err != nil || time.Now().After(exp) {
		db.Exec("DELETE FROM bookings WHERE id=?", id)
		writeError(w, "verification link has expired", http.StatusGone)
		return
	}

	qrToken, err := generateVerificationToken()
	if err != nil {
		writeError(w, "failed to generate QR token", http.StatusInternalServerError)
		return
	}

	longExpiry := bookingLongExpiry(eventID)
	// The status predicate makes this UPDATE a compare-and-set instead of
	// trusting the SELECT above: two concurrent verify requests for the same
	// token (an email client's link-prefetch racing the real click, or a
	// double-click) can both see status='pending' before either UPDATE
	// commits. Without repeating the check here, both would generate and
	// write their own qr_token, and the loser's response would hand out a
	// token the DB no longer recognizes (#1397).
	res, err := db.Exec(
		"UPDATE bookings SET status='confirmed', verify_token=NULL, qr_token=?, expires_at=? WHERE id=? AND status='pending'",
		qrToken, longExpiry.Unix(), id,
	)
	if err != nil {
		writeError(w, "internal server error", http.StatusInternalServerError)
		return
	}
	if n, _ := res.RowsAffected(); n == 0 {
		// A concurrent request already consumed this token between our
		// SELECT above and this UPDATE.
		writeError(w, "invalid or already used verification link", http.StatusNotFound)
		return
	}
	logging.Infof("bookings: verified booking %d for event %d", id, eventID)
	base := strings.TrimRight(config.Server.BaseURL, "/")
	title := eventTitle(eventID)
	loc := bookingMailStringsFor(lang)
	cfg := config.SMTP
	go sendBookingConfirmedEmail(name, email, title, base, qrToken, loc, cfg)

	checkinURL := buildBaseURL(r) + "/checkin/" + qrToken

	w.Header().Set("Content-Type", "application/json")
	json.NewEncoder(w).Encode(map[string]string{
		"status":      "confirmed",
		"qr_token":    qrToken,
		"checkin_url": checkinURL,
	})
}

// PATCH /api/v1/bookings/{id}/status
// Requires auth. Org member or admin only. Accepts {"status":"approved"|"cancelled"}.
func updateBookingStatus(w http.ResponseWriter, r *http.Request) {
	callerID, callerRole := callerFromRequest(r)

	bookingID, ok := requireIntPathValue(w, r, "id", "invalid booking id")
	if !ok {
		return
	}

	eventID, ok := bookingAuthCheck(w, bookingID, callerID, callerRole)
	if !ok {
		return
	}

	var req struct {
		Status string `json:"status"`
	}
	if !decodeJSONBody(w, r, &req) {
		return
	}
	if req.Status != "approved" && req.Status != "cancelled" {
		writeError(w, "status must be 'approved' or 'cancelled'", http.StatusBadRequest)
		return
	}

	res, err := db.Exec("UPDATE bookings SET status=? WHERE id=?", req.Status, bookingID)
	if err != nil {
		writeError(w, "failed to update booking", http.StatusInternalServerError)
		return
	}
	if n, _ := res.RowsAffected(); n == 0 {
		writeError(w, "booking not found", http.StatusNotFound)
		return
	}
	logging.Infof("bookings: booking %d set to %s by user %d", bookingID, req.Status, callerID)
	updateEventAvailability(eventID)
	if req.Status == "approved" {
		var name, email, lang, qrToken string
		if err := db.QueryRow(
			"SELECT name, email, COALESCE(lang,''), COALESCE(qr_token,'') FROM bookings WHERE id=?", bookingID,
		).Scan(&name, &email, &lang, &qrToken); err == nil && qrToken != "" {
			base := strings.TrimRight(config.Server.BaseURL, "/")
			title := eventTitle(eventID)
			loc := bookingMailStringsFor(lang)
			cfg := config.SMTP
			go sendBookingApprovedEmail(name, email, title, base, qrToken, loc, cfg)
		}
	}
	w.WriteHeader(http.StatusNoContent)
}

// GET /api/v1/bookings/checkin/{qr_token}
// Requires auth. Org member or admin only. Returns booking details and marks as checked_in.
//
// Note that the QR token is a lookup key here, not the credential: the route is
// already wrapped in auth() and the caller supplies its own bearer. It is
// deliberately *not* accepted as an authenticator, even though a QR code is
// scanned in public and the value therefore does end up in shared logs
// (#1382). Letting it stand in for a session would turn one scanned sticker
// into a checkin capability for anyone holding it.
func checkinBooking(w http.ResponseWriter, r *http.Request) {
	noStoreTokenResponse(w)

	callerID, callerRole := callerFromRequest(r)

	qrToken := r.PathValue("qr_token")

	var b Booking
	err := db.QueryRow(
		`SELECT id, event_id, name, persons, COALESCE(message,''), status, created_at
		 FROM bookings WHERE qr_token=?`, qrToken,
	).Scan(&b.ID, &b.EventID, &b.Name, &b.Persons, &b.Message, &b.Status, &b.CreatedAt)
	if !rowOr404(w, err, "booking not found") {
		return
	}

	if callerRole != RoleAdmin && !isOrgMemberOfEvent(callerID, b.EventID) {
		writeError(w, "forbidden", http.StatusForbidden)
		return
	}

	// A cancelled booking has no live ticket. This used to fall through and
	// return 200 with the booking details, so staff scanning a withdrawn
	// ticket saw a plausible-looking record instead of a refusal.
	if b.Status == "cancelled" {
		writeError(w, "booking is cancelled", http.StatusGone)
		return
	}
	if b.Status == "pending" {
		writeError(w, "booking is not confirmed yet", http.StatusGone)
		return
	}

	// Bound the QR code to a short window around the event. Previously the
	// token was never checked at all: expires_at is only consulted for
	// status='pending' rows, and cleanup only deletes 'pending' rows too, so a
	// confirmed QR stayed valid indefinitely however long ago its event was.
	// One query for both edges instead of bookingCheckinExpiry/bookingCheckinOpens
	// each re-fetching the same events row separately (#1398).
	opens, exp := bookingCheckinWindow(b.EventID)
	if time.Now().After(exp) {
		writeError(w, "this ticket is past its check-in window", http.StatusGone)
		return
	}
	if !opens.IsZero() && time.Now().Before(opens) {
		writeError(w, "check-in for this event has not opened yet", http.StatusGone)
		return
	}

	if b.Status == "approved" || b.Status == "confirmed" {
		// Single-use: drop the QR token in the same statement that records the
		// check-in, so a photographed ticket cannot be replayed at the door.
		// Checked in by anyone with a photo of the code is exactly the abuse
		// this closes. The status predicate makes the UPDATE itself the
		// single source of truth (compare-and-set) rather than relying on the
		// SELECT above: two concurrent scans of the same code can both pass
		// that SELECT before either UPDATE commits, and without repeating the
		// status check here both would otherwise succeed (#1396).
		res, err := db.Exec(
			"UPDATE bookings SET status='checked_in', qr_token=NULL WHERE id=? AND status IN ('approved','confirmed')", b.ID,
		)
		if err != nil {
			writeError(w, "internal server error", http.StatusInternalServerError)
			return
		}
		if n, _ := res.RowsAffected(); n == 0 {
			// A concurrent scan already consumed this ticket between our
			// SELECT above and this UPDATE.
			writeError(w, "this ticket has already been checked in", http.StatusConflict)
			return
		}
		b.Status = "checked_in"
		b.QRToken = ""
		logging.Infof("bookings: booking %d checked in by user %d", b.ID, callerID)
		updateEventAvailability(b.EventID)
	}

	writeJSON(w, b)
}

// DELETE /api/v1/bookings/{id}
// Requires auth. Org member or admin only.
func deleteBooking(w http.ResponseWriter, r *http.Request) {
	callerID, callerRole := callerFromRequest(r)

	bookingID, ok := requireIntPathValue(w, r, "id", "invalid booking id")
	if !ok {
		return
	}

	eventID, ok := bookingAuthCheck(w, bookingID, callerID, callerRole)
	if !ok {
		return
	}

	db.Exec("DELETE FROM bookings WHERE id=?", bookingID)
	logging.Infof("bookings: booking %d deleted by user %d", bookingID, callerID)
	updateEventAvailability(eventID)
	w.WriteHeader(http.StatusNoContent)
}

// WaitingBookings is one upcoming event with bookings awaiting approval
// (status confirmed), for the review inbox (#2369).
type WaitingBookings struct {
	EventID   int    `json:"event_id"`
	Title     string `json:"title"`
	StartTime string `json:"start_time"`
	Count     int    `json:"count"`
}

// GET /api/v1/bookings/waiting — upcoming events with confirmed bookings
// awaiting approval (#2369). Admins see all; others their organizations'
// events, the same scope as the review counts.
func listWaitingBookings(w http.ResponseWriter, r *http.Request) {
	callerID, role := callerFromRequest(r)
	q := `SELECT e.id, e.title, e.start_time, COUNT(*) FROM bookings b JOIN events e ON e.id = b.event_id
		WHERE b.status = 'confirmed' AND e.end_time >= strftime('%s','now')`
	args := []any{}
	if role != RoleAdmin {
		q += ` AND (e.organization_id IN (SELECT organization_id FROM organization_members WHERE user_id = ?)
			OR e.location_id IN (SELECT location_id FROM location_organizations
				WHERE organization_id IN (SELECT organization_id FROM organization_members WHERE user_id = ?)))`
		args = append(args, callerID, callerID)
	}
	rows, err := db.Query(q+" GROUP BY e.id ORDER BY e.start_time", args...)
	if err != nil {
		writeInternalError(w, err)
		return
	}
	defer rows.Close()
	out := []WaitingBookings{}
	for rows.Next() {
		var wb WaitingBookings
		var start int64
		if err := rows.Scan(&wb.EventID, &wb.Title, &start, &wb.Count); err != nil {
			writeInternalError(w, err)
			return
		}
		wb.StartTime = time.Unix(start, 0).UTC().Format(time.RFC3339)
		out = append(out, wb)
	}
	writeJSON(w, out)
}
