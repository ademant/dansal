package main

import (
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/url"
	"strconv"
	"strings"
	"sync"

	"github.com/ademant/dansal/internal/logging"
)

type FetchURLRequest struct {
	URL            string   `json:"url"`
	Type           string   `json:"type" enum:"ical,json,folkdance-json,gancio-json,rss,kufer,jcal,jsonld,activitypub,sitemap-ical"`
	Tags           []string `json:"tags"`
	Organization   string   `json:"organization,omitempty"`    // find-or-create by name
	OrganizationID *int     `json:"organization_id,omitempty"` // takes precedence over Organization
	TemplateID     *int     `json:"template_id,omitempty"`
	TemplateMode   string   `json:"template_mode,omitempty" enum:"fetch_master,template_master"`
	TemplateData   string   `json:"template_data,omitempty"`
	KuferConfig    string   `json:"kufer_config,omitempty"`
	CategoryFilter []string `json:"category_filter,omitempty"`
	// RobotsAck (#1545): the caller accepts that robots.txt restricts this
	// URL. Required to save a robots-disallowed feed; the source is then
	// fetched on manual action only, never by fetch-all.
	RobotsAck       bool   `json:"robots_ack"`
	RobotsAckReason string `json:"robots_ack_reason"`
	// MaxPastDays / MaxFutureDays (#1578): optional; default 1 and 365.
	MaxPastDays   *int `json:"max_past_days,omitempty"`
	MaxFutureDays *int `json:"max_future_days,omitempty"`
	// PublishMode (#2026): "auto" (default) or "review".
	PublishMode string `json:"publish_mode,omitempty" enum:"auto,review"`
	// MissingAction (#2028): "flag" (default) or "cancel".
	MissingAction string `json:"missing_action,omitempty" enum:"flag,cancel"`
	// SitemapPath (#2391): required for type sitemap-ical.
	SitemapPath string `json:"sitemap_path,omitempty"`
	// FetchIntervalHours (#2395): 1–168, default 1.
	FetchIntervalHours *int `json:"fetch_interval_hours,omitempty"`
}

// FetchSourcePatchRequest is the body accepted by PATCH /api/v1/fetchurl/{id}.
type FetchSourcePatchRequest struct {
	Type           string   `json:"type" enum:"ical,json,folkdance-json,gancio-json,rss,kufer,jcal,jsonld,activitypub,sitemap-ical"`
	Tags           []string `json:"tags"`
	DanceIDs       []int    `json:"dance_ids"`
	OrganizationID *int     `json:"organization_id"`
	TemplateID     *int     `json:"template_id"`
	TemplateMode   string   `json:"template_mode" enum:"fetch_master,template_master"`
	TemplateData   string   `json:"template_data"`
	KuferConfig    string   `json:"kufer_config"`
	CategoryFilter []string `json:"category_filter"`
	Licence        string   `json:"licence"`
	Attribution    string   `json:"attribution"`
	TermsURL       string   `json:"terms_url"`
	OptOut         bool     `json:"opt_out"`
	// MaxPastDays / MaxFutureDays (#1578): nil leaves the setting as it is.
	MaxPastDays   *int `json:"max_past_days"`
	MaxFutureDays *int `json:"max_future_days"`
	// PublishMode (#2026): "" leaves the setting as it is.
	PublishMode string `json:"publish_mode,omitempty" enum:"auto,review"`
	// MissingAction (#2028): "" leaves the setting as it is.
	MissingAction string `json:"missing_action,omitempty" enum:"flag,cancel"`
	// SitemapPath (#2391): nil leaves it as it is.
	SitemapPath *string `json:"sitemap_path,omitempty"`
	// FetchIntervalHours (#2395): nil leaves it as it is.
	FetchIntervalHours *int `json:"fetch_interval_hours,omitempty"`
}

