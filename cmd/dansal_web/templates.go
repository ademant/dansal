package main

import (
	"context"
	"embed"
	"html/template"
	"io/fs"
	"log"
	"net/http"
	"runtime"
	"strings"
	"sync"
	"weak"
)

//go:embed templates
var templateFS embed.FS

//go:embed static/favicon.svg
var faviconSVG []byte

//go:embed static/logo.avif
var logoAVIF []byte

//go:embed static/banner.avif
var bannerAVIF []byte

//go:embed static/ai-badge.svg
var aiBadgeDefault []byte

//go:embed static/qrcode.min.js
var qrcodeJS []byte

//go:embed static/display.js
var displayJS []byte

//go:embed static/base.js
var baseJS []byte

// Shared and event-page stylesheets (#1901), linked from base.html and
// event.html with a ?v= cache-buster instead of being inlined per response.
//
//go:embed static/base.css
var baseCSS []byte

//go:embed static/event.css
var eventCSS []byte

// Vendored Leaflet/leaflet.markercluster (#1329): the exact same pinned
// bytes previously loaded from unpkg.com in ~15 templates -- verified
// byte-identical against each script/link tag's existing SRI hash before
// vendoring, so this is pure self-hosting, not a version change. Directory
// layout mirrors each package's own dist/ layout (images/ alongside
// leaflet.css) so leaflet.css's relative `url(images/layers.png)` etc.
// resolve correctly without rewriting the CSS.
//
//go:embed static/leaflet/leaflet.js
var leafletJS []byte

//go:embed static/leaflet/leaflet.css
var leafletCSS []byte

//go:embed static/leaflet/images/marker-icon.png
var leafletMarkerIcon []byte

//go:embed static/leaflet/images/marker-icon-2x.png
var leafletMarkerIcon2x []byte

//go:embed static/leaflet/images/marker-shadow.png
var leafletMarkerShadow []byte

//go:embed static/leaflet/images/layers.png
var leafletLayersIcon []byte

//go:embed static/leaflet/images/layers-2x.png
var leafletLayersIcon2x []byte

//go:embed static/leaflet.markercluster/leaflet.markercluster.js
var markerclusterJS []byte

//go:embed static/leaflet.markercluster/MarkerCluster.Default.css
var markerclusterCSS []byte

// Vendored flatpickr (#1448, compliance G11): the exact same pinned bytes
// previously loaded from unpkg.com in embed_calendar.html -- verified
// byte-identical against the existing SRI hashes (embed.go's
// fpLocaleSRI/the template's integrity= attributes) before vendoring, so
// this is pure self-hosting, not a version change.
//
//go:embed static/flatpickr/flatpickr.js
var flatpickrJS []byte

//go:embed static/flatpickr/flatpickr.css
var flatpickrCSS []byte

//go:embed static/flatpickr/l10n
var flatpickrLocalesFS embed.FS

func dynamicSVGHandler(imagesDir, key string, fallback []byte) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		data := findSiteAssetOnDisk(imagesDir, key)
		if len(data) == 0 {
			data = fallback
		}
		mime := detectAssetMIME(data)
		if mime == "" {
			mime = "image/svg+xml"
		}
		w.Header().Set("Content-Type", mime)
		w.Header().Set("Cache-Control", "public, max-age=3600")
		// #2000: a content ETag, so after the hour a re-check is a 304, and
		// a newly uploaded asset still gets a new tag.
		writeWithETag(w, r, data)
	}
}

// tmplFuncMap is the merged template function map, assembled from per-domain
// fragments in templatefuncs_*.go (time, location, tags, chat, misc) so the
// literal no longer dominates frontend.go (#1031).
var tmplFuncMap = func() template.FuncMap {
	m := template.FuncMap{}
	for _, part := range []template.FuncMap{tmplFuncsTime, tmplFuncsLocation, tmplFuncsTags, tmplFuncsChat, tmplFuncsMisc, tmplFuncsChanges} {
		for k, v := range part {
			// #1518: a name reused across two templatefuncs_*.go fragments
			// would otherwise have the second silently win, hiding a
			// collision behind whichever slice order happens to iterate
			// last. Panicking at init time catches it at build/test time
			// (this var initializer runs as soon as the package loads, so
			// any `go test ./cmd/dansal_web/...` run exercises it) rather
			// than at some unrelated page render.
			if _, dup := m[k]; dup {
				panic("tmplFuncMap: duplicate template func name " + k)
			}
			m[k] = v
		}
	}
	return m
}()

