package main

import (
	"bytes"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"strconv"
	"strings"
)

// #2394: whether a feed re-import updates a matched event. One rule for the
// import (insertEventCore) and the preview (previewDuplicate):
//
//   - The feed gives a change date: update when it is newer than the stored
//     one, unless a person edited the event after it.
//   - No change date: source_hash (what the feed delivered last time)
//     equal -> nothing to do. Changed and nobody edited the event -> update
//     (a first run with no stored hash compares with the stored row). Edited
//     by a person -> the edit stays; a first run only stores the hash.
//
// "Edited by a person" is personEditedSQL: the import's own writes no
// longer count as a manual edit, which froze every feed event without
// LAST-MODIFIED after its first import.

type feedAction int

const (
	feedSkip      feedAction = iota // nothing changed (or an edit wins): no write
	feedStoreHash                   // nothing to change, remember the hash
	feedKeepEdit                    // the feed changed, a person's edit stays
	feedUpdate                      // merge update
)

// feedFields are the event fields a feed delivers, normalised as stored.
type feedFields struct {
	Title, Description, URL, Pricing    string
	AttendanceMode, OnlineURL, Workshop string
	Start, End, LocationID              int64
	Cancelled                           bool
}

// feedFieldsOf normalises an import's fields the way insertEventCore stores them.
func feedFieldsOf(in EventInput) feedFields {
	f := feedFields{
		Title:          decodeHTMLEntities(in.Title),
		Description:    decodeHTMLEntities(sanitizeFeedHTML(in.Description)),
		URL:            in.URL,
		AttendanceMode: in.AttendanceMode,
		OnlineURL:      in.OnlineURL,
		Workshop:       in.WorkshopDifficulty,
		Start:          in.StartTime,
		End:            in.EndTime,
		LocationID:     in.LocationID,
		Cancelled:      in.IsCancelled,
	}
	if in.Pricing != nil {
		if b, err := json.Marshal(in.Pricing); err == nil {
			f.Pricing = string(b)
		}
	}
	return f
}

// hash is the source_hash of f.
func (f feedFields) hash() string {
	parts := []string{f.Title, f.Description, f.URL, f.Pricing, f.AttendanceMode, f.OnlineURL, f.Workshop,
		strconv.FormatInt(f.Start, 10), strconv.FormatInt(f.End, 10), strconv.FormatInt(f.LocationID, 10), strconv.FormatBool(f.Cancelled)}
	sum := sha256.Sum256([]byte(strings.Join(parts, "\x1f")))
	return hex.EncodeToString(sum[:16])
}

// decideFeedUpdate applies the rule above to a matched event.
func decideFeedUpdate(q querier, existing ExistingEvent, sourceLastModified int64, f feedFields) feedAction {
	if sourceLastModified > 0 {
		if sourceLastModified <= existing.SourceLastModified {
			return feedSkip
		}
		if existing.PersonEdited && sourceLastModified <= existing.ChangedAt {
			return feedSkip
		}
		return feedUpdate
	}
	if f.hash() == existing.SourceHash {
		return feedSkip
	}
	if existing.PersonEdited {
		if existing.SourceHash == "" {
			return feedStoreHash
		}
		return feedKeepEdit
	}
	if !feedDiffers(q, existing.ID, f) {
		return feedStoreHash
	}
	return feedUpdate
}

// feedDiffers reports whether the merge update would change the stored row:
// empty feed values (and no venue) keep what is stored.
func feedDiffers(q querier, id int, f feedFields) bool {
	var s feedFields
	if err := q.QueryRow(`SELECT title, COALESCE(description,''), COALESCE(url,''), COALESCE(json(pricing),''),
		COALESCE(attendance_mode,''), COALESCE(online_url,''), COALESCE(workshop_difficulty,''),
		start_time, COALESCE(end_time,0), COALESCE(location_id,0), is_cancelled FROM events WHERE id = ?`, id).
		Scan(&s.Title, &s.Description, &s.URL, &s.Pricing, &s.AttendanceMode, &s.OnlineURL, &s.Workshop,
			&s.Start, &s.End, &s.LocationID, &s.Cancelled); err != nil {
		return true
	}
	differs := func(feed, stored string) bool { return feed != "" && feed != stored }
	return f.Title != s.Title || f.Start != s.Start || f.End != s.End || f.Cancelled != s.Cancelled ||
		(f.LocationID != 0 && f.LocationID != s.LocationID) ||
		differs(f.Description, s.Description) || differs(f.URL, s.URL) || differs(f.Pricing, s.Pricing) ||
		differs(f.AttendanceMode, s.AttendanceMode) || differs(f.OnlineURL, s.OnlineURL) || differs(f.Workshop, s.Workshop)
}

// stripBOM drops a leading UTF-8 byte order mark, which some CMS plugins
// put before their JSON (#2389); encoding/json refuses it.
func stripBOM(b []byte) []byte {
	return bytes.TrimPrefix(b, []byte("\xef\xbb\xbf"))
}

// releaseReusedUID frees a past event's feed UID for the new date that now
// uses it (#2389): events.uid is UNIQUE. The old row keeps its UID with its
// own start time appended, so it stays traceable.
func releaseReusedUID(q querier, id int) error {
	_, err := q.Exec("UPDATE events SET uid = uid || '#' || start_time WHERE id = ?", id)
	return err
}