type FetchSource struct {
	ID             int      `json:"id"`
	URL            string   `json:"url"`
	Type           string   `json:"type"`
	Tags           []string `json:"tags"`
	DanceIDs       []int    `json:"dance_ids,omitempty"`
	OrganizationID *int     `json:"organization_id,omitempty"`
	LastFetchedAt  string   `json:"last_fetched_at,omitempty"`
	LastResult     string   `json:"last_result,omitempty"`
	CreatedAt      string   `json:"created_at"`
	TemplateID     *int     `json:"template_id,omitempty"`
	TemplateMode   string   `json:"template_mode,omitempty"`
	TemplateData   string   `json:"template_data,omitempty"`
	KuferConfig    string   `json:"kufer_config,omitempty"`
	// CategoryFilter (#1187), iCal sources only: when non-empty, only
	// VEVENTs whose CATEGORIES intersect this list (case-insensitively) are
	// imported; others are skipped entirely (not merely excluded from
	// tags). Empty/unset imports everything, as before. See
	// eventCategoriesMatchFilter in fetchurl.go.
	CategoryFilter []string `json:"category_filter,omitempty"`
	// ImportedOnce (#1376) marks a one-shot source (currently only "jsonld":
	// a single event page, not a subscription) that has already completed
	// its first successful import. adminFetchAll's periodic refresh loop
	// skips such a source instead of re-fetching a page that will 404 once
	// the event has passed, which would otherwise fail forever and inflate
	// consecutive_failures for no benefit.
	ImportedOnce bool `json:"imported_once,omitempty"`
	// Licence/Attribution/TermsURL (#1483, compliance G9): evidence of the
	// basis on which this source's content is republished, and the text/link
	// shown as public "imported from" credit (see event.html, phase-67).
	Licence     string `json:"licence,omitempty"`
	Attribution string `json:"attribution,omitempty"`
	TermsURL    string `json:"terms_url,omitempty"`
	// AttributionDefault (#2151, read-only) is the credit used while
	// Attribution is empty: the source's organization, else its host. The
	// admin form prefills Attribution with it.
	AttributionDefault string `json:"attribution_default,omitempty"`
	// OptOut (#1483): set when the publisher has asked to stop being
	// fetched. The recurring importer (fetch-all) skips opted-out sources;
	// already-imported events and their attribution are left as-is.
	OptOut bool `json:"opt_out,omitempty"`
	// RobotsAck* (#1545): recorded acceptance that robots.txt restricts this
	// feed. Empty RobotsAckAt = not acknowledged. Acknowledged sources are
	// fetched only by an explicit manual action, never by fetch-all.
	RobotsAckAt     string `json:"robots_ack_at,omitempty"`
	RobotsAckBy     string `json:"robots_ack_by,omitempty"`
	RobotsAckReason string `json:"robots_ack_reason,omitempty"`
	RobotsAckRule   string `json:"robots_ack_rule,omitempty"`
	// MaxPastDays / MaxFutureDays (#1578): the import window; see fetch_window.go.
	MaxPastDays   int `json:"max_past_days"`
	MaxFutureDays int `json:"max_future_days"`
	// PublishMode (#2026): "auto" publishes imported events at once;
	// "review" stores new ones unpublished until an admin publishes or
	// rejects them. Updates never change an event's publish state.
	PublishMode string `json:"publish_mode"`
	// MissingAction (#2028): what happens to an upcoming event missing
	// from two successful runs in a row: "flag" or "cancel".
	MissingAction string `json:"missing_action"`
	// SitemapPath (#2391), type sitemap-ical: the path prefix of the event
	// pages in the sitemap (e.g. /Veranstaltung/).
	SitemapPath string `json:"sitemap_path,omitempty"`
	// FetchIntervalHours (#2395): the scheduled fetch (fetch-all) takes the
	// source at most this often; "run now" ignores it. Default 1.
	FetchIntervalHours int `json:"fetch_interval_hours"`
	// RobotsRule is the robots.txt rule that disallows this URL right now.
	// Not stored: set only on the single-source GET (see getFetchSource).
	RobotsRule string `json:"robots_rule,omitempty"`
}

// KuferConfig is the JSON stored in fetch_sources.kufer_config for type="kufer"
// sources (#932). The site's base domain is derived from fetch_sources.url
// itself (the admin-supplied single example event URL, e.g.
// https://www.vhs-delmenhorst.de/fileadmin/kuferweb/webbasys/ics.php?knr=26B8902) —
// the same "url" field every other fetch type already uses. Keywords drive the
// per-source course search. SearchURL/SearchMethod are an optional manual
// override used when none of the known search-endpoint conventions can be
// auto-probed successfully.
type KuferConfig struct {
	Keywords     []string `json:"keywords"`
	SearchURL    string   `json:"search_url,omitempty"`
	SearchMethod string   `json:"search_method,omitempty"`
}

// fetchSourceCols is the SELECT column list for fetch_sources rows.
const fetchSourceCols = "id, url, type, tags, COALESCE((SELECT GROUP_CONCAT(dance_id) FROM fetch_source_dances WHERE fetch_source_id = id),''), organization_id, last_fetched_at, last_result, created_at, template_id, template_mode, COALESCE(template_data,''), COALESCE(kufer_config,''), COALESCE(category_filter,''), imported_once, licence, attribution, terms_url, opt_out, robots_ack_at, robots_ack_by, robots_ack_reason, robots_ack_rule, max_past_days, max_future_days, publish_mode, missing_action, sitemap_path, fetch_interval_hours, COALESCE((SELECT o.name FROM organizations o WHERE o.id = organization_id), '')"

