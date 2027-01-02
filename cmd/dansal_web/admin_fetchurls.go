package main

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"github.com/ademant/dansal/internal/logging"
	"net/http"
	"net/url"
	"strconv"
	"strings"
)

// ── Fetch sources ─────────────────────────────────────────────────────────────

type AdminFetchurlsData struct {
	Sources []FetchSource
	OrgMap  map[int]Organization
	Orgs    []Organization
	IsAdmin bool
	// PendingSuggestionCount (#1333 phase 2) is how many pending_fetch_suggestions
	// rows this caller may review — client.ListFetchSuggestions already applies
	// the same admin-vs-org-member filter the review page itself uses, so this
	// count is exactly "how many are actionable for them", not a raw total.
	PendingSuggestionCount int
	// APFollow (#2024): follow state of each activitypub source, by id.
	APFollow map[int]string
}

type AdminFetchurlEditData struct {
	Source                FetchSource
	Orgs                  []Organization
	OrgMap                map[int]Organization
	Dances                []Dance
	SelectedDanceNames    map[string]bool
	Templates             []EventTemplate
	ErrorKey              string
	ErrorDetail           string // #1421: API validation message / reference
	ErrorField, ErrorCode string // #2217: the field the API refused, marked by base.js
	ErrorRef              string
	KuferKeywords         string
	KuferSearchURL        string
	KuferSearchMethod     string
	// FollowState (#2024): pending, accepted, rejected or "" (activitypub only).
	FollowState string
}

// kuferEditFields extracts the display fields for the edit form from a
// source's stored kufer_config JSON.
func kuferEditFields(src FetchSource) (keywords, searchURL, searchMethod string) {
	if src.KuferConfig == "" {
		return "", "", ""
	}
	var cfg KuferConfig
	if json.Unmarshal([]byte(src.KuferConfig), &cfg) != nil {
		return "", "", ""
	}
	return strings.Join(cfg.Keywords, ", "), cfg.SearchURL, cfg.SearchMethod
}

func adminFetchurlsHandler(cfg *Config, tmpls *Templates, db *sql.DB, client *DansalClient, i18n *I18n) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		su, ok := requireLogin(w, r)
		if !ok {
			return
		}
		token := getSessionToken(r)
		sources, err := client.GetFetchSources(r.Context(), token)
		if err != nil {
			http.Error(w, "could not load feed sources", http.StatusBadGateway)
			return
		}
		orgs, _ := client.GetOrganizations(r.Context())
		orgMap := buildOrgMap(orgs)
		isAdmin := su.Role == "admin"
		if !isAdmin {
			sources = filterByUserOrgs(sources, func(s FetchSource) []int {
				if s.OrganizationID != nil {
					return []int{*s.OrganizationID}
				}
				return nil
			}, memberOrgSet(r, client, su))
		}
		apFollow := map[int]string{}
		for _, s := range sources {
			if s.Type == "activitypub" {
				apFollow[s.ID] = apFollowState(db, s.OrganizationID, s.URL)
			}
		}
		pendingSuggestions, _ := client.ListFetchSuggestions(r.Context(), token)
		title := i18n.T(r, "admin_fetchurls_title")
		renderTemplate(w, tmpls.adminFetchurls, tmplData(r, cfg, i18n, title, AdminFetchurlsData{
			Sources:                sources,
			OrgMap:                 orgMap,
			Orgs:                   orgs,
			IsAdmin:                isAdmin,
			PendingSuggestionCount: len(pendingSuggestions),
			APFollow:               apFollow,
		}))
	}
}

type AdminFetchurlNewData struct {
	Orgs      []Organization
	Templates []EventTemplate
	// RobotsNotice (#1545) is the API's "robots.txt restricts this URL (rule)"
	// message; the form then asks for the acceptance checkbox.
	RobotsNotice          string
	ErrorKey              string
	ErrorDetail           string // #1421: API validation message / reference
	ErrorField, ErrorCode string // #2217: the field the API refused, marked by base.js
	ErrorRef              string
	URL                   string
	Type                  string
	OrgID                 int
	TemplateID            int
	TemplateMode          string
	FromImport            bool
	CreatedAfter          string
	KuferKeywords         string
	KuferSearchURL        string
	KuferSearchMethod     string
	SitemapPath           string // #2391
	FetchIntervalHours    int    // #2395
}

