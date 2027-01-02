package main

import (
	"errors"
	"fmt"
	"maps"
	"net/http"
	"net/http/httptest"
	"regexp"
	"slices"
	"strings"
	"testing"
	"time"
)

// authzAllowed lists the write routes that may change data of an organization
// the caller doesn't belong to, each with the reason. A route missing here
// fails TestWriteRoutesKeepForeignData when it lacks an access check.
var authzAllowed = map[string]string{
	"PUT /api/v1/musicians/{id}":   "musician pages are open to every signed-in user",
	"PATCH /api/v1/musicians/{id}": "musician pages are open to every signed-in user",
	// By design an org may link any venue to itself and edit it afterwards.
	"POST /api/v1/locations/{id}/assign-org":             "linking a venue to one's own org is open",
	"POST /api/v1/locations/bulk-assign-org":             "linking a venue to one's own org is open",
	"PUT /api/v1/locations/{id}/organizations/{org_id}":  "linking a venue to one's own org is open",
	"POST /api/v1/locations/{id}/organizations":          "linking a venue to one's own org is open",
	"POST /api/v1/locations/{id}/organizations/{org_id}": "linking a venue to one's own org is open",
}

// authzIgnoredTables hold bookkeeping that any request may touch.
var authzIgnoredTables = []string{"tokens", "table_versions", "sqlite_sequence", "sqlite_stat1", "schema_migrations", "tags"}

// seedForeignOrg creates an organization with one row in every table a write
// route can reach, and two callers who are members of another organization.
func seedForeignOrg(t *testing.T) (user, publisher int) {
	t.Helper()
	exec := func(q string, a ...any) int {
		t.Helper()
		res, err := db.Exec(q, a...)
		if err != nil {
			t.Fatalf("%s: %v", q, err)
		}
		id, _ := res.LastInsertId()
		return int(id)
	}
	addUser := func(email, role string) int {
		return exec("INSERT INTO users(email,display_name,role,password_hash,email_verified) VALUES(?,?,?,'x',1)", email, email, role)
	}
	addUser("admin@victim.example", RoleAdmin)
	owner := addUser("owner@victim.example", RoleUser)
	user, publisher = addUser("u@example.org", RoleUser), addUser("p@example.org", RolePublisher)
	now := time.Now().Unix()
	exec("INSERT INTO organizations(id,name) VALUES(1,'Victim Org'),(2,'Other Org'),(3,'Third')")
	exec("INSERT INTO organization_members(organization_id,user_id) VALUES(1,?),(2,?),(2,?)", owner, user, publisher)
	exec("INSERT INTO locations(id,location,town) VALUES(1,'V1','T'),(2,'V2','T')")
	exec("INSERT INTO location_organizations(location_id,organization_id) VALUES(1,1),(2,1)")
	for i := 1; i <= 2; i++ {
		start := now + 90000*int64(i)
		exec(`INSERT INTO events(id,title,start_time,end_time,is_published,organization_id,location_id,short_code,
			description,url,suggester_email,suggester_name,suggestion_token,pending_edit_json,created_by_id)
			VALUES(?,?,?,?,?,1,1,?,'','','s@victim.example','S',?,'{"title":"x"}',?)`,
			i, fmt.Sprintf("E%d", i), start, start+900, i-1, fmt.Sprintf("sc%d", i), fmt.Sprintf("tok%d", i), owner)
	}
	exec("INSERT INTO musicians(id,bandname,created_by_id) VALUES(1,'B1',?),(2,'B2',?)", owner, owner)
	exec("INSERT INTO instructors(id,name,created_by_id) VALUES(1,'I1',?)", owner)
	exec("INSERT OR IGNORE INTO dances(id,name,slug) VALUES(1,'D1','d1')")
	exec("INSERT INTO event_series(id,slug,title,description,organization_id,invite_token,created_by_id) VALUES(1,'s','S','',1,'st',?)", owner)
	exec("INSERT INTO fetch_sources(id,url,type,tags,organization_id,created_by_id) VALUES(1,'https://feed.example/x','ical','[]',1,?)", owner)
	exec("INSERT INTO bookings(id,event_id,name,email,status,qr_token,expires_at) VALUES(1,2,'G','g@victim.example','confirmed','1',?)", now+99999)
	exec(`INSERT INTO contact_posts(id,event_id,type,city,nickname,email,email_verified,manage_token,expires_at,user_id)
		VALUES(1,2,'ride_offer','C','N','n@victim.example',1,'mt',?,?)`, now+99999, owner)
	exec("INSERT INTO api_keys(id,user_id,name,api_key) VALUES(1,?,'k','h')", owner)
	exec("INSERT INTO publisher_webhooks(id,publisher_id,url,created_at,updated_at) VALUES(1,?,'https://hook.example',1,1)", owner)
	exec(`INSERT INTO pending_registrations(id,verification_token,approval_token,email,reg_type,org_id,verification_channel,verified,expires_at)
		VALUES(1,'a','b','r@victim.example','join_org',1,'email',1,?)`, now+99999)
	exec("INSERT INTO timetable_entries(id,event_id,start_time,end_time,title) VALUES(1,2,'20:00','21:00','TT')")
	exec("INSERT INTO collections(id,slug,name) VALUES(1,'c','C')")
	return user, publisher
}

