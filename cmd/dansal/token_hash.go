package main

import (
	"fmt"

	"github.com/ademant/dansal/internal/logging"
)

// Bearer tokens are stored as sha256Hex only (#2432); the raw value exists in
// the link, mail or API response. Sessions, API keys, magic-login, board
// session and registration tokens are hashed where they are written, and so
// are the columns below.
//
// Still stored raw, because they have to be shown again:
//   - invite_links.token and pending_registrations.approved_invite_url: admins
//     copy the link from the list; single use, short expiry.
//   - event_series.invite_token: shown to the series' editors until revoked.
//   - bookings.qr_token: printed again in the approval mail. No credential:
//     check-in needs a signed-in member of the event's organization.
var hashedTokenColumns = []struct{ table, column string }{
	{"events", "suggestion_token"},
	{"contact_posts", "manage_token"},
	{"contact_requests", "verify_token"},
	{"bookings", "verify_token"},
	{"verification_tokens", "token"},
}

// hashStoredTokens replaces raw values from before #2432 with their hash, so
// links already sent keep working. Raw tokens never have 64 characters
// (24 or 32 random bytes as base64, older ones 16 as hex), a hash always has:
// hashed values are left alone and the function can run at every start. That
// also covers a database last written by an older version.
func hashStoredTokens() error {
	tx, err := db.Begin()
	if err != nil {
		return err
	}
	defer tx.Rollback()
	total := 0
	for _, c := range hashedTokenColumns {
		rows, err := tx.Query(fmt.Sprintf(
			"SELECT id, %[2]s FROM %[1]s WHERE %[2]s <> '' AND LENGTH(%[2]s) <> 64", c.table, c.column))
		if err != nil {
			return fmt.Errorf("%s.%s: %w", c.table, c.column, err)
		}
		raw := map[int]string{}
		for rows.Next() {
			var id int
			var token string
			if err := rows.Scan(&id, &token); err != nil {
				rows.Close()
				return err
			}
			raw[id] = token
		}
		rows.Close()
		if err := rows.Err(); err != nil {
			return err
		}
		for id, token := range raw {
			if _, err := tx.Exec(fmt.Sprintf("UPDATE %s SET %s=? WHERE id=?", c.table, c.column), sha256Hex(token), id); err != nil {
				return fmt.Errorf("%s.%s: %w", c.table, c.column, err)
			}
		}
		total += len(raw)
	}
	if err := tx.Commit(); err != nil {
		return err
	}
	if total > 0 {
		logging.Infof("hashStoredTokens: hashed %d stored token(s)", total)
	}
	return nil
}
