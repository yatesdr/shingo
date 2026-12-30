package engine

import (
	"slices"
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

// demand_level_sweep_test.go: the level keeper's own tests, the assertions that
// watch the replenishment decision itself (elsewhere every CreateOrder is
// setup). The sim cannot stand in for them: its fixtures' markets refill, so a
// green soak proves circulation, not restraint.

// keeperFixture seeds one consume cell that wants material, with Core answering
// that its position is bare.
//
// single_robot + a bare position is the shape that mints exactly one plain move
// per ask, which is what makes "how many orders did this produce" a countable
// question. The claim is armed (auto_reorder) and its level is 25.
func keeperFixture(t *testing.T) (*Engine, *store.DB, int64, int64) {
	t.Helper()
	db := testEngineDB(t)
	eng := testEngine(t, db)

	procID, err := db.CreateProcess("KEEPER-PROC", "cell level keeper", "", "", false)
	testutil.MustNoErr(t, err, "create process")
	nodeID, err := db.CreateProcessNode(processes.NodeInput{
		ProcessID: procID, CoreNodeName: "ALN_003", Code: "A03", Name: "ALN_003", Sequence: 1, Enabled: true,
	})
	testutil.MustNoErr(t, err, "create node")
	styleID, err := db.CreateStyle("KEEPER-STYLE", "", procID)
	testutil.MustNoErr(t, err, "create style")
	testutil.MustNoErr(t, db.SetActiveStyle(procID, &styleID), "set active style")

	claimID, err := db.UpsertStyleNodeClaim(domain.CoreNodeKinds{}, processes.NodeClaimInput{
		StyleID: styleID, CoreNodeName: "ALN_003", Role: protocol.ClaimRoleConsume,
		SwapMode: protocol.SwapModeSingleRobot, PayloadCode: "PANEL-B",
		UOPCapacity: 40, ReorderPoint: 25, AutoReorder: domain.Ptr(true),
		InboundSource: "SYN_MARKET", OutboundDestination: "SYN_MARKET",
		InboundStaging: "SLN_005", OutboundStaging: "SLN_006",
	})
	testutil.MustNoErr(t, err, "upsert claim")

	_, err = db.EnsureProcessNodeRuntime(nodeID)
	testutil.MustNoErr(t, err, "ensure runtime")

	bridgeCore(t, eng, headOccupancyStub(t, false).URL)
	holdPlaces(t, eng, everyAs(false))
	return eng, db, nodeID, claimID
}

// setLevel writes the cached count with NO bin bound and NO order pointers —
// the W3 state exactly. Deliberately not routed through a tick: the whole point
// of the keeper is that it works when nothing is ticking.
func setLevel(t *testing.T, db *store.DB, nodeID, claimID int64, remaining int) {
	t.Helper()
	testutil.MustNoErr(t, db.SetProcessNodeRuntimeWithBin(nodeID, &claimID, nil, remaining), "seed level")
}

func keeperClaim(t *testing.T, db *store.DB, nodeID int64) *processes.NodeClaim {
	t.Helper()
	node, err := db.GetProcessNode(nodeID)
	testutil.MustNoErr(t, err, "get node")
	claim := requestedClaimAtNode(db, node)
	if claim == nil {
		t.Fatal("fixture has no active claim")
	}
	return claim
}

// ── 1. THE STALE-FLAG TRAP ────────────────────────────────────────────────
//
// below_reorder_since is written on transition only, inside
// evaluateCellLevel/evaluateProduceLevel, so it means "this claim was below its
// level the last time anyone looked", which off the PLC tick can be long ago. A
// sweep keying its ask on the flag would order parts for a full cell once per
// period through any stoppage; CanAcceptOrders does not stop it (a terminal
// order reads as acceptable), nor does the bare-line gate. So the ask comes from
// the count, which the delivery handler writes and no tick is needed to read.
func TestLevelSweep_StaleFlagNeverOrders(t *testing.T) {
	t.Parallel()
	eng, db, nodeID, claimID := keeperFixture(t)
	claim := keeperClaim(t, db, nodeID)

	// The cell was below its level, so the falling edge is stamped.
	setLevel(t, db, nodeID, claimID, 10)
	if below, _ := eng.evaluateCellLevel(claim, 10); !below {
		t.Fatal("fixture should start below its reorder point")
	}
	stamped, err := db.GetClaimBelowReorderSince(claimID)
	testutil.MustNoErr(t, err, "read falling edge")
	if stamped == nil {
		t.Fatal("fixture drifted: the falling edge must be stamped for this trap to mean anything")
	}

	// A bin lands. The count is written by the delivery handler; NOTHING TICKS
	// after it, so no evaluator has run and the flag is still set.
	setLevel(t, db, nodeID, claimID, 40)

	before := countOrders(t, db)
	for i := 0; i < 10; i++ {
		eng.sweepCellLevels()
	}
	if after := countOrders(t, db); after != before {
		t.Fatalf("order count %d → %d across ten sweeps of a FULL cell: the sweep is keyed on "+
			"below_reorder_since, which only records where the level was when something last "+
			"looked. This is the spam generator, and it fires on a healthy plant.", before, after)
	}

	// And the sweep must have MAINTAINED the flag rather than merely ignored
	// it. Deleting the tick blocks deletes the column's only writers; if the
	// sweep does not take that job over, CellLevelStillBreached (the close
	// pass's whole predicate) reads a value nothing updates any more.
	if stamped, err := db.GetClaimBelowReorderSince(claimID); err != nil || stamped != nil {
		t.Errorf("below_reorder_since = %v (err %v) after the cell recovered — the sweep must own "+
			"this column now that the tick blocks are gone", stamped, err)
	}
}

// The band is the same trap one step in, and it is where reading the RETURN
// VALUE of evaluateCellLevel instead of the count would still get it wrong.
//
// Inside the hysteresis band the evaluator reports `below` from the FLAG — that
// is what the band is for, and it is correct for deciding whether the episode
// is still running. It is not the ask predicate. The tick never ordered at 26
// against a level of 25, and neither may the sweep.
func TestLevelSweep_InsideTheHysteresisBandNeverOrders(t *testing.T) {
	t.Parallel()
	eng, db, nodeID, claimID := keeperFixture(t)
	claim := keeperClaim(t, db, nodeID)

	setLevel(t, db, nodeID, claimID, 10)
	eng.evaluateCellLevel(claim, 10)

	// 26 is above the level of 25 but inside the 10% margin, so the flag stays
	// set and evaluateCellLevel still reports `below`.
	setLevel(t, db, nodeID, claimID, 26)

	before := countOrders(t, db)
	eng.sweepCellLevels()
	if after := countOrders(t, db); after != before {
		t.Fatalf("order count %d → %d for a cell at 26 against a level of 25: the ask is being taken "+
			"from evaluateCellLevel's sticky `below`, not from the count", before, after)
	}
}

// ── 2. ONE ASK, NOT TEN ───────────────────────────────────────────────────
//
// W3: the cell is at zero, both runtime order pointers are nil, no bin is
// bound, and NOTHING IS TICKING — a real machine cannot cycle an empty input,
// so the PLC gate correctly stops the counter at exactly the moment the demand
// exists. The old evaluator lived on the tick, so the one ask taken at the
// crossing was the only ask that would ever be taken. If it was refused, the
// cell sat starved forever.
//
// The keeper must ask. Once.
func TestLevelSweep_AsksOnceForAWedgedCell(t *testing.T) {
	t.Parallel()
	eng, db, nodeID, claimID := keeperFixture(t)
	setLevel(t, db, nodeID, claimID, 0)

	eng.sweepCellLevels()
	if got := countOrders(t, db); got != 1 {
		t.Fatalf("first sweep of a wedged cell minted %d orders, want exactly 1 — this is W3: a cell "+
			"at zero with a stopped counter had no way left to ask", got)
	}

	for i := 0; i < 5; i++ {
		eng.sweepCellLevels()
	}
	if got := countOrders(t, db); got != 1 {
		t.Fatalf("order count = %d after six sweeps, want 1 — the level is still breached every "+
			"period, so without the live-order dedup this is 2026-07-21 on a timer", got)
	}
}

// TestLevelSweep_AWindowOfCoresLoadersIsNotAskedFor: a position that Core has
// drawn into a loader keeps the claim its style stored, auto-reorder on and at
// zero. Its bins are the loader's, which Core refills, so neither the periodic
// pass nor the check at a flip orders for it, or opens an episode. Taken out of
// the loader again, the stored claim is what asks.
func TestLevelSweep_AWindowOfCoresLoadersIsNotAskedFor(t *testing.T) {
	t.Parallel()
	for _, role := range []string{"produce", "consume"} {
		t.Run("a "+role+" loader's", func(t *testing.T) {
			t.Parallel()
			eng, db, nodeID, claimID := keeperFixture(t)
			setLevel(t, db, nodeID, claimID, 0)
			seedCoreLoader(t, eng, sharedLoaderInfo("ALN_003", role, "operator", "PANEL-B", 0, 0))

			eng.sweepCellLevels()
			eng.sweepNodeLevelNow(nodeID)

			below, err := db.GetClaimBelowReorderSince(claimID)
			testutil.MustNoErr(t, err, "the claim's episode")
			if got := countOrders(t, db); got != 0 || below != nil {
				t.Errorf("a loader's window at zero was asked for: %d orders, below its level since %v; want none", got, below)
			}
			seedCoreLoader(t, eng)
			eng.sweepCellLevels()
			if got := countOrders(t, db); got != 1 {
				t.Errorf("control: out of the loader the pass made %d orders, want 1", got)
			}
		})
	}
}

// ── 3. THE DEDUP SEES A SYNCHRONOUS CREATE ────────────────────────────────
//
// The second sweep, with no Core round trip, no projection and no outbox drain
// since the first, sees the order the first made: the dedup does not count an
// episode's orders by origin.
func TestLevelSweep_DedupSeesItsOwnCreateWithNoCoreRoundTrip(t *testing.T) {
	t.Parallel()
	eng, db, nodeID, claimID := keeperFixture(t)
	setLevel(t, db, nodeID, claimID, 0)

	eng.sweepCellLevels()
	if got := countOrders(t, db); got != 1 {
		t.Fatalf("first sweep minted %d orders, want 1", got)
	}

	// Whether or not the create stamped origin_id, the dedup must not depend
	// on it: origin grain is blind to a bin inbound from a changeover, a push
	// or the A/B tail, and process-grain, so two nodes on one process sharing a
	// payload would shadow each other.
	var originID any
	testutil.MustNoErr(t, db.DB.QueryRow(`SELECT origin_id FROM orders`).Scan(&originID), "read origin_id")
	if originID != nil {
		t.Logf("origin_id is now populated on Edge-created orders (%v) — the dedup must still not "+
			"depend on it", originID)
	}

	eng.sweepCellLevels()
	if got := countOrders(t, db); got != 1 {
		t.Fatalf("second sweep minted a duplicate (count=%d): the dedup cannot see an order this "+
			"same process created a moment ago", got)
	}
}

// ── 4. TERMINAL DOES NOT REOPEN UNBOUNDEDLY ───────────────────────────────
//
// A skipped order is a real, unserved demand, so the next sweep SHOULD ask
// again — that is the whole difference between this and the tick, which got one
// chance and lost it. What must not happen is the third sweep asking a third
// time while the second ask is still live.
func TestLevelSweep_ReasksAfterTerminalButNotOnTopOfTheReask(t *testing.T) {
	t.Parallel()
	eng, db, nodeID, claimID := keeperFixture(t)
	setLevel(t, db, nodeID, claimID, 0)

	eng.sweepCellLevels()
	if got := countOrders(t, db); got != 1 {
		t.Fatalf("first sweep minted %d orders, want 1", got)
	}

	var firstID int64
	testutil.MustNoErr(t, db.DB.QueryRow(`SELECT id FROM orders`).Scan(&firstID), "read order id")
	testutil.MustNoErr(t, db.UpdateOrderStatus(firstID, string(orders.StatusSkipped)), "skip the order")

	eng.sweepCellLevels()
	if got := countOrders(t, db); got != 2 {
		t.Fatalf("order count = %d after the first ask was SKIPPED, want 2 — the cell is still at "+
			"zero and nothing is coming; refusing to re-ask is how a cell starves", got)
	}

	eng.sweepCellLevels()
	if got := countOrders(t, db); got != 2 {
		t.Fatalf("order count = %d, want 2 — the re-ask is live, so the sweep after it must be silent", got)
	}
}

// ── 5. RECOVERY IS QUIET ──────────────────────────────────────────────────
//
// The healthy ending, end to end: the bin lands, the keeper clears the falling
// edge, the close pass reads that column and ends the episode, and nothing
// speaks again.
func TestLevelSweep_RecoveryClearsTheEdgeAndClosesTheEpisode(t *testing.T) {
	t.Parallel()
	eng, db, nodeID, claimID := keeperFixture(t)
	claim := keeperClaim(t, db, nodeID)

	setLevel(t, db, nodeID, claimID, 0)
	eng.evaluateCellLevel(claim, 0)
	node, err := db.GetProcessNode(nodeID)
	testutil.MustNoErr(t, err, "get node")
	if _, _, err := eng.openCellEpisode(node.ProcessID, claim,
		protocol.EpisodeTriggerAutoreorder, 1, 0, false); err != nil {
		t.Fatalf("open episode: %v", err)
	}
	key := protocol.CellEpisodeKey("KEEPER-PROC", "PANEL-B", protocol.ClaimRoleConsume)
	if _, err := db.GetOpenDemandOrigin(key); err != nil {
		t.Fatalf("fixture drifted: the episode must be open before recovery, got %v", err)
	}

	// The bin lands and the count is written. One combined pass: the keeper
	// clears the edge, then the close pass reads the column it just wrote.
	setLevel(t, db, nodeID, claimID, 40)
	before := countOrders(t, db)
	eng.reconcileDemand()

	if stamped, err := db.GetClaimBelowReorderSince(claimID); err != nil || stamped != nil {
		t.Errorf("below_reorder_since = %v (err %v), want cleared on the rising edge", stamped, err)
	}
	if _, err := db.GetOpenDemandOrigin(key); err == nil {
		t.Error("the episode is still open on a recovered cell — the close pass reads a column the " +
			"keeper had already refreshed in this same pass, so it had everything it needed")
	}

	for i := 0; i < 10; i++ {
		eng.reconcileDemand()
	}
	if after := countOrders(t, db); after != before {
		t.Errorf("order count %d → %d across ten passes over a recovered cell: recovery must be silent", before, after)
	}
}

// ── 6. FAIL-OPEN CARRIES OVER ─────────────────────────────────────────────
//
// The close pass's posture, stated at demand_reconciler.go: a read failure is
// NOT evidence about the plant. It must neither close an episode nor mint an
// order — the next pass re-decides. The keeper inherits it, and this is the arm
// where it bites: the live-order dedup. A dedup that cannot see the orders
// table must not conclude "nothing is coming".
//
// Not parallel: it renames a table out from under the whole DB.
func TestLevelSweep_DedupReadFailureAsksForNothing(t *testing.T) {
	eng, db, nodeID, claimID := keeperFixture(t)
	setLevel(t, db, nodeID, claimID, 0)

	// Take the orders table out from under the dedup query.
	_, err := db.DB.Exec(`ALTER TABLE orders RENAME TO orders_quarantined`)
	testutil.MustNoErr(t, err, "quarantine orders table")

	eng.sweepCellLevels()

	_, err = db.DB.Exec(`ALTER TABLE orders_quarantined RENAME TO orders`)
	testutil.MustNoErr(t, err, "restore orders table")

	if got := countOrders(t, db); got != 0 {
		t.Errorf("the sweep minted %d orders while it could not read what was already in flight — "+
			"a check that cannot see its input must never render as a finding", got)
	}
	if stamped, err := db.GetClaimBelowReorderSince(claimID); err != nil || stamped == nil {
		t.Errorf("below_reorder_since = %v (err %v): the level read SUCCEEDED, so the falling edge "+
			"is a fact and must still be recorded even though the ask could not be decided", stamped, err)
	}
}

// ── 7. THE FLIP SITE'S IMMEDIATE CHECK ────────────────────────────────────
//
// sweepNodeLevelNow is the same decision taken early, and the A/B flip is its
// one caller: a flip is the moment a parked side becomes interesting, and
// waiting a period to notice would be a real regression on an operator-visible
// path. It must make nothing possible that the periodic pass would not.
func TestLevelSweep_ImmediateCheckMatchesThePeriodicPass(t *testing.T) {
	t.Parallel()
	eng, db, nodeID, claimID := keeperFixture(t)
	setLevel(t, db, nodeID, claimID, 0)

	eng.sweepNodeLevelNow(nodeID)
	if got := countOrders(t, db); got != 1 {
		t.Fatalf("immediate check minted %d orders for a cell at zero, want 1", got)
	}
	eng.sweepNodeLevelNow(nodeID)
	eng.sweepCellLevels()
	if got := countOrders(t, db); got != 1 {
		t.Fatalf("order count = %d, want 1 — the immediate check and the periodic pass share one "+
			"dedup or they are two mechanisms again", got)
	}
}

// TestLevelSweep_ReorderPointZeroIsAnOptOut: reorder_point = 0, the documented
// opt-out and the legacy default, fires nothing from the A/B flip tail either;
// a bare remaining <= reorder_point is true at zero against zero.
func TestLevelSweep_ReorderPointZeroIsAnOptOut(t *testing.T) {
	t.Parallel()
	eng, db, nodeID, claimID := keeperFixture(t)
	_, err := db.DB.Exec(`UPDATE style_node_claims SET reorder_point = 0 WHERE id = ?`, claimID)
	testutil.MustNoErr(t, err, "opt the claim out")
	setLevel(t, db, nodeID, claimID, 0)

	eng.sweepCellLevels()
	eng.sweepNodeLevelNow(nodeID)
	if got := countOrders(t, db); got != 0 {
		t.Fatalf("an opted-out claim (reorder_point = 0) at zero minted %d orders, want 0 — the old "+
			"flip tail read remaining <= reorder_point, which is true at 0 <= 0", got)
	}
}

// ── 9. THE AUTOMATIC HALF OF "ALWAYS ON" ──────────────────────────────────
//
// The sweep's live-order dedup sits ABOVE CanAcceptOrders, so it is its own
// admission decision and needs its own copy of the cell question. Before this
// it was the bare `status NOT IN (terminal)` query: a departed leg — a robot
// driving the old bin to the supermarket with every position at the cell
// filled — stopped the sweep here and the guards downstream were never asked.
//
// That made "always on" true only of the operator's button, on a cell whose
// whole point is that nobody has to press it. This is the fast press's case.
func TestLevelSweep_DepartedLegDoesNotHoldTheCellShut(t *testing.T) {
	t.Parallel()
	eng, db, nodeID, claimID := keeperFixture(t)
	setLevel(t, db, nodeID, claimID, 0)

	eng.sweepCellLevels()
	if got := countOrders(t, db); got != 1 {
		t.Fatalf("first sweep minted %d orders, want 1", got)
	}
	var firstID int64
	testutil.MustNoErr(t, db.DB.QueryRow(`SELECT id FROM orders`).Scan(&firstID), "read order id")
	testutil.MustNoErr(t, db.UpdateOrderStatus(firstID, string(orders.StatusInTransit)), "in_transit")

	// UNDEPARTED: a robot is working this cell. Silent, as before.
	eng.sweepCellLevels()
	if got := countOrders(t, db); got != 1 {
		t.Fatalf("order count = %d with an UNDEPARTED leg in flight, want 1 — a robot is still working "+
			"the cell and the sweep must not stack a second order on it", got)
	}

	// DEPARTED: same row, still non-terminal, still at this node — and no
	// longer the cell's.
	changed, err := db.MarkOrderDeparted(firstID, time.Now().UTC())
	testutil.MustNoErr(t, err, "mark departed")
	if !changed {
		t.Fatal("fixture drift: the stamp did not land")
	}
	after, err := db.GetOrder(firstID)
	testutil.MustNoErr(t, err, "re-read")
	if protocol.IsTerminal(after.Status) {
		t.Fatal("fixture drift: the leg must still be non-terminal, or this proves nothing")
	}

	eng.sweepCellLevels()
	if got := countOrders(t, db); got != 2 {
		t.Fatalf("order count = %d with a DEPARTED leg at the node, want 2 — the cell is below its "+
			"level with every position filled and nothing coming, and the sweep is the only thing that "+
			"asks for it without an operator", got)
	}
}

// TestLevelSweep_ASeatMadeAtCoresFullCartMintsNothing: a claim save makes a
// seat where Core holds a full cart, and the bins copy says so; the seat
// repair asked behind the claims report (ClaimsSent) binds the cart, with no
// heartbeat ack between, so the level sweep reads the cart's 40 against a
// level of 10 and asks for nothing.
//
// Scar: on the sim the seat read empty until two heartbeats had confirmed the
// difference, and the sweep ordered a swap for the full cart in between.
func TestLevelSweep_ASeatMadeAtCoresFullCartMintsNothing(t *testing.T) {
	t.Parallel()
	const cart, stamp = int64(9471), int64(5730)
	eng := seatRepairEngine(t, protocol.AskSeatRepair)
	bridgeCore(t, eng, headOccupancyStub(t, true).URL)
	seatMadeByAClaim(t, eng, "SMS")
	holdActableBins(t, eng, stampedRow("SMS-NODE", cart, 2, stamp))
	answerSeatRepairs(t, eng, stampedCartAt("SMS-NODE", cart, 2, 40, "PART-SMS", stamp), false)
	eng.sweepCellLevels()
	if n := countOrders(t, eng.db); n != 0 {
		t.Errorf("the level sweep after a seat was made where Core holds bin %d at 40 minted %d order(s), want "+
			"none: the seat holds the cart, above its level of 10", cart, n)
	}
}

// TestLevelSweep_APositionHoldingAnotherPartsBin: with no changeover open, the
// position holds a carrier recorded as another part than its claim's (pin 7's
// cell), counting 40 against the claim's level of 20 and pack of 100, or 150,
// past that pack. The keeper reads none of its claim's part on hand there, so
// its level is breached, and it asks once, through REQUEST's own swap: the
// claim's part to the position and the carrier standing there lifted, its
// episode opened at none on hand. A second pass adds nothing. Held by a
// person's cancel, the line's switch or its claim's auto-reorder off, it asks
// nothing, its level breached all the same.
func TestLevelSweep_APositionHoldingAnotherPartsBin(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		name  string
		count int
		hold  func(t *testing.T, e *Engine, db *store.DB, nodeID, claimID int64)
	}{
		{name: "counting under the claim's pack", count: 40},
		{name: "counting past the claim's pack", count: 150},
		{name: "a person's cancel holds it", count: 40, hold: func(t *testing.T, e *Engine, _ *store.DB, nodeID, _ int64) {
			holdAt(t, e, nodeID, domain.KeeperAutoReorder, domain.HoldPerson, time.Now(), "Pat")
		}},
		{name: "the line switched off", count: 40, hold: func(t *testing.T, e *Engine, db *store.DB, nodeID, _ int64) {
			node, err := db.GetProcessNode(nodeID)
			testutil.MustNoErr(t, err, "the position")
			testutil.MustNoErr(t, e.FlipAutoReorder(node.ProcessID, false, "Sam", domain.FlipFromProcesses), "switch off")
		}},
		{name: "its claim's auto-reorder off", count: 40, hold: func(t *testing.T, _ *Engine, db *store.DB, _, claimID int64) {
			_, err := db.DB.Exec(`UPDATE style_node_claims SET auto_reorder = 0 WHERE id = ?`, claimID)
			testutil.MustNoErr(t, err, "the claim's auto-reorder off")
		}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			db := testEngineDB(t)
			e := testEngine(t, db)
			nodeID, oldClaimID, newClaimID := residentClaimFixture(t, db)
			runIncomingWithOutgoingCarrier(t, e, db, nodeID, oldClaimID, newClaimID)
			_, err := db.DB.Exec(`UPDATE style_node_claims SET auto_reorder = 1, reorder_point = 20 WHERE id = ?`, newClaimID)
			testutil.MustNoErr(t, err, "the claim armed at a level of 20")
			testutil.MustNoErr(t, seatCount(db, nodeID, tc.count), "the carrier's count")
			rt, err := db.GetProcessNodeRuntime(nodeID)
			testutil.MustNoErr(t, err, "the seat")
			if rt.ActiveBinID == nil || !rt.LinesidePayloadKnown || rt.LinesidePayloadCode != "PART-OLD" ||
				rt.RemainingUOPCached != tc.count {
				t.Fatalf("fixture: the seat reads %+v, want a carrier known as PART-OLD counting %d", rt, tc.count)
			}
			if tc.hold != nil {
				tc.hold(t, e, db, nodeID, newClaimID)
			}

			e.sweepCellLevels()
			if since, err := db.GetClaimBelowReorderSince(newClaimID); err != nil || since == nil {
				t.Errorf("after the keeper's pass the claim's level reads not breached (%v, %v): the %d the "+
					"carrier holds is PART-OLD, none of the claim's PART-NEW", since, err, tc.count)
			}
			live, err := db.ListActiveOrdersByProcessNode(nodeID)
			testutil.MustNoErr(t, err, "the position's orders")
			if tc.hold != nil {
				if len(live) != 0 {
					t.Errorf("held, the keeper's pass made %d order(s), want none", len(live))
				}
				return
			}
			if len(live) != 2 {
				t.Fatalf("the keeper's pass made %d order(s), want one swap's two legs", len(live))
			}
			swapForPart(t, e, db, live[0].ID, live[1].ID, "PART-NEW", "TEST-NODE")
			open, err := db.ListOpenDemandOrigins()
			testutil.MustNoErr(t, err, "the open episodes")
			if len(open) != 1 || open[0].PayloadCode != "PART-NEW" || open[0].OpenedTotal != 0 || open[0].Discretionary {
				t.Errorf("the ask opened %+v, want one PART-NEW episode opened at 0 on hand, not discretionary", open)
			}
			e.sweepCellLevels()
			again, err := db.ListActiveOrdersByProcessNode(nodeID)
			testutil.MustNoErr(t, err, "the position's orders")
			if len(again) != len(live) {
				t.Errorf("a second pass left %d live order(s), want the %d of the first", len(again), len(live))
			}
		})
	}
}