// dbSnapshot maps "table#rowid" to the row's content for every table.
func dbSnapshot(t *testing.T) map[string]string {
	t.Helper()
	tables, err := db.Query("SELECT name FROM sqlite_master WHERE type='table'")
	if err != nil {
		t.Fatal(err)
	}
	var names []string
	for tables.Next() {
		var n string
		if err := tables.Scan(&n); err != nil {
			t.Fatal(err)
		}
		if !slices.Contains(authzIgnoredTables, n) {
			names = append(names, n)
		}
	}
	tables.Close()
	snap := map[string]string{}
	for _, name := range names {
		rows, err := db.Query(`SELECT * FROM "` + name + `"`)
		if err != nil {
			t.Fatal(err)
		}
		cols, _ := rows.Columns()
		for n := 0; rows.Next(); n++ {
			vals, ptrs := make([]any, len(cols)), make([]any, len(cols))
			for i := range vals {
				ptrs[i] = &vals[i]
			}
			if err := rows.Scan(ptrs...); err != nil {
				t.Fatal(err)
			}
			var b strings.Builder
			for i, v := range vals {
				if cols[i] == "last_active_at" || strings.HasPrefix(cols[i], "failed_") {
					continue
				}
				if raw, ok := v.([]byte); ok {
					v = string(raw)
				}
				fmt.Fprintf(&b, "%s=%v|", cols[i], v)
			}
			key := fmt.Sprintf("%s#%v", name, vals[0])
			if _, dup := snap[key]; dup || cols[0] != "id" {
				key = name + "#" + b.String() // link table: the row is its own key
			}
			snap[key] = b.String()
		}
		rows.Close()
	}
	return snap
}

var (
	// foreignRow matches a new link row that hangs on one of the seeded events
	// or venues.
	foreignRow = map[string]*regexp.Regexp{
		"event_":    regexp.MustCompile(`(^|\|)event_id=[12]\|`),
		"location_": regexp.MustCompile(`(^|\|)location_id=[12]\|`),
	}
	pathParam = regexp.MustCompile(`\{[^}]+\}`)
)

// foreignChanges lists the seeded rows that changed or vanished, plus new
// link rows attached to them. New rows with an own id (an event the caller
// created for their own org) are fine.
func foreignChanges(before, after map[string]string) []string {
	var out []string
	for k, v := range before {
		if n, ok := after[k]; !ok {
			out = append(out, "gone: "+k)
		} else if n != v {
			out = append(out, "changed: "+k+" -> "+n)
		}
	}
	for k, v := range after {
		if _, ok := before[k]; ok {
			continue
		}
		for prefix, re := range foreignRow {
			if strings.HasPrefix(k, prefix) && re.MatchString(v) {
				out = append(out, "added: "+k)
			}
		}
	}
	slices.Sort(out)
	return out
}

// newAuthzServer returns all API routes on a fresh database seeded by
// seedForeignOrg, without network access, and a session token per caller.
func newAuthzServer(t *testing.T) (*http.ServeMux, map[string]string) {
	t.Helper()
	setupLoginTest(t)
	oldTZ, oldClient := instanceTZ.Load(), safeClient
	setInstanceLoc(time.UTC)
	// No route may depend on the network here: every outbound fetch fails at once.
	safeClient = &http.Client{Transport: roundTripFunc(func(*http.Request) (*http.Response, error) {
		return nil, errors.New("no network in this test")
	})}
	t.Cleanup(func() {
		setInstanceLoc(oldTZ)
		safeClient = oldClient
	})
	dir := t.TempDir()
	conf().Server.ImagesDir = dir
	initAvatarCaches(dir)
	rateLimiter.set(NewRateLimiter(1e6, time.Minute))
	loginRateLimiter.set(NewRateLimiter(1e6, time.Minute))
	passkeyBeginLimiter.set(NewRateLimiter(1e6, time.Minute))
	createUpdateLimiter.Store(newAccountLimiter(1e6, time.Minute))
	connLimiter.Store(NewConnLimiter(100))
	initSuggestRateLimiters(1e6, 1e6)
	initFetchSuggestRateLimiters(1e6, 1e6)
	initRegisterRateLimiter(1e6)
	initResendRateLimiter()
	user, pub := seedForeignOrg(t)
	mux := http.NewServeMux()
	registerAPIRoutes(mux)
	return mux, map[string]string{"user": testSession(t, user), "publisher": testSession(t, pub)}
}

