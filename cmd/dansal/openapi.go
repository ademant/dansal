package main

import (
	_ "embed"
	"net/http"
)

// openapiSpec is the hand-maintained OpenAPI 3.1 description of this API
// (#1970). TestOpenAPICoversEveryRoute keeps it in step with
// registerAPIRoutes.
//
//go:embed openapi.yaml
var openapiSpec []byte

// GET /api/v1/openapi.yaml — the OpenAPI 3.1 endpoint reference. Public and
// static: it describes the API, not any data.
func getOpenAPISpec(w http.ResponseWriter, r *http.Request) {
	w.Header().Set("Content-Type", "application/yaml; charset=utf-8") // RFC 9512
	w.Header().Set("Cache-Control", "public, max-age=3600")
	w.Write(openapiSpec)
}
