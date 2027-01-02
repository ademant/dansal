package main

import (
	"fmt"
	"net/http"
	"net/http/httptest"
	"slices"
	"strings"
	"testing"
	"time"
)

// seedEventList creates one published future event that uses every table
// behind the event list.
func seedEventList(t testing.TB) {
	t.Helper()
	start := time.Now().Add(24 * time.Hour).Unix()
	for _, q := range []string{
		"INSERT INTO organizations(id,name,contact_email) VALUES(1,'Org','a@example.org')",
		"INSERT INTO locations(id,location,town) VALUES(1,'Hall','Town')",
		"INSERT INTO event_series(id,slug,title,description,organization_id) VALUES(1,'s','S','',1)",
		"INSERT INTO fetch_sources(id,url,type,tags) VALUES(1,'https://feed.example/x','ical','[]')",
		"INSERT INTO dances(id,name,slug) VALUES(901,'Zwiefacher X','zx'),(902,'An Dro X','ax')",
		"INSERT INTO musicians(id,bandname) VALUES(1,'Band')",
		fmt.Sprintf(`INSERT INTO events(id,title,description,start_time,end_time,is_published,location_id,organization_id,series_id,fetch_source_id,changed_at)
			VALUES(1,'E','',%d,%d,1,1,1,1,1,1000),(2,'F','',%[1]d+10,%[2]d+10,1,1,1,NULL,NULL,1000),(3,'G','',%[1]d+20,%[2]d+20,1,1,1,NULL,NULL,1000)`, start, start+3600),
		"INSERT INTO event_dances(event_id,dance_id) VALUES(1,901),(1,902),(2,902)",
	} {
		if _, err := db.Exec(q); err != nil {
			t.Fatalf("%s: %v", q, err)
		}
	}
}

func getEventListETag(path, etag string, h http.HandlerFunc) (int, string, string) {
	r := httptest.NewRequest(http.MethodGet, path, nil)
	if etag != "" {
		r.Header.Set("If-None-Match", etag)
	}
	w := httptest.NewRecorder()
	h(w, r)
	return w.Code, w.Header().Get("ETag"), w.Body.String()
}

// #2421: every source of the public event list changes its ETag; nothing else
// does, and a feed run that only stamps its source keeps the 304.
func TestEventListETagCoversEverySource(t *testing.T) {
	setupDedupTestDB(t)
	seedEventList(t)
	oldImg, oldSeries := imgCache, seriesImgCache
	t.Cleanup(func() { imgCache, seriesImgCache = oldImg, oldSeries })
	imgCache, seriesImgCache = newImageIDCache(), &seriesImageCache{mimeType: map[int]string{}}

	sql := func(q string, a ...any) func() {
		return func() {
			t.Helper()
			if _, err := db.Exec(q, a...); err != nil {
				t.Fatalf("%s: %v", q, err)
			}
		}
	}
	const list, feed = "/api/v1/events?is_published=true", "/api/v1/events.ics"
	later := time.Now().Add(time.Hour).Unix()
	for _, c := range []struct {
		name   string
		change func()
		same   bool
	}{
		{"venue renamed", sql("UPDATE locations SET location='New Hall' WHERE id=1"), false},
		{"organization contact", sql("UPDATE organizations SET contact_email='b@example.org' WHERE id=1"), false},
		{"series cadence", sql("UPDATE event_series SET cadence='weekly' WHERE id=1"), false},
		{"event tag", sql("INSERT INTO event_tags(event_id,tag) VALUES(1,'bal-folk')"), false},
		{"event dance", sql("DELETE FROM event_dances WHERE dance_id=901"), false},
		{"dance renamed", sql("UPDATE dances SET name='Andro' WHERE id=902"), false},
		{"feed attribution", sql("UPDATE fetch_sources SET attribution='CC' WHERE id=1"), false},
		{"board post", sql("INSERT INTO contact_posts(event_id,type,city,nickname,email,email_verified,expires_at) VALUES(1,'ride_offer','C','N','',1,?)", later), false},
		{"remote photo", sql(`INSERT INTO event_remote_images(event_id,note_id,actor,url,status,created_at,updated_at) VALUES(1,'n','a','u','approved',1,1)`), false},
		{"musician", sql("INSERT INTO event_musicians(event_id,musician_id) VALUES(1,1)"), false},
		{"two changes in one second", sql("UPDATE events SET title='E2', changed_at=1000 WHERE id=1"), false},
		{"event image", func() { imgCache.add(1) }, false},
		{"series image", func() { seriesImgCache.add(1, "image/avif") }, false},
		{"image moved to another event", func() { imgCache.remove(1); imgCache.add(2) }, false},
		{"feed run stamp", sql("UPDATE fetch_sources SET last_fetched_at=5, last_result='ok' WHERE id=1"), true},
		{"nothing", func() {}, true},
	} {
		for path, h := range map[string]http.HandlerFunc{list: getEvents, feed: getEventsICS} {
			if code, _, _ := getEventListETag(path, "", h); code != http.StatusOK {
				t.Fatalf("%s: %d", path, code)
			}
		}
		_, before, _ := getEventListETag(list, "", getEvents)
		_, beforeICS, _ := getEventListETag(feed, "", getEventsICS)
		if code, _, _ := getEventListETag(list, before, getEvents); code != http.StatusNotModified {
			t.Errorf("before %s: unchanged list answers %d", c.name, code)
		}
		c.change()
		want := http.StatusOK
		if c.same {
			want = http.StatusNotModified
		}
		if code, _, _ := getEventListETag(list, before, getEvents); code != want {
			t.Errorf("%s: list answers %d, want %d", c.name, code, want)
		}
		if code, _, _ := getEventListETag(feed, beforeICS, getEventsICS); code != want {
			t.Errorf("%s: iCal feed answers %d, want %d", c.name, code, want)
		}
	}
}

