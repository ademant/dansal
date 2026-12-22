package main

import (
	"bytes"
	"compress/gzip"
	"github.com/ademant/dansal/internal/logging"
	"net/http"
	"strings"

	"github.com/andybalholm/brotli"
	"github.com/tdewolff/minify/v2"
	"github.com/tdewolff/minify/v2/css"
	"github.com/tdewolff/minify/v2/js"
)

// serveNegotiatedStatic writes whichever of plain/gz/br precomputed
// representations matches the request's Accept-Encoding (br preferred,
// gzip fallback, plain otherwise) -- shared by every static asset that gets
// the minify+precompute treatment (base.js, qrcode.min.js, the vendored
// Leaflet/markercluster assets, #1323/#1329).
func serveNegotiatedStatic(w http.ResponseWriter, r *http.Request, contentType string, plain, gz, br []byte) {
	w.Header().Set("Vary", "Accept-Encoding")
	w.Header().Set("Content-Type", contentType)
	w.Header().Set("Cache-Control", "public, max-age=604800")
	switch ae := r.Header.Get("Accept-Encoding"); {
	case strings.Contains(ae, "br"):
		w.Header().Set("Content-Encoding", "br")
		w.Write(br)
	case strings.Contains(ae, "gzip"):
		w.Header().Set("Content-Encoding", "gzip")
		w.Write(gz)
	default:
		w.Write(plain)
	}
}

// minifier is package-level so every minify call (base.js, the vendored
// Leaflet/markercluster assets) shares one instance instead of registering
// the same two mimetypes repeatedly.
var minifier = func() *minify.M {
	m := minify.New()
	m.AddFunc("application/javascript", js.Minify)
	m.AddFunc("text/css", css.Minify)
	return m
}()

// minifyBytes minifies raw as mediatype, falling back to serving it
// unminified (logged, not fatal) on any minifier error -- matches this
// file's existing defensive style for base.js.
func minifyBytes(mediatype, label string, raw []byte) []byte {
	min, err := minifier.Bytes(mediatype, raw)
	if err != nil {
		logging.Warnf("minify %s: %v -- serving unminified", label, err)
		return raw
	}
	return min
}

// baseJSMin/baseJSMinGzip/baseJSMinBrotli and qrcodeJSGzip/qrcodeJSBrotli are
// precomputed once at startup, not per request (#1323). base.js's doc
// comments (rationale for #1149, #1269, #1322, etc.) stay in the checked-in
// source -- only this in-memory served copy is minified. qrcode.min.js is a
// third-party file that's already minified, so it skips that step and only
// gets the same compression-negotiation treatment for consistency.
//
// Brotli at BestCompression (quality 11) is used unconditionally rather than
// a faster/lower setting: decompression speed on the client (including a
// mobile device) is essentially independent of the quality level used to
// compress, so there's no runtime cost to paying for the smaller output --
// and because this compresses a fixed static file exactly once at startup
// instead of per request, the (slower) encode time at quality 11 doesn't
// matter either.
var (
	baseCSSMin        []byte
	baseCSSMinGzip    []byte
	baseCSSMinBrotli  []byte
	eventCSSMin       []byte
	eventCSSMinGzip   []byte
	eventCSSMinBrotli []byte

	baseJSMin       []byte
	baseJSMinGzip   []byte
	baseJSMinBrotli []byte
	qrcodeJSGzip    []byte
	qrcodeJSBrotli  []byte
	// display.js (#2035, served since #2096): minified like base.js.
	displayJSMin       []byte
	displayJSMinGzip   []byte
	displayJSMinBrotli []byte

	// Vendored Leaflet/markercluster (#1329) get the same minify+precompute
	// treatment as base.js -- these are the exact same bytes unpkg.com used
	// to serve, just minified and compressed once at startup instead of
	// per request.
	leafletJSMin           []byte
	leafletJSMinGzip       []byte
	leafletJSMinBrotli     []byte
	leafletCSSMin          []byte
	leafletCSSMinGzip      []byte
	leafletCSSMinBrotli    []byte
	markerclusterJSMin     []byte
	markerclusterJSGzip    []byte
	markerclusterJSBrotli  []byte
	markerclusterCSSMin    []byte
	markerclusterCSSGzip   []byte
	markerclusterCSSBrotli []byte

	// Vendored flatpickr (#1448) gets the same treatment. flatpickrLocales
	// maps each flatpickr locale code (embed_calendar.go's fpLocales values,
	// not dansal's own language codes) to its precomputed representations.
	flatpickrJSMin     []byte
	flatpickrJSGzip    []byte
	flatpickrJSBrotli  []byte
	flatpickrCSSMin    []byte
	flatpickrCSSGzip   []byte
	flatpickrCSSBrotli []byte
	flatpickrLocales   map[string]negotiatedAsset
)

