package main

import (
	"database/sql"
	"sync"
)

// Known remote actors (#2296): every actor URI the web DB keeps rows about —
// the tables removeRemoteActor clears. readInboxActivity has no DB handle, so
// the set is cached: loaded with the block cache (startInstanceLoop, every
// blockCacheTTL) and extended at once by the paths that add rows, so a new
// follower is known before the next reload. Removals wait for the reload;
// a stale "known" only means the request is verified as before.
var knownActors struct {
	sync.RWMutex
	m map[string]bool // nil = not loaded: treat every actor as known
}

const knownActorsQuery = `SELECT actor_uri FROM followers
	UNION SELECT actor_uri FROM tag_followers
	UNION SELECT followee_ap_id FROM follows
	UNION SELECT actor_id FROM federated_events
	UNION SELECT actor FROM event_reactions`

func loadKnownActors(db *sql.DB) {
	rows, err := db.Query(knownActorsQuery)
	if err != nil {
		return
	}
	defer rows.Close()
	m := map[string]bool{}
	for rows.Next() {
		var a string
		if rows.Scan(&a) == nil && a != "" {
			m[a] = true
		}
	}
	if rows.Err() != nil {
		return
	}
	knownActors.Lock()
	knownActors.m = m
	knownActors.Unlock()
}

// noteActorKnown adds an actor right after a row about it was stored.
func noteActorKnown(actorURI string) {
	if actorURI == "" {
		return
	}
	knownActors.Lock()
	if knownActors.m != nil {
		knownActors.m[actorURI] = true
	}
	knownActors.Unlock()
}

// isKnownActor reports whether the web DB keeps anything about actorURI.
// Before the first load every actor counts as known (verify as before).
func isKnownActor(actorURI string) bool {
	knownActors.RLock()
	defer knownActors.RUnlock()
	return knownActors.m == nil || knownActors.m[actorURI]
}
