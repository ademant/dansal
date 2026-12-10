package main

import (
	"bytes"
	"encoding/json"
	"image"
	"image/jpeg"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"testing"
	"time"
)

// socialTestServer (after setupEventBannerTestDirs) registers the two social-image routes on a fresh mux.
func socialTestServer(t *testing.T) *http.ServeMux {
	old := orgAvatars
	t.Cleanup(func() { orgAvatars = old })
	orgAvatars = newAvatarSet(filepath.Join(config.Server.ImagesDir, "org-avatars"), "/api/v1/org-avatars/")
	oldInst := instructorAvatars
	t.Cleanup(func() { instructorAvatars = oldInst })
	instructorAvatars = newAvatarSet(filepath.Join(config.Server.ImagesDir, "instructor-avatars"), "/api/v1/instructor-avatars/")
	mux := http.NewServeMux()
	mux.HandleFunc("GET /api/v1/events/{id}/social/{file}", getEventSocialImage)
	mux.HandleFunc("GET /api/v1/organizations/{id}/social/{file}", getOrgSocialImage)
	return mux
}

func socialGet(t *testing.T, mux *http.ServeMux, path string) *httptest.ResponseRecorder {
	t.Helper()
	rec := httptest.NewRecorder()
	mux.ServeHTTP(rec, httptest.NewRequest("GET", path, nil))
	return rec
}

// socialDecode checks a 200 JPEG of the given size and returns the image.
func socialDecode(t *testing.T, rec *httptest.ResponseRecorder, w, h int) image.Image {
	t.Helper()
	if rec.Code != 200 {
		t.Fatalf("status %d: %s", rec.Code, rec.Body.String())
	}
	if ct := rec.Header().Get("Content-Type"); ct != "image/jpeg" {
		t.Fatalf("content type %q", ct)
	}
	if cd := rec.Header().Get("Content-Disposition"); !strings.HasPrefix(cd, "attachment; filename=") {
		t.Fatalf("content disposition %q", cd)
	}
	img, err := jpeg.Decode(bytes.NewReader(rec.Body.Bytes()))
	if err != nil {
		t.Fatalf("decode: %v", err)
	}
	if b := img.Bounds(); b.Dx() != w || b.Dy() != h {
		t.Fatalf("size %dx%d, want %dx%d", b.Dx(), b.Dy(), w, h)
	}
	if dir := os.Getenv("SOCIAL_SAMPLES"); dir != "" { // eyeball the layout
		name := strings.Trim(strings.NewReplacer("/", "_", "?", "_", "=", "").Replace(rec.Header().Get("Content-Disposition")[len("attachment; filename=\""):]), "\"_")
		os.WriteFile(filepath.Join(dir, strconv.Itoa(int(time.Now().UnixNano()%1e6))+"-"+name), rec.Body.Bytes(), 0o644)
	}
	return img
}

func socialInsertEvent(t *testing.T, in EventInput, tags ...string) int {
	t.Helper()
	id, _, _, err := insertEvent(db, in)
	if err != nil {
		t.Fatalf("insert event: %v", err)
	}
	for _, tag := range tags {
		if _, err := db.Exec("INSERT INTO event_tags (event_id, tag) VALUES (?, ?)", id, tag); err != nil {
			t.Fatalf("tag: %v", err)
		}
	}
	return id
}

