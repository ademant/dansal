package main

import "testing"

// #2415: a backfill that fails is not marked as done and runs again at the
// next start, in full.
func TestFailedMigrationIsRetried(t *testing.T) {
	setupLoginTest(t) // fresh install, every version marked
	marked := func(v int) bool {
		var n int
		db.QueryRow("SELECT COUNT(*) FROM schema_migrations WHERE version=?", v).Scan(&n)
		return n > 0
	}
	if !marked(4) || !marked(24) || !marked(59) {
		t.Fatal("a fresh install must have every version marked")
	}
	mustExecSQL(t, "INSERT INTO musicians(id,bandname,updated_at) VALUES(1,'A',NULL)")
	mustExecSQL(t, "INSERT INTO organizations(id,name,updated_at) VALUES(1,'O',NULL)")
	mustExecSQL(t, `INSERT INTO events(id,title,start_time,end_time,pricing) VALUES(1,'E',1,2,'{"type":"free"}'),(2,'F',1,2,'{broken')`)
	mustExecSQL(t, "DELETE FROM schema_migrations WHERE version IN (4,15,24)")
	mustExecSQL(t, "CREATE TABLE rooms(id INTEGER PRIMARY KEY, location_id INTEGER, name TEXT)")
	mustExecSQL(t, "INSERT INTO locations(id,location) VALUES(1,'Hall')")
	mustExecSQL(t, "ALTER TABLE events ADD COLUMN room_id INTEGER REFERENCES rooms(id) ON DELETE SET NULL")
	mustExecSQL(t, "INSERT INTO rooms VALUES(1,1,'Attic')")
	mustExecSQL(t, "UPDATE events SET location_id=1, room_id=1 WHERE id=1")
	mustExecSQL(t, "CREATE TRIGGER fail_org BEFORE UPDATE ON organizations BEGIN SELECT RAISE(ABORT,'test'); END")
	mustExecSQL(t, "CREATE TRIGGER fail_loc BEFORE UPDATE OF location_id ON events BEGIN SELECT RAISE(ABORT,'test'); END")

	migrateDB()
	var stamped, rooms, children int
	db.QueryRow("SELECT COUNT(*) FROM musicians WHERE updated_at IS NOT NULL").Scan(&stamped)
	db.QueryRow("SELECT COUNT(*) FROM rooms").Scan(&rooms)
	db.QueryRow("SELECT COUNT(*) FROM locations WHERE parent_id=1").Scan(&children)
	if marked(4) || marked(15) || stamped != 0 || rooms != 1 || children != 0 {
		t.Errorf("after a failure: v4 marked=%v, v15 marked=%v, %d rows stamped, %d rooms, %d children", marked(4), marked(15), stamped, rooms, children)
	}
	var jsonb, broken string
	db.QueryRow("SELECT typeof(pricing) FROM events WHERE id=1").Scan(&jsonb)
	db.QueryRow("SELECT typeof(pricing) FROM events WHERE id=2").Scan(&broken)
	if !marked(24) || jsonb != "blob" || broken != "text" {
		t.Errorf("v24: marked=%v, %s/%s, want the readable row converted", marked(24), jsonb, broken)
	}

	mustExecSQL(t, "DROP TRIGGER fail_org")
	mustExecSQL(t, "DROP TRIGGER fail_loc")
	for range 2 { // the second run finds nothing to do
		migrateDB()
		var loc string
		db.QueryRow("SELECT COUNT(*) FROM musicians WHERE updated_at IS NOT NULL").Scan(&stamped)
		db.QueryRow("SELECT COUNT(*) FROM locations WHERE parent_id=1").Scan(&children)
		db.QueryRow("SELECT l.location FROM events e JOIN locations l ON l.id=e.location_id WHERE e.id=1").Scan(&loc)
		hasRooms, _ := hasColumn(db, "rooms", "id")
		if !marked(4) || !marked(15) || stamped != 1 || children != 1 || loc != "Attic" || hasRooms {
			t.Errorf("retry: v4=%v v15=%v stamped=%d children=%d venue=%q rooms left=%v", marked(4), marked(15), stamped, children, loc, hasRooms)
		}
	}
}

func TestAddColumn(t *testing.T) {
	setupLoginTest(t)
	for range 2 {
		if err := addColumn(db, "tags", "note TEXT NOT NULL DEFAULT 'x'"); err != nil {
			t.Fatal(err)
		}
	}
	if has, err := hasColumn(db, "tags", "note"); !has || err != nil {
		t.Errorf("column missing: %v", err)
	}
	if err := addColumn(db, "no_such_table", "note TEXT"); err == nil {
		t.Error("a missing table must be an error")
	}
}
