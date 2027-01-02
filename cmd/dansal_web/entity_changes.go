package main

import (
	"context"
	"encoding/json"
	"fmt"
	"html/template"
	"net/http"
	"net/url"
	"slices"
	"strconv"
	"strings"
	"unicode/utf8"

	"github.com/ademant/dansal/internal/logging"
)

// Change log of venues and musicians on their edit pages (#2438).

// EntityFieldChange is one changed field (API fieldChange).
type EntityFieldChange struct {
	Field string `json:"field"`
	Old   any    `json:"old,omitempty"`
	New   any    `json:"new,omitempty"`
}

// EntityChange is one save (API EntityChange).
type EntityChange struct {
	ID        int                 `json:"id"`
	ChangedAt int64               `json:"changed_at"`
	UserName  string              `json:"user_name"`
	System    bool                `json:"system,omitempty"`
	Changes   []EntityFieldChange `json:"changes"`
	// #2439: the report on this change and what the caller may do.
	Dispute    *ChangeDispute `json:"dispute,omitempty"`
	CanDispute bool           `json:"can_dispute,omitempty"`
	CanClose   bool           `json:"can_close,omitempty"`
}

// EntityChangeLog is what the edit pages render.
type EntityChangeLog struct {
	Kind    string // "location" or "musician" (field labels)
	ID      int    // the entity (form actions)
	Entries []EntityChange
	Total   int
	Open    []OpenDispute // #2439: open reports on this entity
	Notice  string        // #2439: outcome of the last report/close (disputeNotices)
}

// entityChangesShown: the newest entries on an edit page.
const entityChangesShown = 30

// GetEntityChanges loads the newest change-log entries; kind is the API
// collection ("locations", "musicians").
func (c *DansalClient) GetEntityChanges(ctx context.Context, kind string, id int, token string) (EntityChangeLog, error) {
	var out []EntityChange
	total, err := c.getWithTotalAuthed(ctx, fmt.Sprintf("/api/v1/%s/%d/changes?limit=%d", kind, id, entityChangesShown), token, &out)
	return EntityChangeLog{Kind: strings.TrimSuffix(kind, "s"), ID: id, Entries: out, Total: total}, err
}

// LastEditor is the updated_by of an entity, read with the caller's token:
// the API names people to signed-in callers only (#2437), and the cached
// public reads the edit pages use are anonymous.
func (c *DansalClient) LastEditor(ctx context.Context, path, token string) string {
	var v struct {
		UpdatedBy string `json:"updated_by"`
	}
	if err := c.do(ctx, http.MethodGet, path, token, nil, &v); err != nil {
		return ""
	}
	return v.UpdatedBy
}

// loadEditHistory fills the editor name and the change log of an edit
// page; failures leave them empty (the page works without them).
func loadEditHistory(ctx context.Context, client *DansalClient, kind string, id int, token string) (string, EntityChangeLog) {
	var editor string
	var log EntityChangeLog
	var open []OpenDispute
	defer func() { log.Open = open }()
	fetchParallel(
		func() error {
			var err error
			open, err = client.GetOpenDisputes(ctx, token, strings.TrimSuffix(kind, "s"), id)
			return optionalList("open change reports", err)
		},
		func() error {
			editor = client.LastEditor(ctx, fmt.Sprintf("/api/v1/%s/%d", kind, id), token)
			return nil
		},
		func() error {
			var err error
			log, err = client.GetEntityChanges(ctx, kind, id, token)
			return optionalList("change log", err)
		},
	)
	return editor, log
}