func TestSocialEventImage(t *testing.T) {
	setupDedupTestDB(t)
	setupEventBannerTestDirs(t)
	seedDefaultTags(db, "")
	mux := socialTestServer(t)

	res, err := db.Exec("INSERT INTO locations (location, town) VALUES ('Kulturhaus Mitte', 'Leipzig')")
	if err != nil {
		t.Fatal(err)
	}
	locID, _ := res.LastInsertId()
	start := time.Now().Add(72 * time.Hour).Unix()

	normal := socialInsertEvent(t, EventInput{Title: "Balfolk im Kulturhaus", StartTime: start, EndTime: start + 4*3600, LocationID: locID, IsPublished: true}, "bal-folk", "workshop")
	long := socialInsertEvent(t, EventInput{Title: strings.Repeat("Ein sehr langer Veranstaltungstitel mit vielen Wörtern ", 6) + "Donaudampfschifffahrtsgesellschaftskapitänsmützenabzeichen", StartTime: start + 86400, EndTime: start + 90000, LocationID: locID, IsPublished: true}, "fest-noz")
	cancelled := socialInsertEvent(t, EventInput{Title: "Abgesagter Ball", StartTime: start + 2*86400, EndTime: start + 2*86400 + 3600, IsCancelled: true, IsPublished: true}, "bal-folk")
	unpublished := socialInsertEvent(t, EventInput{Title: "Entwurf", StartTime: start + 3*86400, EndTime: start + 3*86400 + 3600})

	// An own image for "normal"; "long" and "cancelled" use the fallback.
	writeTestBannerSource(t, config.Server.ImagesDir, normal)
	imgCache.add(normal)
	t.Cleanup(func() { imgCache.remove(normal) })

	for _, id := range []int{normal, long, cancelled} {
		for file, h := range map[string]int{"post.jpg": socialPostHeight, "story.jpg": socialStoryHeight} {
			socialDecode(t, socialGet(t, mux, "/api/v1/events/"+strconv.Itoa(id)+"/social/"+file+"?lang=en"), socialWidth, h)
		}
	}

	// The cancelled event gets the red band across the picture.
	img := socialDecode(t, socialGet(t, mux, "/api/v1/events/"+strconv.Itoa(cancelled)+"/social/post.jpg"), socialWidth, socialPostHeight)
	if r, g, b, _ := img.At(10, socialPostHeight*46/100/2).RGBA(); r>>8 < 150 || g>>8 > 90 || b>>8 > 90 {
		t.Errorf("cancelled band missing: rgb %d %d %d", r>>8, g>>8, b>>8)
	}

	// Long titles wrap to at most 3 lines (post), each within the margins.
	face := mustFace(bannerFontBold, 66)
	lines := wrapText(face, mustFetchEvent(t, long).Title, socialWidth-2*socialPad, 3)
	if len(lines) != 3 || !strings.HasSuffix(lines[2], "…") {
		t.Errorf("wrap: %q", lines)
	}
	for _, l := range lines {
		if textWidth(face, l) > socialWidth-2*socialPad {
			t.Errorf("line overflows: %q", l)
		}
	}

	if rec := socialGet(t, mux, "/api/v1/events/"+strconv.Itoa(unpublished)+"/social/post.jpg"); rec.Code != 404 {
		t.Errorf("unpublished: %d, want 404", rec.Code)
	}
	if rec := socialGet(t, mux, "/api/v1/events/"+strconv.Itoa(normal)+"/social/square.jpg"); rec.Code != 404 {
		t.Errorf("unknown format: %d, want 404", rec.Code)
	}
	if rec := socialGet(t, mux, "/api/v1/events/99999/social/post.jpg"); rec.Code != 404 {
		t.Errorf("unknown event: %d, want 404", rec.Code)
	}

	// The cache file follows the content: a title or time change writes a
	// new file and removes the old one.
	path := "/api/v1/events/" + strconv.Itoa(normal) + "/social/post.jpg?lang=de"
	etag1 := socialGet(t, mux, path).Header().Get("ETag")
	files := func() []string {
		m, _ := filepath.Glob(filepath.Join(socialCacheDir(), "event-"+strconv.Itoa(normal)+"-post-de-*.jpg"))
		return m
	}
	if f := files(); len(f) != 1 {
		t.Fatalf("cache files: %v", f)
	}
	db.Exec("UPDATE events SET title = 'Neuer Titel' WHERE id = ?", normal)
	etag2 := socialGet(t, mux, path).Header().Get("ETag")
	db.Exec("UPDATE events SET start_time = start_time + 3600 WHERE id = ?", normal)
	etag3 := socialGet(t, mux, path).Header().Get("ETag")
	if etag1 == etag2 || etag2 == etag3 {
		t.Errorf("etag unchanged after edit: %s %s %s", etag1, etag2, etag3)
	}
	if f := files(); len(f) != 1 {
		t.Errorf("old cache files kept: %v", f)
	}
	if etag4 := socialGet(t, mux, path).Header().Get("ETag"); etag4 != etag3 {
		t.Errorf("unchanged event re-rendered: %s vs %s", etag4, etag3)
	}
}

