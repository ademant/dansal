package main

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"html/template"
	"math"
	"net/http"
	"net/url"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/ademant/dansal/internal/logging"
)

// Collections (#2043): admin-defined event views. The filter is applied
// by the API (GET /api/v1/events?collection={slug}); every output here —
// page, feeds, embed, display — asks it, so they always list the same
// events. Only federated events (dansal-web's own DB) are matched here.

// CollectionFilter mirrors cmd/dansal's collections.filter_json.
type CollectionFilter struct {
	TagsAny          []string  `json:"tags_any,omitempty"`
	TagsNone         []string  `json:"tags_none,omitempty"`
	OrgsAny          []int     `json:"orgs_any,omitempty"`
	OrgsNone         []int     `json:"orgs_none,omitempty"`
	LocationsAny     []int     `json:"locations_any,omitempty"`
	SourcesAny       []int     `json:"sources_any,omitempty"`
	Town             string    `json:"town,omitempty"`
	Lat              *float64  `json:"lat,omitempty"`
	Lon              *float64  `json:"lon,omitempty"`
	RadiusKm         float64   `json:"radius_km,omitempty"`
	BBox             []float64 `json:"bbox,omitempty"`
	Countries        []string  `json:"countries,omitempty"`
	Regions          []string  `json:"regions,omitempty"`
	MaxDaysAhead     int       `json:"max_days_ahead,omitempty"`
	IncludeFederated bool      `json:"include_federated,omitempty"`
}

// Collection mirrors cmd/dansal's Collection.
type Collection struct {
	ID            int              `json:"id"`
	Slug          string           `json:"slug"`
	Name          string           `json:"name"`
	Description   string           `json:"description"`
	Filter        CollectionFilter `json:"filter"`
	ShowOnHome    bool             `json:"show_on_home"`
	SortOrder     int              `json:"sort_order"`
	UpdatedAt     int64            `json:"updated_at"`
	UpcomingCount int              `json:"upcoming_count"`
}

// collectionInput is the API's create/update body.
type collectionInput struct {
	Slug        string           `json:"slug"`
	Name        string           `json:"name"`
	Description string           `json:"description"`
	Filter      CollectionFilter `json:"filter"`
	ShowOnHome  bool             `json:"show_on_home"`
	SortOrder   int              `json:"sort_order"`
}

// CollectionPreview is POST /api/v1/collections/preview's answer.
type CollectionPreview struct {
	Count  int `json:"count"`
	Events []struct {
		ID        int    `json:"id"`
		Title     string `json:"title"`
		StartTime string `json:"start_time"`
		Town      string `json:"town,omitempty"`
	} `json:"events"`
}

// GetCollections lists the collections; home=true only those shown on the
// home page, in their order.
func (c *DansalClient) GetCollections(ctx context.Context, home bool) ([]Collection, error) {
	var out []Collection
	path := "/api/v1/collections"
	if home {
		path += "?home=true"
	}
	return out, c.get(ctx, path, &out)
}

// GetCollection loads one collection by slug or id (errNotFound when unknown).
func (c *DansalClient) GetCollection(ctx context.Context, ref string) (Collection, error) {
	var out Collection
	return out, c.get(ctx, "/api/v1/collections/"+url.PathEscape(ref), &out)
}

// SaveCollection creates (id == 0) or replaces a collection.
func (c *DansalClient) SaveCollection(ctx context.Context, id int, in collectionInput, token string) (Collection, error) {
	body, _ := json.Marshal(in)
	var out Collection
	if id == 0 {
		return out, c.do(ctx, http.MethodPost, "/api/v1/collections", token, body, &out, http.StatusCreated)
	}
	return out, c.do(ctx, http.MethodPut, fmt.Sprintf("/api/v1/collections/%d", id), token, body, &out)
}

func (c *DansalClient) DeleteCollection(ctx context.Context, id int, token string) error {
	return c.do(ctx, http.MethodDelete, fmt.Sprintf("/api/v1/collections/%d", id), token, nil, nil, http.StatusNoContent)
}

