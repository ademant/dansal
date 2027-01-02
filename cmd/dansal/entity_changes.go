package main

import (
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"maps"
	"net/http"
	"reflect"
	"slices"
	"strconv"
	"time"

	"github.com/ademant/dansal/internal/logging"
	"github.com/ademant/dansal/internal/sqlitedb"
)

// Change log of venues (rooms included) and musicians (#2438): one
// entity_changes row per save that changed something, written in the same
// transaction as the save. Every write path goes through trackEntityChange
// (or recordEntityCreated / noteEntityImage), which compares a snapshot
// before and after the write — so a path can't forget a field, and a save
// that changed nothing leaves no row.

const (
	entityLocation = "location"
	entityMusician = "musician"
)

// entityChangesDDL is the table (createTables and migration 81).
const entityChangesDDL = `CREATE TABLE IF NOT EXISTS entity_changes (
	id          INTEGER PRIMARY KEY,
	entity_type TEXT    NOT NULL CHECK(entity_type IN ('location','musician')),
	entity_id   INTEGER NOT NULL,
	user_id     INTEGER REFERENCES users(id) ON DELETE SET NULL,
	user_name   TEXT    NOT NULL DEFAULT '',
	changed_at  INTEGER NOT NULL,
	changes     TEXT    NOT NULL
) STRICT;
CREATE INDEX IF NOT EXISTS idx_entity_changes_entity ON entity_changes(entity_type, entity_id, changed_at);
CREATE INDEX IF NOT EXISTS idx_entity_changes_changed_at ON entity_changes(changed_at)`

// changeActor is who saved: a person (ID > 0) or an automatic writer
// (ID 0, Name "system": feed imports, the admin socket).
type changeActor struct {
	ID   int
	Name string
}

var systemActor = changeActor{Name: "system"}

// personActor names the caller as stored at the time of the change.
func personActor(q querier, callerID int) changeActor {
	if callerID <= 0 {
		return systemActor
	}
	a := changeActor{Name: resolveDisplayNameQ(q, callerID)}
	// The ID only when the account exists: it's a foreign key, and a save
	// must not fail over the log (the name fallback is the bare number).
	var id int
	if q.QueryRow("SELECT id FROM users WHERE id=?", callerID).Scan(&id) == nil {
		a.ID = id
	}
	return a
}

// idArg is the actor for an updated_by_id column: NULL for automatic writers.
func (a changeActor) idArg() any {
	if a.ID > 0 {
		return a.ID
	}
	return nil
}

// fieldChange is one changed field; Old/New are the JSON values (nil =
// empty). A field without values ("image") only says that it changed.
type fieldChange struct {
	Field string `json:"field"`
	Old   any    `json:"old,omitempty"`
	New   any    `json:"new,omitempty"`
}

// snapshotIgnored: JSON properties that aren't edited data (derived,
// counted, or the change stamp itself).
var snapshotIgnored = map[string]bool{
	"id": true, "created_at": true, "updated_at": true, "updated_by": true,
	"geohash": true, "distance_km": true, "future_event_count": true, "past_event_count": true,
	"next_event_at": true, "parent_name": true, "parent_short_name": true, "children": true,
	"site_plan_url": true, "parent_accessibility_note": true, "image_url": true,
	"avatar_url": true, "gallery": true, "gallery_max": true,
}

// snapshotEntity is the stored state of one entity as JSON properties;
// nil (no error) when it doesn't exist.
func snapshotEntity(q querier, typ string, id int) (map[string]any, error) {
	var v any
	switch typ {
	case entityLocation:
		loc, err := getLocationByID(q, id)
		if err != nil {
			return nilOnNoRows(err)
		}
		slices.Sort(loc.OrganizationIDs)
		slices.Sort(loc.Aliases)
		loc.Media = loadOwnerMedia(q, ownerTypeLocation, id)
		v = loc
	case entityMusician:
		m, err := getMusicianByID(q, id)
		if err != nil {
			return nilOnNoRows(err)
		}
		m.Aliases = loadMusicianAliases(q, id)
		slices.Sort(m.Aliases)
		m.Media = loadOwnerMedia(q, ownerTypeMusician, id)
		v = m
	default:
		return nil, fmt.Errorf("snapshotEntity: unknown type %q", typ)
	}
	b, err := json.Marshal(v)
	if err != nil {
		return nil, err
	}
	var out map[string]any
	if err := json.Unmarshal(b, &out); err != nil {
		return nil, err
	}
	for k := range snapshotIgnored {
		delete(out, k)
	}
	return out, nil
}

