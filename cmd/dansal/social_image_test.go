package main

import (
	"bytes"
	"image"
	"image/jpeg"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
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
