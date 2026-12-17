package main

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"strconv"

	"github.com/ademant/dansal/internal/logging"
)

// Admin merge of two musicians (#2202). The API does the data merge (links,
// name variants, files); this shows the per-field comparison on the shared
// merge page (admin_org_merge.html) and passes the choices through.

// musicianMergeLabels / musicianMergeLiteral label the compared fields: an
// i18n key, or a fixed name where the form uses one too (brand names).
var musicianMergeLabels = map[string]string{
	"bandname": "musician_bandname", "short_name": "musician_short_name", "internetsite": "musician_website",
	"description": "musician_description", "mbid": "musician_mbid", "wikidata_id": "musician_wikidata",
	"country": "musician_country", "begin_year": "musician_begin_year", "biography": "musician_biography",
	"members_json": "musician_members", "albums_json": "musician_albums", "mastodon": "musician_mastodon",
	"instagram": "musician_instagram", "facebook": "musician_facebook", "soundcloud": "musician_soundcloud",
	"email": "instructor_email", "image": "musician_image",
}

var musicianMergeLiteral = map[string]string{
	"discogs_id": "Discogs ID", "spotify": "Spotify", "deezer": "Deezer", "genre": "Genre",
}

// musicianMergeChoiceFields are the fields a choice may be posted for.
var musicianMergeChoiceFields = []string{
	"bandname", "short_name", "internetsite", "description", "mbid", "wikidata_id",
	"discogs_id", "country", "begin_year", "biography", "members_json", "albums_json",
	"mastodon", "instagram", "facebook", "soundcloud", "spotify", "deezer", "genre", "email", "image",
}

// MusicianMergePreview is the API's comparison of two musicians.
type MusicianMergePreview struct {
	Keep   orgMergeSummary    `json:"keep"`
	Merge  orgMergeSummary    `json:"merge"`
	Fields []orgMergeFieldDTO `json:"fields"`
}

// GetMusicianMergePreview fetches the comparison for merging mergeID into keepID.
func (c *DansalClient) GetMusicianMergePreview(ctx context.Context, keepID, mergeID int, token string) (MusicianMergePreview, error) {
	var out MusicianMergePreview
	err := c.do(ctx, http.MethodGet, fmt.Sprintf("/api/v1/musicians/%d/merge-preview?merge_id=%d", keepID, mergeID), token, nil, &out)
	return out, err
}

// MergeMusicians folds mergeID into keepID; a 422 comes back as
// *orgMergeMissingError.
func (c *DansalClient) MergeMusicians(ctx context.Context, keepID, mergeID int, choices map[string]string, token string) error {
	body, _ := json.Marshal(map[string]any{"merge_id": mergeID, "choices": choices})
	resp, err := c.authed(ctx, http.MethodPost, fmt.Sprintf("/api/v1/musicians/%d/merge", keepID), token, body)
	if err != nil {
		return err
	}
	if resp.StatusCode == http.StatusUnprocessableEntity {
		defer resp.Body.Close()
		b, _ := io.ReadAll(io.LimitReader(resp.Body, maxAPIErrorBody))
		var out struct {
			Missing []string `json:"missing"`
		}
		json.Unmarshal(b, &out)
		return &orgMergeMissingError{Missing: out.Missing}
	}
	if err := decodeAPIResponse(resp, nil, http.StatusOK); err != nil {
		return err
	}
	c.invalidateMusicians()
	return nil
}

// GET /admin/musicians/{id}/merge[?with=N]
func adminMusicianMergePageHandler(cfg *Config, tmpls *Templates, client *DansalClient, i18n *I18n) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		if _, ok := requireAdmin(w, r); !ok {
			return
		}
		keepID, mergeID, ok := orgMergeBothIDs(w, r, r.URL.Query().Get("with"))
		if !ok {
			return
		}
		renderMusicianMergePage(w, r, cfg, tmpls, client, i18n, keepID, mergeID, "")
	}
}

func renderMusicianMergePage(w http.ResponseWriter, r *http.Request, cfg *Config, tmpls *Templates, client *DansalClient, i18n *I18n, keepID, mergeID int, errKey string) {
	data := AdminOrgMergeData{KeepID: keepID, MergeID: mergeID, ErrorKey: errKey,
		BasePath: "/admin/musicians", TitleKey: "musician_merge_title", IntroKey: "musician_merge_intro",
		ChooseKey: "musician_merge_choose", NoConflictsKey: "musician_merge_no_conflicts"}
	if mergeID == 0 {
		musicians, err := client.GetMusicians(r.Context())
		if err != nil {
			logging.Errorf("musician merge: list musicians: %v", err)
		}
		for _, m := range musicians {
			if m.ID == keepID {
				data.KeepName = m.Bandname
			} else {
				data.Others = append(data.Others, mergeOption{ID: m.ID, Name: m.Bandname})
			}
		}
	} else {
		preview, err := client.GetMusicianMergePreview(r.Context(), keepID, mergeID, getSessionToken(r))
		if err != nil {
			logging.Errorf("musician merge preview %d into %d: %v", mergeID, keepID, err)
			http.Error(w, "musician not found", http.StatusNotFound)
			return
		}
		data.Compare = true
		data.KeepName = preview.Keep.Name
		data.MergeName = preview.Merge.Name
		data.Rows = mergeRowsFrom(preview.Fields, musicianMergeLabels, musicianMergeLiteral, "image")
	}
	renderTemplate(w, tmpls.adminOrgMerge, tmplData(r, cfg, i18n, i18n.T(r, "musician_merge_title"), data))
}

// POST /admin/musicians/{id}/merge
func adminMusicianMergeSubmitHandler(cfg *Config, tmpls *Templates, client *DansalClient, i18n *I18n) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		if _, ok := requireAdmin(w, r); !ok {
			return
		}
		keepID, ok := intPathValueOr404(w, r, "id")
		if !ok {
			return
		}
		if err := r.ParseForm(); err != nil {
			http.Error(w, "bad request", http.StatusBadRequest)
			return
		}
		mergeID, err := strconv.Atoi(r.FormValue("merge_id"))
		if err != nil || mergeID <= 0 || mergeID == keepID {
			http.Redirect(w, r, fmt.Sprintf("/admin/musicians/%d/merge", keepID), http.StatusSeeOther)
			return
		}
		choices := map[string]string{}
		for _, f := range musicianMergeChoiceFields {
			if v := r.FormValue("choice_" + f); v == "keep" || v == "merge" {
				choices[f] = v
			}
		}
		if err := client.MergeMusicians(r.Context(), keepID, mergeID, choices, getSessionToken(r)); err != nil {
			var missing *orgMergeMissingError
			if errors.As(err, &missing) {
				renderMusicianMergePage(w, r, cfg, tmpls, client, i18n, keepID, mergeID, "org_merge_missing")
				return
			}
			logging.Errorf("musician merge %d into %d: %v", mergeID, keepID, err)
			renderMusicianMergePage(w, r, cfg, tmpls, client, i18n, keepID, mergeID, "musician_merge_error")
			return
		}
		http.Redirect(w, r, musicianEditPath(keepID), http.StatusSeeOther)
	}
}