func (c *DansalClient) PreviewCollection(ctx context.Context, f CollectionFilter, token string) (CollectionPreview, error) {
	body, _ := json.Marshal(f)
	var out CollectionPreview
	return out, c.do(ctx, http.MethodPost, "/api/v1/collections/preview", token, body, &out)
}

// collectionEvents is the collection's upcoming published events, all pages.
func collectionEvents(ctx context.Context, client *DansalClient, slug string, past url.Values) ([]Event, error) {
	return client.feedEventsQuery(ctx, withParams("is_published=true&collection="+url.QueryEscape(slug), past))
}

// collectionFederated picks the federated events a collection with
// include_federated shows: they carry no venue or organisation, so only the
// time window and the tags (as hashtags, e.g. "#BalFolk" for bal-folk) count.
func collectionFederated(f CollectionFilter, all []FederatedEvent, now time.Time) []FederatedEvent {
	if !f.IncludeFederated {
		return nil
	}
	norm := func(s string) string {
		return strings.ToLower(strings.NewReplacer("-", "", "_", "", "#", "").Replace(s))
	}
	has := func(fe FederatedEvent, tags []string) bool {
		for _, t := range fe.Tags {
			for _, want := range tags {
				if norm(t) == norm(want) {
					return true
				}
			}
		}
		return false
	}
	var out []FederatedEvent
	for _, fe := range all {
		start, ok := parseTime(fe.StartTime)
		if !ok {
			continue
		}
		end, ok := parseTime(fe.EndTime)
		if !ok {
			end = start
		}
		if end.Before(now) {
			continue
		}
		if f.MaxDaysAhead > 0 && start.After(now.Add(time.Duration(f.MaxDaysAhead)*24*time.Hour)) {
			continue
		}
		if len(f.TagsAny) > 0 && !has(fe, f.TagsAny) {
			continue
		}
		if len(f.TagsNone) > 0 && has(fe, f.TagsNone) {
			continue
		}
		out = append(out, fe)
	}
	return out
}

// CollectionData is collection.html's data.
type CollectionData struct {
	Collection Collection
	Paragraphs []string
	Events     []Event
	Federated  []FederatedEvent
	GeoJSON    template.JS
	ItemListLD template.JS
}

// collectionItemList is the page's schema.org ItemList.
func collectionItemList(cfg *Config, c Collection, events []Event) template.JS {
	items := make([]map[string]any, 0, len(events))
	for i, e := range events {
		items = append(items, map[string]any{
			"@type":    "ListItem",
			"position": i + 1,
			"url":      "https://" + cfg.Domain + "/events/" + strconv.Itoa(e.ID),
			"name":     e.Title,
		})
	}
	ld := map[string]any{
		"@context":        "https://schema.org",
		"@type":           "ItemList",
		"name":            c.Name,
		"url":             "https://" + cfg.Domain + "/c/" + c.Slug,
		"numberOfItems":   len(items),
		"itemListElement": items,
	}
	if c.Description != "" {
		ld["description"] = c.Description
	}
	b, _ := json.Marshal(ld) // escapes <, > and & — safe inside <script>
	return template.JS(b)
}

func collectionParagraphs(s string) []string {
	var out []string
	for _, p := range strings.Split(strings.ReplaceAll(s, "\r\n", "\n"), "\n\n") {
		if p = strings.TrimSpace(p); p != "" {
			out = append(out, p)
		}
	}
	return out
}

