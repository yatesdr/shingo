//go:build sim

package engine

import (
	"database/sql"

	"shingoedge/store"
	"shingoedge/store/processes"
)

// SimMachineReady reports whether a process's machine can cycle now, for the
// fake PLC's readiness gate (makeReadinessGate, its one caller), which ticks a
// counter only when it can. Every active non-loader node needs a bound carrier
// and a consume seat parts in it, unless the seat's own part has a lineside
// pile; a produce carrier stops at its pack, read from the payload catalog
// (store.ClaimCapacitySQL). Retired claims and parked A/B sides do not gate.
// overrun (simwarlink.FakeClient.Overrun) drops the two produce stops (no
// carrier, a full one) and nothing else. Errors fail open: a rig that stops
// swapping is worse than one that swaps a carrier early. The sim operator's
// release gate is binNotDone.
// PIN: TestSimMachineReady_FailsOpen, TestSimMachineReady_OverrunStillStopsAStarvedInput
func SimMachineReady(db *sql.DB, processID, styleID int64, overrun bool) bool {
	rows, err := db.Query(`
		SELECT c.role, c.swap_mode, `+store.ClaimCapacitySQL("c")+`, r.active_bin_id, r.remaining_uop_cached, r.active_pull,
			EXISTS (SELECT 1 FROM node_lineside_bucket b WHERE b.node_id = pn.id
				AND b.payload_code = c.payload_code AND b.state = 'active' AND b.qty > 0)
		FROM process_nodes pn
		JOIN style_node_claims c ON c.style_id = ? AND c.core_node_name = pn.core_node_name
			AND c.retired_at IS NULL
		JOIN process_node_runtime_states r ON r.process_node_id = pn.id
		WHERE pn.process_id = ?`, styleID, processID)
	if err != nil {
		return true
	}
	defer rows.Close()

	for rows.Next() {
		var role string
		var uopCap, remainingUOP int
		var activeBinID sql.NullInt64
		var activePull, onPile bool
		// Scanned into a claim rather than a bare string so the loader question
		// is asked by name, the same way every other reader asks it. SwapMode is
		// a sql.Scanner, so this costs nothing at the scan.
		var claim processes.NodeClaim
		if err := rows.Scan(&role, &claim.SwapMode, &uopCap, &activeBinID, &remainingUOP, &activePull, &onPile); err != nil {
			return true
		}
		// Loader windows are operator-managed, not PLC-ticked.
		if claim.IsLoaderNode() {
			continue
		}
		// Parked A/B side (active_pull=false): the line isn't filling or draining
		// it right now, so its fill level does not gate the cell — the active
		// partner does. It may legitimately sit full while parked, awaiting its
		// swap-out. The bound-bin checks below only apply to nodes the line is
		// actually working.
		if !activePull {
			continue
		}
		// A consume seat runs on its pile through the exchange: the operator
		// pulled the old bin's last parts lineside, and a tick drains the pile
		// first (drainLinesideFirst). Only the seat's own part's pile counts.
		// PIN: TestSimMachineReady_ConsumeAtZeroRunsOnThePile, TestSimMachineReady_AnotherPartsPileDoesNotFeedTheSeat
		empty := !activeBinID.Valid || activeBinID.Int64 == 0
		if role == "consume" && (empty || remainingUOP <= 0) && onPile {
			continue
		}
		// An overrun cell strokes whatever its output seat holds: full, past
		// full, or nothing.
		if role == "produce" && overrun {
			continue
		}
		// Every active non-loader node needs a bound carrier.
		if empty {
			return false // nothing on the position
		}
		// Consume nodes need UOP > 0 — a real cell cannot cycle an empty input,
		// so the counter must stop rather than drive the count negative.
		if role == "consume" && remainingUOP <= 0 {
			return false // starved
		}
		// Produce nodes must stop when the output carrier is full — a real machine
		// cannot cycle into a full bin. The relief swap (or an A/B flip) carries it
		// out and binds an empty, then the gate reopens. Without this the count
		// drives past capacity. A/B headroom comes from the parked partner, which
		// is skipped above and becomes active on the flip.
		if role == "produce" && uopCap > 0 && remainingUOP >= uopCap {
			return false // output full
		}
	}
	return true
}
