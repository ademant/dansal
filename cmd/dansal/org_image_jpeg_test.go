package main

import (
	"bytes"
	"image"
	"image/color"
	"image/jpeg"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"testing"
)

// #2255: an AVIF org banner has a JPEG variant at ?format=jpeg (for the
// ActivityPub actor), and deleting the banner removes the JPEG sibling too,
// so the image is really gone.
func TestOrgImageJPEGVariantAndDelete(t *testing.T) {
	setupDedupTestDB(t)
	setupEventBannerTestDirs(t)
	config.Server.ImageFormat = "avif"
	config.Server.ImageXMax, config.Server.ImageYMax = 200, 200
	db.Exec("INSERT INTO organizations (id, name) VALUES (7, 'Org')")

	img := image.NewRGBA(image.Rect(0, 0, 64, 32))
	for y := range 32 {
		for x := range 64 {
			img.Set(x, y, color.RGBA{200, 80, 40, 255})
		}
	}
	var buf bytes.Buffer
	jpeg.Encode(&buf, img, nil)
	if err := saveImageToDir(7, orgImagesDir, &buf, false); err != nil {
		t.Fatal(err)
	}

	get := func(target string) *httptest.ResponseRecorder {
		req := httptest.NewRequest(http.MethodGet, target, nil)
		req.SetPathValue("id", "7")
		rec := httptest.NewRecorder()
		getOrgImage(rec, req)
		return rec
	}
	if rec := get("/api/v1/org-images/7"); rec.Code != 200 || rec.Header().Get("Content-Type") != "image/avif" {
		t.Fatalf("plain: %d %s", rec.Code, rec.Header().Get("Content-Type"))
	}
	if rec := get("/api/v1/org-images/7?format=jpeg"); rec.Code != 200 || rec.Header().Get("Content-Type") != "image/jpeg" {
		t.Fatalf("jpeg: %d %s", rec.Code, rec.Header().Get("Content-Type"))
	}

	req := authedRequest(t, http.MethodDelete, "/api/v1/org-images/7", nil, 1, RoleAdmin)
	req.SetPathValue("id", "7")
	rec := httptest.NewRecorder()
	deleteOrgImage(rec, req)
	if rec.Code != http.StatusNoContent {
		t.Fatalf("delete: %d %s", rec.Code, rec.Body)
	}
	for _, f := range []string{"7.avif", "7.jpeg"} {
		if _, err := os.Stat(filepath.Join(orgImagesDir, f)); !os.IsNotExist(err) {
			t.Errorf("%s still on disk after delete", f)
		}
	}
	if rec := get("/api/v1/org-images/7"); rec.Code != http.StatusNotFound {
		t.Errorf("after delete: %d", rec.Code)
	}
}
