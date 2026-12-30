package store

import (
	"database/sql"
	"fmt"
)

// v218 corrects orders.recovers_order_id's comment: v185's text says it is set
// only on a return for a bin a cancel left on a robot's deck, and its writers
// (dispatch.Need.Recovers) also set it on a cancelled or failed order's
// set-down return (engine's set-down return) and on the bins page's Return,
// to the bin's last order once that order is over (RecoverCarriedBin). Down
// puts v185's text back (comments.sql). A comment is no post-condition, so it
// has no verify (v188Verify's reason).
// PIN: TestV218_UpAndDown

// v218RecoversOrderIDComment is orders.recovers_order_id's comment from v218.
const v218RecoversOrderIDComment = `COMMENT ON COLUMN orders.recovers_order_id IS 'The order whose bin this ` +
	`Core-minted return takes home (v140): a cancelled or failed order whose bin was left on a robot''s deck ` +
	`or set down short of its last drop, or, on the bins page''s Return, the bin''s last order once that ` +
	`order is over. Written once, at issue; NULL on every other order.'`

// v218Up is migration 218's apply function.
func v218Up(tx *sql.Tx) error {
	return migrationExec(tx, "v218", v218RecoversOrderIDComment)
}

// v218Down puts back orders.recovers_order_id's comment as v185 wrote it.
func v218Down(tx *sql.Tx) error {
	c, err := v185Comment("COMMENT ON COLUMN orders.recovers_order_id IS ")
	if err != nil {
		return fmt.Errorf("v218 down: %w", err)
	}
	return migrationExec(tx, "v218 down", c)
}