func TestSocialOrgImage(t *testing.T) {
	setupDedupTestDB(t)
	setupEventBannerTestDirs(t)
	seedDefaultTags(db, "")
	mux := socialTestServer(t)

	if _, err := db.Exec("INSERT INTO organizations (id, name) VALUES (1, 'Balfolk Freundeskreis Leipzig e. V.'), (2, 'Leer'), (3, 'Einer')"); err != nil {
		t.Fatal(err)
	}
	writeTestBannerSource(t, orgImagesDir, 1)
	orgImgCache.add(1, "image/jpeg")
	org1, org3 := 1, 3
	start := time.Now().Add(24 * time.Hour).Unix()
	for i := range 7 {
		socialInsertEvent(t, EventInput{Title: "Ball Nummer " + strconv.Itoa(i+1) + " mit einem etwas längeren Titel", StartTime: start + int64(i)*86400, EndTime: start + int64(i)*86400 + 3600, IsPublished: true, IsCancelled: i == 2, OrganizationID: &org1}, "bal-folk")
	}
	// Ended and unpublished events are not listed.
	socialInsertEvent(t, EventInput{Title: "Vorbei", StartTime: start - 3*86400, EndTime: start - 3*86400 + 3600, IsPublished: true, OrganizationID: &org1})
	socialInsertEvent(t, EventInput{Title: "Einziger", StartTime: start, EndTime: start + 3600, IsPublished: true, OrganizationID: &org3})
	socialInsertEvent(t, EventInput{Title: "Entwurf", StartTime: start, EndTime: start + 3600, OrganizationID: &org3})

	if ev, _ := socialOrgUpcoming(1, 5); len(ev) != 5 || ev[0].Title != "Ball Nummer 1 mit einem etwas längeren Titel" {
		t.Errorf("upcoming org 1: %d events", len(ev))
	}
	if ev, _ := socialOrgUpcoming(3, 5); len(ev) != 1 {
		t.Errorf("upcoming org 3: %d events, want 1", len(ev))
	}
	for _, c := range []struct {
		path string
		h    int
	}{
		{"/api/v1/organizations/1/social/post.jpg?count=5", socialPostHeight},
		{"/api/v1/organizations/1/social/story.jpg?count=8", socialStoryHeight},
		{"/api/v1/organizations/1/social/post.jpg?count=1&lang=fr", socialPostHeight},
		{"/api/v1/organizations/2/social/post.jpg", socialPostHeight},
		{"/api/v1/organizations/3/social/story.jpg?count=5", socialStoryHeight},
	} {
		socialDecode(t, socialGet(t, mux, c.path), socialWidth, c.h)
	}
	if rec := socialGet(t, mux, "/api/v1/organizations/42/social/post.jpg"); rec.Code != 404 {
		t.Errorf("unknown org: %d", rec.Code)
	}
}

func TestDrawQRDecodable(t *testing.T) {
	img := image.NewRGBA(image.Rect(0, 0, 300, 300))
	if err := drawQR(img, img.Bounds(), "https://example.org/events/123"); err != nil {
		t.Fatal(err)
	}
	// Quiet zone white, some dark modules inside.
	if r, _, _, _ := img.At(1, 1).RGBA(); r>>8 != 255 {
		t.Error("no white quiet zone")
	}
	dark := 0
	for y := 0; y < 300; y += 3 {
		for x := 0; x < 300; x += 3 {
			if r, _, _, _ := img.At(x, y).RGBA(); r>>8 == 0 {
				dark++
			}
		}
	}
	if dark < 1000 {
		t.Errorf("only %d dark samples", dark)
	}
}