type templateFamily string

const (
	familyPages templateFamily = "pages"
	familyEmbed templateFamily = "embed"
)

type templateVariant string

const (
	variantV1 templateVariant = "v1"
	variantV2 templateVariant = "v2"
	// variantPage (#2314) is the lean event list for a second domain
	// (balfolk.page): only "/" is served, every other path redirects to the
	// main domain (pageVariantGuard).
	variantPage templateVariant = "page"
)

var templateVariantDirs = map[templateFamily]map[templateVariant]string{
	familyPages: {variantV1: "templates/v1", variantV2: "templates/v2", variantPage: "templates/page"},
	familyEmbed: {variantV1: "templates/embed"},
}

// templateSharedFiles lists the files parsed before each page of a family and
// variant, in order. A v2 page (#2284) parses the v1 shared partials first and
// then v2/base.html, whose "base" replaces v1's; the v1 partials
// (nav-links, event-attr-icons, …) stay available to v2 pages. Pages a
// variant lacks fall back to v1 (resolvePage).
var templateSharedFiles = map[templateFamily]map[templateVariant][]string{
	familyPages: {
		variantV1:   {"templates/v1/base.html", "templates/v1/partials_admin_event_rows.html", "templates/v1/partials_event.html", "templates/v1/partials_login.html", "templates/v1/partials_register.html", "templates/v1/partials_search.html", "templates/v1/partials_suggest.html", "templates/v1/partials_forms.html"},
		variantV2:   {"templates/v1/base.html", "templates/v1/partials_admin_event_rows.html", "templates/v1/partials_event.html", "templates/v1/partials_login.html", "templates/v1/partials_register.html", "templates/v1/partials_search.html", "templates/v1/partials_suggest.html", "templates/v1/partials_forms.html", "templates/v2/base.html", "templates/v2/partials_v2.html"},
		variantPage: {"templates/page/base.html"},
	},
	familyEmbed: {variantV1: {"templates/embed/embed_tokens.html"}},
}

func withUIVariant(r *http.Request, variant templateVariant) *http.Request {
	return r.WithContext(context.WithValue(r.Context(), ctxUIVariant, variant))
}

func uiVariantMiddleware(cfg *Config) func(http.Handler) http.Handler {
	return func(next http.Handler) http.Handler {
		return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			next.ServeHTTP(w, withUIVariant(r, cfg.uiVariantForHost(r.Host)))
		})
	}
}

func variantForRequest(r *http.Request) templateVariant {
	if v, ok := r.Context().Value(ctxUIVariant).(templateVariant); ok {
		return v
	}
	return variantV1
}

func (t *Templates) pageTemplate(r *http.Request, family templateFamily, page string) *template.Template {
	return t.resolvePage(variantForRequest(r), family, page)
}

// page is pageTemplate for the pages family: the request's variant of a
// page (#2284), else the v1 page.
func (t *Templates) page(r *http.Request, name string) *template.Template {
	return t.pageTemplate(r, familyPages, name)
}

func (t *Templates) resolvePage(variant templateVariant, family templateFamily, page string) *template.Template {
	if tpl := t.variantSets[variant][family][page]; tpl != nil {
		return tpl
	}
	return t.variantSets[variantV1][family][page]
}

func loadVariantSet(family templateFamily, variant templateVariant) map[string]*template.Template {
	dir := templateVariantDirs[family][variant]
	entries, err := fs.ReadDir(templateFS, dir)
	if err != nil {
		log.Fatalf("read %s templates in %s: %v", family, dir, err)
	}
	shared := templateSharedFiles[family][variant]
	set := map[string]*template.Template{}
	for _, e := range entries {
		name := e.Name()
		if e.IsDir() || !strings.HasSuffix(name, ".html") {
			continue
		}
		page := strings.TrimSuffix(name, ".html")
		switch family {
		case familyPages:
			if name == "base.html" || strings.HasPrefix(name, "partials_") {
				continue
			}
			files := append(append([]string{}, shared...), dir+"/"+name)
			t, err := template.New("base").Funcs(tmplFuncMap).ParseFS(templateFS, files...)
			if err != nil {
				log.Fatalf("load template %s/%s: %v", dir, name, err)
			}
			set[page] = t
		case familyEmbed:
			if name == "embed_tokens.html" {
				continue
			}
			files := append([]string{dir + "/" + name}, shared...)
			t, err := template.New(name).Funcs(tmplFuncMap).ParseFS(templateFS, files...)
			if err != nil {
				log.Fatalf("load embed template %s/%s: %v", dir, name, err)
			}
			named := t.Lookup(name)
			if named == nil {
				log.Fatalf("load embed template %s/%s: no template named %q", dir, name, name)
			}
			set[page] = named
		}
	}
	if family == familyPages && variant == variantV2 {
		addV2AdminPages(set)
	}
	return set
}