// An event passing by changes the validator without any write.
func TestNextEventListChange(t *testing.T) {
	setupDedupTestDB(t)
	if _, err := db.Exec(`INSERT INTO events(id,title,start_time,end_time,is_published) VALUES
		(1,'a',100,200,1),(2,'b',150,300,1),(3,'draft',110,120,0)`); err != nil {
		t.Fatal(err)
	}
	var seen []string
	for now := int64(90); now <= 310; now += 10 {
		v, err := nextEventListChange(now)
		if err != nil {
			t.Fatal(err)
		}
		if len(seen) == 0 || seen[len(seen)-1] != v {
			seen = append(seen, v)
		}
	}
	want := []string{"100-200-0", "150-200-0", "0-200-0", "0-300-0", "0-0-0"}
	if !slices.Equal(seen, want) {
		t.Errorf("validators over time %v, want %v", seen, want)
	}
}

// #2430: dance names come from a subquery per event.
func TestEventDanceNames(t *testing.T) {
	setupDedupTestDB(t)
	seedEventList(t)
	for id, want := range map[int]string{1: "Zwiefacher X,An Dro X", 2: "An Dro X", 3: ""} {
		ev, err := getEventByID(db, id)
		if err != nil {
			t.Fatal(err)
		}
		if got := strings.Join(ev.DanceNames, ","); got != want {
			t.Errorf("event %d: dances %q, want %q", id, got, want)
		}
	}
	rows, err := db.Query("EXPLAIN QUERY PLAN "+eventListSelect+" WHERE e.id = ?", 1)
	if err != nil {
		t.Fatal(err)
	}
	defer rows.Close()
	for rows.Next() {
		var a, b, c int
		var detail string
		if err := rows.Scan(&a, &b, &c, &detail); err != nil {
			t.Fatal(err)
		}
		if strings.Contains(detail, "MATERIALIZE") || strings.HasPrefix(detail, "SCAN ") && detail != "SCAN CONSTANT ROW" {
			t.Errorf("single event read: %s", detail)
		}
	}
}

// BenchmarkEventRead reads events on an instance with many dance links (#2430).
func BenchmarkEventRead(b *testing.B) {
	setupDedupTestDB(b)
	if _, err := db.Exec(`
		INSERT INTO dances(id,name,slug) WITH RECURSIVE n(i) AS (SELECT 1000 UNION ALL SELECT i+1 FROM n WHERE i < 1049) SELECT i,'D'||i,'d'||i FROM n;
		INSERT INTO events(id,title,description,start_time,end_time,is_published)
			WITH RECURSIVE n(i) AS (SELECT 1 UNION ALL SELECT i+1 FROM n WHERE i < 20000) SELECT i,'E'||i,'',2000000000+i,2000000000+i,1 FROM n;
		INSERT INTO event_dances(event_id,dance_id) SELECT e.id, 1000+(e.id*7+k.v)%50 FROM events e, (SELECT 0 v UNION SELECT 1 UNION SELECT 2) k;
		ANALYZE`); err != nil {
		b.Fatal(err)
	}
	b.Run("single", func(b *testing.B) {
		for b.Loop() {
			if _, err := getEventByID(db, 12345); err != nil {
				b.Fatal(err)
			}
		}
	})
	b.Run("list100", func(b *testing.B) {
		for b.Loop() {
			if evs, err := queryEvents(db, eventListSelect+" WHERE e.is_published=1 ORDER BY e.start_time LIMIT 100"); err != nil || len(evs) != 100 {
				b.Fatal(len(evs), err)
			}
		}
	})
}