// collectionHandler serves GET /c/{slug} and its feeds /c/{slug}.ics,
// .rss and .json.
func collectionHandler(cfg *Config, tmpls *Templates, db *sql.DB, client *DansalClient, i18n *I18n) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		slug := r.PathValue("slug")
		format := ""
		for _, ext := range []string{"ics", "rss", "json"} {
			if s, ok := strings.CutSuffix(slug, "."+ext); ok {
				slug, format = s, ext
				break
			}
		}
		c, err := client.GetCollection(r.Context(), slug)
		if errors.Is(err, errNotFound) || (err == nil && c.Slug != slug) {
			// An id or an old spelling isn't a page address.
			htmlError(w, r, http.StatusNotFound)
			return
		}
		if err != nil {
			logHTTPError(w, r, err, "could not load collection", http.StatusBadGateway)
			return
		}
		if format != "" {
			past, err := feedPastParams(r, cfg, time.Now())
			if err != nil {
				http.Error(w, err.Error(), http.StatusBadRequest)
				return
			}
			events, err := collectionEvents(r.Context(), client, slug, past)
			if err != nil {
				logHTTPError(w, r, err, "could not load events", http.StatusBadGateway)
				return
			}
			r.SetPathValue("format", format)
			serveEventFeed(w, r, cfg, client, c.Name, c.Name, events, i18n)
			return
		}

		events, err := collectionEvents(r.Context(), client, slug, nil)
		if err != nil {
			logHTTPError(w, r, err, "could not load events", http.StatusBadGateway)
			return
		}
		if events == nil {
			events = []Event{}
		}
		var fed []FederatedEvent
		if c.Filter.IncludeFederated && cfg.ShowFederatedEvents && db != nil {
			if all, err := listFederatedEvents(db); err == nil {
				fed = collectionFederated(c.Filter, all, time.Now())
			} else {
				logging.Errorf("collection %s: federated events: %v", slug, err)
			}
		}
		td := tmplData(r, cfg, i18n, c.Name, CollectionData{
			Collection: c,
			Paragraphs: collectionParagraphs(c.Description),
			Events:     events,
			Federated:  fed,
			GeoJSON:    cityEventsGeoJSON(events),
			ItemListLD: collectionItemList(cfg, c, events),
		})
		if c.Description != "" {
			td.MetaDescription = metaDescText(c.Description)
		} else {
			td.MetaDescription = i18n.Strings(i18n.detectLang(r)).TF("coll_meta_desc", c.Name, len(events))
		}
		renderTemplate(w, tmpls.collection, td)
	}
}

// metaDescText shortens free text to a meta description.
func metaDescText(s string) string {
	s = strings.Join(strings.Fields(s), " ")
	if r := []rune(s); len(r) > 160 {
		s = strings.TrimSpace(string(r[:157])) + "…"
	}
	return s
}

// embedCollectionHandler serves GET /embed/collection/{slug} — the
// collection's events in the /embed/events widget.
func embedCollectionHandler(cfg *Config, tmpls *Templates, client *DansalClient, i18n *I18n) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		slug := r.PathValue("slug")
		if _, err := client.GetCollection(r.Context(), slug); err != nil {
			if errors.Is(err, errNotFound) {
				http.NotFound(w, r)
				return
			}
			http.Error(w, "service unavailable", http.StatusServiceUnavailable)
			return
		}
		events, err := collectionEvents(r.Context(), client, slug, nil)
		if err != nil {
			http.Error(w, "service unavailable", http.StatusServiceUnavailable)
			return
		}
		if n, err := strconv.Atoi(r.URL.Query().Get("limit")); err == nil && n > 0 && n < len(events) {
			events = events[:n]
		}
		mode := r.URL.Query().Get("mode")
		if mode == "" {
			mode = "agenda"
		}
		orgNames := map[int]string{}
		if orgs, err := client.GetOrganizations(r.Context()); err == nil {
			for _, o := range orgs {
				orgNames[o.ID] = o.Name
			}
		}
		lang := embedLang(r, i18n)
		renderEmbed(w, tmpls.embedEvents, map[string]any{
			"Lang":     lang,
			"Nonce":    nonceFromRequest(r),
			"Mode":     mode,
			"Events":   events,
			"OrgNames": orgNames,
			"Strings":  i18n.Strings(lang),
			"BaseURL":  cfg.BaseURL,
			"SiteName": embedSiteName(cfg),
		})
	}
}