func scanFetchSource(s scanner) (FetchSource, error) {
	var src FetchSource
	var tagsJSON, danceIDsCSV, categoryFilterJSON string
	var lastFetched, lastResult sql.NullString
	var orgID, templateID sql.NullInt64
	var templateMode sql.NullString
	var orgName string
	if err := s.Scan(&src.ID, &src.URL, &src.Type, &tagsJSON, &danceIDsCSV, &orgID, &lastFetched, &lastResult, &src.CreatedAt, &templateID, &templateMode, &src.TemplateData, &src.KuferConfig, &categoryFilterJSON, &src.ImportedOnce, &src.Licence, &src.Attribution, &src.TermsURL, &src.OptOut, &src.RobotsAckAt, &src.RobotsAckBy, &src.RobotsAckReason, &src.RobotsAckRule, &src.MaxPastDays, &src.MaxFutureDays, &src.PublishMode, &src.MissingAction, &src.SitemapPath, &src.FetchIntervalHours, &orgName); err != nil {
		return FetchSource{}, err
	}
	src.AttributionDefault = defaultSourceAttribution(src.URL, orgName) // #2151
	if tagsJSON != "" {
		json.Unmarshal([]byte(tagsJSON), &src.Tags)
	}
	if categoryFilterJSON != "" {
		json.Unmarshal([]byte(categoryFilterJSON), &src.CategoryFilter)
	}
	if danceIDsCSV != "" {
		for part := range strings.SplitSeq(danceIDsCSV, ",") {
			if id, err := strconv.Atoi(strings.TrimSpace(part)); err == nil {
				src.DanceIDs = append(src.DanceIDs, id)
			}
		}
	}
	if orgID.Valid {
		id := int(orgID.Int64)
		src.OrganizationID = &id
	}
	if lastFetched.Valid {
		src.LastFetchedAt = epochStrToRFC3339(lastFetched.String)
	}
	if lastResult.Valid {
		src.LastResult = lastResult.String
	}
	if templateID.Valid {
		id := int(templateID.Int64)
		src.TemplateID = &id
	}
	if templateMode.Valid {
		src.TemplateMode = templateMode.String
	}
	return src, nil
}

// upsertFetchSource inserts or updates a fetch source by URL, returning its id.
func upsertFetchSource(rawURL, typ string, tags []string, orgID *int, callerID int) (int64, error) {
	tagsJSON, _ := json.Marshal(tags)
	var id int64
	err := db.QueryRow("SELECT id FROM fetch_sources WHERE url = ?", rawURL).Scan(&id)
	if errors.Is(err, sql.ErrNoRows) {
		var orgVal any
		if orgID != nil {
			orgVal = *orgID
		}
		result, err := db.Exec(
			"INSERT INTO fetch_sources (url, type, tags, organization_id, created_by_id) VALUES (?, ?, ?, ?, ?)",
			rawURL, typ, string(tagsJSON), orgVal, callerID,
		)
		if err != nil {
			return 0, err
		}
		return result.LastInsertId()
	}
	if err != nil {
		return 0, err
	}
	var orgVal any
	if orgID != nil {
		orgVal = *orgID
	}
	_, err = db.Exec("UPDATE fetch_sources SET type = ?, tags = ?, organization_id = ? WHERE id = ?", typ, string(tagsJSON), orgVal, id)
	return id, err
}

func setFetchSourceDances(id int, danceIDs []int) error {
	if _, err := db.Exec("DELETE FROM fetch_source_dances WHERE fetch_source_id = ?", id); err != nil {
		return err
	}
	for _, danceID := range danceIDs {
		if _, err := db.Exec("INSERT OR IGNORE INTO fetch_source_dances (fetch_source_id, dance_id) VALUES (?, ?)", id, danceID); err != nil {
			return err
		}
	}
	return nil
}

// GET /api/v1/fetchurl
func getFetchSources(w http.ResponseWriter, r *http.Request) {
	callerID, callerRole := callerFromRequest(r)
	if callerRole == RolePublisher {
		writeError(w, "Forbidden: publishers may not access fetch sources", http.StatusForbidden)
		return
	}

	query := "SELECT " + fetchSourceCols + " FROM fetch_sources"
	var args []any
	if callerRole != RoleAdmin {
		query += " WHERE organization_id IN (SELECT organization_id FROM organization_members WHERE user_id = ?)"
		args = append(args, callerID)
	}
	writeTotalCountHeader(w, query, args)
	applyListPagination(r, "id ASC", &query, &args)

	rows, err := db.Query(query, args...)
	if err != nil {
		writeInternalError(w, err)
		return
	}
	defer rows.Close()

	var sources []FetchSource
	for rows.Next() {
		src, err := scanFetchSource(rows)
		if err != nil {
			writeInternalError(w, err)
			return
		}
		sources = append(sources, src)
	}

	writeJSON(w, sources)
}