// kuferConfigFromForm builds the JSON stored in fetch_sources.kufer_config
// from the admin form's keyword textfield + optional manual override fields.
func kuferConfigFromForm(r *http.Request) string {
	rawKeywords := strings.TrimSpace(r.FormValue("kufer_keywords"))
	if rawKeywords == "" {
		return ""
	}
	var keywords []string
	for _, kw := range strings.Split(rawKeywords, ",") {
		if kw = strings.TrimSpace(kw); kw != "" {
			keywords = append(keywords, kw)
		}
	}
	cfg := KuferConfig{
		Keywords:     keywords,
		SearchURL:    strings.TrimSpace(r.FormValue("kufer_search_url")),
		SearchMethod: r.FormValue("kufer_search_method"),
	}
	b, err := json.Marshal(cfg)
	if err != nil {
		logging.Errorf("could not marshal kufer config: %v", err)
		return ""
	}
	return string(b)
}

func adminFetchurlNewPageHandler(cfg *Config, tmpls *Templates, db *sql.DB, client *DansalClient, i18n *I18n) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		su, ok := requireLogin(w, r)
		if !ok {
			return
		}
		orgs, err := client.GetOrganizations(r.Context())
		if err != nil {
			logging.Errorf("admin fetchurl: could not load organizations: %v", err)
		}
		if su.Role != "admin" {
			userOrgSet := memberOrgSet(r, client, su)
			var filtered []Organization
			for _, o := range orgs {
				if userOrgSet[o.ID] {
					filtered = append(filtered, o)
				}
			}
			orgs = filtered
		}
		orgID, _ := strconv.Atoi(r.URL.Query().Get("org_id"))
		templateID, _ := strconv.Atoi(r.URL.Query().Get("template_id"))
		orgIDs := orgIDsForTemplates(r, client, su)
		templates, err := listTemplates(db, su.ID, orgIDs)
		if err != nil {
			logging.Errorf("admin fetchurl: could not load templates: %v", err)
		}
		title := i18n.T(r, "fetch_new_title")
		renderTemplate(w, tmpls.adminFetchurlNew, tmplData(r, cfg, i18n, title, AdminFetchurlNewData{
			Orgs:         orgs,
			Templates:    templates,
			URL:          r.URL.Query().Get("url"),
			Type:         r.URL.Query().Get("type"),
			OrgID:        orgID,
			TemplateID:   templateID,
			FromImport:   r.URL.Query().Get("from_import") != "" || r.URL.Query().Get("created_after") != "",
			CreatedAfter: r.URL.Query().Get("created_after"),
		}))
	}
}