// TestLevelSweep_AProductionPositionHoldingAnotherPartsParts: no changeover
// open, a production position (level: its pack of 40) holds a bin recorded as
// PART-OLD, another part, with parts in it: 10, or 90, past two packs. The
// keeper asks at once, as an operator's REQUEST there does (the same orders),
// its episode, and REQUEST's, opened at 0 on hand and not discretionary. A
// second pass adds nothing. A person's cancel, the line's switch or the
// claim's flag off holds it, the level still breached. The reconciler leaves
// the ask's episode open while the bin stands. An empty carrier, recorded as
// empty or as another part, is filled: no ask, no breach.
func TestLevelSweep_AProductionPositionHoldingAnotherPartsParts(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		name  string
		part  string // the part the seat records for its bin, known; "" a known empty
		count int
		asks  bool
		held  bool
		hold  func(t *testing.T, e *Engine, db *store.DB, f *walkerFixture)
	}{
		{name: "another part's parts, under the claim's level", part: "PART-OLD", count: 10, asks: true},
		{name: "another part's parts, past two of the claim's packs", part: "PART-OLD", count: 90, asks: true},
		{name: "a person's cancel holds it", part: "PART-OLD", count: 10, held: true,
			hold: func(t *testing.T, e *Engine, _ *store.DB, f *walkerFixture) {
				holdAt(t, e, f.node(t, "PROD"), domain.KeeperAutoReorder, domain.HoldPerson, time.Now(), "Pat")
			}},
		{name: "the line switched off", part: "PART-OLD", count: 10, held: true,
			hold: func(t *testing.T, e *Engine, _ *store.DB, f *walkerFixture) {
				testutil.MustNoErr(t, e.FlipAutoReorder(f.ProcessID, false, "Sam", domain.FlipFromProcesses), "switch off")
			}},
		{name: "its claim's auto-reorder off", part: "PART-OLD", count: 10, held: true,
			hold: func(t *testing.T, _ *Engine, db *store.DB, f *walkerFixture) {
				_, err := db.DB.Exec(`UPDATE style_node_claims SET auto_reorder = 0 WHERE id = ?`, f.ClaimIDs["PROD"])
				testutil.MustNoErr(t, err, "the claim's auto-reorder off")
			}},
		{name: "an empty carrier", part: "", count: 0},
		{name: "an empty carrier being filled", part: "", count: 30},
		{name: "another part's carrier, empty", part: "PART-OLD", count: 0},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			e, db, f := otherPartsProduction(t, tc.part, tc.count)
			nodeID := f.node(t, "PROD")
			if tc.hold != nil {
				tc.hold(t, e, db, f)
			}

			e.sweepCellLevels()
			since, err := db.GetClaimBelowReorderSince(f.ClaimIDs["PROD"])
			testutil.MustNoErr(t, err, "the claim's level")
			if breached := tc.asks || tc.held; (since != nil) != breached {
				t.Errorf("after the keeper's pass the claim's level reads breached %v, want %v: the bin "+
					"counts %d and the seat records it as %q", since != nil, breached, tc.count, tc.part)
			}
			live, err := db.ListActiveOrdersByProcessNode(nodeID)
			testutil.MustNoErr(t, err, "the position's orders")
			if !tc.asks {
				if len(live) != 0 {
					t.Errorf("the keeper's pass made %d order(s), want none", len(live))
				}
				return
			}
			if len(live) == 0 {
				t.Fatal("the keeper's pass made no order, want REQUEST's production swap")
			}
			twin, twinDB, twinF := otherPartsProduction(t, tc.part, tc.count)
			_, err = twin.RequestProduceSwap(twinF.node(t, "PROD"), 0)
			testutil.MustNoErr(t, err, "REQUEST at the twin position")
			if got, want := orderRows(t, db, f), orderRows(t, twinDB, twinF); !slices.Equal(got, want) {
				t.Errorf("the keeper asked\n%s\nwant REQUEST's production swap\n%s",
					strings.Join(got, "\n"), strings.Join(want, "\n"))
			}
			e.reconcileDemandEpisodes()
			for who, d := range map[string]*store.DB{"the keeper's ask, after a reconciler pass": db, "REQUEST": twinDB} {
				open, err := d.ListOpenDemandOrigins()
				testutil.MustNoErr(t, err, "the open episodes")
				if len(open) != 1 || open[0].PayloadCode != "PART-NEW" || open[0].OpenedTotal != 0 || open[0].Discretionary {
					t.Errorf("%s opened %+v, want one PART-NEW episode opened at 0 of it on hand, not discretionary",
						who, open)
				}
			}
			e.sweepCellLevels()
			again, err := db.ListActiveOrdersByProcessNode(nodeID)
			testutil.MustNoErr(t, err, "the position's orders")
			if len(again) != len(live) {
				t.Errorf("a second pass left %d live order(s), want the %d of the first", len(again), len(live))
			}
		})
	}
}

