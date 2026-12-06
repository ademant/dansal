package main

import (
	"fmt"
	"net/http"
	"net/http/httptest"
	"regexp"
	"sort"
	"strings"
	"testing"

	"gopkg.in/yaml.v2"
)

// recordingMux records the patterns registerAPIRoutes registers (#1970).
type recordingMux struct{ patterns []string }

func (m *recordingMux) Handle(p string, _ http.Handler) { m.patterns = append(m.patterns, p) }
func (m *recordingMux) HandleFunc(p string, _ func(http.ResponseWriter, *http.Request)) {
	m.patterns = append(m.patterns, p)
}

// registeredRoutes returns "METHOD /path" for every API route: the mux
// patterns (minus the OPTIONS schema responders, which the spec describes in
// its info text instead of per route) plus the .ics paths icsRouter serves.
func registeredRoutes(t *testing.T) map[string]bool {
	t.Helper()
	var m recordingMux
	registerAPIRoutes(&m)
	routes := map[string]bool{}
	for _, p := range append(m.patterns, icsRoutes...) {
		method, path, ok := strings.Cut(p, " ")
		if !ok {
			t.Fatalf("route pattern %q has no method — every API route must name one", p)
		}
		if method == http.MethodOptions {
			continue
		}
		if routes[p] {
			t.Errorf("route %q registered twice", p)
		}
		routes[method+" "+path] = true
	}
	if len(routes) < 100 {
		t.Fatalf("only %d routes recorded — registerAPIRoutes no longer registers through its mux argument?", len(routes))
	}
	return routes
}

// normalize turns yaml.v2's map[interface{}]interface{} into map[string]any.
func normalize(v any) any {
	switch x := v.(type) {
	case map[interface{}]interface{}:
		m := make(map[string]any, len(x))
		for k, val := range x {
			m[fmt.Sprint(k)] = normalize(val)
		}
		return m
	case []interface{}:
		for i := range x {
			x[i] = normalize(x[i])
		}
		return x
	}
	return v
}

func loadSpec(t *testing.T) map[string]any {
	t.Helper()
	var raw any
	if err := yaml.Unmarshal(openapiSpec, &raw); err != nil {
		t.Fatalf("openapi.yaml does not parse: %v", err)
	}
	spec, ok := normalize(raw).(map[string]any)
	if !ok {
		t.Fatal("openapi.yaml is not a mapping")
	}
	if v, _ := spec["openapi"].(string); !strings.HasPrefix(v, "3.1") {
		t.Fatalf("openapi = %q, want 3.1.x", v)
	}
	return spec
}

var httpMethods = []string{"get", "head", "post", "put", "patch", "delete"}

type specOp struct {
	route string
	op    map[string]any
	path  string
}

func specOps(t *testing.T, spec map[string]any) []specOp {
	t.Helper()
	paths, ok := spec["paths"].(map[string]any)
	if !ok {
		t.Fatal("openapi.yaml has no paths")
	}
	var ops []specOp
	for path, item := range paths {
		im, _ := item.(map[string]any)
		for _, m := range httpMethods {
			if op, ok := im[m].(map[string]any); ok {
				ops = append(ops, specOp{strings.ToUpper(m) + " " + path, op, path})
			}
		}
	}
	return ops
}

// TestOpenAPICoversEveryRoute (#1970): openapi.yaml lists exactly the routes
// the API registers — a new route needs a spec entry, a removed one must
// leave the spec.
func TestOpenAPICoversEveryRoute(t *testing.T) {
	routes := registeredRoutes(t)
	spec := loadSpec(t)
	inSpec := map[string]bool{}
	for _, o := range specOps(t, spec) {
		inSpec[o.route] = true
	}
	var missing, stale []string
	for r := range routes {
		if !inSpec[r] {
			missing = append(missing, r)
		}
	}
	for r := range inSpec {
		if !routes[r] {
			stale = append(stale, r)
		}
	}
	sort.Strings(missing)
	sort.Strings(stale)
	for _, r := range missing {
		t.Errorf("route %s is registered but missing from cmd/dansal/openapi.yaml — add an operation for it", r)
	}
	for _, r := range stale {
		t.Errorf("openapi.yaml lists %s, which is not registered — remove it or fix the path", r)
	}
}

// deprecatedRouteRx finds registrations wrapped in deprecatedAlias, directly
// or inside auth(…)/optAuth(…).
var deprecatedVarRx = regexp.MustCompile(`(?m)^var (\w+) = deprecatedAlias\(`)

var deprecatedRouteRx = regexp.MustCompile(`smux\.Handle(?:Func)?\("([A-Z]+ \S+)"\s*,\s*(?:auth\(|optAuth\()?deprecatedAlias\(`)

