package main

import (
	"fmt"
	"net/http"
	"net/url"
	"sort"
	"strconv"

	"github.com/ademant/dansal/internal/logging"
)

// RecentChange is one row in the unified "recent changes" overview: the most
// recent edit (or feed-fetch update, for events) across all admin-managed
// entity types, merged and sorted by time.
type RecentChange struct {
	Kind      string // events, locations, organizations, musicians, instructors
	Name      string
	EditURL   string
	ChangedBy string
	ChangedAt int64
	ViaFetch  bool
	Disputed  bool // #2439: an open report on a change of this entry
}

const recentChangesLimit = 50

// AdminRecentChangesData is the template data for /admin/recent-changes.
type AdminRecentChangesData struct {
	Changes []RecentChange
}

// adminRecentChangesHandler renders a single time-sorted overview of the
// last edit to every event/location/organization/musician/instructor, by
// merging the existing list endpoints in Go rather than adding a dedicated
// REST endpoint. It's a last-state snapshot, not a full history.
//
// Available to any logged-in user (same gate as /admin/management, no role
// check) — changed_by is never exposed to anonymous visitors since this
// route requires login.
func adminRecentChangesHandler(cfg *Config, tmpls *Templates, client *DansalClient, i18n *I18n) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		_, ok := requireLogin(w, r)
		if !ok {
			return
		}
		ctx := r.Context()
		token := getSessionToken(r)

		var changes []RecentChange

		if events, err := client.GetAdminEvents(ctx, token, url.Values{"include_past": {"true"}}); err == nil {
			for _, ev := range events {
				if ev.ChangedAt == "" {
					continue
				}
				ts := parseChangedAt(ev.ChangedAt)
				if ts == 0 {
					continue
				}
				name := ev.Title
				if t, ok := parseTime(ev.StartTime); ok {
					name = ev.Title + " (" + t.Format("2006-01-02") + ")"
				}
				changes = append(changes, RecentChange{
					Kind:      "events",
					Name:      name,
					EditURL:   "/admin/events/" + strconv.Itoa(ev.ID) + "/edit",
					ChangedBy: ev.ChangedBy,
					ChangedAt: ts,
					ViaFetch:  ev.ChangedBy == "fetch",
				})
			}
		}
		if locs, err := getListAuthed[Location](ctx, client, token, "/api/v1/locations"); err == nil {
			for _, loc := range locs {
				if loc.UpdatedAt == 0 {
					continue
				}
				changes = append(changes, RecentChange{
					Kind:      "locations",
					Name:      loc.Location,
					EditURL:   "/admin/locations/" + strconv.Itoa(loc.ID) + "/edit",
					ChangedBy: loc.UpdatedBy,
					ChangedAt: loc.UpdatedAt,
				})
			}
		}
		if orgs, err := getListAuthed[Organization](ctx, client, token, "/api/v1/organizations"); err == nil {
			for _, o := range orgs {
				if o.UpdatedAt == 0 {
					continue
				}
				changes = append(changes, RecentChange{
					Kind:      "organizations",
					Name:      o.Name,
					EditURL:   "/admin/organizations/" + strconv.Itoa(o.ID) + "/edit",
					ChangedBy: o.UpdatedBy,
					ChangedAt: o.UpdatedAt,
				})
			}
		}
		if musicians, err := getListAuthed[Musician](ctx, client, token, "/api/v1/musicians"); err == nil {
			for _, m := range musicians {
				if m.UpdatedAt == 0 {
					continue
				}
				changes = append(changes, RecentChange{
					Kind:      "musicians",
					Name:      m.Bandname,
					EditURL:   "/admin/musicians/" + strconv.Itoa(m.ID) + "/edit",
					ChangedBy: m.UpdatedBy,
					ChangedAt: m.UpdatedAt,
				})
			}
		}
		if instructors, err := getListAuthed[Instructor](ctx, client, token, "/api/v1/instructors"); err == nil {
			for _, inst := range instructors {
				if inst.UpdatedAt == 0 {
					continue
				}
				changes = append(changes, RecentChange{
					Kind:      "instructors",
					Name:      inst.Name,
					EditURL:   "/admin/instructors/" + strconv.Itoa(inst.ID) + "/edit",
					ChangedBy: inst.UpdatedBy,
					ChangedAt: inst.UpdatedAt,
				})
			}
		}

		if open, err := client.GetOpenDisputes(ctx, token, "", 0); err == nil {
			disputed := map[string]bool{}
			for _, d := range open {
				disputed[fmt.Sprintf("/admin/%ss/%d/edit", d.EntityType, d.EntityID)] = true
			}
			for i := range changes {
				changes[i].Disputed = disputed[changes[i].EditURL]
			}
		} else {
			logging.Warnf("recent changes: open change reports: %v", err)
		}

		sort.Slice(changes, func(i, j int) bool { return changes[i].ChangedAt > changes[j].ChangedAt })
		if len(changes) > recentChangesLimit {
			changes = changes[:recentChangesLimit]
		}

		title := i18n.T(r, "recent_changes_title")
		renderTemplate(w, tmpls.adminRecentChanges, tmplData(r, cfg, i18n, title, AdminRecentChangesData{
			Changes: changes,
		}))
	}
}
