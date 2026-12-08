package main

import (
	"context"
	"crypto/tls"
	"encoding/json"
	"errors"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"
)

// fedCapture routes every fediverse POST, whatever the host, to one TLS
// test server and records the activities per host.
type fedCapture struct {
	mu  sync.Mutex
	got map[string][]map[string]any // host → activities in order
}

func newFedCapture(t *testing.T) *fedCapture {
	c := &fedCapture{got: map[string][]map[string]any{}}
	srv := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		body, _ := io.ReadAll(r.Body)
		var a map[string]any
		json.Unmarshal(body, &a)
		c.mu.Lock()
		c.got[r.Host] = append(c.got[r.Host], a)
		c.mu.Unlock()
		w.WriteHeader(http.StatusAccepted)
	}))
	t.Cleanup(srv.Close)
	tr := srv.Client().Transport.(*http.Transport).Clone()
	tr.DialContext = func(ctx context.Context, network, _ string) (net.Conn, error) {
		return (&net.Dialer{}).DialContext(ctx, network, srv.Listener.Addr().String())
	}
	tr.TLSClientConfig = &tls.Config{InsecureSkipVerify: true}
	old := fedHTTPClient
	fedHTTPClient = &http.Client{Transport: tr}
	t.Cleanup(func() { fedHTTPClient = old })
	return c
}

func (c *fedCapture) take() map[string][]map[string]any {
	c.mu.Lock()
	defer c.mu.Unlock()
	g := c.got
	c.got = map[string][]map[string]any{}
	return g
}

// stubNodeInfo answers lookups from a table and counts them per host.
func stubNodeInfo(t *testing.T, software map[string]string) map[string]int {
	calls := map[string]int{}
	var mu sync.Mutex
	old := nodeInfoLookup
	nodeInfoLookup = func(_ context.Context, host string) (nodeInfo, error) {
		mu.Lock()
		calls[host]++
		mu.Unlock()
		if sw, ok := software[host]; ok {
			return nodeInfo{Software: sw, Version: "1.0"}, nil
		}
		return nodeInfo{}, errors.New("HTTP 404")
	}
	t.Cleanup(func() { nodeInfoLookup = old })
	return calls
}

func objType(a map[string]any) string {
	switch o := a["object"].(type) {
	case map[string]any:
		s, _ := o["type"].(string)
		return s
	case string:
		return "IRI"
	}
	return ""
}

func TestEventPushPerRecipient(t *testing.T) {
	db := initDB(filepath.Join(t.TempDir(), "web.db"))
	defer db.Close()
	capture := newFedCapture(t)
	calls := stubNodeInfo(t, map[string]string{"mobi.test": "Mobilizon", "masto.test": "mastodon"})
	cfg := &Config{Domain: "example.test", APEventSoftware: []string{"gancio", "mobilizon"}, APEventHosts: []string{"pav.test"}}

	const orgID = 3
	actor, err := ensureActor(db, orgID, "folk")
	if err != nil {
		t.Fatal(err)
	}
	for _, h := range []string{"mobi.test", "masto.test", "pav.test"} {
		addFollower(db, orgID, "https://"+h+"/users/x", "https://"+h+"/inbox")
	}
	e := Event{ID: 42, Title: "Bal", StartTime: "2027-01-01T20:00:00Z", IsPublished: true, OrganizationID: intPtr2032(orgID)}

	check := func(step string, want map[string]string) {
		t.Helper()
		got := capture.take()
		for host, typ := range want {
			if len(got[host]) != 1 {
				t.Errorf("%s: %s got %d activities", step, host, len(got[host]))
				continue
			}
			if o := objType(got[host][0]); o != typ {
				t.Errorf("%s: %s got object %q, want %q", step, host, o, typ)
			}
		}
	}
	deliverPairToFollowers(cfg, db, actor, buildCreateActivity(cfg, "folk", e), buildCreateEventActivity(cfg, "folk", e))
	check("create", map[string]string{"mobi.test": "Event", "pav.test": "Event", "masto.test": "Note"})
	deliverOrgUpdate(cfg, db, actor, e)
	check("update", map[string]string{"mobi.test": "Event", "pav.test": "Event", "masto.test": "Note"})
	deliverDeleteToFollowers(cfg, db, e.ID, orgID)
	got := capture.take()
	for host, wantID := range map[string]string{
		"mobi.test":  "https://example.test/events/42/ap-event",
		"masto.test": "https://example.test/events/42",
	} {
		if len(got[host]) != 1 {
			t.Fatalf("delete: %s got %d", host, len(got[host]))
		}
		if id := got[host][0]["object"].(map[string]any)["id"]; id != wantID {
			t.Errorf("delete to %s: tombstone %v, want %s", host, id, wantID)
		}
	}
	// Relay: an Announce of the Event's IRI for event platforms.
	relay, err := ensureRelayActor(db, "relay")
	if err != nil {
		t.Fatal(err)
	}
	addFollower(db, relay.OrgID, "https://mobi.test/users/r", "https://mobi.test/inbox")
	addFollower(db, relay.OrgID, "https://masto.test/users/r", "https://masto.test/inbox")
	deliverPairToFollowers(cfg, db, relay, buildAnnounceActivity(cfg, "relay", "folk", e), buildAnnounceEventActivity(cfg, "relay", e))
	got = capture.take()
	if a := got["mobi.test"]; len(a) != 1 || a[0]["type"] != "Announce" || a[0]["object"] != "https://example.test/events/42/ap-event" {
		t.Errorf("relay to mobilizon: %v", a)
	}
	if a := got["masto.test"]; len(a) != 1 || objType(a[0]) != "Note" {
		t.Errorf("relay to mastodon: %v", a)
	}
	// One NodeInfo lookup per host within the TTL; listed host never looked up.
	if calls["mobi.test"] != 1 || calls["masto.test"] != 1 || calls["pav.test"] != 0 {
		t.Errorf("nodeinfo calls = %v", calls)
	}
	// The Event activities declare the extra terms.
	ctx, _ := json.Marshal(apEventContext)
	for _, term := range []string{`"offers"`, `"joinMode"`, `"timezone"`, `"ical"`, `"PropertyValue"`} {
		if !strings.Contains(string(ctx), term) {
			t.Errorf("@context lacks %s", term)
		}
	}
}