func adminFetchurlNewPostHandler(cfg *Config, tmpls *Templates, db *sql.DB, client *DansalClient, i18n *I18n) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		su, ok := requireLogin(w, r)
		if !ok {
			return
		}
		if err := r.ParseForm(); err != nil {
			http.Error(w, "bad request", http.StatusBadRequest)
			return
		}
		rawURL := strings.TrimSpace(r.FormValue("url"))
		typ := r.FormValue("type")
		rawTags := strings.TrimSpace(r.FormValue("tags"))
		var tags []string
		for _, t := range strings.FieldsFunc(rawTags, func(r rune) bool { return r == ',' || r == ' ' }) {
			if t = strings.TrimSpace(t); t != "" {
				tags = append(tags, t)
			}
		}
		var orgID *int
		if v := r.FormValue("organization_id"); v != "" {
			if n, err := strconv.Atoi(v); err == nil {
				orgID = &n
			}
		}
		if su.Role != "admin" {
			if orgID == nil {
				forbidden(w, r)
				return
			}
			if !memberOrgSet(r, client, su)[*orgID] {
				forbidden(w, r)
				return
			}
		}
		var templateID *int
		templateMode := r.FormValue("template_mode")
		if v := r.FormValue("template_id"); v != "" {
			if n, err := strconv.Atoi(v); err == nil && n > 0 {
				templateID = &n
			}
		}
		if templateID == nil {
			templateMode = ""
		}
		createdAfter := r.FormValue("created_after")
		kuferConfig := kuferConfigFromForm(r)
		token := getSessionToken(r)
		robotsAck := r.FormValue("robots_ack") != ""
		// #2024: a fediverse account is given as @name@host or a URL and
		// resolved to its actor before the source is stored.
		var apInbox, apErrorKey string
		var err error
		if typ == "activitypub" {
			switch {
			case su.Role != "admin":
				forbidden(w, r)
				return
			case orgID == nil:
				apErrorKey = "fetch_ap_org_required"
			default:
				var apID string
				if apID, apInbox, err = resolveActorFromInput(r.Context(), client.HTTP, rawURL); err != nil {
					logging.Warnf("fetch source: resolve %q: %v", rawURL, err)
					apErrorKey = "fetch_ap_resolve_error"
				} else {
					rawURL = apID
				}
			}
			if apErrorKey != "" && err == nil {
				err = errors.New(apErrorKey)
			}
		}
		if err == nil {
			_, err = client.CreateFetchSource(r.Context(), NewFetchSource{
				URL: rawURL, Type: typ, Tags: tags, OrganizationID: orgID,
				PublishMode:        r.FormValue("publish_mode"),
				MissingAction:      r.FormValue("missing_action"),
				SitemapPath:        strings.TrimSpace(r.FormValue("sitemap_path")),
				FetchIntervalHours: formInt(r, "fetch_interval_hours"),
				KuferConfig:        kuferConfig,
				RobotsAck:          robotsAck, RobotsAckReason: robotsAckReasonAdmin,
				TemplateID: templateID, TemplateMode: templateMode, TemplateData: fetchTemplateData(db, templateID),
			}, token)
		}
		if err == nil && typ == "activitypub" {
			invalidateAPSources()
			if ferr := followAPSource(r.Context(), cfg, db, client, *orgID, rawURL, apInbox); ferr != nil {
				logging.Errorf("fetch source: follow %s from org %d: %v", rawURL, *orgID, ferr)
			}
			// #2025: start with the account's current programme.
			if src, ok := apSourceFor(cfg, rawURL); ok {
				backfillAPSource(cfg, db, fedHTTPClient, src, "source created")
			}
		}
		if err != nil {
			robotsNotice, restricted := robotsNotAcknowledgedMessage(err)
			orgs, _ := client.GetOrganizations(r.Context())
			orgIDInt := 0
			if orgID != nil {
				orgIDInt = *orgID
			}
			templates, _ := listTemplates(db, su.ID, orgIDsForTemplates(r, client, su))
			tplIDInt := 0
			if templateID != nil {
				tplIDInt = *templateID
			}
			title := i18n.T(r, "fetch_new_title")
			errorKey := "fetch_add_error"
			if apErrorKey != "" {
				errorKey = apErrorKey
			}
			if restricted {
				// Not an error in the feed itself: the user must accept robots.txt first (#1545).
				errorKey = ""
			}
			renderTemplate(w, tmpls.adminFetchurlNew, tmplData(r, cfg, i18n, title, AdminFetchurlNewData{
				Orgs:               orgs,
				Templates:          templates,
				ErrorKey:           errorKey,
				RobotsNotice:       robotsNotice,
				URL:                rawURL,
				Type:               typ,
				OrgID:              orgIDInt,
				TemplateID:         tplIDInt,
				TemplateMode:       templateMode,
				FromImport:         createdAfter != "",
				CreatedAfter:       createdAfter,
				KuferKeywords:      r.FormValue("kufer_keywords"),
				KuferSearchURL:     r.FormValue("kufer_search_url"),
				KuferSearchMethod:  r.FormValue("kufer_search_method"),
				SitemapPath:        r.FormValue("sitemap_path"),
				FetchIntervalHours: formInt(r, "fetch_interval_hours"),
			}))
			return
		}
		if createdAfter != "" {
			q := url.Values{}
			q.Set("created_after", createdAfter)
			q.Set("include_past", "1")
			http.Redirect(w, r, "/admin/events?"+q.Encode(), http.StatusSeeOther)
			return
		}
		http.Redirect(w, r, "/admin/fetchurls", http.StatusSeeOther)
	}
}

