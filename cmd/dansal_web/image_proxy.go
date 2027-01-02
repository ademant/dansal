package main

import (
	"io"
	"net/http"
)

// apiImagePrefixes lists the API's public image-serving endpoints, mirroring
// corpPublicImagePrefixes in cmd/dansal/main.go (#1148). The API returns these
// paths as root-relative URLs in its JSON (eventImageURL, orgImageURL, …) and
// the web templates render them verbatim into <img src>. Behind a reverse
// proxy that fronts both tiers they resolve against the API, but when the web
// tier is reached directly — local development, and the e2e suite's
// BASE_URL=http://localhost:8080 — nothing serves them, so every image 404s
// into a 0×0 broken <img> that renders as invisible (#1374).
//
// Each entry maps an API path prefix to the path-value name the API's own
// route uses, so the web route table stays a line-for-line mirror.
var apiImagePrefixes = []struct {
	apiPrefix string
	idParam   string
}{
	{"/api/v1/images/", "event_id"},
	{"/api/v1/event-banner/", "event_id"},
	{"/api/v1/org-images/", "id"},
	{"/api/v1/org-avatars/", "id"},
	{"/api/v1/musician-images/", "id"},
	{"/api/v1/musician-avatars/", "id"},
	{"/api/v1/instructor-avatars/", "id"},
	{"/api/v1/location-images/", "id"},
	{"/api/v1/series-images/", "id"},
	{"/api/v1/contact-post-images/", "img_id"},
	{"/api/v1/gallery-images/", "id"},
}

// apiImageSamePath are image routes with more than one path value, proxied
// under their own path.
var apiImageSamePath = []string{
	"/api/v1/events/{id}/social/{file}",
	"/api/v1/organizations/{id}/social/{file}",
}

// registerImageProxy mounts imageProxyHandler for every image route the API
// exposes, so the root-relative URLs the web templates render resolve against
// the web origin in every deployment (#1374).
func registerImageProxy(mux *http.ServeMux, client *DansalClient) {
	for _, p := range apiImagePrefixes {
		mux.Handle("GET "+p.apiPrefix+"{"+p.idParam+"}", imageProxyHandler(client, p.apiPrefix, p.idParam))
	}
	// Social-media images (#2036): two path values, same path on both tiers.
	for _, pat := range apiImageSamePath {
		mux.Handle("GET "+pat, imageProxySamePathHandler(client))
	}
}

// imageProxyHandler forwards a GET for one image to the API backend, streaming
// the response (including Content-Type) back to the browser. This makes
// /api/v1/*-images/{id} URLs work when the browser hits the web frontend
// instead of the API directly (#1374). idParam is the path-value name the
// route was registered with, mirroring the API's own route.
func imageProxyHandler(client *DansalClient, prefix, idParam string) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		proxyAPIImage(w, r, client, prefix+r.PathValue(idParam))
	}
}

// imageProxySamePathHandler proxies routes whose web path is the API path
// (the social-media images, #2036).
func imageProxySamePathHandler(client *DansalClient) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		proxyAPIImage(w, r, client, r.URL.Path)
	}
}

// proxyAPIImage fetches apiPath (plus the request's query) from the API
// and streams the answer back with its caching headers.
func proxyAPIImage(w http.ResponseWriter, r *http.Request, client *DansalClient, apiPath string) {
	apiURL := client.BaseURL + apiPath
	// The query string selects the variant the caller wants and must be
	// preserved: ?format=jpeg is the Fediverse JPEG sibling (#1054) and
	// ?thumb=sq|wide the grid-thumbnail crops (#1158). Dropping it would
	// silently hand back the canonical image instead.
	if r.URL.RawQuery != "" {
		apiURL += "?" + r.URL.RawQuery
	}
	req, err := http.NewRequestWithContext(r.Context(), http.MethodGet, apiURL, nil)
	if err != nil {
		logHTTPError(w, r, err, "proxy error", http.StatusBadGateway)
		return
	}
	// A caller-supplied If-None-Match / If-Modified-Since is passed
	// through so revalidations still answer 304 instead of re-sending
	// the whole image.
	for _, h := range []string{"If-None-Match", "If-Modified-Since", "Authorization"} {
		if v := r.Header.Get(h); v != "" {
			req.Header.Set(h, v)
		}
	}
	resp, err := client.HTTP.Do(req)
	if err != nil {
		logHTTPError(w, r, err, "proxy error", http.StatusBadGateway)
		return
	}
	defer resp.Body.Close()
	for _, h := range []string{
		"Content-Type", "Cache-Control", "ETag", "Last-Modified",
		"Vary", "Cross-Origin-Resource-Policy", "Content-Disposition",
	} {
		if v := resp.Header.Get(h); v != "" {
			w.Header().Set(h, v)
		}
	}
	// Write through the upstream status so a missing image stays a 404
	// rather than becoming a broken image on the client.
	w.WriteHeader(resp.StatusCode)
	if resp.StatusCode == http.StatusNotModified {
		return
	}
	io.Copy(w, resp.Body) //nolint:errcheck
}