// v2AdminShared is what a v1 admin page is parsed with in the v2 variant
// (#2368): the v1 partials, v2/base.html for its icons and logo, the v2
// partials, and last the v2 admin frame, whose "base" replaces both others.
var v2AdminShared = append(append([]string{}, templateSharedFiles[familyPages][variantV1]...),
	"templates/v2/base.html", "templates/v2/partials_v2.html", "templates/v2/partials_admin.html")

// addV2AdminPages adds every v1 admin_*.html page the v2 directory lacks to
// the v2 set, framed by templates/v2/partials_admin.html (#2368): the page's
// content block, scripts and handler stay the v1 ones, only the frame and
// the styling (static/v2/admin.css) change.
func addV2AdminPages(set map[string]*template.Template) {
	dir := templateVariantDirs[familyPages][variantV1]
	entries, err := fs.ReadDir(templateFS, dir)
	if err != nil {
		log.Fatalf("read %s: %v", dir, err)
	}
	for _, e := range entries {
		name := e.Name()
		page := strings.TrimSuffix(name, ".html")
		if e.IsDir() || !strings.HasPrefix(name, "admin_") || !strings.HasSuffix(name, ".html") || set[page] != nil {
			continue
		}
		files := append(append([]string{}, v2AdminShared...), dir+"/"+name)
		t, err := template.New("base").Funcs(tmplFuncMap).ParseFS(templateFS, files...)
		if err != nil {
			log.Fatalf("load v2 admin template %s: %v", name, err)
		}
		set[page] = t
	}
}

type Templates struct {
	variantSets               map[templateVariant]map[templateFamily]map[string]*template.Template
	index                     *template.Template
	search                    *template.Template
	event                     *template.Template
	org                       *template.Template
	location                  *template.Template
	login                     *template.Template
	settings                  *template.Template
	verify                    *template.Template
	bookingVerify             *template.Template
	confirmLink               *template.Template
	checkin                   *template.Template
	adminUsers                *template.Template
	adminBookings             *template.Template
	adminOrgs                 *template.Template
	adminOrgEdit              *template.Template
	adminOrgMerge             *template.Template
	adminFetchurls            *template.Template
	adminFetchurlNew          *template.Template
	adminFetchurlEdit         *template.Template
	adminLocations            *template.Template
	adminLocationsMaintenance *template.Template
	adminLocationEdit         *template.Template
	musicians                 *template.Template
	musician                  *template.Template
	tag                       *template.Template
	tagsIndex                 *template.Template
	dances                    *template.Template // #2230
	dance                     *template.Template
	cities                    *template.Template
	city                      *template.Template
	collection                *template.Template
	adminCollections          *template.Template
	adminCollectionEdit       *template.Template
	adminMusicians            *template.Template
	adminMusicianEdit         *template.Template
	instructors               *template.Template
	instructor                *template.Template
	adminInstructors          *template.Template
	adminInstructorEdit       *template.Template
	adminEvents               *template.Template
	adminEventsMaintenance    *template.Template
	adminEventForm            *template.Template
	adminDuplicate            *template.Template
	adminRemoteImages         *template.Template // #2034
	adminReview               *template.Template // #2369
	adminEventsImport         *template.Template
	adminTemplates            *template.Template
	adminTemplateAssign       *template.Template
	adminDances               *template.Template
	adminCategoryMappings     *template.Template
	adminOIDCProviders        *template.Template
	adminInfo                 *template.Template
	adminStats                *template.Template
	impressum                 *template.Template
	watchlist                 *template.Template
	offline                   *template.Template
	agenda                    *template.Template
	orgs                      *template.Template
	suggestEvent              *template.Template
	suggestDone               *template.Template
	suggestVerified           *template.Template
	suggestLink               *template.Template
	suggestFetch              *template.Template
	suggestFetchDone          *template.Template
	invite                    *template.Template
	register                  *template.Template
	registerDone              *template.Template
	registerVerified          *template.Template
	adminRegistrations        *template.Template
	adminFetchurlSuggestions  *template.Template
	adminManagement           *template.Template
	adminRecentChanges        *template.Template
	help                      *template.Template
	contactManage             *template.Template
	board                     *template.Template
	adminSeries               *template.Template
	adminSeriesNew            *template.Template
	adminSeriesEdit           *template.Template
	adminEnrich               *template.Template
	adminOrgDashboard         *template.Template
	adminLocationDashboard    *template.Template
	adminInstructorDashboard  *template.Template
	adminMusicianDashboard    *template.Template
	adminTimetable            *template.Template
	adminEventDescription     *template.Template
	seriesToken               *template.Template
	embedEvents               *template.Template
	display                   *template.Template // #2035
	timetablePrint            *template.Template // #2104
	embedEvent                *template.Template
	embedTimetable            *template.Template
	embedOrg                  *template.Template
	embedNext                 *template.Template
	embedMonth                *template.Template // #2172
	embedCalendar             *template.Template
	embedLocations            *template.Template
	dashboard                 *template.Template
	festivals                 *template.Template
	errorPage                 *template.Template
}

