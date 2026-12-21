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

// keep_staged_decide_test.go — THE decision for a keep-staged spot
// (decideSpot), pure, and the keeper's hold: which keeper an order's end
// holds, and who restarts it.

func decideClaim() *processes.NodeClaim {
	return &processes.NodeClaim{CoreNodeName: "LINE", KeepStagedNode: "SPOT", InboundSource: "SRC",
		PayloadCode: "PART", Role: protocol.ClaimRoleConsume}
}

func TestDecideSpot_TheRule(t *testing.T) {
	t.Parallel()
	right := spotRead{known: true, occupied: true, payload: "PART", binID: 6}
	wrong := spotRead{known: true, occupied: true, payload: "OTHER", binID: 7, binLabel: "BIN-7"}
	unlabelled := spotRead{known: true, occupied: true, payload: "OTHER", binID: 9}
	bare := spotRead{known: true}
	person := domain.KeeperHeld{Hold: domain.HoldPerson, Sentence: "Keep-staged was stopped here by Pat"}
	retry := domain.KeeperHeld{Hold: domain.HoldRetry, Sentence: "Keep-staged waits ten minutes"}
	failed := &domain.Order{ID: 41, Status: protocol.StatusFailed}
	cases := []struct {
		name        string
		unkept      bool // no claim keeps the spot any more
		f           spotFacts
		wantRefills int
		wantHome    int64
		wantNote    string
	}{
		{"idle, spare standing: nothing", false, spotFacts{read: right}, 0, 0, ""},
		{"idle, bare: one", false, spotFacts{read: bare}, 1, 0, ""},
		{"bare, one coming: nothing more, never two in flight", false, spotFacts{read: bare, coming: 1}, 0, 0, ""},
		{"wrong spare: taken home, and nothing comes while it stands", false, spotFacts{read: wrong}, 0, 7, ""},
		{"an empty on a consume spot is wrong: the same", false,
			spotFacts{read: spotRead{known: true, occupied: true, binID: 8}}, 0, 8, ""},
		{"wrong spare already going: nothing more", false, spotFacts{read: wrong, leaving: true}, 0, 0, ""},
		{"right spare going: nothing ahead of its lift", false, spotFacts{read: right, leaving: true}, 0, 0, ""},
		{"wrong spare Core does not name: it stays, and the board says to move it", false,
			spotFacts{read: spotRead{known: true, occupied: true, payload: "OTHER"}}, 0, 0, "Move it by hand"},
		{"wrong spare Core did not take: it stays, and the board says to move it", false,
			spotFacts{read: wrong, refused: failed}, 0, 0, "order 41 failed"},
		{"a leg on its way to the spot or holding a bin there: a wrong spare stays", false,
			spotFacts{read: wrong, drops: true}, 0, 0, "still bringing a bin"},
		{"the line's swap queued to set down there: a wrong spare still goes home", false,
			spotFacts{read: wrong, queued: true}, 0, 7, ""},
		{"the line's swap queued to set down there: nothing comes onto the bare spot", false,
			spotFacts{read: bare, queued: true}, 0, 0, "still bringing a bin"},
		{"a leg on its way beside a queued one: a wrong spare stays", false,
			spotFacts{read: wrong, drops: true, queued: true}, 0, 0, "still bringing a bin"},
		{"stopped by a person: a wrong spare stays", false, spotFacts{read: wrong, held: person}, 0, 0, "stopped here"},
		{"stopped by a person: nothing comes", false, spotFacts{read: bare, held: person}, 0, 0, "stopped here"},
		{"stopped by a person, the line's swap queued behind a wrong spare: it stays, and the board names it", false,
			spotFacts{read: wrong, held: person, queued: true}, 0, 0,
			"Keep-staged is stopped and bin BIN-7 blocks SPOT. Move it, or restart keep-staged."},
		{"stopped by a person, the swap queued behind a bin with no label: named by Core's id", false,
			spotFacts{read: unlabelled, held: person, queued: true}, 0, 0,
			"Keep-staged is stopped and bin 9 blocks SPOT. Move it, or restart keep-staged."},
		{"stopped by a person, a leg on its way too: the stop's own sentence", false,
			spotFacts{read: wrong, held: person, queued: true, drops: true}, 0, 0, "stopped here"},
		{"stopped by a person, the swap queued at a bare spot: the stop's own sentence", false,
			spotFacts{read: bare, held: person, queued: true}, 0, 0, "stopped here"},
		{"stopped by a person, the swap queued behind a bin Core did not take: the stop's own sentence", false,
			spotFacts{read: wrong, held: person, queued: true, refused: failed}, 0, 0, "stopped here"},
		{"stopped by a person, the swap queued behind a bin already going: the stop's own sentence", false,
			spotFacts{read: wrong, held: person, queued: true, leaving: true}, 0, 0, "stopped here"},
		{"held for a retry: a wrong spare still goes home", false, spotFacts{read: wrong, held: retry}, 0, 7, ""},
		{"held for a retry: nothing comes", false, spotFacts{read: bare, held: retry}, 0, 0, "ten minutes"},
		{"kept by no claim: what stands there goes home", true, spotFacts{read: right}, 0, 6, ""},
		{"kept by no claim, bare: nothing", true, spotFacts{read: bare}, 0, 0, ""},
		{"kept by no claim, stopped by a person: it stays", true, spotFacts{read: wrong, held: person}, 0, 0, "stopped here"},
		{"kept by no claim, the line's swap queued there: what stands there goes home", true,
			spotFacts{read: right, queued: true}, 0, 6, ""},
		{"unknown spot: nothing", false, spotFacts{}, 0, 0, ""},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			t.Parallel()
			claim := decideClaim()
			if c.unkept {
				claim = nil
			}
			plan, note := decideSpot("SPOT", claim, c.f)
			if plan.refills != c.wantRefills || plan.home != c.wantHome {
				t.Errorf("plan = %+v, want refills=%d home=%d", plan, c.wantRefills, c.wantHome)
			}
			if (c.wantNote == "") != (note == "") || !strings.Contains(note, c.wantNote) {
				t.Errorf("note = %q, want one containing %q", note, c.wantNote)
			}
		})
	}
}