// TestWriteRoutesKeepForeignData calls every write route as a user and as a
// publisher of another organization and compares the whole database before and
// after (#2435). It covers new routes by itself: one without an access check
// fails here unless it is listed in authzAllowed.
func TestWriteRoutesKeepForeignData(t *testing.T) {
	const body = `{"ids":[1,2],"id":1,"event_ids":[1,2],"add_musician_ids":[1],"musician_ids":[1],"food":"X",
		"pricing":{"type":"free"},"date":"2037-09-01","location_ids":[1,2],"organization_id":2,"org_id":2,"keep_id":1,
		"merge_ids":[2],"merge_id":2,"target_id":1,"source_ids":[2],"location_id":2,"title":"X","name":"X","bandname":"X",
		"location":"X","start_time":"2037-09-01T20:00:00Z","end_time":"2037-09-01T22:00:00Z","status":"cancelled",
		"mode":"accept","tags":["bal-folk"],"role":"admin","email":"h@example.org","url":"https://h.example/","type":"ical",
		"entity":"event","old_id":1,"new_id":2,"message":"x","reason":"x","target":"eventbrite","descriptions":{"1":"x"},
		"entries":[{"title":"x","start_time":"20:00","end_time":"21:00"}]}`
	// Arrays and other shapes some routes expect; a 400 would hide a missing check.
	bodies := []string{body, `[{"title":"x","start_time":"20:00","end_time":"21:00"}]`, `[1]`, ""}

	var rec recordingMux
	registerAPIRoutes(&rec)
	slices.Sort(rec.patterns)

	var mux *http.ServeMux
	var tokens map[string]string
	var before map[string]string
	reset := func() {
		mux, tokens = newAuthzServer(t)
		before = dbSnapshot(t)
	}
	reset()

	tested := 0
	for _, pattern := range rec.patterns {
		method, path, _ := strings.Cut(pattern, " ")
		if !slices.Contains([]string{"POST", "PUT", "PATCH", "DELETE"}, method) ||
			strings.Contains(path, "login") || strings.Contains(path, "/me") && !strings.Contains(path, "merge") {
			continue // session and own-account routes
		}
		tested++
		for _, who := range []string{"user", "publisher"} {
			for _, b := range bodies {
				url := pathParam.ReplaceAllString(path, "1")
				r := httptest.NewRequest(method, url, strings.NewReader(b))
				r.Header.Set("Content-Type", "application/json")
				if method == "PATCH" {
					r.Header.Set("Content-Type", "application/merge-patch+json")
				}
				r.RemoteAddr = "192.0.2.1:5"
				r.Header.Set("Authorization", "Bearer "+tokens[who])
				w := httptest.NewRecorder()
				mux.ServeHTTP(w, r)
				if w.Code == http.StatusInternalServerError {
					t.Errorf("%s as %s -> %d %s: a failing route hides a missing check", pattern, who, w.Code, strings.TrimSpace(w.Body.String()))
				}
				after := dbSnapshot(t)
				if diff := foreignChanges(before, after); len(diff) > 0 && authzAllowed[pattern] == "" {
					t.Errorf("%s as %s of another org -> %d, changed:\n  %s", pattern, who, w.Code, strings.Join(diff, "\n  "))
				}
				// Any change (e.g. a venue link) would grant more in later calls.
				if !maps.Equal(before, after) || !sessionWorks(tokens[who]) {
					reset()
				}
			}
		}
	}
	if tested < 100 {
		t.Errorf("only %d write routes tested", tested)
	}
}