func TestHostWantsEvent(t *testing.T) {
	db := initDB(filepath.Join(t.TempDir(), "web.db"))
	defer db.Close()
	calls := stubNodeInfo(t, map[string]string{"gancio.test": "gancio"})

	if hostWantsEvent(&Config{}, db, "gancio.test") || calls["gancio.test"] != 0 {
		t.Error("empty lists must mean Notes only, without lookups")
	}
	cfg := &Config{APEventSoftware: []string{"Gancio"}, APEventHosts: []string{"Pav.Test"}}
	if !hostWantsEvent(cfg, db, "gancio.test") {
		t.Error("gancio not recognised (case-insensitive)")
	}
	if hostWantsEvent(cfg, db, "down.test") {
		t.Error("failed lookup must mean Note")
	}
	if !hostWantsEvent(cfg, db, "pav.test") || calls["pav.test"] != 0 {
		t.Error("listed host must get Event without a lookup, even with no NodeInfo")
	}
	hostWantsEvent(cfg, db, "down.test")
	hostWantsEvent(cfg, db, "gancio.test")
	if calls["down.test"] != 1 || calls["gancio.test"] != 1 {
		t.Errorf("cache within TTL: calls = %v", calls)
	}
	// Failure TTL (1 h) expires earlier than the success TTL (24 h).
	db.Exec("UPDATE remote_instances SET nodeinfo_fetched_at = ?", time.Now().Add(-2*time.Hour).Unix())
	hostWantsEvent(cfg, db, "down.test")
	hostWantsEvent(cfg, db, "gancio.test")
	if calls["down.test"] != 2 || calls["gancio.test"] != 1 {
		t.Errorf("after 2 h: calls = %v", calls)
	}
}