// TestLegAtSpot: what one live leg's steps and status say about the spot.
// Only a leg Core holds queued whose first act there is a set-down leaves the
// standing bin to the keeper (queued); one past Core's queue is waited for
// (drops), and so is one holding a bin there or lifting there before it sets
// down, in any status: its plan may name the bin standing there.
func TestLegAtSpot(t *testing.T) {
	t.Parallel()
	step := func(a, n string) protocol.ComplexOrderStep { return protocol.ComplexOrderStep{Action: a, Node: n} }
	stages := []protocol.ComplexOrderStep{step(protocol.ActionPickup, "MKT"), step(protocol.ActionDropoff, "SPOT"),
		step(protocol.ActionPickup, "SPOT"), step(protocol.ActionDropoff, "LINE")}
	liftsFirst := []protocol.ComplexOrderStep{step(protocol.ActionPickup, "SPOT"), step(protocol.ActionDropoff, "LINE"),
		step(protocol.ActionPickup, "LINE"), step(protocol.ActionDropoff, "SPOT")}
	holds := []protocol.ComplexOrderStep{step(protocol.ActionPickup, "SPOT"), step(protocol.ActionWait, "SPOT"),
		step(protocol.ActionDropoff, "LINE")}
	lifts := []protocol.ComplexOrderStep{step(protocol.ActionPickup, "SPOT"), step(protocol.ActionDropoff, "LINE")}
	elsewhere := []protocol.ComplexOrderStep{step(protocol.ActionPickup, "MKT"), step(protocol.ActionDropoff, "LINE")}
	for _, c := range []struct {
		name               string
		steps              []protocol.ComplexOrderStep
		status             protocol.Status
		wantDrops, wantQue bool
	}{
		{"staging there, queued at Core", stages, protocol.StatusQueued, false, true},
		{"staging there, not yet queued", stages, protocol.StatusAcknowledged, true, false},
		{"staging there, on its way", stages, protocol.StatusDispatched, true, false},
		{"staging there, set down", stages, protocol.StatusStaged, true, false},
		{"staging there, collected again", stages, protocol.StatusInTransit, true, false},
		{"lifting there before setting down, queued", liftsFirst, protocol.StatusQueued, true, false},
		{"holding a bin there, queued", holds, protocol.StatusQueued, true, false},
		{"holding a bin there, staged", holds, protocol.StatusStaged, true, false},
		{"only lifting there, queued", lifts, protocol.StatusQueued, false, false},
		{"only lifting there, on its way", lifts, protocol.StatusDispatched, false, false},
		{"not at the spot", elsewhere, protocol.StatusQueued, false, false},
	} {
		if d, q := legAtSpot(c.status, c.steps, "SPOT"); d != c.wantDrops || q != c.wantQue {
			t.Errorf("%s: drops=%v queued=%v, want drops=%v queued=%v", c.name, d, q, c.wantDrops, c.wantQue)
		}
	}
}