func nilOnNoRows(err error) (map[string]any, error) {
	if errors.Is(err, sql.ErrNoRows) {
		return nil, nil
	}
	return nil, err
}

// diffSnapshots lists the fields whose value differs, sorted by name. An
// omitted (empty) property counts as nil.
func diffSnapshots(before, after map[string]any) []fieldChange {
	keys := map[string]bool{}
	for k := range before {
		keys[k] = true
	}
	for k := range after {
		keys[k] = true
	}
	var out []fieldChange
	for _, k := range slices.Sorted(maps.Keys(keys)) {
		o, n := before[k], after[k]
		if isEmptyValue(o) && isEmptyValue(n) || reflect.DeepEqual(o, n) {
			continue
		}
		out = append(out, fieldChange{Field: k, Old: o, New: n})
	}
	return out
}

// isEmptyValue: what omitempty would drop, so "" vs missing is no change.
func isEmptyValue(v any) bool {
	switch x := v.(type) {
	case nil:
		return true
	case string:
		return x == ""
	case bool:
		return !x
	case float64:
		return x == 0
	case []any:
		return len(x) == 0
	case map[string]any:
		return len(x) == 0
	}
	return false
}

// recordEntityChanges stores one row; nothing when changes is empty.
func recordEntityChanges(q querier, typ string, id int, a changeActor, changes []fieldChange) error {
	if len(changes) == 0 {
		return nil
	}
	b, err := json.Marshal(changes)
	if err != nil {
		return err
	}
	_, err = q.Exec(`INSERT INTO entity_changes (entity_type, entity_id, user_id, user_name, changed_at, changes)
		VALUES (?, ?, ?, ?, ?, ?)`, typ, id, a.idArg(), a.Name, time.Now().Unix(), string(b))
	return err
}

// trackEntityChange runs write and records what it changed. q must be the
// transaction write uses, so the row commits or rolls back with it.
func trackEntityChange(q querier, typ string, id int, a changeActor, write func() error) error {
	before, err := snapshotEntity(q, typ, id)
	if err != nil {
		return err
	}
	if err := write(); err != nil {
		return err
	}
	after, err := snapshotEntity(q, typ, id)
	if err != nil {
		return err
	}
	return recordEntityChanges(q, typ, id, a, diffSnapshots(before, after))
}

// recordEntityCreated records a new entity: every filled field, old nil.
func recordEntityCreated(q querier, typ string, id int, a changeActor) error {
	after, err := snapshotEntity(q, typ, id)
	if err != nil || after == nil {
		return err
	}
	changes := append([]fieldChange{{Field: "created"}}, diffSnapshots(nil, after)...)
	return recordEntityChanges(q, typ, id, a, changes)
}

// noteEntityImage records that a picture changed (the file itself isn't
// stored in the log). Outside a transaction, after the file was written;
// a failure is logged, the upload stands.
func noteEntityImage(typ string, id int, callerID int, field string) {
	if err := recordEntityChanges(db, typ, id, personActor(db, callerID), []fieldChange{{Field: field}}); err != nil {
		logging.Errorf("entity change %s %d %s: %v", typ, id, field, err)
	}
}

// moveEntityChanges gives a merge survivor the merged entity's history.
func moveEntityChanges(q querier, typ string, fromID, toID int) error {
	_, err := q.Exec("UPDATE entity_changes SET entity_id=? WHERE entity_type=? AND entity_id=?", toID, typ, fromID)
	return err
}

// deleteEntityChanges drops a deleted entity's history (no FK: the table
// serves two entity types).
func deleteEntityChanges(q querier, typ string, id int) error {
	_, err := q.Exec("DELETE FROM entity_changes WHERE entity_type=? AND entity_id=?", typ, id)
	return err
}

// entityChangeContactFields: values only for callers who may edit the entry.
var entityChangeContactFields = map[string]map[string]bool{
	entityMusician: {"email": true},
}

