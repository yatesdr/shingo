package engine

import (
	"strings"
	"testing"
	"time"

	"shingo/protocol"
	"shingo/protocol/testutil"
	"shingoedge/domain"
	"shingoedge/orders"
	"shingoedge/store"
	"shingoedge/store/processes"
)

// keep_staged_decide_test.go: the keep-staged keeper's hold: which keeper an
// order's end holds, and who restarts it.

// TestKeeperOf_TheSpotsOrdersAreKeepStagedsAndTheRestTheLines: an order's
// end holds the keeper it was for (orders.Manager.KeeperOf): keep-staged for
// a refill of the spot the line keeps or a return from it, auto-reorder for
// the line's own orders and for an order with no position.
func TestKeeperOf_TheSpotsOrdersAreKeepStagedsAndTheRestTheLines(t *testing.T) {
	t.Parallel()
	eng, _, nodeID := keeperCell(t)
	for _, tc := range []struct {
		name  string
		order domain.Order
		want  domain.Keeper
	}{
		{"a refill of the spot", domain.Order{OrderType: protocol.OrderTypeRetrieve, SourceNode: ksMarket,
			DeliveryNode: ksSpot, ProcessNodeID: &nodeID}, domain.KeeperKeepStaged},
		{"a return from the spot", domain.Order{OrderType: protocol.OrderTypeMove, SourceNode: ksSpot,
			DeliveryNode: ksMarket, ProcessNodeID: &nodeID}, domain.KeeperKeepStaged},
		{"the line's own delivery", domain.Order{OrderType: protocol.OrderTypeRetrieve, SourceNode: ksMarket,
			DeliveryNode: ksLine, ProcessNodeID: &nodeID}, domain.KeeperAutoReorder},
		{"the line's swap", domain.Order{OrderType: protocol.OrderTypeComplex, DeliveryNode: ksLine,
			ProcessNodeID: &nodeID}, domain.KeeperAutoReorder},
		{"no position", domain.Order{OrderType: protocol.OrderTypeRetrieve, SourceNode: ksMarket,
			DeliveryNode: ksSpot}, domain.KeeperAutoReorder},
	} {
		if got := eng.keeperOf(&tc.order); got != tc.want {
			t.Errorf("%s: keeper %q, want %q", tc.name, got, tc.want)
		}
	}
}

// The board's RESUME, end to end: a person's cancel holds the keeper, RESUME
// restarts it and asks for the spot at once, and nothing is sent to the line.
func TestKeepStagedKeeper_ResumeRefillsWithoutASwap(t *testing.T) {
	t.Parallel()
	eng, db, nodeID := keeperCell(t)
	endedRefill(t, eng, endByPerson)
	if asks := sweeps(t, eng, 1); len(asks) != 0 {
		t.Fatalf("asked %+v while held, want nothing", asks)
	}
	testutil.MustNoErr(t, eng.RestartKeeper(nodeID, domain.KeeperKeepStaged), "resume")
	if asks := takeSpareAsks(t, eng, protocol.SpareKeepResponse{}); len(asks) != 1 || !asks[0].Fill {
		t.Fatalf("RESUME asked %+v, want one refill of the spot", asks)
	}
	if got := ordersSent(t, db, nodeID); len(got) != 0 {
		t.Errorf("RESUME sent %v to the line; it must only ask for the spot", got)
	}
	if w := eng.KeepStagedNote(ksLine); w.Note != "" {
		t.Errorf("board note = %q after RESUME, want it cleared", w.Note)
	}
	if err := eng.RestartKeeper(nodeID+999, domain.KeeperKeepStaged); err == nil {
		t.Error("RESUME on an unknown node succeeded")
	}
}