// TestAnonymousReadsHidePeople calls every GET route without a login and looks
// for the name of the last editor and for private addresses (#2437).
func TestAnonymousReadsHidePeople(t *testing.T) {
	mux, tokens := newAuthzServer(t)
	tables, err := db.Query(`SELECT m.name, p.name FROM sqlite_master m, pragma_table_info(m.name) p
		WHERE m.type='table' AND p.name IN ('updated_by','changed_by')`)
	if err != nil {
		t.Fatal(err)
	}
	var stmts []string
	for tables.Next() {
		var table, col string
		if err := tables.Scan(&table, &col); err != nil {
			t.Fatal(err)
		}
		stmts = append(stmts, fmt.Sprintf(`UPDATE "%s" SET "%s"='Edda Editor'`, table, col))
	}
	tables.Close()
	if len(stmts) < 5 {
		t.Fatalf("only %d tables with an editor column", len(stmts))
	}
	for _, q := range append([]string{
		"INSERT INTO locations(id,location,town,parent_id) VALUES(3,'Room','T',1)",
		"INSERT INTO event_locations(event_id,location_id) VALUES(1,2)",
		"INSERT INTO event_musicians(event_id,musician_id) VALUES(1,1)",
		"INSERT INTO event_instructors(event_id,instructor_id) VALUES(1,1)",
		"INSERT INTO timetable_entries(event_id,start_time,end_time,title) VALUES(1,'20:00','21:00','T1')",
		"UPDATE events SET is_published=1, series_id=1",
	}, stmts...) {
		if _, err := db.Exec(q); err != nil {
			t.Fatalf("%s: %v", q, err)
		}
	}
	get := func(url, token string) *httptest.ResponseRecorder {
		r := httptest.NewRequest("GET", url, nil)
		r.RemoteAddr = "192.0.2.1:5"
		if token != "" {
			r.Header.Set("Authorization", "Bearer "+token)
		}
		w := httptest.NewRecorder()
		mux.ServeHTTP(w, r)
		return w
	}
	var rec recordingMux
	registerAPIRoutes(&rec)
	read := 0
	for _, pattern := range rec.patterns {
		method, path, _ := strings.Cut(pattern, " ")
		if method != "GET" {
			continue
		}
		url := pathParam.ReplaceAllString(path, "1")
		for _, q := range []string{"", "?include_past=true&with_musicians=true&with_instructors=true&with_event_counts=true", "?code=sc1"} {
			w := get(url+q, "")
			if w.Code == http.StatusOK {
				read++
			}
			for _, private := range []string{"Edda Editor", "victim.example"} {
				if strings.Contains(w.Body.String(), private) {
					t.Errorf("GET %s%s shows %q without a login", path, q, private)
				}
			}
		}
	}
	if read < 40 {
		t.Errorf("only %d public reads tested", read)
	}
	for _, url := range []string{
		"/api/v1/locations", "/api/v1/locations/1", "/api/v1/locations/1/children", "/api/v1/musicians", "/api/v1/musicians/1",
		"/api/v1/organizations", "/api/v1/organizations/1", "/api/v1/instructors", "/api/v1/instructors/1",
	} {
		in, out := get(url, tokens["user"]), get(url, "")
		if !strings.Contains(in.Body.String(), "Edda Editor") {
			t.Errorf("GET %s hides the editor from a signed-in user: %d", url, in.Code)
		}
		if e := in.Header().Get("ETag"); e != "" && e == out.Header().Get("ETag") && !slices.Contains(out.Header().Values("Vary"), "Authorization") {
			t.Errorf("GET %s: one ETag for two representations", url)
		}
		if !strings.Contains(out.Body.String(), "updated_at") && strings.Contains(in.Body.String(), "updated_at") {
			t.Errorf("GET %s: updated_at must stay public", url)
		}
	}
}

func TestEnrichEventAccess(t *testing.T) {
	setupLoginTest(t)
	_, pub := seedForeignOrg(t)
	if _, err := db.Exec("UPDATE events SET organization_id=2 WHERE id=2"); err != nil {
		t.Fatal(err)
	}
	call := func(id int) int {
		r := httptest.NewRequest("POST", "/", strings.NewReader(`{"add_musician_ids":[1,999],"pricing":{"type":"free"}}`))
		r.SetPathValue("id", fmt.Sprint(id))
		r.Header.Set("Content-Type", "application/json")
		r.Header.Set("Authorization", "Bearer "+testSession(t, pub))
		w := httptest.NewRecorder()
		TokenMiddleware(http.HandlerFunc(enrichEvent)).ServeHTTP(w, r)
		return w.Code
	}
	for id, want := range map[int]int{1: http.StatusForbidden, 2: http.StatusOK, 99: http.StatusNotFound} {
		if got := call(id); got != want {
			t.Errorf("event %d: %d, want %d", id, got, want)
		}
	}
	var links int
	var by string
	db.QueryRow("SELECT COUNT(*) FROM event_musicians").Scan(&links)
	db.QueryRow("SELECT changed_by FROM events WHERE id=2").Scan(&by)
	if links != 1 || by != "p@example.org" {
		t.Errorf("links=%d changed_by=%q, want 1 and the publisher", links, by)
	}
}

type roundTripFunc func(*http.Request) (*http.Response, error)

func (f roundTripFunc) RoundTrip(r *http.Request) (*http.Response, error) { return f(r) }