// EntityChange is one row of GET …/{id}/changes.
type EntityChange struct {
	ID        int           `json:"id"`
	ChangedAt int64         `json:"changed_at"`
	UserName  string        `json:"user_name"`
	System    bool          `json:"system,omitempty"`
	Changes   []fieldChange `json:"changes"`
	// #2439: the report on this change (open, else the newest closed one)
	// and what the caller may do about it.
	Dispute    *ChangeDispute `json:"dispute,omitempty"`
	CanDispute bool           `json:"can_dispute,omitempty"`
	CanClose   bool           `json:"can_close,omitempty"`
	userID     int
}

// entityChangesHandler serves GET /api/v1/{locations|musicians}/{id}/changes:
// signed-in callers, newest first, limit/offset, X-Total-Count.
func entityChangesHandler(typ string) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		callerID, role := callerFromRequest(r)
		if role == "" {
			writeError(w, "Unauthorized", http.StatusUnauthorized)
			return
		}
		id, err := strconv.Atoi(r.PathValue("id"))
		if err != nil || id <= 0 {
			writeError(w, "invalid id", http.StatusBadRequest)
			return
		}
		if snap, err := snapshotEntity(db, typ, id); err != nil {
			writeInternalError(w, err)
			return
		} else if snap == nil {
			writeError(w, "Not found", http.StatusNotFound)
			return
		}
		limit, offset := parseLimitOffset(r, 20, 200)
		var total int
		if err := db.QueryRowContext(r.Context(), "SELECT COUNT(*) FROM entity_changes WHERE entity_type=? AND entity_id=?", typ, id).Scan(&total); err != nil {
			writeInternalError(w, err)
			return
		}
		rows, err := sqlitedb.QueryAll(r.Context(), db, func(rows *sql.Rows) (c EntityChange, err error) {
			var raw string
			var uid sql.NullInt64
			if err := rows.Scan(&c.ID, &c.ChangedAt, &uid, &c.UserName, &raw); err != nil {
				return c, err
			}
			c.System = !uid.Valid && c.UserName == systemActor.Name
			c.userID = int(uid.Int64)
			return c, json.Unmarshal([]byte(raw), &c.Changes)
		}, `SELECT id, changed_at, user_id, user_name, changes FROM entity_changes
			WHERE entity_type=? AND entity_id=? ORDER BY changed_at DESC, id DESC LIMIT ? OFFSET ?`, typ, id, limit, offset)
		if err != nil {
			writeInternalError(w, err)
			return
		}
		if err := annotateDisputes(db, typ, id, callerID, role, rows); err != nil {
			writeInternalError(w, err)
			return
		}
		if hidden := entityChangeContactFields[typ]; len(hidden) > 0 && !mayEditEntity(typ, id, callerID, role) {
			for i := range rows {
				rows[i].Changes = slices.DeleteFunc(rows[i].Changes, func(f fieldChange) bool { return hidden[f.Field] })
			}
		}
		if rows == nil {
			rows = []EntityChange{}
		}
		w.Header().Set("Content-Type", "application/json")
		w.Header().Set("Cache-Control", "private, no-store")
		w.Header().Set("X-Total-Count", strconv.Itoa(total))
		json.NewEncoder(w).Encode(rows)
	}
}

// mayEditEntity mirrors the write checks: musicians — admin and user
// roles; locations — admin, or a member of a linked organization.
func mayEditEntity(typ string, id, callerID int, role string) bool {
	switch {
	case role == RoleAdmin:
		return true
	case typ == entityMusician:
		return role == RoleUser
	case typ == entityLocation:
		return (role == RoleUser || role == RolePublisher) && locationHasOrgMember(id, callerID)
	}
	return false
}

// parseLimitOffset reads ?limit= (1..max, default def) and ?offset= (≥ 0).
func parseLimitOffset(r *http.Request, def, max int) (limit, offset int) {
	limit = def
	if n, err := strconv.Atoi(r.URL.Query().Get("limit")); err == nil && n > 0 {
		limit = min(n, max)
	}
	if n, err := strconv.Atoi(r.URL.Query().Get("offset")); err == nil && n > 0 {
		offset = n
	}
	return limit, offset
}

// trackedWrite is inTx + trackEntityChange for a person's write.
func trackedWrite(typ string, id, callerID int, write func(tx *sql.Tx) error) error {
	return inTx(func(tx *sql.Tx) error {
		return trackEntityChange(tx, typ, id, personActor(tx, callerID), func() error { return write(tx) })
	})
}