// GET /api/v1/fetchurl/{id}
func getFetchSource(w http.ResponseWriter, r *http.Request) {
	callerID, callerRole := callerFromRequest(r)
	if callerRole == RolePublisher {
		writeError(w, "Forbidden: publishers may not access fetch sources", http.StatusForbidden)
		return
	}
	id := r.PathValue("id")
	src, err := scanFetchSource(db.QueryRow(
		"SELECT "+fetchSourceCols+" FROM fetch_sources WHERE id = ?", id,
	))
	if !rowOr404(w, err, "Fetch source not found") {
		return
	}
	if callerRole != RoleAdmin {
		if !requireExistingOrgMember(w, callerID, nullIntFromPtr(src.OrganizationID)) {
			return
		}
	}

	// The restriction is shown on the single-source view only: listing every
	// feed would look up robots.txt for each host on every page load.
	if rule := robotsDisallowRule(r.Context(), src.URL); rule != "" {
		src.RobotsRule = rule
	}
	writeJSON(w, src)
}

// POST /api/v1/feeds/{id}/robots-ack — an admin or member of the source's
// organization accepts that robots.txt restricts this feed (#1545). The feed
// is then fetched on manual action only. Stores who accepted, when, why and
// against which rule. Does nothing when robots.txt does not restrict the feed.
func robotsAckFetchSource(w http.ResponseWriter, r *http.Request) {
	callerID, callerRole := callerFromRequest(r)
	if callerRole == RolePublisher {
		writeError(w, "Forbidden: publishers may not trigger fetch sources", http.StatusForbidden)
		return
	}
	id := r.PathValue("id")
	src, err := scanFetchSource(db.QueryRow(
		"SELECT "+fetchSourceCols+" FROM fetch_sources WHERE id = ?", id,
	))
	if !rowOr404(w, err, "Fetch source not found") {
		return
	}
	if callerRole != RoleAdmin {
		if !requireExistingOrgMember(w, callerID, nullIntFromPtr(src.OrganizationID)) {
			return
		}
	}
	var ack robotsAckRequest
	if !decodeJSONBody(w, r, &ack) {
		return
	}
	rule := robotsDisallowRule(r.Context(), src.URL)
	if rule == "" {
		writeJSON(w, src)
		return
	}
	recordRobotsAck(&src, rule, ack.RobotsAckReason, resolveDisplayName(callerID))
	logging.Infof("robots-ack: source_id=%d url=%q rule=%q caller=%d", src.ID, src.URL, rule, callerID)
	writeJSON(w, src)
}

// PATCH /api/v1/fetchurl/{id}
func patchFetchSource(w http.ResponseWriter, r *http.Request) {
	callerID, callerRole := callerFromRequest(r)
	if callerRole == RolePublisher {
		writeError(w, "Forbidden: publishers may not modify fetch sources", http.StatusForbidden)
		return
	}
	id := r.PathValue("id")
	src, err := scanFetchSource(db.QueryRow(
		"SELECT "+fetchSourceCols+" FROM fetch_sources WHERE id = ?", id,
	))
	if !rowOr404(w, err, "not found") {
		return
	}
	if callerRole != RoleAdmin {
		if !requireExistingOrgMember(w, callerID, nullIntFromPtr(src.OrganizationID)) {
			return
		}
	}

	var req FetchSourcePatchRequest
	if !decodeJSONBody(w, r, &req) {
		return
	}
	if err := validateFetchWindow(req.MaxPastDays, req.MaxFutureDays); err != nil {
		writeError(w, err.Error(), http.StatusBadRequest)
		return
	}
	if req.MissingAction != "" && !validMissingAction(req.MissingAction) {
		writeError(w, errMissingAction, http.StatusBadRequest)
		return
	}
	if !validPublishMode(req.PublishMode) {
		writeError(w, errPublishMode, http.StatusBadRequest)
		return
	}

	if req.Type != "" {
		src.Type = req.Type
	}
	if src.Type == fetchTypeActivityPub {
		if _, role := callerFromRequest(r); role != RoleAdmin {
			writeError(w, "Forbidden: only admins may edit fediverse accounts", http.StatusForbidden)
			return
		}
		if req.OrganizationID == nil {
			writeError(w, "a fediverse account needs an organization to follow it from", http.StatusBadRequest)
			return
		}
	}
	if req.SitemapPath != nil {
		src.SitemapPath = strings.TrimSpace(*req.SitemapPath)
	}
	if req.FetchIntervalHours != nil {
		if !validFetchInterval(*req.FetchIntervalHours) {
			writeFieldError(w, "fetch_interval_hours", "invalid", errFetchInterval, http.StatusBadRequest)
			return
		}
		src.FetchIntervalHours = *req.FetchIntervalHours
	}
	if src.Type == fetchTypeSitemapICal && !validSitemapPath(src.SitemapPath) {
		writeFieldError(w, "sitemap_path", "required", errSitemapPathRequired, http.StatusBadRequest)
		return
	}
	if req.Tags != nil {
		src.Tags = req.Tags
	}
	if req.CategoryFilter != nil {
		src.CategoryFilter = req.CategoryFilter
	}
	src.DanceIDs = req.DanceIDs
	src.OrganizationID = req.OrganizationID
	src.TemplateID = req.TemplateID
	src.TemplateMode = req.TemplateMode
	src.TemplateData = req.TemplateData
	src.KuferConfig = req.KuferConfig
	src.Licence = req.Licence
	src.Attribution = req.Attribution
	src.TermsURL = req.TermsURL
	src.OptOut = req.OptOut
	if src.TemplateID == nil {
		src.TemplateData = ""
	}

	tagsJSON, _ := json.Marshal(src.Tags)
	categoryFilterJSON, _ := json.Marshal(src.CategoryFilter)
	var orgVal any
	if src.OrganizationID != nil {
		orgVal = *src.OrganizationID
	}
	var tplVal any
	if src.TemplateID != nil {
		tplVal = *src.TemplateID
	}
	var tplDataVal any
	if src.TemplateData != "" {
		tplDataVal = src.TemplateData
	}
	var kuferVal any
	if src.KuferConfig != "" {
		kuferVal = src.KuferConfig
	}
	if _, err := db.Exec(
		"UPDATE fetch_sources SET type = ?, tags = ?, organization_id = ?, template_id = ?, template_mode = ?, template_data = ?, kufer_config = ?, category_filter = ?, licence = ?, attribution = ?, terms_url = ?, opt_out = ?, sitemap_path = ?, fetch_interval_hours = ?, updated_at = strftime('%s','now'), updated_by = ? WHERE id = ?",
		src.Type, string(tagsJSON), orgVal, tplVal, src.TemplateMode, tplDataVal, kuferVal, string(categoryFilterJSON), src.Licence, src.Attribution, src.TermsURL, src.OptOut, src.SitemapPath, src.FetchIntervalHours, resolveDisplayName(callerID), src.ID,
	); err != nil {
		writeInternalError(w, err)
		return
	}
	if err := setFetchSourceDances(src.ID, src.DanceIDs); err != nil {
		writeInternalError(w, err)
		return
	}
	if err := setFetchSourceWindow(src.ID, req.MaxPastDays, req.MaxFutureDays); err != nil {
		writeInternalError(w, err)
		return
	}
	if req.PublishMode != "" {
		if _, err := db.Exec("UPDATE fetch_sources SET publish_mode = ? WHERE id = ?", req.PublishMode, src.ID); err != nil {
			writeInternalError(w, err)
			return
		}
		src.PublishMode = req.PublishMode
	}
	if req.MissingAction != "" {
		if _, err := db.Exec("UPDATE fetch_sources SET missing_action = ? WHERE id = ?", req.MissingAction, src.ID); err != nil {
			writeInternalError(w, err)
			return
		}
		src.MissingAction = req.MissingAction
	}
	if req.MaxPastDays != nil {
		src.MaxPastDays = *req.MaxPastDays
	}
	if req.MaxFutureDays != nil {
		src.MaxFutureDays = *req.MaxFutureDays
	}

	writeJSON(w, src)
}