// flatpickrLocaleCodes are the l10n files vendored under static/flatpickr/l10n
// -- see embed_calendar.go's fpLocales for which dansal language maps to which
// of these.
var flatpickrLocaleCodes = []string{"de", "fr", "es", "it", "nl", "uk", "cat", "pt", "pl", "cs"}

// negotiatedAsset bundles the three representations serveNegotiatedStatic
// picks between, for assets (like each flatpickr locale file) kept in a map
// rather than named variables.
type negotiatedAsset struct {
	plain, gzip, brotli []byte
}

func init() {
	baseCSSMin = minifyBytes("text/css", "base.css", baseCSS)
	baseCSSMinGzip = mustGzip(baseCSSMin)
	baseCSSMinBrotli = mustBrotli(baseCSSMin)
	eventCSSMin = minifyBytes("text/css", "event.css", eventCSS)
	eventCSSMinGzip = mustGzip(eventCSSMin)
	eventCSSMinBrotli = mustBrotli(eventCSSMin)

	baseJSMin = minifyBytes("application/javascript", "base.js", baseJS)
	baseJSMinGzip = mustGzip(baseJSMin)
	baseJSMinBrotli = mustBrotli(baseJSMin)
	qrcodeJSGzip = mustGzip(qrcodeJS)
	qrcodeJSBrotli = mustBrotli(qrcodeJS)
	displayJSMin = minifyBytes("application/javascript", "display.js", displayJS)
	displayJSMinGzip = mustGzip(displayJSMin)
	displayJSMinBrotli = mustBrotli(displayJSMin)

	leafletJSMin = minifyBytes("application/javascript", "leaflet.js", leafletJS)
	leafletJSMinGzip = mustGzip(leafletJSMin)
	leafletJSMinBrotli = mustBrotli(leafletJSMin)
	leafletCSSMin = minifyBytes("text/css", "leaflet.css", leafletCSS)
	leafletCSSMinGzip = mustGzip(leafletCSSMin)
	leafletCSSMinBrotli = mustBrotli(leafletCSSMin)
	markerclusterJSMin = minifyBytes("application/javascript", "leaflet.markercluster.js", markerclusterJS)
	markerclusterJSGzip = mustGzip(markerclusterJSMin)
	markerclusterJSBrotli = mustBrotli(markerclusterJSMin)
	markerclusterCSSMin = minifyBytes("text/css", "MarkerCluster.Default.css", markerclusterCSS)
	markerclusterCSSGzip = mustGzip(markerclusterCSSMin)
	markerclusterCSSBrotli = mustBrotli(markerclusterCSSMin)

	flatpickrJSMin = minifyBytes("application/javascript", "flatpickr.js", flatpickrJS)
	flatpickrJSGzip = mustGzip(flatpickrJSMin)
	flatpickrJSBrotli = mustBrotli(flatpickrJSMin)
	flatpickrCSSMin = minifyBytes("text/css", "flatpickr.css", flatpickrCSS)
	flatpickrCSSGzip = mustGzip(flatpickrCSSMin)
	flatpickrCSSBrotli = mustBrotli(flatpickrCSSMin)

	flatpickrLocales = make(map[string]negotiatedAsset, len(flatpickrLocaleCodes))
	for _, loc := range flatpickrLocaleCodes {
		raw, err := flatpickrLocalesFS.ReadFile("static/flatpickr/l10n/" + loc + ".js")
		if err != nil {
			logging.Warnf("flatpickr locale %s: %v -- skipping", loc, err)
			continue
		}
		minified := minifyBytes("application/javascript", "flatpickr/l10n/"+loc+".js", raw)
		flatpickrLocales[loc] = negotiatedAsset{plain: minified, gzip: mustGzip(minified), brotli: mustBrotli(minified)}
	}
}

func mustGzip(b []byte) []byte {
	var buf bytes.Buffer
	gw, _ := gzip.NewWriterLevel(&buf, gzip.BestCompression)
	gw.Write(b)
	gw.Close()
	return buf.Bytes()
}

func mustBrotli(b []byte) []byte {
	var buf bytes.Buffer
	bw := brotli.NewWriterLevel(&buf, brotli.BestCompression)
	bw.Write(b)
	bw.Close()
	return buf.Bytes()
}