func TestAPEventPlatformFields(t *testing.T) {
	cfg := &Config{Domain: "example.test"}
	berlin, err := time.LoadLocation("Europe/Berlin")
	if err != nil {
		t.Skip("no tzdata")
	}
	old := apZone.Load()
	apZone.Store(berlin)
	t.Cleanup(func() { apZone.Store(old) })

	summer := buildAPEvent(cfg, "folk", Event{ID: 1, Title: "S", StartTime: "2027-07-01T18:00:00Z"})
	winter := buildAPEvent(cfg, "folk", Event{ID: 2, Title: "W", StartTime: "2027-01-01T19:00:00Z"})
	if summer.StartTime != "2027-07-01T20:00:00+02:00" || winter.StartTime != "2027-01-01T20:00:00+01:00" {
		t.Errorf("offsets: summer %s, winter %s", summer.StartTime, winter.StartTime)
	}
	if summer.Timezone != "Europe/Berlin" {
		t.Errorf("timezone = %q", summer.Timezone)
	}
	if summer.ID != "https://example.test/events/1/ap-event" || summer.URL != "https://example.test/events/1" {
		t.Errorf("id/url = %s / %s", summer.ID, summer.URL)
	}

	ev := buildAPEvent(cfg, "folk", Event{ID: 3, Title: "B", Description: "**hi**", IsCancelled: true,
		BookingURL: "https://tickets.test/b", Tags: []string{"bal-folk"},
		Pricing:  &Pricing{Type: "single", Amount: 12},
		Location: &Location{Location: "Hall", Attributes: map[string]bool{"wheelchair": true}}})
	if ev.JoinMode != "external" || ev.ExternalParticipationURL != "https://tickets.test/b" {
		t.Errorf("join: %q %q", ev.JoinMode, ev.ExternalParticipationURL)
	}
	if ev.ICalStatus != "CANCELLED" || ev.Category != "PARTY" || !strings.Contains(ev.Content, "<strong>hi</strong>") {
		t.Errorf("status %q category %q content %q", ev.ICalStatus, ev.Category, ev.Content)
	}
	b, _ := json.Marshal(ev)
	for _, want := range []string{`"rel":"payment"`, `"href":"https://tickets.test/b"`, `"mz:ticket:external_url"`,
		`"mz:accessibility:wheelchairAccessible","value":"fully"`, `"draft":false`, `"commentsEnabled":false`, `"price":12`} {
		if !strings.Contains(string(b), want) {
			t.Errorf("event JSON lacks %s: %s", want, b)
		}
	}
	if strings.Contains(string(b), "smokeFree") {
		t.Error("smokeFree emitted though unset")
	}
	plain := buildAPEvent(cfg, "folk", Event{ID: 4, Title: "P"})
	if plain.ExternalParticipationURL != "https://example.test/events/4" || plain.ICalStatus != "CONFIRMED" || plain.Offers != nil {
		t.Errorf("plain event: %+v", plain)
	}

	for _, c := range []struct {
		tags []string
		want string
	}{
		{[]string{"fest-noz", "workshop"}, "PARTY"},
		{[]string{"concert"}, "MUSIC"},
		{[]string{"festival"}, "MUSIC"},
		{[]string{"dance-workshop"}, "WORKSHOPS_SKILL_SHARING"},
		{[]string{"open-air"}, ""},
	} {
		if got := mobilizonCategory(c.tags); got != c.want {
			t.Errorf("category %v = %q, want %q", c.tags, got, c.want)
		}
	}

	for _, c := range []struct {
		p        *Pricing
		booking  string
		want     string
		wantFree bool
	}{
		{&Pricing{Type: "free"}, "", `"price":0`, true},
		{&Pricing{Type: "donation"}, "", "null", false},
		{&Pricing{Type: "donation", Amount: 5}, "", `"price":5`, false},
		{&Pricing{Type: "multiple", Currency: "CHF", Prices: []Price{{Amount: 15}, {Amount: 10}}}, "", `"lowPrice":10`, false},
		{nil, "https://t.test", `"url":"https://t.test"`, false},
		{nil, "", "null", false},
	} {
		offers, free := apEventOffers(Event{Pricing: c.p, BookingURL: c.booking}, "https://example.test/events/1")
		ob, _ := json.Marshal(offers)
		if !strings.Contains(string(ob), c.want) || (free != nil) != c.wantFree {
			t.Errorf("offers %+v = %s (free %v), want %s", c.p, ob, free, c.want)
		}
	}
}

func TestAPEventObjectHandler(t *testing.T) {
	api := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/api/v1/events/5":
			json.NewEncoder(w).Encode(map[string]any{"id": 5, "title": "Bal", "is_published": true, "start_time": "2027-01-01T20:00:00Z"})
		case "/api/v1/events/6":
			json.NewEncoder(w).Encode(map[string]any{"id": 6, "title": "Draft", "is_published": false})
		default:
			http.NotFound(w, r)
		}
	}))
	defer api.Close()
	cfg := &Config{Domain: "example.test", RelayActorName: "relay"}
	h := apEventObjectHandler(cfg, &DansalClient{BaseURL: api.URL, HTTP: api.Client()})
	get := func(id string) *httptest.ResponseRecorder {
		req := httptest.NewRequest("GET", "/events/"+id+"/ap-event", nil)
		req.SetPathValue("id", id)
		rec := httptest.NewRecorder()
		h(rec, req)
		return rec
	}
	rec := get("5")
	var ev map[string]any
	json.Unmarshal(rec.Body.Bytes(), &ev)
	if rec.Code != 200 || ev["type"] != "Event" || ev["id"] != "https://example.test/events/5/ap-event" || ev["@context"] == nil {
		t.Errorf("published: %d %s", rec.Code, rec.Body)
	}
	for _, id := range []string{"6", "7"} {
		if rec := get(id); rec.Code != http.StatusGone || !strings.Contains(rec.Body.String(), "Tombstone") {
			t.Errorf("event %s: %d %s", id, rec.Code, rec.Body)
		}
	}
}