// fetchFailureAlertThreshold is the number of consecutive failed runs a fetch
// source must accumulate before admins are alerted. Transient network
// hiccups (one-off timeouts, momentary TLS issues) resolve on their own
// within a run or two and shouldn't page anyone.
const fetchFailureAlertThreshold = 3

// recordFetchResult persists the outcome of a fetch-source run (last_result,
// consecutive_failures) and, when a source crosses fetchFailureAlertThreshold
// consecutive failures, notifies admins exactly once — not on every
// subsequent failed run — so a persistently broken feed is surfaced without
// spamming on every retry. The counter (and alert eligibility) resets to 0 on
// the next successful run.
func recordFetchResult(src FetchSource, events int, fetchErr error) {
	// Serialized with the imports' writes (#1561) so this bookkeeping write
	// doesn't lose a race for SQLite's write lock.
	if fetchErr != nil {
		var failures int
		importWriteMu.Lock()
		db.QueryRow("UPDATE fetch_sources SET last_result = ?, consecutive_failures = consecutive_failures + 1 WHERE id = ? RETURNING consecutive_failures",
			"error: "+fetchErr.Error(), src.ID).Scan(&failures)
		importWriteMu.Unlock()
		if failures == fetchFailureAlertThreshold {
			notifyAdminsFetchFailure(src, failures, fetchErr)
		}
		return
	}
	importWriteMu.Lock()
	result := fmt.Sprintf("%d", events)
	if _, ok := notModifiedRuns.LoadAndDelete(src.ID); ok { // #2395
		result = "not modified (HTTP 304)"
	}
	if note, ok := missingNotes.LoadAndDelete(src.ID); ok { // #2028, #2391
		result += "; " + note.(string)
	}
	db.Exec("UPDATE fetch_sources SET last_result = ?, consecutive_failures = 0 WHERE id = ?",
		result, src.ID)
	importWriteMu.Unlock()
}