// #2094: what the org poster says about where its events are.
func TestSocialOrgPlaces(t *testing.T) {
	ip := func(n int) *int { return &n }
	ev := func(locID int, parent *int, name, short, town string) Event {
		return Event{LocationID: ip(locID), Location: &Location{ID: locID, Location: name, ShortName: short, Town: town,
			Address: "Hauptstr. 1", Zipcode: "04109", ParentID: parent}}
	}
	parents := map[int]socialPlace{10: {name: "Kulturhaus Mitte", short: "KHM"}}
	for _, c := range []struct {
		name      string
		events    []Event
		venue     socialVenueBlock
		wantPlace []string
	}{
		{"one venue, no rooms",
			[]Event{ev(10, nil, "Kulturhaus Mitte", "KHM", "Leipzig"), ev(10, nil, "Kulturhaus Mitte", "KHM", "Leipzig")},
			socialVenueBlock{"Kulturhaus Mitte", "Hauptstr. 1, 04109 Leipzig"}, []string{"", ""}},
		{"one venue, same room",
			[]Event{ev(11, ip(10), "Großer Saal", "Saal", "Leipzig"), ev(11, ip(10), "Großer Saal", "Saal", "Leipzig")},
			socialVenueBlock{"Kulturhaus Mitte", "Hauptstr. 1, 04109 Leipzig"}, []string{"", ""}},
		{"one venue, different rooms",
			[]Event{ev(11, ip(10), "Großer Saal", "Saal", "Leipzig"), ev(12, ip(10), "Studio", "", "Leipzig"), ev(10, nil, "Kulturhaus Mitte", "KHM", "Leipzig")},
			socialVenueBlock{"Kulturhaus Mitte", "Hauptstr. 1, 04109 Leipzig"}, []string{"Saal", "Studio", "KHM"}},
		{"different venues",
			[]Event{ev(11, ip(10), "Großer Saal", "Saal", "Leipzig"), ev(20, nil, "Tanzhaus Halle", "", "Halle"), ev(25, nil, "Alte Mühle", "", "Halle"), ev(30, nil, "Leipzig Arena", "", "Leipzig")},
			socialVenueBlock{}, []string{"KHM · Leipzig", "Tanzhaus Halle", "Alte Mühle · Halle", "Leipzig Arena"}},
		{"an event without venue",
			[]Event{ev(10, nil, "Kulturhaus Mitte", "KHM", "Leipzig"), {}},
			socialVenueBlock{}, []string{"KHM · Leipzig", ""}},
		{"unknown parent falls back to the room",
			[]Event{ev(41, ip(40), "Kleiner Saal", "", "Leipzig")},
			socialVenueBlock{"Kleiner Saal", "Hauptstr. 1, 04109 Leipzig"}, []string{""}},
	} {
		venue, places := socialOrgPlaces(c.events, parents)
		if venue != c.venue || !slices.Equal(places, c.wantPlace) {
			t.Errorf("%s: venue %+v places %q, want %+v %q", c.name, venue, places, c.venue, c.wantPlace)
		}
	}
}

// #2094: the poster endpoint resolves the building of rooms and draws the
// venue footer; a changed venue gives a new cache hash.
func TestSocialOrgImageVenue(t *testing.T) {
	setupDedupTestDB(t)
	setupEventBannerTestDirs(t)
	seedDefaultTags(db, "")
	mux := socialTestServer(t)
	if _, err := db.Exec("INSERT INTO organizations (id, name) VALUES (5, 'Hausband')"); err != nil {
		t.Fatal(err)
	}
	if _, err := db.Exec(`INSERT INTO locations (id, location, short_name, address, zipcode, town) VALUES (50, 'Kulturhaus Mitte', 'KHM', 'Hauptstr. 1', '04109', 'Leipzig')`); err != nil {
		t.Fatal(err)
	}
	if _, err := db.Exec(`INSERT INTO locations (id, location, short_name, parent_id) VALUES (51, 'Großer Saal', 'Saal', 50), (52, 'Studio', '', 50)`); err != nil {
		t.Fatal(err)
	}
	org := 5
	start := time.Now().Add(24 * time.Hour).Unix()
	socialInsertEvent(t, EventInput{Title: "Ball im Saal", StartTime: start, EndTime: start + 3600, IsPublished: true, OrganizationID: &org, LocationID: 51}, "bal-folk")
	socialInsertEvent(t, EventInput{Title: "Workshop im Studio", StartTime: start + 86400, EndTime: start + 90000, IsPublished: true, OrganizationID: &org, LocationID: 52}, "workshop")

	events, err := socialOrgUpcoming(5, 5)
	if err != nil || len(events) != 2 {
		t.Fatalf("upcoming: %d events, %v", len(events), err)
	}
	parents := socialParentPlaces(events)
	if parents[50].name != "Kulturhaus Mitte" {
		t.Fatalf("parent places = %+v", parents)
	}
	spec := buildSocialOrgSpec(Organization{ID: 5, Name: "Hausband"}, events, parents, "post", socialPostHeight, "de")
	if spec.venue.name != "Kulturhaus Mitte" || spec.venue.address != "Hauptstr. 1, 04109 Leipzig" || spec.rows[0].place != "Saal" || spec.rows[1].place != "Studio" {
		t.Errorf("spec venue %+v rows %+v", spec.venue, spec.rows)
	}
	for file, h := range map[string]int{"post.jpg": socialPostHeight, "story.jpg": socialStoryHeight} {
		socialDecode(t, socialGet(t, mux, "/api/v1/organizations/5/social/"+file), socialWidth, h)
	}
	other := spec
	other.venue.address = "Nebenstr. 2, 04109 Leipzig"
	if other.hash() == spec.hash() {
		t.Error("venue address is not part of the cache hash")
	}
}

