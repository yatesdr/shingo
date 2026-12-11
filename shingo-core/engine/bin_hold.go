package engine

// bin_hold.go — the bin hold's timer. A hold lock past its loader's dwell is
// expired: the loop unlocks it, so the cart is sourceable again without the
// operator's push. One minute, the keeper's cadence - a dwell is minutes, and
// an expired hold sitting a few extra seconds is nothing.
//
// ONLY hold locks (locked_by 'hold') are touched: a lock a person placed by
// hand stays until they clear it, however old it gets.

import (
	"time"

	"shingo/protocol/clock"
	"shingocore/store/bins"
)

const binHoldTickInterval = 60 * time.Second

// binHoldLoop unlocks expired hold locks every minute until the engine stops.
func (e *Engine) binHoldLoop() {
	ticker := clock.Default().NewTicker(binHoldTickInterval)
	defer ticker.Stop()
	for {
		select {
		case <-e.stopChan:
			return
		case <-ticker.C():
			e.unlockExpiredHolds()
		}
	}
}

// unlockExpiredHolds unlocks every hold lock past its loader's dwell. A read
// or unlock failure is logged and the rest still tried: one stuck bin must
// not hold the whole plant's expired holds.
func (e *Engine) unlockExpiredHolds() {
	ids, err := bins.ExpiredHoldLocks(e.db.DB)
	if err != nil {
		e.dbg("bin hold: expired locks: %v", err)
		return
	}
	for _, id := range ids {
		if err := bins.UnlockHold(e.db.DB, id); err != nil {
			e.logFn("bin hold: %d expired but the unlock failed: %v", id, err)
			continue
		}
		e.logFn("bin hold: %d's dwell expired - unlocked", id)
	}
}