// registerStaticAssets serves the embedded, precompressed /static/* assets.
// Every /static/ URL a template or base.js references must be routed here:
// TestStaticAssetsReferencedAreServed checks that (#2096: display.js was
// embedded in no var and routed nowhere, so /display stayed empty).
func registerStaticAssets(mux *http.ServeMux) {
	mux.HandleFunc("GET /static/qrcode.min.js", func(w http.ResponseWriter, r *http.Request) {
		// Respect Save-Data: return a tiny stub to reduce traffic.
		if saveDataOn(r) {
			w.Header().Set("Content-Type", "application/javascript")
			w.Write([]byte("/* Save-Data: on - script omitted */"))
			return
		}
		serveNegotiatedStatic(w, r, "application/javascript", qrcodeJS, qrcodeJSGzip, qrcodeJSBrotli)
	})
	mux.HandleFunc("GET /static/base.js", func(w http.ResponseWriter, r *http.Request) {
		// No Save-Data stub here (unlike qrcode.min.js): this file carries
		// the data-fn dispatcher, nav/menu toggles, and map-init helpers
		// every page depends on for basic interactivity — a stub would
		// break the page rather than just skip an optional feature.
		serveNegotiatedStatic(w, r, "application/javascript", baseJSMin, baseJSMinGzip, baseJSMinBrotli)
	})
	mux.HandleFunc("GET /static/base.css", func(w http.ResponseWriter, r *http.Request) {
		serveNegotiatedStatic(w, r, "text/css; charset=utf-8", baseCSSMin, baseCSSMinGzip, baseCSSMinBrotli)
	})
	mux.HandleFunc("GET /static/event.css", func(w http.ResponseWriter, r *http.Request) {
		serveNegotiatedStatic(w, r, "text/css; charset=utf-8", eventCSSMin, eventCSSMinGzip, eventCSSMinBrotli)
	})
	// Vendored Leaflet/markercluster (#1329) -- see frontend.go's embed
	// comment for why these are the exact same bytes unpkg.com served.
	mux.HandleFunc("GET /static/leaflet/leaflet.js", func(w http.ResponseWriter, r *http.Request) {
		serveNegotiatedStatic(w, r, "application/javascript", leafletJSMin, leafletJSMinGzip, leafletJSMinBrotli)
	})
	mux.HandleFunc("GET /static/leaflet/leaflet.css", func(w http.ResponseWriter, r *http.Request) {
		serveNegotiatedStatic(w, r, "text/css", leafletCSSMin, leafletCSSMinGzip, leafletCSSMinBrotli)
	})
	mux.HandleFunc("GET /static/leaflet.markercluster/leaflet.markercluster.js", func(w http.ResponseWriter, r *http.Request) {
		serveNegotiatedStatic(w, r, "application/javascript", markerclusterJSMin, markerclusterJSGzip, markerclusterJSBrotli)
	})
	mux.HandleFunc("GET /static/leaflet.markercluster/MarkerCluster.Default.css", func(w http.ResponseWriter, r *http.Request) {
		serveNegotiatedStatic(w, r, "text/css", markerclusterCSSMin, markerclusterCSSGzip, markerclusterCSSBrotli)
	})
	// Vendored flatpickr (#1448) -- see frontend.go's embed comment.
	mux.HandleFunc("GET /static/flatpickr/flatpickr.js", func(w http.ResponseWriter, r *http.Request) {
		serveNegotiatedStatic(w, r, "application/javascript", flatpickrJSMin, flatpickrJSGzip, flatpickrJSBrotli)
	})
	mux.HandleFunc("GET /static/flatpickr/flatpickr.css", func(w http.ResponseWriter, r *http.Request) {
		serveNegotiatedStatic(w, r, "text/css", flatpickrCSSMin, flatpickrCSSGzip, flatpickrCSSBrotli)
	})
	mux.HandleFunc("GET /static/flatpickr/l10n/{locale}", func(w http.ResponseWriter, r *http.Request) {
		// net/http's ServeMux wildcard must span the whole path segment
		// ("{locale}.js" panics at startup: "bad wildcard segment") — so
		// the ".js" suffix is stripped in the handler instead of the pattern.
		locale := strings.TrimSuffix(r.PathValue("locale"), ".js")
		asset, ok := flatpickrLocales[locale]
		if !ok {
			http.NotFound(w, r)
			return
		}
		serveNegotiatedStatic(w, r, "application/javascript", asset.plain, asset.gzip, asset.brotli)
	})
	// leaflet.css references these by relative path (url(images/...)) --
	// served at the same relative layout as upstream's dist/ so the CSS
	// needs no rewriting. Small, already-compressed PNGs: no minify/br/gzip
	// negotiation, just a long cache lifetime.
	for path, data := range map[string][]byte{
		"/static/leaflet/images/marker-icon.png":    leafletMarkerIcon,
		"/static/leaflet/images/marker-icon-2x.png": leafletMarkerIcon2x,
		"/static/leaflet/images/marker-shadow.png":  leafletMarkerShadow,
		"/static/leaflet/images/layers.png":         leafletLayersIcon,
		"/static/leaflet/images/layers-2x.png":      leafletLayersIcon2x,
	} {
		path, data := path, data
		mux.HandleFunc("GET "+path, func(w http.ResponseWriter, r *http.Request) {
			w.Header().Set("Content-Type", "image/png")
			w.Header().Set("Cache-Control", "public, max-age=604800")
			w.Write(data)
		})
	}
	mux.HandleFunc("GET /static/v2/{file...}", v2StaticHandler) // #2284
	mux.HandleFunc("GET /static/display.js", func(w http.ResponseWriter, r *http.Request) {
		serveNegotiatedStatic(w, r, "application/javascript", displayJSMin, displayJSMinGzip, displayJSMinBrotli)
	})
}