// #2101, #2106: theme, row times, banner, names and the link options.
func TestSocialOrgPosterOptions(t *testing.T) {
	setupDedupTestDB(t)
	setupEventBannerTestDirs(t)
	seedDefaultTags(db, "")
	mux := socialTestServer(t)
	if _, err := db.Exec("INSERT INTO organizations (id, name, website) VALUES (7, 'Bannergruppe', 'https://www.balfolk-koeln.de/termine/'), (8, 'Ohne Bild', '')"); err != nil {
		t.Fatal(err)
	}
	db.Exec("INSERT INTO users (id, email, display_name, role) VALUES (21, 'member@example.test', 'M', 'user'), (22, 'other@example.test', 'O', 'user')")
	db.Exec("INSERT INTO organization_members (user_id, organization_id) VALUES (21, 7)")
	db.Exec("INSERT INTO musicians (id, bandname) VALUES (1, 'Trio A'), (2, 'Duo B'), (3, 'Solo C')")
	db.Exec("INSERT INTO instructors (id, name) VALUES (1, 'Anna')")
	writeTestBannerSource(t, orgImagesDir, 7)
	orgImgCache.add(7, "image/jpeg")
	org7, org8 := 7, 8
	loc := time.Now().In(instanceLoc())
	start := time.Date(loc.Year(), loc.Month(), loc.Day()+2, 19, 0, 0, 0, instanceLoc()).Unix()
	ball := socialInsertEvent(t, EventInput{Title: "Ball", StartTime: start, EndTime: start + 4*3600, IsPublished: true, OrganizationID: &org7}, "bal-folk")
	socialInsertEvent(t, EventInput{Title: "Festival", StartTime: start + 86400, EndTime: start + 3*86400, IsPublished: true, OrganizationID: &org7})
	socialInsertEvent(t, EventInput{Title: "Offenes Ende", StartTime: start + 5*86400, IsPublished: true, OrganizationID: &org8})
	db.Exec("INSERT INTO event_musicians (event_id, musician_id) VALUES (?, 1), (?, 2), (?, 3)", ball, ball, ball)
	db.Exec("INSERT INTO event_instructors (event_id, instructor_id) VALUES (?, 1)", ball)

	events, err := socialOrgUpcoming(7, 5)
	if err != nil || len(events) != 2 || len(events[0].Musicians) != 3 || len(events[0].Instructors) != 1 {
		t.Fatalf("upcoming with names: %d events, %v", len(events), err)
	}
	o7, _ := getOrganizationByID(db, 7)
	spec := buildSocialOrgSpec(o7, events, nil, "post", socialPostHeight, "de")
	if !spec.hasBanner || spec.hasLogo {
		t.Errorf("org image should be the banner: banner %v logo %v", spec.hasBanner, spec.hasLogo)
	}
	if r := spec.rows[0]; r.when != "19:00–23:00" || r.people != "Musik: Duo B, Solo C + 1 weitere · Workshop: Anna" {
		t.Errorf("row 0: when %q people %q", r.when, r.people)
	}
	if r := spec.rows[1]; !strings.HasPrefix(r.when, "19:00 – ") || r.people != "" {
		t.Errorf("row 1 (several days): when %q people %q", r.when, r.people)
	}
	o8, _ := getOrganizationByID(db, 8)
	ev8, _ := socialOrgUpcoming(8, 5)
	if s8 := buildSocialOrgSpec(o8, ev8, nil, "post", socialPostHeight, "de"); s8.hasBanner || s8.rows[0].when != "19:00" {
		t.Errorf("org 8: banner %v when %q", s8.hasBanner, s8.rows[0].when)
	}

	// A musician added gives a new hash.
	before := spec.hash()
	db.Exec("INSERT INTO musicians (id, bandname) VALUES (4, 'Quartett D')")
	db.Exec("INSERT INTO event_musicians (event_id, musician_id) VALUES (?, 4)", ball)
	events, _ = socialOrgUpcoming(7, 5)
	if buildSocialOrgSpec(o7, events, nil, "post", socialPostHeight, "de").hash() == before {
		t.Error("hash unchanged after adding a musician")
	}

	// Light theme: white background at the top-left below the brand strip.
	for _, file := range []string{"post.jpg", "story.jpg"} {
		img := socialDecode(t, socialGet(t, mux, "/api/v1/organizations/8/social/"+file+"?theme=light"), socialWidth, map[string]int{"post.jpg": socialPostHeight, "story.jpg": socialStoryHeight}[file])
		if r, g, b, _ := img.At(10, 40).RGBA(); r>>8 < 240 || g>>8 < 240 || b>>8 < 240 {
			t.Errorf("%s light: background %d/%d/%d", file, r>>8, g>>8, b>>8)
		}
		img = socialDecode(t, socialGet(t, mux, "/api/v1/organizations/8/social/"+file), socialWidth, map[string]int{"post.jpg": socialPostHeight, "story.jpg": socialStoryHeight}[file])
		if r, _, _, _ := img.At(10, 40).RGBA(); r>>8 > 60 {
			t.Errorf("%s default should stay dark: %d", file, r>>8)
		}
	}
	socialDecode(t, socialGet(t, mux, "/api/v1/organizations/7/social/story.jpg?theme=light"), socialWidth, socialStoryHeight)

	// Link options.
	link := func(query string, user int, role string) (socialOrgSpec, bool, string) {
		r := httptest.NewRequest("GET", "/api/v1/organizations/7/social/post.jpg?"+query, nil)
		if user > 0 {
			r.Header.Set("X-User-ID", strconv.Itoa(user))
			r.Header.Set("X-User-Role", role)
		}
		s := buildSocialOrgSpec(o7, nil, nil, "post", socialPostHeight, "de")
		custom, msg := socialOrgLink(r, o7, &s)
		return s, custom, msg
	}
	std, _, _ := link("", 0, "")
	q := "qr_url=" + url.QueryEscape("https://balfolk-koeln.de/termine?x=1") + "&more_text=" + url.QueryEscape("Alle Termine")
	if s, custom, _ := link(q, 0, ""); custom || s.qrURL != std.qrURL || s.domain != std.domain {
		t.Errorf("anonymous qr_url honoured: %q %q", s.qrURL, s.domain)
	}
	if s, custom, _ := link(q, 22, "user"); custom || s.qrURL != std.qrURL {
		t.Errorf("non-member qr_url honoured: %q", s.qrURL)
	}
	if s, custom, _ := link(q, 21, "user"); !custom || s.qrURL != "https://balfolk-koeln.de/termine?x=1" || s.domain != "Alle Termine" {
		t.Errorf("member: custom %v qr %q text %q", custom, s.qrURL, s.domain)
	}
	if s, _, _ := link("qr_url="+url.QueryEscape("https://www.balfolk-koeln.de/termine/"), 1, "admin"); s.domain != "balfolk-koeln.de/termine" {
		t.Errorf("admin default more text %q", s.domain)
	}
	if _, _, msg := link("qr_url=javascript:alert(1)", 21, "user"); msg == "" {
		t.Error("invalid qr_url accepted")
	}
	if s, custom, _ := link("qr=website", 0, ""); custom || s.qrURL != "https://www.balfolk-koeln.de/termine/" || s.domain != "balfolk-koeln.de/termine" {
		t.Errorf("qr=website: %v %q %q", custom, s.qrURL, s.domain)
	}

	// Through the handler: an authorised custom poster is private, a bad
	// qr_url is a 400, an anonymous one the public poster.
	req := httptest.NewRequest("GET", "/api/v1/organizations/7/social/post.jpg?"+q, nil)
	req.Header.Set("X-User-ID", "21")
	req.Header.Set("X-User-Role", "user")
	rec := httptest.NewRecorder()
	mux.ServeHTTP(rec, req)
	socialDecode(t, rec, socialWidth, socialPostHeight)
	if cc := rec.Header().Get("Cache-Control"); !strings.HasPrefix(cc, "private") {
		t.Errorf("custom poster cache-control %q", cc)
	}
	pub := socialGet(t, mux, "/api/v1/organizations/7/social/post.jpg?"+q)
	socialDecode(t, pub, socialWidth, socialPostHeight)
	if pub.Header().Get("ETag") == rec.Header().Get("ETag") || !strings.HasPrefix(pub.Header().Get("Cache-Control"), "public") {
		t.Error("anonymous request got the custom poster")
	}
	req = httptest.NewRequest("GET", "/api/v1/organizations/7/social/post.jpg?qr_url=ftp://x", nil)
	req.Header.Set("X-User-ID", "21")
	req.Header.Set("X-User-Role", "user")
	rec = httptest.NewRecorder()
	if mux.ServeHTTP(rec, req); rec.Code != 400 {
		t.Errorf("bad qr_url: %d", rec.Code)
	}

	// Event image: names lines.
	e, _ := getEventByID(db, ball)
	e.Musicians, _ = fetchEventMusicians(ball)
	e.Instructors, _ = fetchEventInstructors(ball)
	es := buildSocialEventSpec(e, "post", socialPostHeight, "en")
	if len(es.people) != 2 || es.people[0] != "Music: Duo B, Quartett D + 2 more" || es.people[1] != "Workshop: Anna" {
		t.Errorf("event people %q", es.people)
	}
	socialDecode(t, socialGet(t, mux, "/api/v1/events/"+strconv.Itoa(ball)+"/social/post.jpg"), socialWidth, socialPostHeight)
}