// TestProduceStroke_AnEmptyBinOfAnotherPartTakesTheClaimsPart: a production
// position (PART-NEW, its level its pack of 40) holds bin 77, recorded as
// PART-OLD, another part, at 0 or below. The tick that fills it, plain or
// strict, with the seat's hold or without, records the bin as PART-NEW, known:
// none of its count is another part's, all of it the claim's, and the keeper
// asks nothing below the level. At the level it asks once, as REQUEST does.
func TestProduceStroke_AnEmptyBinOfAnotherPartTakesTheClaimsPart(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		name           string
		count, strokes int
		held           int // the seat's hold of PART-NEW before the tick
		strict         bool
		want           int // the bin's count after the tick
	}{
		{name: "at 0, one stroke", count: 0, strokes: 1, want: 1},
		{name: "at 0, a tick of 3", count: 0, strokes: 3, want: 3},
		{name: "below 0, a tick past it", count: -3, strokes: 4, want: 1},
		{name: "below 0, a tick to 0", count: -3, strokes: 3, want: 0},
		{name: "at 0, the seat's hold replayed with the stroke", count: 0, strokes: 1, held: 5, want: 6},
		{name: "strict, at 0", count: 0, strokes: 1, strict: true, want: 1},
		{name: "strict, a pile and a tick past one pack", count: 0, strokes: 60, held: 30, strict: true, want: 40},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			e, db, f := otherPartsProduction(t, "PART-OLD", tc.count)
			nodeID := f.node(t, "PROD")
			if tc.strict {
				_, err := db.DB.Exec(`UPDATE style_node_claims SET strict_pack = 1 WHERE id = ?`, f.ClaimIDs["PROD"])
				testutil.MustNoErr(t, err, "the claim's strict pack")
			}
			if tc.held != 0 {
				testutil.MustNoErr(t, seatHold(db, nodeID, tc.held, "PART-NEW"), "the seat's hold")
			}
			countStrokes(e, CounterDeltaEvent{ProcessID: f.ProcessID, StyleID: f.StyleID, Delta: int64(tc.strokes)})

			rt, claim := seatAndClaim(t, db, f)
			if rt.RemainingUOPCached != tc.want || string(rt.LinesidePayloadCode) != "PART-NEW" ||
				!rt.LinesidePayloadKnown || rt.LinesideSource != "stroke" {
				t.Fatalf("after the tick the seat counts %d of %q (known %t, from %q), want %d of PART-NEW, "+
					"known, from the stroke", rt.RemainingUOPCached, rt.LinesidePayloadCode, rt.LinesidePayloadKnown,
					rt.LinesideSource, tc.want)
			}
			if rt.RecordsOtherPart(claim) || rt.HoldsAnotherPartsParts(claim) || rt.ClaimPartOnHand(claim) != tc.want {
				t.Errorf("the seat reads another part %t, another part's parts %t, %d of the claim's part on "+
					"hand, want false, false, %d", rt.RecordsOtherPart(claim), rt.HoldsAnotherPartsParts(claim),
					rt.ClaimPartOnHand(claim), tc.want)
			}

			e.sweepCellLevels()
			live, err := db.ListActiveOrdersByProcessNode(nodeID)
			testutil.MustNoErr(t, err, "the position's orders")
			if full := tc.want >= 40; (len(live) != 0) != full {
				t.Fatalf("at %d of a level of 40 the keeper made %d order(s), want an ask only at the level",
					tc.want, len(live))
			}
			if tc.want < 40 {
				countStrokes(e, CounterDeltaEvent{ProcessID: f.ProcessID, StyleID: f.StyleID,
					Delta: int64(40 - tc.want)})
				e.sweepCellLevels()
			}
			twin, twinDB, twinF := otherPartsProduction(t, "PART-NEW", 40)
			_, err = twin.RequestProduceSwap(twinF.node(t, "PROD"), 0)
			testutil.MustNoErr(t, err, "REQUEST at the twin position")
			if got, want := orderRows(t, db, f), orderRows(t, twinDB, twinF); !slices.Equal(got, want) {
				t.Errorf("at the level the keeper asked\n%s\nwant REQUEST's production swap\n%s",
					strings.Join(got, "\n"), strings.Join(want, "\n"))
			}
		})
	}
}

