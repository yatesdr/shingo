package store

import (
	"database/sql"
	"fmt"

	"shingocore/store/schema"
)

// v193 - the maintenance kiosk's write key.
//
// The kiosk wall page is public: it reads with no session and never times
// out. Its two writes (call-over, release) still demanded a signed-in
// session, so a monitor went read-only whenever its session lapsed. The fix
// is a credential the monitor holds instead of a session: one kiosk key on
// the setup, carried once by the Kiosk link and kept in the monitor's
// browser, accepted by the two doors as a session's alternative. Rotating it
// (the Regenerate button) revokes every monitor holding the old one.
//
// An EMPTY key is no key: the doors then demand a session, which is today's
// behavior until someone Regenerates.
func v193Up(tx *sql.Tx) error {
	if _, err := tx.Exec(`ALTER TABLE maintenance_setup
		ADD COLUMN IF NOT EXISTS kiosk_key text NOT NULL DEFAULT ''`); err != nil {
		return fmt.Errorf("maintenance_setup kiosk_key: %w", err)
	}
	return nil
}

func v193Verify(q schema.Querier) bool {
	return schema.ColumnExists(q, "maintenance_setup", "kiosk_key")
}

func v193Down(tx *sql.Tx) error {
	if _, err := tx.Exec(`ALTER TABLE maintenance_setup
		DROP COLUMN IF EXISTS kiosk_key`); err != nil {
		return fmt.Errorf("maintenance_setup kiosk_key down: %w", err)
	}
	return nil
}