// TestRestartKeeper_TheTileRestartsOneKeeper: a held keeper's chip tapped is a
// person restarting that keeper alone. Auto-reorder's restart ends its hold,
// a person's included, and stamps the restart; keep-staged's hold stands, and
// nothing is sent. A keeper the Edge does not have is refused, and so is
// keep-staged at a position that keeps no spot.
func TestRestartKeeper_TheTileRestartsOneKeeper(t *testing.T) {
	t.Parallel()
	eng, db, nodeID := keeperCell(t)
	endedRefill(t, eng, endByPerson)
	holdAt(t, eng, nodeID, domain.KeeperAutoReorder, domain.HoldPerson, time.Now().Add(-time.Minute), "Pat")
	testutil.MustNoErr(t, eng.RestartKeeper(nodeID, domain.KeeperAutoReorder), "the auto-reorder chip")
	ks, ar := keptSpotHeld(t, db, nodeID)
	if ar.Held != domain.HoldNone || ar.RestartedAt.IsZero() {
		t.Errorf("after the tile's restart auto-reorder holds %q (restart %v), want running and stamped", ar.Held, ar.RestartedAt)
	}
	if ks.Held != domain.HoldPerson {
		t.Errorf("the auto-reorder restart left keep-staged %q, want the person's hold: one keeper at a time", ks.Held)
	}
	if asks, sent := spareAsks(t, eng), ordersSent(t, db, nodeID); len(asks) != 0 || len(sent) != 0 {
		t.Errorf("the auto-reorder restart asked %+v and sent %v, want nothing", asks, sent)
	}
	if err := eng.RestartKeeper(nodeID, "snoozer"); err == nil {
		t.Error("a restart of a keeper the Edge does not have answered ok")
	}
	_, err := db.DB.Exec(`UPDATE style_node_claims SET keep_staged_node = '' WHERE id = ?`, keeperClaimByID(t, db, nodeID).ID)
	testutil.MustNoErr(t, err, "the claim keeps no spot")
	if err := eng.RestartKeeper(nodeID, domain.KeeperKeepStaged); err == nil {
		t.Error("keep-staged restarted at a position that keeps no spot")
	}
}

// End to end: a refill a person cancelled is not asked for again by any sweep and
// the board says the keeper is stopped, offering the restart; REQUEST restarts it.
// The REQUEST itself asks only for the line; the sweep after it asks for the spot.
func TestKeepStagedKeeper_CancelPausesAndRequestResumes(t *testing.T) {
	t.Parallel()
	eng, _, nodeID := keeperCell(t)
	endedRefill(t, eng, endByPerson)
	if asks := sweeps(t, eng, 3); len(asks) != 0 {
		t.Fatalf("asked %+v after a cancel, want nothing", asks)
	}
	if w := eng.KeepStagedNote(ksLine); !strings.Contains(w.Note, "stopped here by Pat") || w.Hold != domain.HoldPerson {
		t.Fatalf("board word = %+v, want it to say Pat stopped the keeper", w)
	}
	_, err := eng.RequestNodeMaterial(nodeID, 1)
	testutil.MustNoErr(t, err, "REQUEST")
	if asks := spareAsks(t, eng); len(asks) != 0 {
		t.Fatalf("REQUEST asked %+v for the spot, want nothing: a request asks only for the line", asks)
	}
	eng.sweepCellLevels()
	if asks := takeSpareAsks(t, eng, protocol.SpareKeepResponse{}); len(asks) != 1 || !asks[0].Fill {
		t.Errorf("the sweep after REQUEST asked %+v, want one refill", asks)
	}
	if w := eng.KeepStagedNote(ksLine); w.Hold != domain.HoldNone || w.Note != "" {
		t.Errorf("board word = %+v after REQUEST, want the hold gone", w)
	}
}

// keptSpotHeld is the keep-staged keeper's row at the position, and its
// auto-reorder's, as the keeper and the sweep read them.
func keptSpotHeld(t *testing.T, db *store.DB, nodeID int64) (keepStaged, autoReorder domain.KeeperState) {
	t.Helper()
	st, _, err := processes.KeepStagedState(db.DB, nodeID)
	testutil.MustNoErr(t, err, "the keep-staged row")
	rt, err := db.GetProcessNodeRuntime(nodeID)
	testutil.MustNoErr(t, err, "runtime")
	return st, rt.AutoReorder
}

