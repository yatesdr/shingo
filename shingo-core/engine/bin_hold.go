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

// unlockExpiredHolds unlocks every hold lock past its loader's dwell and
// announces each unlock (HoldUnlockedEvent). A read or unlock failure is
// logged and the rest still tried: one stuck bin must not hold the whole
// plant's expired holds.
func (e *Engine) unlockExpiredHolds() {
	ids, err := bins.ExpiredHoldLocks(e.db.DB)
	if err != nil {
		e.dbg("bin hold: expired locks: %v", err)
		return
	}
	for _, id := range ids {
		released, err := bins.UnlockHold(e.db.DB, id)
		if err != nil {
			e.logFn("bin hold: %d expired but the unlock failed: %v", id, err)
			continue
		}
		if released == nil {
			continue // pushed between the read and the unlock: already announced
		}
		e.Events.Emit(HoldUnlockedEvent(*released, ""))
		e.logFn("bin hold: %d's dwell expired - unlocked", id)
	}
}

// emitHoldsReleased announces the bins a loader save's hold toggle-off
// unlocked (service.LoaderService.SetHoldsReleasedFunc).
func (e *Engine) emitHoldsReleased(released []bins.HoldRelease) {
	for _, r := range released {
		e.Events.Emit(HoldUnlockedEvent(r, ""))
	}
}

// HoldUnlockedEvent is the bin-update event for a bin whose hold lock came off
// (a PUSH, the dwell, the toggle-off), actor "" when no one asked. It wakes the
// fulfillment scanner, so a line waiting for the cart need not wait for the
// periodic pass, and the bins feed, so the station's tile stops showing the
// hold. PIN: TestBinHold_TheRideThroughTheDoors
func HoldUnlockedEvent(r bins.HoldRelease, actor string) Event {
	return Event{Type: EventBinUpdated, Payload: BinUpdatedEvent{
		BinID: r.BinID, NodeID: r.NodeID, Action: BinActionUnlocked, PayloadCode: r.PayloadCode, Actor: actor,
	}}
}