// changeFieldLabels: field → i18n key, or "=Text" for a literal (the edit
// forms show brand names untranslated). Unknown fields show their name.
var changeFieldLabels = map[string]map[string]string{
	"location": {
		"location": "loc_name", "short_name": "loc_short_name", "address": "loc_address", "zipcode": "loc_zipcode",
		"town": "loc_town", "country": "loc_country", "country_code": "loc_country_code", "region": "loc_region",
		"latitude": "loc_latitude", "longitude": "loc_longitude", "internetsite": "loc_website",
		"accessibility_note": "loc_accessibility_note", "parking": "parking_label", "floor_condition": "floor_label",
		"capacity": "loc_capacity", "size_sqm": "loc_size_sqm", "notes_md": "loc_notes", "aliases": "loc_aliases",
		"organization_ids": "nav_orgs", "attributes": "admin_attributes", "no_street_shoes": "no_street_shoes_label",
		"parent_id": "access_note_building", "media": "media_admin_title", "wikidata_id": "musician_wikidata",
		"mb_place_id": "musician_mbid", "osm_id": "=OpenStreetMap", "osm_type": "=OpenStreetMap",
		"plan_x": "loc_siteplan_section", "plan_y": "loc_siteplan_section", "site_plan": "loc_siteplan_section",
	},
	"musician": {
		"bandname": "musician_bandname", "short_name": "musician_short_name", "aliases": "musician_aliases",
		"country": "musician_country", "begin_year": "musician_begin_year", "description": "musician_description",
		"biography": "musician_biography", "members_json": "musician_members", "albums_json": "musician_albums",
		"internetsite": "musician_website", "email": "instructor_email", "mbid": "musician_mbid",
		"wikidata_id": "musician_wikidata", "discogs_id": "=Discogs ID", "mastodon": "musician_mastodon",
		"instagram": "musician_instagram", "facebook": "musician_facebook", "soundcloud": "musician_soundcloud",
		"spotify": "=Spotify", "deezer": "=Deezer", "genre": "=Genre", "media": "media_admin_title",
		"image": "musician_image", "image_ai_generated": "evt_image_ai_label", "avatar": "avatar_section",
		"gallery": "gallery_title",
	},
}

// changeFieldsShared: labels for entries every kind has.
var changeFieldsShared = map[string]string{"created": "chg_f_created", "merged": "chg_f_merged"}

func changeFieldLabel(strs I18nStrings, kind, field string) string {
	key, ok := changeFieldsShared[field]
	if !ok {
		key, ok = changeFieldLabels[kind][field]
	}
	switch {
	case !ok:
		return field
	case strings.HasPrefix(key, "="):
		return key[1:]
	}
	return strs.T(key)
}

// changeValueMax: longer texts (descriptions) are cut in the list.
const changeValueMax = 160

// changeValue renders one old/new value: "—" for empty, ✓/✗ for booleans,
// lists joined, maps as their true keys (attributes), media by URL.
func changeValue(v any) string {
	s := changeValueText(v)
	if s == "" {
		return "—"
	}
	if utf8.RuneCountInString(s) > changeValueMax {
		r := []rune(s)
		s = string(r[:changeValueMax]) + "…"
	}
	return s
}

func changeValueText(v any) string {
	switch x := v.(type) {
	case nil:
		return ""
	case string:
		return x
	case bool:
		if x {
			return "✓"
		}
		return "✗"
	case float64:
		return strconv.FormatFloat(x, 'f', -1, 64)
	case []any:
		parts := make([]string, 0, len(x))
		for _, e := range x {
			if p := changeValueText(e); p != "" {
				parts = append(parts, p)
			}
		}
		return strings.Join(parts, ", ")
	case map[string]any:
		if u, ok := x["url"].(string); ok { // a media link
			return u
		}
		var keys []string
		for k, val := range x {
			if b, ok := val.(bool); !ok || b {
				keys = append(keys, k)
			}
		}
		slices.Sort(keys)
		return strings.Join(keys, ", ")
	}
	b, _ := json.Marshal(v)
	return string(b)
}

// changeHasValues: a field with old/new values (not "image changed").
func changeHasValues(f EntityFieldChange) bool { return f.Old != nil || f.New != nil }

var tmplFuncsChanges = template.FuncMap{
	"changeFieldLabel": changeFieldLabel,
	"changeValue":      changeValue,
	"changeHasValues":  changeHasValues,
}

// --- Disputed changes (#2439) ---

// ChangeDispute is a report on one change (API ChangeDispute).
type ChangeDispute struct {
	ID           int    `json:"id"`
	Open         bool   `json:"open"`
	CreatedAt    int64  `json:"created_at"`
	ReporterName string `json:"reporter_name,omitempty"`
	Message      string `json:"message,omitempty"`
	ClosedAt     int64  `json:"closed_at,omitempty"`
	ClosedByName string `json:"closed_by_name,omitempty"`
	Outcome      string `json:"outcome,omitempty"`
}