func adminFetchurlEditPageHandler(cfg *Config, tmpls *Templates, db *sql.DB, client *DansalClient, i18n *I18n) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		su, ok := requireLogin(w, r)
		if !ok {
			return
		}
		id, ok := intPathValueOr404(w, r, "id")
		if !ok {
			return
		}
		token := getSessionToken(r)
		src, err := client.GetFetchSource(r.Context(), id, token)
		if err != nil {
			http.NotFound(w, r)
			return
		}
		orgs, _ := client.GetOrganizations(r.Context())
		orgMap := buildOrgMap(orgs)
		if su.Role != "admin" {
			userOrgSet := memberOrgSet(r, client, su)
			if src.OrganizationID == nil || !userOrgSet[*src.OrganizationID] || src.Type == "activitypub" {
				forbidden(w, r)
				return
			}
		}
		orgIDs := orgIDsForTemplates(r, client, su)
		dances, _ := client.GetDances(r.Context())
		selected := buildSelectedDanceNamesFromIDs(src.DanceIDs, dances)
		templates, _ := listTemplates(db, su.ID, orgIDs)
		title := i18n.T(r, "admin_edit")
		kuferKw, kuferURL, kuferMethod := kuferEditFields(src)
		renderTemplate(w, tmpls.adminFetchurlEdit, tmplData(r, cfg, i18n, title, AdminFetchurlEditData{
			FollowState:        apFollowState(db, src.OrganizationID, src.URL),
			Source:             src,
			Orgs:               orgs,
			OrgMap:             orgMap,
			Dances:             dances,
			SelectedDanceNames: selected,
			Templates:          templates,
			KuferKeywords:      kuferKw,
			KuferSearchURL:     kuferURL,
			KuferSearchMethod:  kuferMethod,
		}))
	}
}

func adminFetchurlSaveHandler(cfg *Config, tmpls *Templates, db *sql.DB, client *DansalClient, i18n *I18n) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		su, ok := requireLogin(w, r)
		if !ok {
			return
		}
		id, ok := intPathValueOr404(w, r, "id")
		if !ok {
			return
		}
		if err := r.ParseForm(); err != nil {
			http.Error(w, "bad request", http.StatusBadRequest)
			return
		}

		typ := r.FormValue("type")
		rawTags := strings.TrimSpace(r.FormValue("tags"))
		var tags []string
		for _, t := range strings.FieldsFunc(rawTags, func(r rune) bool { return r == ',' || r == ' ' }) {
			if t = strings.TrimSpace(t); t != "" {
				tags = append(tags, t)
			}
		}
		var orgID *int
		if v := r.FormValue("organization_id"); v != "" {
			if n, err := strconv.Atoi(v); err == nil {
				orgID = &n
			}
		}

		token := getSessionToken(r)
		if su.Role != "admin" {
			userOrgSet := memberOrgSet(r, client, su)
			// Verify they own the source's current org
			existing, ferr := client.GetFetchSource(r.Context(), id, token)
			if ferr != nil || existing.OrganizationID == nil || !userOrgSet[*existing.OrganizationID] {
				forbidden(w, r)
				return
			}
			// Also verify the new org (if changed) is still theirs
			if orgID == nil || !userOrgSet[*orgID] {
				forbidden(w, r)
				return
			}
		}

		var danceIDs []int
		for _, v := range r.Form["dance_ids"] {
			if n, err2 := strconv.Atoi(v); err2 == nil {
				danceIDs = append(danceIDs, n)
			}
		}

		var templateID *int
		if v := r.FormValue("template_id"); v != "" {
			if n, err := strconv.Atoi(v); err == nil {
				templateID = &n
			}
		}
		templateMode := r.FormValue("template_mode")
		kuferConfig := kuferConfigFromForm(r)

		update := FetchSourceUpdate{
			Type:          typ,
			Tags:          tags,
			DanceIDs:      danceIDs,
			OrgID:         orgID,
			TemplateID:    templateID,
			TemplateMode:  templateMode,
			TemplateData:  fetchTemplateData(db, templateID),
			KuferConfig:   kuferConfig,
			Licence:       r.FormValue("licence"),
			Attribution:   r.FormValue("attribution"),
			TermsURL:      r.FormValue("terms_url"),
			OptOut:        r.FormValue("opt_out") != "",
			PublishMode:   r.FormValue("publish_mode"),
			MissingAction: r.FormValue("missing_action"),
			SitemapPath:   strings.TrimSpace(r.FormValue("sitemap_path")),
			// #2395
			FetchIntervalHours: formInt(r, "fetch_interval_hours"),
		}
		before, _ := client.GetFetchSource(r.Context(), id, token)
		if before.Type == "activitypub" && su.Role != "admin" {
			forbidden(w, r)
			return
		}
		if err := client.UpdateFetchSource(r.Context(), id, update, token); err != nil {
			src, _ := client.GetFetchSource(r.Context(), id, token)
			orgs, _ := client.GetOrganizations(r.Context())
			orgMap := buildOrgMap(orgs)
			dances, _ := client.GetDances(r.Context())
			selected := buildSelectedDanceNamesFromIDs(danceIDs, dances)
			templates, _ := listTemplates(db, su.ID, orgIDsForTemplates(r, client, su))
			title := i18n.T(r, "admin_edit")
			se := adminSaveError(err)
			renderTemplate(w, tmpls.adminFetchurlEdit, tmplData(r, cfg, i18n, title, AdminFetchurlEditData{
				Source:             src,
				Orgs:               orgs,
				OrgMap:             orgMap,
				Dances:             dances,
				SelectedDanceNames: selected,
				Templates:          templates,
				ErrorKey:           se.Key,
				ErrorDetail:        se.Detail,
				ErrorField:         se.Field, ErrorCode: se.Code,
				ErrorRef:          se.Ref,
				KuferKeywords:     r.FormValue("kufer_keywords"),
				KuferSearchURL:    r.FormValue("kufer_search_url"),
				KuferSearchMethod: r.FormValue("kufer_search_method"),
			}))
			return
		}
		if before.Type == "activitypub" {
			syncAPSourceFollow(r.Context(), cfg, db, client, before, orgID)
		}
		http.Redirect(w, r, "/admin/fetchurls", http.StatusSeeOther)
	}
}