// A PERSON'S CANCEL OF A SPARE'S REFILL HOLDS ONLY KEEP-STAGED, AND ONE REQUEST
// RESTARTS IT. The refill is the keep-staged keeper's order (KeeperOf), so the
// cancel holds that keeper as a person's (orders.Manager.CancelOrderByPerson),
// written before the end runs the keeper, and leaves the line's auto-reorder
// running. The line's REQUEST then restarts the keeper (restartAtRequest).
//
// Scar: the cancel paused the line's auto-reorder too, so stopping a spare's
// refill stopped the line asking for its own material.
func TestKeepStagedKeeper_APersonsCancelOfARefillHoldsOnlyKeepStaged(t *testing.T) {
	t.Parallel()
	eng, db, nodeID := keeperCell(t)
	refill := ksRefill(t, eng)
	testutil.MustNoErr(t, eng.orderMgr.CancelOrderByPerson(refill.ID, "Pat"), "a person cancels the refill")
	testutil.MustNoErr(t, eng.orderMgr.ApplyCoreWord(refill.UUID, orders.CoreWord{Status: protocol.StatusCancelled, Version: 2}),
		"Core's word on it")
	if asks := sweeps(t, eng, 3); len(asks) != 0 {
		t.Errorf("asked %+v after the cancel, want nothing", asks)
	}
	ks, ar := keptSpotHeld(t, db, nodeID)
	if want := "cancelled order " + itoa(refill.ID); ks.Held != domain.HoldPerson || ks.By != "Pat" || ks.Why != want {
		t.Errorf("after the refill's cancel keep-staged holds %+v, want a person's by Pat (%q)", ks, want)
	}
	if ar.Held != domain.HoldNone {
		t.Errorf("after the refill's cancel the line's auto-reorder holds %q, want nothing: the refill was keep-staged's", ar.Held)
	}

	_, err := eng.RequestNodeMaterial(nodeID, 1)
	testutil.MustNoErr(t, err, "REQUEST")
	if ks, _ := keptSpotHeld(t, db, nodeID); ks.Held != domain.HoldNone {
		t.Errorf("after REQUEST keep-staged holds %q, want nothing", ks.Held)
	}
}

// THE SWEEP'S OWN ASK RESTARTS NOTHING. The line's request door restarts the
// keepers only at a person's REQUEST (restartAtRequest): an automatic ask is
// no person's word, so a held keep-staged keeper and a held auto-reorder stay
// held after it.
func TestKeepStagedKeeper_AutoReordersOwnAskRestartsNothing(t *testing.T) {
	t.Parallel()
	eng, db, nodeID := keeperCell(t)
	endedRefill(t, eng, endByPerson)
	if ks, _ := keptSpotHeld(t, db, nodeID); ks.Held != domain.HoldPerson {
		t.Fatalf("fixture: the cancelled refill holds keep-staged %q, want a person's", ks.Held)
	}
	holdAt(t, eng, nodeID, domain.KeeperAutoReorder, domain.HoldRetry, time.Now().Add(-time.Hour), "a retry run out")

	_, err := eng.requestNodeMaterialFor(nodeID, 1, protocol.EpisodeTriggerAutoreorder)
	testutil.MustNoErr(t, err, "the sweep's ask")
	ks, ar := keptSpotHeld(t, db, nodeID)
	if ks.Held != domain.HoldPerson {
		t.Errorf("after the sweep's ask keep-staged holds %q, want the person's hold as it was", ks.Held)
	}
	if ar.Held != domain.HoldRetry || !ar.RestartedAt.IsZero() {
		t.Errorf("the sweep's ask restarted the line's auto-reorder (hold %q, restart %v); it is not a person's",
			ar.Held, ar.RestartedAt)
	}
}