// TestProduceStroke_ABinItDoesNotRenameKeepsItsRecord: a stroke into a bin of
// another part with parts in it leaves the seat's record as it was, and the
// keeper asks for the position at once. A known empty, a bin recorded as the
// claim's part and one recorded as an allowed alternate keep their records
// too, at 0, and are filled with no ask below the level.
func TestProduceStroke_ABinItDoesNotRenameKeepsItsRecord(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		name  string
		part  string // the part the seat records for its bin, known; "" a known empty
		count int
		asks  bool
	}{
		{name: "another part's parts, 1", part: "PART-OLD", count: 1, asks: true},
		{name: "another part's parts, 10", part: "PART-OLD", count: 10, asks: true},
		{name: "a known empty", part: "", count: 0},
		{name: "the claim's part, at 0", part: "PART-NEW", count: 0},
		{name: "an allowed alternate, at 0", part: "PART-ALT", count: 0},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			e, db, f := otherPartsProduction(t, tc.part, tc.count)
			nodeID := f.node(t, "PROD")
			_, err := db.DB.Exec(`UPDATE style_node_claims SET allowed_payload_codes = '["PART-NEW","PART-ALT"]'
				WHERE id = ?`, f.ClaimIDs["PROD"])
			testutil.MustNoErr(t, err, "the claim's alternate")
			countStrokes(e, CounterDeltaEvent{ProcessID: f.ProcessID, StyleID: f.StyleID, Delta: 1})

			rt, _ := seatAndClaim(t, db, f)
			if rt.RemainingUOPCached != tc.count+1 || string(rt.LinesidePayloadCode) != tc.part ||
				!rt.LinesidePayloadKnown || rt.LinesideSource != string(domain.CarrierFromLanding) {
				t.Fatalf("after one stroke the seat counts %d of %q (known %t, from %q), want %d of %q, known, "+
					"from the landing", rt.RemainingUOPCached, rt.LinesidePayloadCode, rt.LinesidePayloadKnown,
					rt.LinesideSource, tc.count+1, tc.part)
			}
			e.sweepCellLevels()
			live, err := db.ListActiveOrdersByProcessNode(nodeID)
			testutil.MustNoErr(t, err, "the position's orders")
			if (len(live) != 0) != tc.asks {
				t.Errorf("the keeper made %d order(s), want an ask %t", len(live), tc.asks)
			}
		})
	}
}