func loadTemplates() *Templates {
	sets := map[templateVariant]map[templateFamily]map[string]*template.Template{}
	for family, variants := range templateVariantDirs {
		for variant := range variants {
			if sets[variant] == nil {
				sets[variant] = map[templateFamily]map[string]*template.Template{}
			}
			sets[variant][family] = loadVariantSet(family, variant)
		}
	}
	pages := sets[variantV1][familyPages]
	embeds := sets[variantV1][familyEmbed]
	load := func(page string) *template.Template {
		t := pages[page]
		if t == nil {
			log.Fatalf("load template %s: no template in %s", page, templateVariantDirs[familyPages][variantV1])
		}
		return t
	}
	loadEmbed := func(page string) *template.Template {
		t := embeds[page]
		if t == nil {
			log.Fatalf("load embed template %s: no template in %s", page, templateVariantDirs[familyEmbed][variantV1])
		}
		return t
	}
	t := &Templates{
		variantSets:               sets,
		index:                     load("index"),
		search:                    load("search"),
		event:                     load("event"),
		org:                       load("org"),
		location:                  load("location"),
		login:                     load("login"),
		settings:                  load("settings"),
		verify:                    load("verify"),
		bookingVerify:             load("booking_verify"),
		confirmLink:               load("confirm_link"),
		checkin:                   load("checkin"),
		adminUsers:                load("admin_users"),
		adminBookings:             load("admin_bookings"),
		adminOrgs:                 load("admin_orgs"),
		adminOrgEdit:              load("admin_org_edit"),
		adminOrgMerge:             load("admin_org_merge"),
		adminFetchurls:            load("admin_fetchurls"),
		adminFetchurlNew:          load("admin_fetchurl_new"),
		adminFetchurlEdit:         load("admin_fetchurl_edit"),
		adminLocations:            load("admin_locations"),
		adminLocationsMaintenance: load("admin_locations_maintenance"),
		adminLocationEdit:         load("admin_location_edit"),
		musicians:                 load("musicians"),
		musician:                  load("musician"),
		tag:                       load("tag"),
		tagsIndex:                 load("tags"),
		dances:                    load("dances"),
		dance:                     load("dance"),
		cities:                    load("cities"),
		city:                      load("city"),
		collection:                load("collection"),
		adminCollections:          load("admin_collections"),
		adminCollectionEdit:       load("admin_collection_edit"),
		adminMusicians:            load("admin_musicians"),
		adminMusicianEdit:         load("admin_musician_edit"),
		instructors:               load("instructors"),
		instructor:                load("instructor"),
		adminInstructors:          load("admin_instructors"),
		adminInstructorEdit:       load("admin_instructor_edit"),
		adminEvents:               load("admin_events"),
		adminEventsMaintenance:    load("admin_events_maintenance"),
		adminEventForm:            load("admin_event_form"),
		adminDuplicate:            load("admin_duplicate"),
		adminRemoteImages:         load("admin_remote_images"),
		adminReview:               load("admin_review"),
		adminEventsImport:         load("admin_events_import"),
		adminTemplates:            load("admin_templates"),
		adminTemplateAssign:       load("admin_template_assign"),
		adminDances:               load("admin_dances"),
		adminCategoryMappings:     load("admin_category_mappings"),
		adminOIDCProviders:        load("admin_oidc_providers"),
		adminInfo:                 load("admin_info"),
		adminStats:                load("admin_stats"),
		impressum:                 load("impressum"),
		watchlist:                 load("watchlist"),
		offline:                   load("offline"),
		agenda:                    load("agenda"),
		orgs:                      load("orgs"),
		suggestEvent:              load("events_suggest"),
		suggestDone:               load("events_suggest_done"),
		suggestVerified:           load("events_suggest_verified"),
		suggestLink:               load("events_suggest_link"),
		suggestFetch:              load("fetchurl_suggest"),
		suggestFetchDone:          load("fetchurl_suggest_done"),
		invite:                    load("invite"),
		register:                  load("register"),
		registerDone:              load("register_done"),
		registerVerified:          load("register_verified"),
		adminRegistrations:        load("admin_registrations"),
		adminFetchurlSuggestions:  load("admin_fetchurl_suggestions"),
		adminManagement:           load("admin_management"),
		adminRecentChanges:        load("admin_recent_changes"),
		help:                      load("help"),
		contactManage:             load("contact_manage"),
		board:                     load("board"),
		adminSeries:               load("admin_series"),
		adminSeriesNew:            load("admin_series_new"),
		adminSeriesEdit:           load("admin_series_edit"),
		adminEnrich:               load("admin_enrich"),
		adminOrgDashboard:         load("admin_org_dashboard"),
		adminLocationDashboard:    load("admin_location_dashboard"),
		adminInstructorDashboard:  load("admin_instructor_dashboard"),
		adminMusicianDashboard:    load("admin_musician_dashboard"),
		adminTimetable:            load("admin_timetable"),
		adminEventDescription:     load("admin_event_description"),
		seriesToken:               load("series_token"),
		embedEvents:               loadEmbed("embed_events"),
		display:                   loadEmbed("display"),
		timetablePrint:            loadEmbed("timetable_print"),
		embedEvent:                loadEmbed("embed_event"),
		embedTimetable:            loadEmbed("embed_timetable"),
		embedOrg:                  loadEmbed("embed_org"),
		embedNext:                 loadEmbed("embed_next"),
		embedMonth:                loadEmbed("embed_month"),
		embedCalendar:             loadEmbed("embed_calendar"),
		embedLocations:            loadEmbed("embed_locations"),
		dashboard:                 load("dashboard"),
		festivals:                 load("festivals"),
		errorPage:                 load("error"),
	}
	for family, set := range sets[variantV1] {
		for page, tpl := range set {
			vs := map[templateVariant]*template.Template{}
			for v := range sets {
				if v != variantV1 && sets[v][family][page] != nil {
					vs[v] = sets[v][family][page]
				}
			}
			if len(vs) == 0 {
				continue
			}
			key := weak.Make(tpl)
			variantRegistry.Store(key, vs)
			runtime.AddCleanup(tpl, func(k weak.Pointer[template.Template]) { variantRegistry.Delete(k) }, key)
		}
	}
	return t
}

// variantRegistry maps every loaded v1 page template that has a version in
// another ui variant to those versions, so renderTemplate can serve the
// request's variant of a page a handler picked as tmpls.<page>
// (#2319–#2331) without each handler calling tmpls.page. The key is weak and
// the entry is dropped with its v1 template (tests load templates many
// times); the entry holds only the variant templates, never the key.
var variantRegistry sync.Map // weak.Pointer[template.Template] → map[templateVariant]*template.Template

// variantTemplate returns the variant's version of a v1 page template, or
// tmpl itself (v1 request, unknown template, page the variant lacks).
func variantTemplate(tmpl *template.Template, variant templateVariant) *template.Template {
	if variant == "" || variant == variantV1 {
		return tmpl
	}
	e, ok := variantRegistry.Load(weak.Make(tmpl))
	if !ok {
		return tmpl
	}
	if v := e.(map[templateVariant]*template.Template)[variant]; v != nil {
		return v
	}
	return tmpl
}
