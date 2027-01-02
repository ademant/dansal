package main

import (
	"go/ast"
	"go/parser"
	"go/token"
	"os"
	"path/filepath"
	"reflect"
	"sort"
	"strings"
	"testing"
)

// structFields parses every non-test .go file in dir and returns, per struct
// type, its JSON properties (name → normalised type: "string", "int",
// "[]Location", ...; pointers and omitempty don't count), embedded structs
// resolved.
func structFields(t *testing.T, dir string) map[string]map[string]string {
	t.Helper()
	fset := token.NewFileSet()
	specs := map[string]*ast.StructType{}
	entries, err := os.ReadDir(dir)
	if err != nil {
		t.Fatal(err)
	}
	for _, e := range entries {
		n := e.Name()
		if !strings.HasSuffix(n, ".go") || strings.HasSuffix(n, "_test.go") {
			continue
		}
		f, err := parser.ParseFile(fset, filepath.Join(dir, n), nil, parser.SkipObjectResolution)
		if err != nil {
			t.Fatal(err)
		}
		for _, d := range f.Decls {
			gd, ok := d.(*ast.GenDecl)
			if !ok || gd.Tok != token.TYPE {
				continue
			}
			for _, s := range gd.Specs {
				ts := s.(*ast.TypeSpec)
				if st, ok := ts.Type.(*ast.StructType); ok && ts.TypeParams == nil {
					specs[ts.Name.Name] = st
					inlineStructs(ts.Name.Name, st, specs)
				}
			}
		}
	}
	out := map[string]map[string]string{}
	var structName string
	var fields func(st *ast.StructType, into map[string]string, depth int)
	fields = func(st *ast.StructType, into map[string]string, depth int) {
		for _, f := range st.Fields.List {
			tag := ""
			if f.Tag != nil {
				tag = reflect.StructTag(strings.Trim(f.Tag.Value, "`")).Get("json")
			}
			name, _, _ := strings.Cut(tag, ",")
			if name == "-" {
				continue
			}
			if len(f.Names) > 0 && name == "" {
				continue // not a JSON property (e.g. yaml-only config types)
			}
			if len(f.Names) == 0 { // embedded
				if emb, ok := specs[typeString(f.Type)]; ok && name == "" && depth < 4 {
					fields(emb, into, depth+1)
				}
				continue
			}
			for _, id := range f.Names {
				if !id.IsExported() {
					continue
				}
				typ := typeString(f.Type)
				if typ == "struct" {
					typ = structName + "." + name // see inlineStructs
				}
				into[name] = typ
			}
		}
	}
	for name, st := range specs {
		m := map[string]string{}
		structName = name
		fields(st, m, 0)
		out[name] = m
	}
	return out
}

// inlineStructs registers a field's anonymous struct type under
// "Parent.json_name", so it is compared like a named one.
func inlineStructs(parent string, st *ast.StructType, specs map[string]*ast.StructType) {
	for _, f := range st.Fields.List {
		inner, ok := f.Type.(*ast.StructType)
		if p, isPtr := f.Type.(*ast.StarExpr); isPtr {
			inner, ok = p.X.(*ast.StructType)
		}
		if !ok || f.Tag == nil || len(f.Names) == 0 {
			continue
		}
		name, _, _ := strings.Cut(reflect.StructTag(strings.Trim(f.Tag.Value, "`")).Get("json"), ",")
		if name == "" || name == "-" {
			continue
		}
		specs[parent+"."+name] = inner
		inlineStructs(parent+"."+name, inner, specs)
	}
}

// typeString normalises a field type: pointers dropped, package qualifiers
// kept ("time.Time"), the int family merged.
func typeString(e ast.Expr) string {
	switch v := e.(type) {
	case *ast.Ident:
		switch v.Name {
		case "int", "int32", "int64", "uint", "uint32", "uint64":
			return "int"
		case "float32", "float64":
			return "float"
		case "interface{}", "any":
			return "any"
		}
		return v.Name
	case *ast.StarExpr:
		return typeString(v.X)
	case *ast.ArrayType:
		return "[]" + typeString(v.Elt)
	case *ast.MapType:
		return "map[" + typeString(v.Key) + "]" + typeString(v.Value)
	case *ast.SelectorExpr:
		s := typeString(v.X) + "." + v.Sel.Name
		switch s {
		case "sql.NullInt64":
			return "int"
		case "sql.NullString":
			return "string"
		case "json.RawMessage":
			return "any"
		}
		return s
	case *ast.InterfaceType:
		return "any"
	case *ast.StructType:
		return "struct"
	}
	return "?"
}

// apiContractPairs maps a dansal-web type to its API counterpart where the
// names differ.
var apiContractPairs = map[string]string{
	"EventCreateReq":        "EventCreateRequest",
	"EventUpdateReq":        "EventWriteRequest",
	"EventLocReq":           "EventLocationRequest",
	"LoginResponse.user":    "User",
	"SuggestClone.location": "SuggestCloneVenue",
	"EntityFieldChange":     "fieldChange",
}

// sameType: equal names, or a web type whose API counterpart (pairs) has
// the API's name; "[]X" likewise.
func sameType(web, api string) bool {
	if web == api {
		return true
	}
	for strings.HasPrefix(web, "[]") && strings.HasPrefix(api, "[]") {
		web, api = web[2:], api[2:]
	}
	return apiContractPairs[web] == api
}

// apiContractExceptions: web fields the API type doesn't declare, with the
// reason they are right anyway. Key "Type.json_name".
var apiContractExceptions = map[string]string{}

// #2427: a web type's JSON field must exist in the API type of the same
// name with the same type — otherwise a rename or removal in the API
// decodes to an empty value in dansal-web without an error.
func TestAPITypesMatchWebTypes(t *testing.T) {
	api := structFields(t, "../dansal")
	web := structFields(t, ".")
	var names []string
	for n := range web {
		names = append(names, n)
	}
	sort.Strings(names)
	var problems []string
	compared := 0
	for _, wn := range names {
		an := wn
		if p, ok := apiContractPairs[wn]; ok {
			an = p
		}
		af, ok := api[an]
		if !ok || len(af) == 0 || len(web[wn]) == 0 {
			continue
		}
		compared++
		wf := web[wn]
		var fnames []string
		for f := range wf {
			fnames = append(fnames, f)
		}
		sort.Strings(fnames)
		for _, f := range fnames {
			key := wn + "." + f
			if _, ok := apiContractExceptions[key]; ok {
				continue
			}
			at, ok := af[f]
			switch {
			case !ok:
				problems = append(problems, key+": not in API type "+an)
			case !sameType(wf[f], at):
				problems = append(problems, key+": web "+wf[f]+", API "+at)
			}
		}
	}
	t.Logf("compared %d type pairs", compared)
	if compared < 20 {
		t.Fatalf("only %d pairs compared — the parser lost track", compared)
	}
	for _, p := range problems {
		t.Error(p)
	}
}
