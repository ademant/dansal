package main

import (
	"embed"
	"io/fs"
	"log"
	"net/http"
	"path"
	"strings"
)

// static/v2 (#2284): the v2 design's stylesheet, script and self-hosted fonts
// (Inter, Fraunces; OFL, see fonts/OFL-*.txt — no font host in the CSP, no
// requests to Google). CSS and JS are minified and precompressed once at
// startup like base.js; fonts are served as they are (woff2 is compressed).
//
//go:embed static/v2
var staticV2FS embed.FS

// v2Assets maps a file under static/v2 ("v2.css", "fonts/inter-latin-wght-normal.woff2")
// to its precomputed representations and content type.
var v2Assets = func() map[string]v2Asset {
	m := map[string]v2Asset{}
	err := fs.WalkDir(staticV2FS, "static/v2", func(p string, d fs.DirEntry, err error) error {
		if err != nil || d.IsDir() {
			return err
		}
		raw, err := staticV2FS.ReadFile(p)
		if err != nil {
			return err
		}
		name := strings.TrimPrefix(p, "static/v2/")
		switch path.Ext(p) {
		case ".css":
			min := minifyBytes("text/css", name, raw)
			m[name] = v2Asset{ctype: "text/css; charset=utf-8", negotiatedAsset: negotiatedAsset{min, mustGzip(min), mustBrotli(min)}}
		case ".js":
			min := minifyBytes("application/javascript", name, raw)
			m[name] = v2Asset{ctype: "application/javascript; charset=utf-8", negotiatedAsset: negotiatedAsset{min, mustGzip(min), mustBrotli(min)}}
		case ".woff2":
			m[name] = v2Asset{ctype: "font/woff2", raw: true, negotiatedAsset: negotiatedAsset{plain: raw}}
		case ".txt":
			m[name] = v2Asset{ctype: "text/plain; charset=utf-8", raw: true, negotiatedAsset: negotiatedAsset{plain: raw}}
		}
		return nil
	})
	if err != nil {
		log.Fatalf("static/v2: %v", err)
	}
	return m
}()

type v2Asset struct {
	negotiatedAsset
	ctype string
	raw   bool // served as is, no Content-Encoding negotiation
}

// v2StaticHandler serves GET /static/v2/{file...}.
func v2StaticHandler(w http.ResponseWriter, r *http.Request) {
	a, ok := v2Assets[r.PathValue("file")]
	if !ok {
		http.NotFound(w, r)
		return
	}
	if !a.raw {
		serveNegotiatedStatic(w, r, a.ctype, a.plain, a.gzip, a.brotli)
		return
	}
	w.Header().Set("Content-Type", a.ctype)
	// Font file names never change content; a new font is a new name.
	w.Header().Set("Cache-Control", "public, max-age=31536000, immutable")
	w.Header().Set("Access-Control-Allow-Origin", "*")
	w.Write(a.plain)
}
