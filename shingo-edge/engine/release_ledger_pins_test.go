package engine

import (
	"fmt"
	"testing"

	"shingo/protocol"
	"shingo/protocol/testutil"
)

// release_ledger_pins_test.go — the ledger commits with its effect.
//
// A crash between a release's effect and the ledger row that records it is
// stood in for by a trigger that aborts the ledger insert. If the two commit
// separately, the effect survives with no record, and the retry the operator
// makes applies it again. If they commit together, the crash leaves neither,
// and the retry applies it once.

// crashLedger arms a trigger that fails the ledger insert of one kind, as a
// process dying between the effect and its record would.
func crashLedger(kind string) func(h *relHarness) {
	return func(h *relHarness) {
		_, err := h.db.Exec(fmt.Sprintf(`CREATE TRIGGER crash_ledger BEFORE INSERT ON release_paperwork
			WHEN NEW.kind = '%s' BEGIN SELECT RAISE(ABORT, 'crash before the ledger row'); END`, kind))
		testutil.MustNoErr(h.t, err, "arm the crash")
	}
}

// crashThenRetry is the operator's release, crashed, then retried once the
// Edge is back: if the first attempt's envelope went out, Core refuses it (a
// manifest sync it could not make) and the leg is staged again; the trigger is
// gone (the restart); the operator
// presses RELEASE again with the same quantities.
func crashThenRetry(leg string, disp ReleaseDisposition) func(h *relHarness) error {
	return func(h *relHarness) error {
		_ = h.eng.ReleaseOrderWithLineside(h.leg(leg), disp)
		if h.order(leg).Status == protocol.StatusInTransit {
			h.coreRefuses(leg, "manifest_sync_failed")
		}
		_, err := h.db.Exec(`DROP TRIGGER crash_ledger`)
		testutil.MustNoErr(h.t, err, "restart")
		return h.eng.ReleaseOrderWithLineside(h.leg(leg), disp)
	}
}

func TestReleaseLedgerPins(t *testing.T) {
	t.Parallel()
	twoRobotConsume := pairSpec{mode: protocol.SwapModeTwoRobot, role: protocol.ClaimRoleConsume}
	twoRobot := pairSpec{mode: protocol.SwapModeTwoRobot}
	S, D := protocol.StatusStaged, protocol.StatusDispatched
	runRelCells(t, []relCell{
		// PULL PARTS 5: the pile gains 5 once, and the log carries one capture
		// of 5, however the first attempt died. That release is remembered, so
		// the second press is answered with it and sends it.
		{name: "ledger/capture crashes before its record, then the release is retried",
			want: "hold:pressed | evac=in_transit supply=dispatched | rel=evac | ingest=0 capred=-5 | pile=5",
			build: func(h *relHarness) {
				pairAt(twoRobotConsume, "evac", S, "supply", D)(h)
				crashLedger("capture")(h)
			},
			act:   crashThenRetry("evac", dispPull(5)),
			probe: func(h *relHarness) []string { return []string{fmt.Sprintf("pile=%d", h.pile(fxPart))} }},
		// The produce bin's ingest: shipped once, by the attempt that recorded
		// it; the crashed attempt ships nothing and releases nothing.
		{name: "ledger/ingest crashes before its record, then the release is retried",
			want: "ok | evac=in_transit supply=dispatched | rel=evac | ingest=1 capred=0 | uop=0",
			build: func(h *relHarness) {
				pairAt(twoRobot, "evac", S, "supply", D)(h)
				crashLedger("ingest")(h)
			},
			act: crashThenRetry("evac", dispEmpty), probe: probes(pUOP)},
	})
}

// TestCapture_TheRowNamesTheBinTheReleaseWorkedOut: a PULL PARTS that knows its
// bin sends Core no count, for the capture row takes the parts off that bin. So
// the row names it: Core's bin at the position where the seat binds none (its
// landing not here yet, or refused) or another. The parts used to stay on the
// bin and stand at lineside too. With no bin known the row names none and the
// release carries the count, 0. The row's seat after it stays the seat's own,
// which is all an older Core reads: it does with the row what it did.
func TestCapture_TheRowNamesTheBinTheReleaseWorkedOut(t *testing.T) {
	t.Parallel()
	seatBinds := func(cart *int64, b func(h *relHarness)) func(h *relHarness) {
		return func(h *relHarness) {
			b(h)
			testutil.MustNoErr(h.t, seatCart(h.db, h.nodeID, cart), "the seat's cart")
		}
	}
	coreHolds := func(h *relHarness) { consumeSwap(h); h.binAtPress(fxCount) }
	bin, other := int64(fxBin), int64(fxBin+1)
	// charges is each capture row: its parts, the bin it names, the seat's cart
	// after it.
	charges := func(h *relHarness) []string {
		var rows string
		testutil.MustNoErr(h.t, h.db.QueryRow(`SELECT COALESCE(group_concat(json_extract(body, '$.parts') || ' off ' ||
			COALESCE(json_extract(body, '$.cart'), 'no bin') || ', the seat ' || COALESCE(json_extract(body, '$.after.cart'), 'none')), '-')
			FROM station_log WHERE kind = 'capture' AND era > 0`).Scan(&rows), "the capture rows")
		return []string{rows}
	}
	off := func(from, seat string) string { return "5 off " + from + ", the seat " + seat }
	mine, others := fmt.Sprint(fxBin), fmt.Sprint(fxBin+1)
	var cells []relCell
	for _, c := range []struct {
		name, count, row string
		capred           int
		build            func(h *relHarness)
	}{
		{"the seat binds it", "nil", off(mine, mine), -5, seatBinds(&bin, coreHolds)},
		{"the seat binds none", "nil", off(mine, "none"), -5, seatBinds(nil, coreHolds)},
		{"the seat binds another", "nil", off(mine, others), -5, seatBinds(&other, coreHolds)},
		{"no bin known", "0", off("no bin", "none"), 0, seatBinds(nil, consumeSwap)},
	} {
		cells = append(cells, relCell{name: "capture/" + c.name,
			want: fmt.Sprintf("ok | swap=in_transit | rel=swap | ingest=0 capred=%d | pile=5 | %s | env:swap uop=%s kind=pull_parts",
				c.capred, c.row, c.count),
			build: c.build, act: orderClick("swap", dispPull(5)), probe: probes(pPile, charges, pEnv)})
	}
	runRelCells(t, cells)
}