// notifyAdminsFetchFailure alerts admin users that a fetch source has failed
// fetchFailureAlertThreshold times in a row.
func notifyAdminsFetchFailure(src FetchSource, failures int, fetchErr error) {
	msg := fmt.Sprintf("Fetch source #%d (%s) has failed %d times in a row: %v — check /admin/fetchurls.", src.ID, src.URL, failures, fetchErr)
	forEachAdmin(func(id int, email, chatID, matrixID string, matrixVerified bool) {
		notifyUser(chatID, matrixID, matrixVerified, email, "Fetch source failing", msg)
	})
}

// POST /api/v1/fetchurl
func fetchURL(w http.ResponseWriter, r *http.Request) {
	callerID, callerRole := callerFromRequest(r)
	if callerRole == RolePublisher {
		writeError(w, "Forbidden: publishers may not create fetch sources", http.StatusForbidden)
		return
	}
	if callerRole != RoleAdmin && callerRole != RoleUser {
		writeError(w, "Forbidden", http.StatusForbidden)
		return
	}

	var req FetchURLRequest
	if !decodeJSONBody(w, r, &req) {
		return
	}
	if err := validateFetchWindow(req.MaxPastDays, req.MaxFutureDays); err != nil {
		writeError(w, err.Error(), http.StatusBadRequest)
		return
	}
	if req.MissingAction != "" && !validMissingAction(req.MissingAction) {
		writeError(w, errMissingAction, http.StatusBadRequest)
		return
	}
	if !validPublishMode(req.PublishMode) {
		writeError(w, errPublishMode, http.StatusBadRequest)
		return
	}
	if req.MissingAction == "" {
		req.MissingAction = missingActionFlag
	}
	if req.PublishMode == "" {
		req.PublishMode = publishModeAuto
	}

	if !strings.Contains(req.URL, "://") {
		req.URL = "https://" + req.URL
	}
	// webcal:// and webcals:// are iCal subscription aliases (the latter the
	// secure variant, analogous to http/https); treat both as https.
	lowerURL := strings.ToLower(req.URL)
	if strings.HasPrefix(lowerURL, "webcals://") {
		req.URL = "https://" + req.URL[len("webcals://"):]
	} else if strings.HasPrefix(lowerURL, "webcal://") {
		req.URL = "https://" + req.URL[len("webcal://"):]
	}
	parsed, err := url.Parse(req.URL)
	if err != nil || (parsed.Scheme != "http" && parsed.Scheme != "https") {
		writeError(w, "URL must use http or https scheme", http.StatusBadRequest)
		return
	}

	if req.Type == "" {
		req.Type = detectFetchType(req.URL)
	}
	if !validFetchType(req.Type) {
		writeError(w, "Unsupported type; use 'ical', 'rss', or 'folkdance-json'", http.StatusBadRequest)
		return
	}
	if req.FetchIntervalHours != nil && !validFetchInterval(*req.FetchIntervalHours) {
		writeFieldError(w, "fetch_interval_hours", "invalid", errFetchInterval, http.StatusBadRequest)
		return
	}
	// #2391: a sitemap-ical source needs the path of its event pages.
	req.SitemapPath = strings.TrimSpace(req.SitemapPath)
	if req.Type == fetchTypeSitemapICal && !validSitemapPath(req.SitemapPath) {
		writeFieldError(w, "sitemap_path", "required", errSitemapPathRequired, http.StatusBadRequest)
		return
	}

	if req.OrganizationID == nil && req.Organization != "" {
		req.OrganizationID = ensureOrgByName(req.Organization)
	}
	// #2024: a fediverse account is followed from an organization's actor,
	// so it needs one; and only admins may follow accounts.
	if req.Type == fetchTypeActivityPub {
		if callerRole != RoleAdmin {
			writeError(w, "Forbidden: only admins may add fediverse accounts", http.StatusForbidden)
			return
		}
		if req.OrganizationID == nil {
			writeError(w, "a fediverse account needs an organization to follow it from", http.StatusBadRequest)
			return
		}
		if parsed.Scheme != "https" {
			writeError(w, "a fediverse account must be an https actor URL", http.StatusBadRequest)
			return
		}
	}
	if callerRole != RoleAdmin {
		if req.OrganizationID == nil || !isOrgMember(callerID, *req.OrganizationID) {
			writeError(w, "Forbidden: organization_id must be one you belong to", http.StatusForbidden)
			return
		}
	}

	// robots.txt (#1545): saving a feed that robots.txt disallows requires the
	// caller to accept the restriction. Refused before anything is written, so
	// the UI can show the notice and resend with robots_ack set.
	robotsRule := ""
	if req.Type != fetchTypeActivityPub { // #2024: an actor isn't crawled
		robotsRule = robotsDisallowRule(r.Context(), req.URL)
	}
	if robotsRule != "" && !req.RobotsAck {
		writeErrorCode(w, "robots_not_acknowledged", fmt.Sprintf("robots.txt restricts this URL (%s); confirm to save it as manual-only", robotsRule), http.StatusConflict)
		return
	}

	sourceID, err := upsertFetchSource(req.URL, req.Type, req.Tags, req.OrganizationID, callerID)
	if err != nil {
		writeInternalError(w, err)
		return
	}

	if req.TemplateID != nil || req.TemplateMode != "" {
		var tplVal any
		if req.TemplateID != nil {
			tplVal = *req.TemplateID
		}
		var tplDataVal any
		if req.TemplateData != "" {
			tplDataVal = req.TemplateData
		}
		db.Exec("UPDATE fetch_sources SET template_id = ?, template_mode = ?, template_data = ? WHERE id = ?",
			tplVal, req.TemplateMode, tplDataVal, sourceID)
	}
	if req.KuferConfig != "" {
		db.Exec("UPDATE fetch_sources SET kufer_config = ? WHERE id = ?", req.KuferConfig, sourceID)
	}
	if req.CategoryFilter != nil {
		categoryFilterJSON, _ := json.Marshal(req.CategoryFilter)
		db.Exec("UPDATE fetch_sources SET category_filter = ? WHERE id = ?", string(categoryFilterJSON), sourceID)
	}
	if err := setFetchSourceWindow(int(sourceID), req.MaxPastDays, req.MaxFutureDays); err != nil {
		writeInternalError(w, err)
		return
	}
	db.Exec("UPDATE fetch_sources SET publish_mode = ?, missing_action = ?, sitemap_path = ? WHERE id = ?", req.PublishMode, req.MissingAction, req.SitemapPath, sourceID)
	if req.FetchIntervalHours != nil {
		db.Exec("UPDATE fetch_sources SET fetch_interval_hours = ? WHERE id = ?", *req.FetchIntervalHours, sourceID)
	}

	src := FetchSource{ID: int(sourceID), URL: req.URL, Type: req.Type, Tags: req.Tags, OrganizationID: req.OrganizationID, TemplateID: req.TemplateID, TemplateMode: req.TemplateMode, TemplateData: req.TemplateData, KuferConfig: req.KuferConfig, CategoryFilter: req.CategoryFilter, PublishMode: req.PublishMode, MissingAction: req.MissingAction, SitemapPath: req.SitemapPath}
	if robotsRule != "" {
		recordRobotsAck(&src, robotsRule, req.RobotsAckReason, resolveDisplayName(callerID))
	}
	if skipScheduledFetch(src) {
		// #2024: nothing to fetch; events arrive in the inbox once the
		// account accepts the follow.
		writeJSONStatus(w, http.StatusCreated, []Event{})
		return
	}
	allEvents, counts, err := importFromSource(r.Context(), src)
	if err != nil {
		recordFetchResult(src, 0, err)
		logging.Errorf("fetchurl: source_id=%d url=%q type=%s result=error caller=%d err=%v", src.ID, src.URL, src.Type, callerID, err)
		writeError(w, err.Error(), http.StatusBadGateway)
		return
	}
	recordFetchResult(src, len(allEvents), nil)
	logging.Infof("fetchurl: source_id=%d url=%q type=%s result=ok events=%d caller=%d", src.ID, src.URL, src.Type, len(allEvents), callerID)

	w.Header().Set("Content-Type", "application/json")
	if counts.AllNew() && len(allEvents) > 0 {
		w.WriteHeader(http.StatusCreated)
	}
	json.NewEncoder(w).Encode(allEvents)
}