// homeCollections is the home page's list of collections with upcoming
// events; errors only hide the list.
func homeCollections(ctx context.Context, client *DansalClient) []Collection {
	all, err := client.GetCollections(ctx, true)
	if err != nil {
		logging.Errorf("index: could not load collections: %v", err)
		return nil
	}
	out := all[:0]
	for _, c := range all {
		if c.UpcomingCount > 0 {
			out = append(out, c)
		}
	}
	return out
}

// ── Admin ────────────────────────────────────────────────────────────────

type AdminCollectionsData struct {
	Collections []Collection
}

// collOption is one choice of a multi-select on the edit form.
type collOption struct {
	ID       int
	Label    string
	Selected bool
}

// collTagRow is one tag on the edit form: include and/or exclude.
type collTagRow struct {
	Slug, Label string
	Any, None   bool
}

type AdminCollectionEditData struct {
	Collection  Collection
	IsNew       bool
	Saved       bool
	Error       string
	TagRows     []collTagRow
	OrgsAny     []collOption
	OrgsNone    []collOption
	Locations   []collOption
	Sources     []collOption
	ShowFedHint bool
}

func collOptions[T any](items []T, id func(T) int, label func(T) string, selected []int) []collOption {
	out := make([]collOption, 0, len(items))
	for _, it := range items {
		out = append(out, collOption{ID: id(it), Label: label(it), Selected: slices.Contains(selected, id(it))})
	}
	slices.SortFunc(out, func(a, b collOption) int { return strings.Compare(strings.ToLower(a.Label), strings.ToLower(b.Label)) })
	return out
}

func adminCollectionsHandler(cfg *Config, tmpls *Templates, client *DansalClient, i18n *I18n) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		if _, ok := requireAdmin(w, r); !ok {
			return
		}
		list, err := client.GetCollections(r.Context(), false)
		if err != nil {
			logHTTPError(w, r, err, "could not load collections", http.StatusBadGateway)
			return
		}
		renderTemplate(w, tmpls.adminCollections, tmplData(r, cfg, i18n, i18n.T(r, "admin_coll_title"), AdminCollectionsData{Collections: list}))
	}
}

func renderCollectionEdit(w http.ResponseWriter, r *http.Request, cfg *Config, tmpls *Templates, client *DansalClient, i18n *I18n, c Collection, isNew bool, errMsg string) {
	d := AdminCollectionEditData{Collection: c, IsNew: isNew, Error: errMsg, Saved: r.URL.Query().Get("saved") == "1", ShowFedHint: cfg.ShowFederatedEvents}
	ctx := r.Context()
	var tags []Tag
	var orgs []Organization
	var locs []Location
	var sources []FetchSource
	fetchParallel(
		func() error { tags, _ = client.GetTags(ctx); return nil },
		func() error { orgs, _ = client.GetOrganizations(ctx); return nil },
		func() error { locs, _ = client.GetLocations(ctx); return nil },
		func() error { sources, _ = client.GetFetchSources(ctx, getSessionToken(r)); return nil },
	)
	strs := i18n.Strings(i18n.detectLang(r))
	slices.SortFunc(tags, func(a, b Tag) int { return a.SortOrder - b.SortOrder })
	for _, t := range tags {
		label := tagLabel(strs, t.Slug, t.Name)
		if t.Emoji != "" {
			label = t.Emoji + " " + label
		}
		d.TagRows = append(d.TagRows, collTagRow{Slug: t.Slug, Label: label, Any: slices.Contains(c.Filter.TagsAny, t.Slug), None: slices.Contains(c.Filter.TagsNone, t.Slug)})
	}
	orgID := func(o Organization) int { return o.ID }
	orgName := func(o Organization) string { return o.Name }
	d.OrgsAny = collOptions(orgs, orgID, orgName, c.Filter.OrgsAny)
	d.OrgsNone = collOptions(orgs, orgID, orgName, c.Filter.OrgsNone)
	locName := make(map[int]string, len(locs))
	for _, l := range locs {
		locName[l.ID] = l.Location
	}
	d.Locations = collOptions(locs, func(l Location) int { return l.ID }, func(l Location) string {
		label := l.Location
		if l.ParentID != nil && locName[*l.ParentID] != "" {
			label += " — " + locName[*l.ParentID]
		}
		if l.Town != "" {
			label += " (" + l.Town + ")"
		}
		return label
	}, c.Filter.LocationsAny)
	d.Sources = collOptions(sources, func(s FetchSource) int { return s.ID }, func(s FetchSource) string { return s.URL }, c.Filter.SourcesAny)
	title := i18n.T(r, "admin_coll_edit")
	if isNew {
		title = i18n.T(r, "admin_coll_new")
	}
	if errMsg != "" {
		w.WriteHeader(http.StatusBadRequest)
	}
	renderTemplate(w, tmpls.adminCollectionEdit, tmplData(r, cfg, i18n, title, d))
}