// #2105: ?with_instructors=true attaches id and name only.
func TestEventsWithInstructors(t *testing.T) {
	setupDedupTestDB(t)
	st := time.Now().Add(24 * time.Hour).Unix()
	id := socialInsertEvent(t, EventInput{Title: "Kurs", StartTime: st, EndTime: st + 3600, IsPublished: true})
	db.Exec("INSERT INTO instructors (id, name, email) VALUES (1, 'Bea', 'bea@example.test'), (2, 'Al', '')")
	db.Exec("INSERT INTO event_instructors (event_id, instructor_id) VALUES (?, 1), (?, 2)", id, id)
	for _, c := range []struct {
		q    string
		want int
	}{{"?include_past=true", 0}, {"?include_past=true&with_instructors=true", 2}} {
		rec := httptest.NewRecorder()
		getEvents(rec, httptest.NewRequest("GET", "/api/v1/events"+c.q, nil))
		var got []Event
		if err := json.Unmarshal(rec.Body.Bytes(), &got); err != nil || len(got) != 1 {
			t.Fatalf("%q: %v %s", c.q, err, rec.Body.String())
		}
		if len(got[0].Instructors) != c.want {
			t.Errorf("%q: %d instructors", c.q, len(got[0].Instructors))
		}
		if c.want > 0 && (got[0].Instructors[0].Name != "Al" || got[0].Instructors[1].Email != "") {
			t.Errorf("instructors %+v", got[0].Instructors)
		}
	}
}