type BulkSourceResult struct {
	URL        string `json:"url"`
	SourceID   int    `json:"source_id"`
	Events     int    `json:"events"`
	AllCreated bool   `json:"all_created"`
	Error      string `json:"error,omitempty"`
}

// DELETE /api/v1/fetchurl/{id}
func deleteFetchSource(w http.ResponseWriter, r *http.Request) {
	callerID, callerRole := callerFromRequest(r)
	if callerRole == RolePublisher {
		writeError(w, "Forbidden: publishers may not delete fetch sources", http.StatusForbidden)
		return
	}
	if callerRole != RoleAdmin && callerRole != RoleUser {
		writeError(w, "Forbidden", http.StatusForbidden)
		return
	}
	id := r.PathValue("id")
	if callerRole != RoleAdmin {
		src, err := scanFetchSource(db.QueryRow("SELECT "+fetchSourceCols+" FROM fetch_sources WHERE id = ?", id))
		if !rowOr404(w, err, "Fetch source not found") {
			return
		}
		if !requireExistingOrgMember(w, callerID, nullIntFromPtr(src.OrganizationID)) {
			return
		}
	}
	result, err := db.Exec("DELETE FROM fetch_sources WHERE id = ?", id)
	if err != nil {
		writeInternalError(w, err)
		return
	}
	if n, _ := result.RowsAffected(); n == 0 {
		writeError(w, "Fetch source not found", http.StatusNotFound)
		return
	}
	w.WriteHeader(http.StatusNoContent)
}