func adminCollectionNewHandler(cfg *Config, tmpls *Templates, client *DansalClient, i18n *I18n) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		if _, ok := requireAdmin(w, r); !ok {
			return
		}
		renderCollectionEdit(w, r, cfg, tmpls, client, i18n, Collection{}, true, "")
	}
}

func adminCollectionEditHandler(cfg *Config, tmpls *Templates, client *DansalClient, i18n *I18n) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		if _, ok := requireAdmin(w, r); !ok {
			return
		}
		id, ok := intPathValueOr404(w, r, "id")
		if !ok {
			return
		}
		c, err := client.GetCollection(r.Context(), strconv.Itoa(id))
		if errors.Is(err, errNotFound) {
			http.NotFound(w, r)
			return
		}
		if err != nil {
			logHTTPError(w, r, err, "could not load collection", http.StatusBadGateway)
			return
		}
		renderCollectionEdit(w, r, cfg, tmpls, client, i18n, c, false, "")
	}
}

// formInts reads a multi-value form field of ids.
func formInts(vals []string) []int {
	var out []int
	for _, v := range vals {
		if n, err := strconv.Atoi(strings.TrimSpace(v)); err == nil && n > 0 {
			out = append(out, n)
		}
	}
	return out
}

// formList splits a comma-separated text field.
func formList(s string) []string {
	var out []string
	for _, p := range strings.Split(s, ",") {
		if p = strings.TrimSpace(p); p != "" {
			out = append(out, p)
		}
	}
	return out
}

func formFloat(s string) (float64, bool) {
	f, err := strconv.ParseFloat(strings.TrimSpace(strings.ReplaceAll(s, ",", ".")), 64)
	return f, err == nil && !math.IsNaN(f) && !math.IsInf(f, 0)
}

// collectionFilterFromForm builds the filter from the edit form (also the
// preview's request body, posted as the same form).
func collectionFilterFromForm(r *http.Request) CollectionFilter {
	f := CollectionFilter{
		OrgsAny:          formInts(r.Form["orgs_any"]),
		OrgsNone:         formInts(r.Form["orgs_none"]),
		LocationsAny:     formInts(r.Form["locations_any"]),
		SourcesAny:       formInts(r.Form["sources_any"]),
		Town:             strings.TrimSpace(r.FormValue("town")),
		Countries:        formList(r.FormValue("countries")),
		Regions:          formList(r.FormValue("regions")),
		IncludeFederated: r.FormValue("include_federated") == "1",
	}
	for _, t := range r.Form["tags_any"] {
		if t != "" {
			f.TagsAny = append(f.TagsAny, t)
		}
	}
	for _, t := range r.Form["tags_none"] {
		if t != "" {
			f.TagsNone = append(f.TagsNone, t)
		}
	}
	if lat, ok := formFloat(r.FormValue("lat")); ok {
		if lon, ok := formFloat(r.FormValue("lon")); ok {
			f.Lat, f.Lon = &lat, &lon
			f.RadiusKm, _ = formFloat(r.FormValue("radius_km"))
		}
	}
	if n, err := strconv.Atoi(strings.TrimSpace(r.FormValue("max_days_ahead"))); err == nil {
		f.MaxDaysAhead = n
	}
	return f
}