// otherPartsProduction is otherPartsPosition's production position.
func otherPartsProduction(t *testing.T, part string, count int) (*Engine, *store.DB, *walkerFixture) {
	t.Helper()
	return otherPartsPosition(t, protocol.ClaimRoleProduce, part, count)
}

// otherPartsPosition is a position PROD of role, single_robot, its claim armed
// for PART-NEW with a pack of 40 and no reorder point (a production level the
// pack), whose seat holds bin 77 counting count, recorded known as part ("" a
// known empty), with Core seeing it occupied.
func otherPartsPosition(t *testing.T, role protocol.ClaimRole, part string, count int) (*Engine, *store.DB, *walkerFixture) {
	t.Helper()
	db := testEngineDB(t)
	bin := int64(77)
	f := seedWalkerProcess(t, db, "OTHER", []walkerNode{{Suffix: "PROD", Role: role,
		SwapMode: protocol.SwapModeSingleRobot, PayloadCode: "PART-NEW", Capacity: 40, AutoReorder: true,
		BoundBin: &bin, Remaining: count}})
	e := testEngine(t, db)
	bridgeCore(t, e, headOccupancyStub(t, false).URL)
	holdPlaces(t, e, occupiedAt(f.Names["PROD"]))
	nodeID := f.node(t, "PROD")
	e.recordLinesideCarrier(nodeID, f.Names["PROD"], domain.KnownCarrier(domain.LinesidePayloadCode(part)),
		domain.CarrierFromLanding)
	rt, err := db.GetProcessNodeRuntime(nodeID)
	testutil.MustNoErr(t, err, "the seat")
	if rt.ActiveBinID == nil || !rt.LinesidePayloadKnown || string(rt.LinesidePayloadCode) != part ||
		rt.RemainingUOPCached != count {
		t.Fatalf("fixture: the seat reads %+v, want bin 77 known as %q counting %d", rt, part, count)
	}
	return e, db, f
}

// seatAndClaim is the PROD position's seat and its claim as stored.
func seatAndClaim(t *testing.T, db *store.DB, f *walkerFixture) (*processes.RuntimeState, *processes.NodeClaim) {
	t.Helper()
	rt, err := db.GetProcessNodeRuntime(f.node(t, "PROD"))
	testutil.MustNoErr(t, err, "the seat")
	claim, err := db.GetStyleNodeClaim(f.ClaimIDs["PROD"])
	testutil.MustNoErr(t, err, "the claim")
	return rt, claim
}

// orderRows is mintedRows' orders alone: what was asked, without the episode
// rows, whose trigger names who asked.
func orderRows(t *testing.T, db *store.DB, f *walkerFixture) []string {
	t.Helper()
	var out []string
	for _, r := range mintedRows(t, db, f) {
		if strings.HasPrefix(r, "order ") {
			out = append(out, r)
		}
	}
	return out
}
