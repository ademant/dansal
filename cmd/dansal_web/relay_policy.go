package main

import (
	"context"
	"database/sql"
	"encoding/json"
	"net"
	"net/http"
	"time"

	"github.com/ademant/dansal/internal/logging"
)

// Relay policy (#2010). Outgoing: every published event of an organization
// goes to the org's own followers (Create), is boosted by the relay actor to
// the relay's followers (Announce) and sent to followers of its tags
// (Create from the relay). An organization can opt out of the latter two
// (organizations.relay_opt_out); its own followers always get its posts.
// Incoming: see RelayMode in config.go.

const (
	relayModeBroadcast     = "broadcast"
	relayModeBidirectional = "bidirectional"
)

// effectiveRelayMode resolves an empty relay_mode: incoming events are only
// worth storing when the instance shows them.
func (c *Config) effectiveRelayMode() string {
	if c.RelayMode != "" {
		return c.RelayMode
	}
	if c.ShowFederatedEvents {
		return relayModeBidirectional
	}
	return relayModeBroadcast
}

// acceptsInboundEventsFrom reports whether an incoming Create/Announce/
// Update of an event from actorURI is stored: never in broadcast mode, and
// in bidirectional mode only from an account a local actor follows (an
// accepted follow) — before #2010 any validly signed sender could add
// events.
func acceptsInboundEventsFrom(cfg *Config, db *sql.DB, actorURI string) bool {
	if cfg.effectiveRelayMode() != relayModeBidirectional {
		return false
	}
	var n int
	db.QueryRow("SELECT COUNT(*) FROM follows WHERE followee_ap_id = ? AND state = 'accepted'", actorURI).Scan(&n)
	return n > 0
}

// orgRelaySharing reports whether orgID's events may be boosted by the relay
// and sent to tag followers. ok is false when the organization couldn't be
// loaded; callers then skip this cycle (and retry on the next) rather than
// share content of an org that may have opted out.
func orgRelaySharing(ctx context.Context, client *DansalClient, orgID int) (share, ok bool) {
	org, err := client.GetOrganization(ctx, orgID)
	if err != nil {
		logging.Errorf("relay policy: load org %d: %v", orgID, err)
		return false, false
	}
	return !org.RelayOptOut, true
}

// GET /internal/relay/status — localhost-only, for the webmin site-config
// page: the effective relay mode and the organizations that opted out.
func internalRelayStatusHandler(cfg *Config, client *DansalClient) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		host, _, _ := net.SplitHostPort(r.RemoteAddr)
		if host != "127.0.0.1" && host != "::1" {
			http.NotFound(w, r)
			return
		}
		ctx, cancel := context.WithTimeout(r.Context(), 10*time.Second)
		defer cancel()
		out := struct {
			Mode         string   `json:"mode"`
			Configured   bool     `json:"configured"`
			OptedOutOrgs []string `json:"opted_out_orgs"`
		}{Mode: cfg.effectiveRelayMode(), Configured: cfg.RelayMode != "", OptedOutOrgs: []string{}}
		if orgs, err := client.GetOrganizations(ctx); err == nil {
			for _, o := range orgs {
				if o.RelayOptOut {
					out.OptedOutOrgs = append(out.OptedOutOrgs, o.Name)
				}
			}
		}
		w.Header().Set("Content-Type", "application/json")
		json.NewEncoder(w).Encode(out)
	}
}