// What is coming counts only for the claim's part and role: a refill for the
// outgoing style does not stand in for this one's.
func TestDecideSpot_CountsOnlyThisPart(t *testing.T) {
	t.Parallel()
	c := decideClaim()
	pn := int64(1)
	rows := []domain.Order{
		{ID: 1, OrderType: protocol.OrderTypeRetrieve, Status: protocol.StatusQueued, DeliveryNode: "SPOT",
			SourceNode: "SRC", PayloadCode: "PART-OLD", ProcessNodeID: &pn},
	}
	if got := spotComing(rows, c, nil); got != 0 {
		t.Fatalf("coming = %d with only another part's refill on its way, want 0", got)
	}
	plan, _ := decideSpot("SPOT", c, spotFacts{read: spotRead{known: true}, coming: spotComing(rows, c, nil)})
	if plan.refills != 1 {
		t.Fatalf("refills = %d, want 1: another part's refill does not fill this spot", plan.refills)
	}
}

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
// restarts it and refills the spot at once, and nothing is sent to the line
// (no swap legs).
func TestKeepStagedKeeper_ResumeRefillsWithoutASwap(t *testing.T) {
	t.Parallel()
	eng, db, nodeID := keeperCell(t)
	endedRefill(t, eng, db, nodeID, endByPerson)
	eng.sweepCellLevels()
	if got := readSpotOrders(t, db, nodeID); got.refills != 0 {
		t.Fatalf("refills = %d while held, want 0", got.refills)
	}
	testutil.MustNoErr(t, eng.RestartKeeper(nodeID, domain.KeeperKeepStaged), "resume")
	if got := readSpotOrders(t, db, nodeID); got.refills != 1 {
		t.Fatalf("refills = %d after RESUME, want 1", got.refills)
	}
	rows, rerr := db.ListActiveOrdersByProcessNode(nodeID)
	testutil.MustNoErr(t, rerr, "rows")
	for _, o := range rows {
		if o.DeliveryNode == ksLine || o.OrderType == protocol.OrderTypeComplex {
			t.Errorf("RESUME sent order %d (%s to %s) to the line; it must only refill the spot", o.ID, o.OrderType, o.DeliveryNode)
		}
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
	endedRefill(t, eng, db, nodeID, endByPerson)
	holdAt(t, eng, nodeID, domain.KeeperAutoReorder, domain.HoldPerson, time.Now().Add(-time.Minute), "Pat")
	live := func() int {
		rows, err := db.ListActiveOrdersByProcessNode(nodeID)
		testutil.MustNoErr(t, err, "the position's live orders")
		return len(rows)
	}
	before := live()

	testutil.MustNoErr(t, eng.RestartKeeper(nodeID, domain.KeeperAutoReorder), "the auto-reorder chip")
	ks, ar := keptSpotHeld(t, db, nodeID)
	if ar.Held != domain.HoldNone || ar.RestartedAt.IsZero() {
		t.Errorf("after the tile's restart auto-reorder holds %q (restart %v), want running and stamped", ar.Held, ar.RestartedAt)
	}
	if ks.Held != domain.HoldPerson {
		t.Errorf("the auto-reorder restart left keep-staged %q, want the person's hold: one keeper at a time", ks.Held)
	}
	if got := live(); got != before {
		t.Errorf("the auto-reorder restart left %d live orders at the position, was %d: it sends nothing", got, before)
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

// TestKeepStagedKeeper_AResumeThatMeetsTheCellDecidedRunsOnceItIsFree: a
// RESUME tap that meets the cell being decided (here a holder on another
// goroutine, as a REQUEST, a SEND BACK or a save holds it) answers ok and takes
// effect once the cell is free: the tap's pass is turned away and run then
// (runTurnedAway).
//
// Scar: the tap's pass was logged and dropped, so it did nothing, and only the
// next level sweep, up to a minute on, refilled the spot.
func TestKeepStagedKeeper_AResumeThatMeetsTheCellDecidedRunsOnceItIsFree(t *testing.T) {
	t.Parallel()
	eng, db, nodeID := keeperCell(t)
	endedRefill(t, eng, db, nodeID, endByPerson)
	mu := eng.primeNodeLock(keeperClaimByID(t, db, nodeID))
	held, release, gone := make(chan struct{}), make(chan struct{}), make(chan struct{})
	go func() {
		defer close(gone)
		mu.Lock()
		close(held)
		<-release
		mu.Unlock()
	}()
	<-held
	testutil.MustNoErr(t, eng.RestartKeeper(nodeID, domain.KeeperKeepStaged), "resume")
	if got := readSpotOrders(t, db, nodeID); got.refills != 0 {
		close(release)
		t.Fatalf("refills = %d while another goroutine holds the cell, want 0 yet", got.refills)
	}
	close(release)
	<-gone
	runTurnedAway(eng)
	if got := readSpotOrders(t, db, nodeID); got.refills != 1 {
		t.Fatalf("refills = %d once the cell was free, want the tap's 1: the RESUME the held lock turned away "+
			"was never run again", got.refills)
	}
}

// End to end: a refill a person cancelled is not re-created by any sweep and
// the board says the keeper is stopped, offering the restart; REQUEST
// restarts it. The REQUEST orders nothing for the spot itself: its swap, with
// the spot bare, fetches from the market and stages on the spot, so the
// keeper's next pass waits for that leg instead of refilling.
func TestKeepStagedKeeper_CancelPausesAndRequestResumes(t *testing.T) {
	t.Parallel()
	eng, db, nodeID := keeperCell(t)
	endedRefill(t, eng, db, nodeID, endByPerson)
	for i := 0; i < 3; i++ {
		eng.sweepCellLevels()
	}
	if got := readSpotOrders(t, db, nodeID); got.refills != 0 {
		t.Fatalf("refills = %d after a cancel, want 0", got.refills)
	}
	if w := eng.KeepStagedNote(ksLine); !strings.Contains(w.Note, "stopped here by Pat") || w.Hold != domain.HoldPerson {
		t.Fatalf("board word = %+v, want it to say Pat stopped the keeper", w)
	}
	_, err := eng.RequestNodeMaterial(nodeID, 1)
	testutil.MustNoErr(t, err, "REQUEST")
	if got := readSpotOrders(t, db, nodeID); got.refills != 0 {
		t.Fatalf("refills = %d after REQUEST, want none: a request asks only for the line", got.refills)
	}
	eng.sweepCellLevels()
	if w := eng.KeepStagedNote(ksLine); w.Hold != domain.HoldNone || !strings.Contains(w.Note, "still bringing a bin") {
		t.Errorf("board word = %+v after REQUEST, want the hold gone and the keeper waiting for the swap's staging", w)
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
	eng.sweepCellLevels()
	rows, err := db.ListActiveOrdersByProcessNode(nodeID)
	testutil.MustNoErr(t, err, "rows")
	if len(rows) != 1 || rows[0].DeliveryNode != ksSpot {
		t.Fatalf("fixture: the first sweep made %+v, want the spot's one refill", rows)
	}
	refill := rows[0].ID
	testutil.MustNoErr(t, eng.orderMgr.CancelOrderByPerson(refill, "Pat"), "a person cancels the refill")
	if o, err := db.GetOrder(refill); err != nil || o.Status != protocol.StatusCancelled {
		t.Fatalf("fixture: the refill reads %+v (%v), want it cancelled at the tap", o, err)
	}
	for i := 0; i < 3; i++ {
		eng.sweepCellLevels()
	}
	ks, ar := keptSpotHeld(t, db, nodeID)
	if want := "cancelled order " + itoa(refill); ks.Held != domain.HoldPerson || ks.By != "Pat" || ks.Why != want {
		t.Errorf("after the refill's cancel keep-staged holds %+v, want a person's by Pat (%q)", ks, want)
	}
	if ar.Held != domain.HoldNone {
		t.Errorf("after the refill's cancel the line's auto-reorder holds %q, want nothing: the refill was keep-staged's", ar.Held)
	}
	if got := readSpotOrders(t, db, nodeID); got.refills != 0 {
		t.Errorf("refills = %d after the cancel, want 0", got.refills)
	}

	_, err = eng.RequestNodeMaterial(nodeID, 1)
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
	endedRefill(t, eng, db, nodeID, endByPerson)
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

// THE LINE'S AUTO-REORDER SWITCH STOPS THE KEEPER TOO. Switched off, the
// line's setting holds both keepers (domain.KeepStagedHeld): the sweep asks
// nothing for the line and the keeper does not top up a bare spot, and the
// board says why. Switched on, the keeper refills it.
//
// Scar: the switch reached only auto-reorder, so a line switched off still
// called robots to its keep-staged spot.
func TestKeepStagedKeeper_TheLineSwitchedOffStopsTheSpot(t *testing.T) {
	t.Parallel()
	eng, db, nodeID := keeperCell(t)
	node, err := db.GetProcessNode(nodeID)
	testutil.MustNoErr(t, err, "node")
	testutil.MustNoErr(t, eng.FlipAutoReorder(node.ProcessID, false, "Pat", domain.FlipFromProcesses), "the line off")
	for i := 0; i < 3; i++ {
		eng.sweepCellLevels()
	}
	if got := readSpotOrders(t, db, nodeID); got.refills != 0 {
		t.Errorf("refills = %d on a bare spot with the line switched off, want 0", got.refills)
	}
	if w := eng.KeepStagedNote(ksLine); w.Hold != domain.HoldLineOff || !strings.Contains(w.Note, "switched off by Pat") {
		t.Errorf("board word = %+v, want the line's switch by Pat", w)
	}
	// Turning the line on needs its counter (TestArming_ProcessesRefusesTurningItOnWithNoCounter):
	// the setting is written as the door writes it.
	testutil.MustNoErr(t, processes.FlipAutoReorder(db.DB, node.ProcessID, true, "Pat", domain.FlipFromProcesses,
		time.Now()), "the line on")
	eng.sweepCellLevels()
	if got := readSpotOrders(t, db, nodeID); got.refills != 1 {
		t.Errorf("refills = %d on a bare spot with the line switched on, want 1", got.refills)
	}
}

// NOTHING IS ORDERED AHEAD OF A LIFT. A swap waiting at Core to take the
// standing spare leaves the spot as it is; the refill comes at the lift
// (TestKeepStagedKeeper_ALiftAtTheSpotOrdersTheRefill). So a swap cancelled
// before its lift leaves no refill queued behind a spare that never moved.
func TestKeepStagedKeeper_NothingAheadOfALift(t *testing.T) {
	t.Parallel()
	eng, db, nodeID, _ := keepStagedCell(t, protocol.ClaimRoleConsume, protocol.SwapModeTwoRobot,
		map[string]protocol.NodeBinInfo{ksLine: {Occupied: true, PayloadCode: ksPart}, ksSpot: {Occupied: true, PayloadCode: ksPart}})
	holdingSwap(t, db, nodeID) // built from the keep-staged claim: it lifts the spare
	for i := 0; i < 3; i++ {
		eng.sweepCellLevels()
	}
	if got := readSpotOrders(t, db, nodeID); got.refills != 0 || got.returns != 0 {
		t.Fatalf("refills=%d returns=%d with the spare still standing, want none", got.refills, got.returns)
	}
}

// A BIN THAT IS NOT THE SPARE IS TAKEN HOME, then the spot is refilled at the
// lift. The keeper asks Core to take it home by name, naming no destination
// (protocol.OrderTypeTakeHome), once: the next passes read it leaving. While
// it stands nothing comes, since a refill could not be set down on it; once
// the spot reads bare the keeper orders the spare.
func TestKeepStagedKeeper_AWrongBinIsTakenHome(t *testing.T) {
	t.Parallel()
	for name, wrong := range map[string]protocol.NodeBinInfo{
		"another part": {Occupied: true, PayloadCode: "PART-OTHER"},
		"an empty":     {Occupied: true},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			line := protocol.NodeBinInfo{Occupied: true, PayloadCode: ksPart}
			eng, db, nodeID, _ := keepStagedCell(t, protocol.ClaimRoleConsume, protocol.SwapModeTwoRobot,
				map[string]protocol.NodeBinInfo{ksLine: line, ksSpot: wrong})
			for i := 0; i < 3; i++ {
				eng.sweepCellLevels()
			}
			if got := readSpotOrders(t, db, nodeID); got.refills != 0 || got.returns != 1 {
				t.Fatalf("refills=%d returns=%d with a wrong bin on the spot, want its one take-home and nothing coming",
					got.refills, got.returns)
			}
			sent := sentTakeHomes(t, db)[ksSpot]
			if len(sent) != 1 || sent[0].BinID == 0 || sent[0].DeliveryNode != "" {
				t.Fatalf("take-homes sent = %+v, want one naming the bin and no destination", sent)
			}
			if note := eng.KeepStagedNote(ksLine).Note; note != "" {
				t.Errorf("board note = %q, want none: nobody need move the bin", note)
			}
			holdCoreRows(t, eng, map[string]protocol.NodeBinInfo{ksLine: line}, ksSpot) // the take-home lifted it
			eng.sweepCellLevels()
			if got := readSpotOrders(t, db, nodeID); got.refills != 1 {
				t.Fatalf("refills = %d once the spot reads bare, want 1", got.refills)
			}
		})
	}
}

// A BIN THAT IS NOT THE SPARE STAYS when a person stopped keep-staged at the
// spot, when Core does not name it, and when Core refused to take it home
// (no home with room, another order holds it): the board asks a person to move
// it, and the keeper does not ask again. A refusal holds no keeper, so the
// spot is refilled as soon as it reads bare. Any other hold takes it home and
// stops only the refill.
// MUTATION: let holdFailedAt hold a refused take-home: Core_refused_it fails, a retry held and no refill once the bin is moved by hand.
func TestKeepStagedKeeper_AWrongBinStays(t *testing.T) {
	t.Parallel()
	line := protocol.NodeBinInfo{Occupied: true, PayloadCode: ksPart}
	wrong := protocol.NodeBinInfo{Occupied: true, PayloadCode: "PART-OTHER"}
	cell := func(t *testing.T) (*Engine, *store.DB, int64) {
		t.Helper()
		eng, db, nodeID, _ := keepStagedCell(t, protocol.ClaimRoleConsume, protocol.SwapModeTwoRobot,
			map[string]protocol.NodeBinInfo{ksLine: line, ksSpot: wrong})
		return eng, db, nodeID
	}
	homes := func(t *testing.T, db *store.DB) int {
		t.Helper()
		return len(sentTakeHomes(t, db)[ksSpot])
	}
	t.Run("a person stopped keep-staged there", func(t *testing.T) {
		t.Parallel()
		eng, db, nodeID := cell(t)
		holdAt(t, eng, nodeID, domain.KeeperKeepStaged, domain.HoldPerson, time.Now(), "Pat")
		eng.sweepCellLevels()
		if n := homes(t, db); n != 0 {
			t.Fatalf("take-homes = %d with keep-staged stopped by a person, want none", n)
		}
		if note := eng.KeepStagedNote(ksLine).Note; !strings.Contains(note, "Pat") {
			t.Errorf("board note = %q, want the person's stop", note)
		}
	})
	t.Run("a retry hold takes it home and orders nothing", func(t *testing.T) {
		t.Parallel()
		eng, db, nodeID := cell(t)
		holdAt(t, eng, nodeID, domain.KeeperKeepStaged, domain.HoldRetry, time.Now(), domain.KeeperByCore)
		eng.sweepCellLevels()
		holdCoreRows(t, eng, map[string]protocol.NodeBinInfo{ksLine: line}, ksSpot)
		eng.sweepCellLevels()
		if got := readSpotOrders(t, db, nodeID); got.returns != 1 || got.refills != 0 {
			t.Fatalf("refills=%d returns=%d under a retry hold, want the take-home and no refill", got.refills, got.returns)
		}
	})
	t.Run("Core does not name it", func(t *testing.T) {
		t.Parallel()
		eng, db, _ := cell(t)
		holdCoreRows(t, eng, map[string]protocol.NodeBinInfo{ksLine: line, ksSpot: wrong}, ksSpot)
		eng.sweepCellLevels()
		if n := homes(t, db); n != 0 {
			t.Fatalf("take-homes = %d of a bin Core does not name, want none", n)
		}
		if note := eng.KeepStagedNote(ksLine).Note; !strings.Contains(note, ksSpot) || !strings.Contains(note, "Move it by hand") {
			t.Errorf("board note = %q, want it to name %s for a person to move", note, ksSpot)
		}
	})
	t.Run("Core refused it", func(t *testing.T) {
		t.Parallel()
		eng, db, nodeID := cell(t)
		eng.sweepCellLevels()
		rows, err := db.ListActiveOrdersByProcessNode(nodeID)
		testutil.MustNoErr(t, err, "rows")
		if len(rows) != 1 {
			t.Fatalf("fixture: %d live orders after the first pass, want the take-home", len(rows))
		}
		testutil.MustNoErr(t, eng.orderMgr.HandleDispatchReply(rows[0].UUID, orders.ReplyError, "", "",
			"bin W has no home with room"), "Core's refusal")
		for i := 0; i < 3; i++ {
			eng.sweepCellLevels()
		}
		if n := homes(t, db); n != 1 {
			t.Fatalf("take-homes = %d after Core refused the first, want it asked once", n)
		}
		if note := eng.KeepStagedNote(ksLine).Note; !strings.Contains(note, "did not take") ||
			!strings.Contains(note, "Move it by hand") {
			t.Errorf("board note = %q, want Core's refusal and a person to move the bin", note)
		}
		if ks, _ := keptSpotHeld(t, db, nodeID); ks.Held != domain.HoldNone {
			t.Errorf("keep-staged holds %q after the refusal, want none: the refill waits for nothing", ks.Held)
		}
		holdCoreRows(t, eng, map[string]protocol.NodeBinInfo{ksLine: line}, ksSpot) // moved by hand
		eng.sweepCellLevels()
		if got := readSpotOrders(t, db, nodeID); got.refills != 1 {
			t.Fatalf("refills = %d once the bin was moved by hand, want 1 at once", got.refills)
		}
	})
}

// A lift at the spot runs the keeper at once: the refill behind the spare is
// ordered at the pickup, not at the swap's end.
func TestKeepStagedKeeper_ALiftAtTheSpotOrdersTheRefill(t *testing.T) {
	t.Parallel()
	eng, db, nodeID, _ := keepStagedCell(t, protocol.ClaimRoleConsume, protocol.SwapModeTwoRobot,
		map[string]protocol.NodeBinInfo{ksLine: {Occupied: true, PayloadCode: ksPart}, ksSpot: {}})
	claim := keeperClaimByID(t, db, nodeID)
	a, _ := BuildTwoRobotSwapSteps(claim)
	leg := mkSwapLeg(t, db, nodeID, "lift-swap", a, "")
	testutil.MustNoErr(t, db.UpdateOrderStatus(leg.ID, string(protocol.StatusInTransit)), "with the fleet")

	order, err := db.GetOrderByUUID(leg.UUID)
	testutil.MustNoErr(t, err, "leg")
	eng.keepSpotOnPickup(order, ksSpot)
	if got := readSpotOrders(t, db, nodeID); got.refills != 1 {
		t.Fatalf("refills = %d after the lift, want 1", got.refills)
	}
	eng.keepSpotOnPickup(order, ksLine)
	if got := readSpotOrders(t, db, nodeID); got.refills != 1 {
		t.Fatalf("refills = %d after a pickup elsewhere, want still 1", got.refills)
	}
}