// syncAPSourceFollow (#2024) follows the account from the source's (new)
// organization: Undo from the old one when it changed, and a fresh Follow
// when the follow is missing or was rejected.
func syncAPSourceFollow(ctx context.Context, cfg *Config, db *sql.DB, client *DansalClient, before FetchSource, newOrg *int) {
	invalidateAPSources()
	if before.OrganizationID != nil && (newOrg == nil || *newOrg != *before.OrganizationID) {
		unfollowAPSource(cfg, db, *before.OrganizationID, before.URL)
	}
	if newOrg == nil {
		return
	}
	inbox, err := resolveInboxURL(ctx, client, before.URL)
	if err != nil {
		logging.Errorf("fetch source %d: resolve inbox of %s: %v", before.ID, before.URL, err)
		return
	}
	if err := followAPSource(ctx, cfg, db, client, *newOrg, before.URL, inbox); err != nil {
		logging.Errorf("fetch source %d: follow %s: %v", before.ID, before.URL, err)
	}
}

func adminFetchurlDeleteHandler(cfg *Config, db *sql.DB, client *DansalClient) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		su, ok := requireLogin(w, r)
		if !ok {
			return
		}
		id, ok := intPathValueOr404(w, r, "id")
		if !ok {
			return
		}
		token := getSessionToken(r)
		src, ferr := client.GetFetchSource(r.Context(), id, token)
		if su.Role != "admin" {
			if ferr != nil || src.OrganizationID == nil || !memberOrgSet(r, client, su)[*src.OrganizationID] || src.Type == "activitypub" {
				forbidden(w, r)
				return
			}
		}
		if err := client.DeleteFetchSource(r.Context(), id, token); err != nil {
			logging.Errorf("delete fetch source %d: %v", id, err)
		} else if src.Type == "activitypub" && src.OrganizationID != nil {
			invalidateAPSources() // #2024: stop following the account
			unfollowAPSource(cfg, db, *src.OrganizationID, src.URL)
		}
		http.Redirect(w, r, "/admin/fetchurls", http.StatusSeeOther)
	}
}

// filterFetchSourceIDsByOrg narrows ids to those belonging to an org in
// memberSet — used by non-admin callers of bulk fetch-source actions so a
// caller can't act on sources outside orgs they belong to (#1108).
func filterFetchSourceIDsByOrg(r *http.Request, client *DansalClient, memberSet map[int]bool, ids []int, token string) []int {
	idSet := make(map[int]bool, len(ids))
	for _, id := range ids {
		idSet[id] = true
	}
	sources, err := client.GetFetchSources(r.Context(), token)
	if err != nil {
		return nil
	}
	var out []int
	for _, src := range sources {
		if idSet[src.ID] && src.OrganizationID != nil && memberSet[*src.OrganizationID] {
			out = append(out, src.ID)
		}
	}
	return out
}