// adminCollectionSaveHandler serves POST /admin/collections (create) and
// POST /admin/collections/{id} (update).
func adminCollectionSaveHandler(cfg *Config, tmpls *Templates, client *DansalClient, i18n *I18n) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		if _, ok := requireAdmin(w, r); !ok {
			return
		}
		if err := r.ParseForm(); err != nil {
			http.Error(w, "bad request", http.StatusBadRequest)
			return
		}
		id := 0
		if v := r.PathValue("id"); v != "" {
			n, err := strconv.Atoi(v)
			if err != nil {
				http.NotFound(w, r)
				return
			}
			id = n
		}
		sortOrder, _ := strconv.Atoi(strings.TrimSpace(r.FormValue("sort_order")))
		in := collectionInput{
			Slug:        strings.TrimSpace(r.FormValue("slug")),
			Name:        strings.TrimSpace(r.FormValue("name")),
			Description: strings.TrimSpace(r.FormValue("description")),
			Filter:      collectionFilterFromForm(r),
			ShowOnHome:  r.FormValue("show_on_home") == "1",
			SortOrder:   sortOrder,
		}
		saved, err := client.SaveCollection(r.Context(), id, in, getSessionToken(r))
		if err != nil {
			// Show the form again with what was entered and the API's reason.
			c := Collection{ID: id, Slug: in.Slug, Name: in.Name, Description: in.Description, Filter: in.Filter, ShowOnHome: in.ShowOnHome, SortOrder: in.SortOrder}
			renderCollectionEdit(w, r, cfg, tmpls, client, i18n, c, id == 0, err.Error())
			return
		}
		http.Redirect(w, r, fmt.Sprintf("/admin/collections/%d/edit?saved=1", saved.ID), http.StatusSeeOther)
	}
}

func adminCollectionDeleteHandler(client *DansalClient) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		if _, ok := requireAdmin(w, r); !ok {
			return
		}
		id, ok := intPathValueOr404(w, r, "id")
		if !ok {
			return
		}
		if err := client.DeleteCollection(r.Context(), id, getSessionToken(r)); err != nil && !errors.Is(err, errNotFound) {
			logging.Errorf("delete collection %d: %v", id, err)
		}
		http.Redirect(w, r, "/admin/collections", http.StatusSeeOther)
	}
}

// adminCollectionPreviewHandler serves POST /admin/collections/preview: the
// edit form's live preview (count + first events) for the unsaved filter.
func adminCollectionPreviewHandler(client *DansalClient) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		if _, ok := requireAdmin(w, r); !ok {
			return
		}
		if err := r.ParseForm(); err != nil {
			writeJSONResponse(w, http.StatusBadRequest, map[string]string{"error": "bad request"})
			return
		}
		p, err := client.PreviewCollection(r.Context(), collectionFilterFromForm(r), getSessionToken(r))
		if err != nil {
			writeJSONResponse(w, http.StatusBadRequest, map[string]string{"error": err.Error()})
			return
		}
		writeJSONResponse(w, http.StatusOK, p)
	}
}

// Form helpers for admin_collection_edit.html.

func fmtCoord(p *float64) string {
	if p == nil {
		return ""
	}
	return strconv.FormatFloat(*p, 'f', -1, 64)
}

func (f CollectionFilter) LatStr() string       { return fmtCoord(f.Lat) }
func (f CollectionFilter) LonStr() string       { return fmtCoord(f.Lon) }
func (f CollectionFilter) CountriesStr() string { return strings.Join(f.Countries, ", ") }
func (f CollectionFilter) RegionsStr() string   { return strings.Join(f.Regions, ", ") }
func (f CollectionFilter) RadiusStr() string {
	if f.RadiusKm == 0 {
		return ""
	}
	return strconv.FormatFloat(f.RadiusKm, 'f', -1, 64)
}