// POST /api/v1/fetchurl/bulk-delete
func bulkDeleteFetchSources(w http.ResponseWriter, r *http.Request) {
	callerID, callerRole := callerFromRequest(r)
	if callerRole == RolePublisher {
		writeError(w, "Forbidden: publishers may not delete fetch sources", http.StatusForbidden)
		return
	}
	if callerRole != RoleAdmin && callerRole != RoleUser {
		writeError(w, "Forbidden", http.StatusForbidden)
		return
	}
	var req struct {
		IDs []int `json:"ids"`
	}
	if !decodeJSONBody(w, r, &req) {
		return
	}
	if len(req.IDs) == 0 {
		writeError(w, "ids required", http.StatusBadRequest)
		return
	}
	// #1316: was one SELECT per id to check org membership; batched into a
	// single WHERE id IN (...) lookup instead, same shape bulkFetchURLsByIDs
	// below already uses.
	toDelete := req.IDs
	if callerRole != RoleAdmin {
		memberOrgs := userOrgSet(callerID)
		args := make([]any, len(req.IDs))
		for i, id := range req.IDs {
			args[i] = id
		}
		query := "SELECT " + fetchSourceCols + " FROM fetch_sources WHERE id IN (" + sqlPlaceholders(len(req.IDs)) + ")"
		rows, err := db.Query(query, args...)
		if err != nil {
			writeInternalError(w, err)
			return
		}
		toDelete = nil
		for rows.Next() {
			src, err := scanFetchSource(rows)
			if err != nil {
				continue
			}
			if src.OrganizationID != nil && memberOrgs[*src.OrganizationID] {
				toDelete = append(toDelete, src.ID)
			}
		}
		rows.Close()
	}
	for _, id := range toDelete {
		db.Exec("DELETE FROM fetch_sources WHERE id = ?", id)
	}
	w.WriteHeader(http.StatusNoContent)
}

// POST /api/v1/fetchurl/bulk-fetch
func bulkFetchURLsByIDs(w http.ResponseWriter, r *http.Request) {
	callerID, callerRole := callerFromRequest(r)
	if callerRole == RolePublisher {
		writeError(w, "Forbidden: publishers may not access fetch sources", http.StatusForbidden)
		return
	}
	if callerRole != RoleAdmin && callerRole != RoleUser {
		writeError(w, "Forbidden", http.StatusForbidden)
		return
	}
	var req struct {
		IDs []int `json:"ids"`
	}
	if !decodeJSONBody(w, r, &req) {
		return
	}
	if len(req.IDs) == 0 {
		writeError(w, "ids required", http.StatusBadRequest)
		return
	}

	args := make([]any, len(req.IDs))
	for i, id := range req.IDs {
		args[i] = id
	}
	query := "SELECT " + fetchSourceCols + " FROM fetch_sources WHERE id IN (" + sqlPlaceholders(len(req.IDs)) + ")"
	rows, err := db.Query(query, args...)
	if err != nil {
		writeInternalError(w, err)
		return
	}
	defer rows.Close()
	memberOrgs := userOrgSet(callerID)
	var sources []FetchSource
	for rows.Next() {
		src, err := scanFetchSource(rows)
		if err != nil {
			continue
		}
		if callerRole != RoleAdmin {
			if src.OrganizationID == nil || !memberOrgs[*src.OrganizationID] {
				continue
			}
		}
		if skipScheduledFetch(src) {
			continue // #2024: push-only
		}
		sources = append(sources, src)
	}

	results := make([]BulkSourceResult, len(sources))
	var wg sync.WaitGroup
	ctx := r.Context()
	for i, src := range sources {
		wg.Add(1)
		go func(i int, src FetchSource) {
			defer wg.Done()
			events, counts, err := importFromSource(ctx, src)
			if err != nil {
				recordFetchResult(src, 0, err)
				results[i] = BulkSourceResult{URL: src.URL, SourceID: src.ID, Error: err.Error()}
				return
			}
			recordFetchResult(src, len(events), nil)
			results[i] = BulkSourceResult{URL: src.URL, SourceID: src.ID, Events: len(events), AllCreated: counts.AllNew()}
		}(i, src)
	}
	wg.Wait()

	writeJSON(w, results)
}

// POST /api/v1/fetchurl/bulk-assign-org
func bulkAssignFetchSourceOrg(w http.ResponseWriter, r *http.Request) {
	userRole := r.Header.Get("X-User-Role")
	if userRole != RoleAdmin {
		writeError(w, "Forbidden", http.StatusForbidden)
		return
	}
	var req struct {
		IDs            []int `json:"ids"`
		OrganizationID *int  `json:"organization_id"`
	}
	if !decodeJSONBody(w, r, &req) {
		return
	}
	if len(req.IDs) == 0 {
		writeError(w, "ids required", http.StatusBadRequest)
		return
	}
	for _, id := range req.IDs {
		db.Exec("UPDATE fetch_sources SET organization_id = ? WHERE id = ?", req.OrganizationID, id)
	}
	w.WriteHeader(http.StatusNoContent)
}