// fetchRunResultJSON is the admin "run now" button's JSON response shape.
// Factored out so it's directly unit-testable: it must carry
// timezone_fallback/unparsed, which admin_fetchurl_edit.html's and
// admin_fetchurls.html's tzNote(d) JS helper both read to warn the admin a
// feed degraded — a hand-inlined map literal here previously omitted them,
// so that warning silently never appeared after a manual run (#1401).
func fetchRunResultJSON(result FetchRunResult) map[string]int {
	return map[string]int{
		"count":             result.Count,
		"new":               result.New,
		"updated":           result.Updated,
		"unchanged":         result.Unchanged,
		"timezone_fallback": result.TimezoneFallback,
		"unparsed":          result.Unparsed,
	}
}

// fetchRunAllowed reports whether the caller may run feed source id: an admin
// always may, anyone else only for a source of an organisation they belong to.
func fetchRunAllowed(r *http.Request, client *DansalClient, su *SessionUser, id int, token string) bool {
	if su.Role == "admin" {
		return true
	}
	src, err := client.GetFetchSource(r.Context(), id, token)
	return err == nil && src.OrganizationID != nil && memberOrgSet(r, client, su)[*src.OrganizationID]
}

func adminFetchurlRunHandler(cfg *Config, client *DansalClient) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		su, ok := requireLogin(w, r)
		if !ok {
			return
		}
		id, ok := intPathValueOr404(w, r, "id")
		if !ok {
			return
		}
		token := getSessionToken(r)
		if !fetchRunAllowed(r, client, su, id, token) {
			forbidden(w, r)
			return
		}
		if r.Header.Get("Accept") == "application/json" {
			// The page polls the job (#1709), so this answers at once with its id.
			job, err := client.StartFetchSource(r.Context(), id, token)
			if err != nil {
				writeJSONError(w, r, http.StatusBadGateway, err.Error())
				return
			}
			w.Header().Set("Content-Type", "application/json")
			w.WriteHeader(http.StatusAccepted)
			json.NewEncoder(w).Encode(map[string]int{"job_id": job.JobID})
			return
		}
		// Without JavaScript the request waits for the run by polling, up to the
		// web's timeout. The import itself keeps running on the API.
		_, runErr := client.RunFetchSource(r.Context(), id, token)
		if _, restricted := robotsNotAcknowledgedMessage(runErr); restricted {
			// The feed needs an accepted robots.txt restriction before any manual
			// fetch; the edit page explains and offers the acceptance (#1545).
			http.Redirect(w, r, fmt.Sprintf("/admin/fetchurls/%d/edit", id), http.StatusSeeOther)
			return
		}
		http.Redirect(w, r, "/admin/fetchurls", http.StatusSeeOther)
	}
}

// adminFetchurlRunJobHandler reports a run started by adminFetchurlRunHandler.
// The page polls it until the state is no longer "running" (#1709).
func adminFetchurlRunJobHandler(cfg *Config, client *DansalClient) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		su, ok := requireLogin(w, r)
		if !ok {
			return
		}
		id, ok := intPathValueOr404(w, r, "id")
		if !ok {
			return
		}
		jobID, ok := intPathValueOr404(w, r, "job")
		if !ok {
			return
		}
		token := getSessionToken(r)
		if !fetchRunAllowed(r, client, su, id, token) {
			forbidden(w, r)
			return
		}
		job, err := client.GetFetchJob(r.Context(), id, jobID, token)
		if err != nil {
			writeJSONError(w, r, http.StatusBadGateway, err.Error())
			return
		}
		w.Header().Set("Content-Type", "application/json")
		switch job.State {
		case "ok":
			res, _ := fetchRunResultFromJob(job)
			body := map[string]any{"state": "ok"}
			for k, v := range fetchRunResultJSON(res) {
				body[k] = v
			}
			json.NewEncoder(w).Encode(body)
		case "error":
			json.NewEncoder(w).Encode(map[string]string{"state": "error", "error": job.Error, "error_code": job.ErrorCode})
		default:
			json.NewEncoder(w).Encode(map[string]string{"state": "running"})
		}
	}
}