// TestOpenAPIDeprecatedMatchesAliases: an operation is deprecated: true
// exactly when its route is a deprecatedAlias (which sends Deprecation/Link).
func TestOpenAPIDeprecatedMatchesAliases(t *testing.T) {
	src := readAllSources(t)
	aliased := map[string]bool{}
	for _, m := range deprecatedRouteRx.FindAllStringSubmatch(src, -1) {
		aliased[m[1]] = true
	}
	// Handlers declared as `var name = deprecatedAlias(…)` (events.go,
	// locations.go) and registered by name.
	for _, v := range deprecatedVarRx.FindAllStringSubmatch(src, -1) {
		rx := regexp.MustCompile(`smux\.Handle(?:Func)?\("([A-Z]+ \S+)"\s*,\s*(?:\w+\()*` + v[1] + `\b`)
		for _, m := range rx.FindAllStringSubmatch(src, -1) {
			aliased[m[1]] = true
		}
	}
	if len(aliased) == 0 {
		t.Fatal("no deprecatedAlias routes found — the source-scanning assumption broke")
	}
	for _, o := range specOps(t, loadSpec(t)) {
		dep, _ := o.op["deprecated"].(bool)
		switch {
		case aliased[o.route] && !dep:
			t.Errorf("%s is a deprecatedAlias but not deprecated: true in openapi.yaml", o.route)
		case !aliased[o.route] && dep:
			t.Errorf("%s is deprecated: true in openapi.yaml but not registered through deprecatedAlias", o.route)
		}
	}
}

// TestOpenAPIStructure: unique operationIds, every {param} of a path
// declared as an in: path parameter, and every $ref resolving.
func TestOpenAPIStructure(t *testing.T) {
	spec := loadSpec(t)
	comps, _ := spec["components"].(map[string]any)
	resolve := func(ref string) (map[string]any, bool) {
		cur := any(spec)
		for _, part := range strings.Split(strings.TrimPrefix(ref, "#/"), "/") {
			m, ok := cur.(map[string]any)
			if !ok {
				return nil, false
			}
			if cur, ok = m[part]; !ok {
				return nil, false
			}
		}
		m, ok := cur.(map[string]any)
		return m, ok
	}

	var walk func(where string, v any)
	walk = func(where string, v any) {
		switch x := v.(type) {
		case map[string]any:
			if ref, ok := x["$ref"].(string); ok {
				if _, ok := resolve(ref); !ok {
					t.Errorf("%s: $ref %q does not resolve", where, ref)
				}
			}
			for k, val := range x {
				walk(where+"/"+k, val)
			}
		case []any:
			for _, val := range x {
				walk(where, val)
			}
		}
	}
	walk("#", spec)
	if comps == nil {
		t.Fatal("no components")
	}

	braces := regexp.MustCompile(`\{([^}]+)\}`)
	ids := map[string]string{}
	for _, o := range specOps(t, spec) {
		id, _ := o.op["operationId"].(string)
		if id == "" {
			t.Errorf("%s has no operationId", o.route)
		} else if prev, dup := ids[id]; dup {
			t.Errorf("operationId %q used by both %s and %s", id, prev, o.route)
		} else {
			ids[id] = o.route
		}
		if s, _ := o.op["summary"].(string); s == "" {
			t.Errorf("%s has no summary", o.route)
		}
		if _, ok := o.op["responses"].(map[string]any); !ok {
			t.Errorf("%s has no responses", o.route)
		}
		declared := map[string]bool{}
		params, _ := o.op["parameters"].([]any)
		for _, p := range params {
			pm, _ := p.(map[string]any)
			if ref, ok := pm["$ref"].(string); ok {
				pm, _ = resolve(ref)
			}
			if pm["in"] == "path" {
				declared[fmt.Sprint(pm["name"])] = true
			}
		}
		for _, m := range braces.FindAllStringSubmatch(o.path, -1) {
			if !declared[m[1]] {
				t.Errorf("%s: path parameter {%s} is not declared", o.route, m[1])
			}
		}
	}
}

// TestOpenAPIServed: GET /api/v1/openapi.yaml returns the embedded spec.
func TestOpenAPIServed(t *testing.T) {
	mux := http.NewServeMux()
	registerAPIRoutes(mux)
	rec := httptest.NewRecorder()
	mux.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/api/v1/openapi.yaml", nil))
	if rec.Code != http.StatusOK || !strings.HasPrefix(rec.Header().Get("Content-Type"), "application/yaml") ||
		!strings.Contains(rec.Body.String(), "openapi: 3.1") {
		t.Fatalf("status=%d content-type=%q", rec.Code, rec.Header().Get("Content-Type"))
	}
}
