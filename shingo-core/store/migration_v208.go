package store

import (
	"database/sql"
	"fmt"
)

// v208 corrects bins.lifted_at's comment: an arrival leaves it, and the next
// bump that is not a lift's clears it (service's bumpEpochRaw); v185's text
// said the arrival clears it. Down puts v185's text back (comments.sql). A
// comment is no post-condition, so it has no verify (v188Verify's reason).
// PIN: TestV208_UpAndDown

// v208LiftedAtComment is bins.lifted_at's comment from v208.
const v208LiftedAtComment = `COMMENT ON COLUMN bins.lifted_at IS 'When a streamed carrier''s generation ` +
	`ended at a lift (v151): set with the bump in the lift''s UPDATE. An arrival leaves it; the next bump ` +
	`that is not a lift''s clears it (v208). A late window starting at or after it is not the lifted ` +
	`carrier''s (refused as after_lift).'`

// v208Up is migration 208's apply function.
func v208Up(tx *sql.Tx) error {
	return migrationExec(tx, "v208", v208LiftedAtComment)
}

// v208Down puts back bins.lifted_at's comment as v185 wrote it.
func v208Down(tx *sql.Tx) error {
	c, err := v185Comment("COMMENT ON COLUMN bins.lifted_at IS ")
	if err != nil {
		return fmt.Errorf("v208 down: %w", err)
	}
	return migrationExec(tx, "v208 down", c)
}