func adminFetchurlBulkHandler(cfg *Config, client *DansalClient) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		user, ok := requireLogin(w, r)
		if !ok {
			return
		}
		if err := r.ParseForm(); err != nil {
			http.Error(w, "bad request", http.StatusBadRequest)
			return
		}
		ids := parseFormIDs(r.Form, "src_ids")
		if len(ids) == 0 {
			http.Redirect(w, r, "/admin/fetchurls", http.StatusSeeOther)
			return
		}
		token := getSessionToken(r)
		action := r.FormValue("bulk_action")
		switch action {
		case "delete":
			if user.Role != "admin" {
				forbidden(w, r)
				return
			}
			if err := client.BulkDeleteFetchSources(r.Context(), ids, token); err != nil {
				logging.Errorf("bulk delete fetch sources: %v", err)
			}
		case "run":
			runIDs := ids
			if user.Role != "admin" {
				runIDs = filterFetchSourceIDsByOrg(r, client, memberOrgSet(r, client, user), ids, token)
			}
			if err := client.BulkRunFetchSources(r.Context(), runIDs, token); err != nil {
				logging.Errorf("bulk run fetch sources: %v", err)
			}
		case "assign-org":
			if user.Role != "admin" {
				forbidden(w, r)
				return
			}
			if err := client.BulkAssignFetchSourceOrg(r.Context(), ids, parseFormOptionalInt(r.Form, "organization_id"), token); err != nil {
				logging.Errorf("bulk assign fetch source org: %v", err)
			}
		case "add-tag":
			newTag := strings.TrimSpace(r.FormValue("new_tag"))
			if newTag != "" {
				idSet := make(map[int]bool, len(ids))
				for _, id := range ids {
					idSet[id] = true
				}
				var memberSet map[int]bool
				if user.Role != "admin" {
					memberSet = memberOrgSet(r, client, user)
				}
				sources, err := client.GetFetchSources(r.Context(), token)
				if err == nil {
					for _, src := range sources {
						if !idSet[src.ID] {
							continue
						}
						if user.Role != "admin" && (src.OrganizationID == nil || !memberSet[*src.OrganizationID]) {
							continue
						}
						hasTag := false
						for _, t := range src.Tags {
							if t == newTag {
								hasTag = true
								break
							}
						}
						if !hasTag {
							newTags := append(src.Tags, newTag)
							update := FetchSourceUpdate{
								Type:          src.Type,
								Tags:          newTags,
								DanceIDs:      src.DanceIDs,
								OrgID:         src.OrganizationID,
								TemplateID:    src.TemplateID,
								TemplateMode:  src.TemplateMode,
								TemplateData:  src.TemplateData,
								KuferConfig:   src.KuferConfig,
								Licence:       src.Licence,
								Attribution:   src.Attribution,
								TermsURL:      src.TermsURL,
								OptOut:        src.OptOut,
								PublishMode:   src.PublishMode,
								MissingAction: src.MissingAction,
							}
							if err := client.UpdateFetchSource(r.Context(), src.ID, update, token); err != nil {
								logging.Errorf("bulk add tag %q to fetch source %d: %v", newTag, src.ID, err)
							}
						}
					}
				}
			}
		}
		http.Redirect(w, r, "/admin/fetchurls", http.StatusSeeOther)
	}
}

// robotsAckReasonAdmin is the recorded reason when an admin accepts a
// robots.txt restriction through the feed form (#1545).
const robotsAckReasonAdmin = "accepted in the admin UI (robots.txt restriction, manual fetch only)"

// adminFetchurlRobotsAckHandler records the acceptance of a robots.txt
// restriction for an existing feed, so it can be fetched manually (#1545).
// Same authorization as the manual run: admin, or a member of the source's org.
func adminFetchurlRobotsAckHandler(cfg *Config, client *DansalClient) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		su, ok := requireLogin(w, r)
		if !ok {
			return
		}
		id, ok := intPathValueOr404(w, r, "id")
		if !ok {
			return
		}
		token := getSessionToken(r)
		if su.Role != "admin" {
			src, ferr := client.GetFetchSource(r.Context(), id, token)
			if ferr != nil || src.OrganizationID == nil || !memberOrgSet(r, client, su)[*src.OrganizationID] {
				forbidden(w, r)
				return
			}
		}
		if err := client.AckRobotsFetchSource(r.Context(), id, robotsAckReasonAdmin, token); err != nil {
			logging.Errorf("robots-ack fetchurl %d: %v", id, err)
		}
		http.Redirect(w, r, fmt.Sprintf("/admin/fetchurls/%d/edit", id), http.StatusSeeOther)
	}
}

// formInt reads a whole number from the form; 0 when empty or invalid.
func formInt(r *http.Request, key string) int {
	n, err := strconv.Atoi(strings.TrimSpace(r.FormValue(key)))
	if err != nil {
		return 0
	}
	return n
}