// OpenDispute is one open report (API OpenDispute).
type OpenDispute struct {
	ID             int    `json:"id"`
	ChangeID       int    `json:"change_id"`
	EntityType     string `json:"entity_type"`
	EntityID       int    `json:"entity_id"`
	CreatedAt      int64  `json:"created_at"`
	ChangedAt      int64  `json:"changed_at"`
	ChangeUserName string `json:"change_user_name"`
}

// GetOpenDisputes lists the open reports; typ "" = all entities.
func (c *DansalClient) GetOpenDisputes(ctx context.Context, token, typ string, id int) ([]OpenDispute, error) {
	q := url.Values{}
	if typ != "" {
		q.Set("entity_type", typ)
		if id > 0 {
			q.Set("entity_id", strconv.Itoa(id))
		}
	}
	var out []OpenDispute
	err := c.do(ctx, http.MethodGet, "/api/v1/change-disputes?"+q.Encode(), token, nil, &out)
	return out, err
}

// DisputeChange reports a change; notified = the editor was told.
func (c *DansalClient) DisputeChange(ctx context.Context, kind string, id, changeID int, message, token string) (bool, error) {
	var out struct {
		Notified bool `json:"notified"`
	}
	err := c.do(ctx, http.MethodPost, fmt.Sprintf("/api/v1/%s/%d/changes/%d/dispute", kind, id, changeID), token,
		jsonBytes(map[string]string{"message": message}), &out, http.StatusCreated)
	return out.Notified, err
}

// CloseDispute closes the open report on a change (outcome resolved|correct).
func (c *DansalClient) CloseDispute(ctx context.Context, kind string, id, changeID int, outcome, token string) error {
	return c.do(ctx, http.MethodPost, fmt.Sprintf("/api/v1/%s/%d/changes/%d/dispute/close", kind, id, changeID), token,
		jsonBytes(map[string]string{"outcome": outcome}), nil, http.StatusNoContent)
}

// disputeNotices: ?dispute= values the edit page reports (chg_notice_*).
var disputeNotices = map[string]bool{"sent": true, "unnotified": true, "closed": true, "failed": true}

// historyNotice reads the outcome the report/close redirect left.
func historyNotice(r *http.Request) string {
	if v := r.URL.Query().Get("dispute"); disputeNotices[v] {
		return v
	}
	return ""
}

// adminDisputeHandler: POST /admin/{locations|musicians}/{id}/changes/{change_id}/dispute
// (close=true: …/dispute/close). Back to the change list with a notice.
func adminDisputeHandler(client *DansalClient, kind string, close bool) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		if _, ok := requireLogin(w, r); !ok {
			return
		}
		id, ok := intPathValueOr404(w, r, "id")
		if !ok {
			return
		}
		cid, ok := intPathValueOr404(w, r, "change_id")
		if !ok {
			return
		}
		notice := "closed"
		var err error
		if close {
			err = client.CloseDispute(r.Context(), kind, id, cid, r.FormValue("outcome"), getSessionToken(r))
		} else {
			var told bool
			told, err = client.DisputeChange(r.Context(), kind, id, cid, r.FormValue("message"), getSessionToken(r))
			notice = map[bool]string{true: "sent", false: "unnotified"}[told]
		}
		if err != nil {
			logging.Warnf("change report %s %d/%d: %v", kind, id, cid, err)
			notice = "failed"
		}
		http.Redirect(w, r, fmt.Sprintf("/admin/%s/%d/edit?dispute=%s#sec-history", kind, id, notice), http.StatusSeeOther)
	}
}

// resolveDisputesOnSave closes, as resolved, the reports the editor ticked
// on the edit form ("this save fixes …"); never one that wasn't ticked.
func resolveDisputesOnSave(r *http.Request, client *DansalClient, kind string, id int) {
	for _, v := range r.Form["resolve_dispute"] {
		cid, err := strconv.Atoi(v)
		if err != nil || cid <= 0 {
			continue
		}
		if err := client.CloseDispute(r.Context(), kind, id, cid, "resolved", getSessionToken(r)); err != nil {
			logging.Warnf("resolve change report %s %d/%d on save: %v", kind, id, cid, err)
		}
	}
}

func jsonBytes(v any) []byte { b, _ := json.Marshal(v); return b }
