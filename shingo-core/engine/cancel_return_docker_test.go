//go:build docker

package engine

import (
	"cmp"
	"encoding/json"
	"fmt"
	"strings"
	"sync"
	"testing"
	"time"

	"shingo/protocol"
	"shingo/protocol/clock"
	"shingo/protocol/testutil"
	"shingocore/dispatch"
	"shingocore/internal/testdb"
	"shingocore/store"
	"shingocore/store/bins"
	"shingocore/store/loaders"
	"shingocore/store/nodes"
	"shingocore/store/orders"
	"shingocore/store/payloads"
	"shingocore/store/plantclaims"
	"shingocore/store/reservations"

	"shingo/protocol/eventbus"
	"shingocore/domain"
)

// cancel_return_docker_test.go — the cancel-return policy end to end through the
// watch: a bin left on a robot's deck by a CANCELLED order goes back to where
// the plant sources it from, once per episode, and never on a guess.
//
// Fixtures live in cancel_return_pins_docker_test.go.

// ── fixtures ────────────────────────────────────────────────────────────────

// laneGroup is a node group of nLanes lanes, each depth slots deep (depth 1 is
// the mouth, the slot a robot reaches first).
func laneGroup(t *testing.T, db *store.DB, prefix string, nLanes, depth int) (*nodes.Node, []*nodes.Node, [][]*nodes.Node) {
	t.Helper()
	ngrpType, err := db.GetNodeTypeByCode(protocol.NodeClassNGRP)
	testutil.MustNoErr(t, err, "get NGRP type")
	laneType, err := db.GetNodeTypeByCode(protocol.NodeClassLANE)
	testutil.MustNoErr(t, err, "get LANE type")
	grp := &nodes.Node{Name: prefix + "-GRP", NodeTypeID: &ngrpType.ID, Enabled: true, IsSynthetic: true}
	testutil.MustNoErr(t, db.CreateNode(grp), "create group")
	var lanes []*nodes.Node
	var slots [][]*nodes.Node
	for i := 0; i < nLanes; i++ {
		testdb.MarkGroup(t, db, grp.ID)
		lane := &nodes.Node{Name: fmt.Sprintf("%s-L%d", prefix, i), NodeTypeID: &laneType.ID,
			ParentID: &grp.ID, Enabled: true, IsSynthetic: true}
		testutil.MustNoErr(t, db.CreateNode(lane), "create lane")
		var row []*nodes.Node
		for d := 1; d <= depth; d++ {
			dd := d
			s := &nodes.Node{Name: fmt.Sprintf("%s-L%d-S%d", prefix, i, d), ParentID: &lane.ID, Enabled: true, Depth: &dd}
			testutil.MustNoErr(t, db.CreateNode(s), "create slot")
			row = append(row, s)
		}
		lanes = append(lanes, lane)
		slots = append(slots, row)
	}
	return grp, lanes, slots
}

// binAt stands a bin of payload on a node.
func binAt(t *testing.T, db *store.DB, at *nodes.Node, payload string) *bins.Bin {
	t.Helper()
	bt := &bins.BinType{Code: "RES-" + at.Name, Description: "tote"}
	testutil.MustNoErr(t, db.CreateBinType(bt), "create resident bin type")
	b := &bins.Bin{BinTypeID: bt.ID, Label: "resident-" + at.Name, NodeID: &at.ID, Status: "available"}
	testutil.MustNoErr(t, db.CreateBin(b), "create resident bin")
	_, err := db.DB.Exec(`UPDATE bins SET payload_code=$1 WHERE id=$2`, payload, b.ID)
	testutil.MustNoErr(t, err, "stamp resident payload")
	return b
}

// theReturn is the one on-deck order the policy created for the bin.
func theReturn(t *testing.T, db *store.DB, binID int64) *orders.Order {
	t.Helper()
	ords := onDeckOrders(t, db, binID)
	if len(ords) != 1 {
		t.Fatalf("on-deck orders for bin %d = %d, want exactly one return", binID, len(ords))
	}
	return ords[0]
}

func lastBinAction(t *testing.T, db *store.DB, binID int64) (action, actor, detail string) {
	t.Helper()
	err := db.DB.QueryRow(`SELECT action, actor, detail FROM recovery_actions
		WHERE target_type='bin' AND target_id=$1 ORDER BY id DESC LIMIT 1`, binID).Scan(&action, &actor, &detail)
	testutil.MustNoErr(t, err, "read last recovery action")
	return action, actor, detail
}

func countBinActions(t *testing.T, db *store.DB, binID int64, action string) int {
	t.Helper()
	var n int
	testutil.MustNoErr(t, db.DB.QueryRow(`SELECT count(*) FROM recovery_actions
		WHERE target_type='bin' AND target_id=$1 AND action=$2`, binID, action).Scan(&n), "count actions")
	return n
}

// setCarrierTerminalRow rewrites the carrier's terminal history row: what a
// given producer leaves behind.
func setCarrierTerminalRow(t *testing.T, db *store.DB, ord *orders.Order, status protocol.Status, code, detail string, at time.Time) {
	t.Helper()
	_, err := db.DB.Exec(`UPDATE orders SET status=$1 WHERE id=$2`, string(status), ord.ID)
	testutil.MustNoErr(t, err, "set carrier status")
	_, err = db.DB.Exec(`DELETE FROM order_history WHERE order_id=$1`, ord.ID)
	testutil.MustNoErr(t, err, "clear carrier history")
	_, err = db.DB.Exec(`INSERT INTO order_history (order_id, status, detail, code, created_at)
		VALUES ($1,$2,$3,$4,$5)`, ord.ID, string(status), detail, code, at)
	testutil.MustNoErr(t, err, "write carrier terminal row")
	ord.Status = status
}

func forgetReturnAttempts(e *Engine) {
	e.dropObsMu.Lock()
	e.returnAttempted = nil
	e.dropObsMu.Unlock()
}

// ── 1. the ordinary case ────────────────────────────────────────────────────

// A supply bin cancelled mid-carry goes back into the group its claim sources
// it from — and LKND's consolidation puts it in the lane already holding that
// payload, which is the "slot it left" tie-break written once for every store.
func TestCancelReturn_SupplyBinGoesBackToItsClaimSourceGroup(t *testing.T) {
	t.Parallel()
	db := testdb.Open(t)
	backend := testdb.NewTrackingBackend()
	eng := newTestEngine(t, db, backend)

	grp, _, slots := laneGroup(t, db, "CR1", 2, 2)
	binAt(t, db, slots[0][1], "CR1-P") // lane 0 already holds the payload, at the back
	seedClaim(t, db, "PROC-CR1", "STY", "LINE-CR1", "CR1-P", grp.Name, true)
	bin, carrier := seedCancelledCarry(t, db, "AMR-CR1", "CR1-P", "LINE-CR1")
	cacheRobot(eng, loadedDispatchable("AMR-CR1"))

	eng.sweepCarriedBins()

	ret := theReturn(t, db, bin.ID)
	if ret.DeliveryNode != slots[0][0].Name {
		t.Errorf("return goes to %q, want %s — the free mouth of the lane already holding CR1-P", ret.DeliveryNode, slots[0][0].Name)
	}
	if ret.RecoversOrderID == nil || *ret.RecoversOrderID != carrier.ID {
		t.Errorf("recovers_order_id = %v, want the cancelled order %d", ret.RecoversOrderID, carrier.ID)
	}
	reqs := backend.CreateRequests()
	if len(reqs) != 1 || reqs[0].Vehicle != "AMR-CR1" || len(reqs[0].Blocks) != 1 {
		t.Fatalf("fleet requests = %+v, want one single-block request pinned to AMR-CR1", reqs)
	}
	action, actor, detail := lastBinAction(t, db, bin.ID)
	if action != actionReturnOrdered || actor != cancelReturnActor {
		t.Errorf("audit = %s by %s, want %s by %s", action, actor, actionReturnOrdered, cancelReturnActor)
	}
	if !strings.Contains(detail, grp.Name) {
		t.Errorf("audit detail %q does not name the source it returned to", detail)
	}
	// A DISPATCHED return refuses the button, exactly as a dispatched recovery does.
	if _, _, err := eng.RecoverCarriedBin(bin.ID, "operator:test"); err == nil ||
		!strings.Contains(err.Error(), "already in flight") {
		t.Errorf("Recover on a dispatched return: %v, want 'already in flight'", err)
	}
}

// ── 2. claims, not node_payloads ────────────────────────────────────────────

// node_payloads is a store restriction that defaults to allow; no finder
// sources from it. A claim naming G wins over a declaration naming G2, and a
// payload no claim names holds — even with a declaration.
func TestCancelReturn_TheClaimDecidesNotNodePayloads(t *testing.T) {
	t.Parallel()
	db := testdb.Open(t)
	eng := newTestEngine(t, db, testdb.NewTrackingBackend())

	g, gSlot := storeGroupWithSlot(t, db, "CR2A")
	_, g2Slot := storeGroupWithSlot(t, db, "CR2B")
	pa := seedRecoveryPayload(t, db, "CR2-P")
	testutil.MustNoErr(t, db.AssignPayloadToNode(g2Slot.ID, pa.ID), "declare the payload at G2")
	seedClaim(t, db, "PROC-CR2", "STY", "LINE-CR2", "CR2-P", g.Name, true)

	bin, _ := seedCancelledCarry(t, db, "AMR-CR2A", "CR2-P", "LINE-CR2")
	cacheRobot(eng, loadedDispatchable("AMR-CR2A"))
	eng.sweepCarriedBins()
	if ret := theReturn(t, db, bin.ID); ret.DeliveryNode != gSlot.Name {
		t.Errorf("return goes to %q, want %s — the claim's source, not node_payloads' G2", ret.DeliveryNode, gSlot.Name)
	}

	pq := seedRecoveryPayload(t, db, "CR2-Q")
	testutil.MustNoErr(t, db.AssignPayloadToNode(g2Slot.ID, pq.ID), "declare Q at G2 too")
	lone, _ := seedCancelledCarry(t, db, "AMR-CR2B", "CR2-Q", "LINE-CR2")
	cacheRobot(eng, loadedDispatchable("AMR-CR2B"))
	eng.sweepCarriedBins()
	assertNoRecoveryOrder(t, db, lone.ID)
	action, _, detail := lastBinAction(t, db, lone.ID)
	if action != actionReturnHeld || !strings.Contains(detail, "no claim reports where CR2-Q is sourced from") {
		t.Errorf("audit = %s %q, want a hold saying no claim reports where CR2-Q is sourced from", action, detail)
	}
}

// ── 3. the walk ─────────────────────────────────────────────────────────────

// The cancelled order's own process's source first; full, the next claim's
// source for the same payload. A claim naming a LANE is refused: a lane is not a
// source (the config checks refuse it at save), and a need naming a lane
// searches that lane only, so a bin returned anywhere else in its group is one
// that line never finds.
func TestCancelReturn_WalkFallsToTheNextSourceAndALaneSourceIsRefused(t *testing.T) {
	t.Parallel()
	db := testdb.Open(t)
	eng := newTestEngine(t, db, testdb.NewTrackingBackend())

	own, ownSlot := storeGroupWithSlot(t, db, "CR3-OWN")
	binAt(t, db, ownSlot, "CR3-X") // the own process's source is full
	other, otherSlot := storeGroupWithSlot(t, db, "CR3-OTH")
	seedClaim(t, db, "PROC-CR3A", "STY", "LINE-CR3A", "CR3-P", own.Name, false)
	seedClaim(t, db, "PROC-CR3B", "STY", "LINE-CR3B", "CR3-P", other.Name, false)

	bin, _ := seedCancelledCarry(t, db, "AMR-CR3A", "CR3-P", "LINE-CR3A")
	cacheRobot(eng, loadedDispatchable("AMR-CR3A"))
	eng.sweepCarriedBins()
	if ret := theReturn(t, db, bin.ID); ret.DeliveryNode != otherSlot.Name {
		t.Errorf("return goes to %q, want %s — own source full, the next claim's source", ret.DeliveryNode, otherSlot.Name)
	}

	// The lane-named source: the claim names lane 1 of a two-lane group with
	// room in both lanes. Held, never resolved through the group.
	_, lanes, _ := laneGroup(t, db, "CR3-LN", 2, 2)
	seedClaim(t, db, "PROC-CR3L", "STY", "LINE-CR3L", "CR3-LP", lanes[1].Name, true)
	lb, _ := seedCancelledCarry(t, db, "AMR-CR3L", "CR3-LP", "LINE-CR3L")
	cacheRobot(eng, loadedDispatchable("AMR-CR3L"))
	eng.sweepCarriedBins()
	assertNoRecoveryOrder(t, db, lb.ID)
	if action, _, detail := lastBinAction(t, db, lb.ID); action != actionReturnHeld ||
		!strings.Contains(detail, "a lane is not a source; name its group") {
		t.Errorf("audit = %s %q, want a hold saying a lane is not a source", action, detail)
	}
}

// ── 4. evacuations, and empties by declaration ──────────────────────────────

// Off a press, not off storage: a payload bin goes to its claim's source.
func TestCancelReturn_AnEvacuatedPayloadGoesToItsClaimSource(t *testing.T) {
	t.Parallel()
	db := testdb.Open(t)
	eng := newTestEngine(t, db, testdb.NewTrackingBackend())

	press := &nodes.Node{Name: "CR4-PRESS", Enabled: true}
	testutil.MustNoErr(t, db.CreateNode(press), "create press")
	src, srcSlot := storeGroupWithSlot(t, db, "CR4-SRC")
	seedClaim(t, db, "PROC-CR4", "STY", "LINE-CR4", "CR4-P", src.Name, true)
	full, _ := evacOff(t, db, "AMR-CR4F", "CR4-P", press)
	cacheRobot(eng, loadedDispatchable("AMR-CR4F"))
	eng.sweepCarriedBins()
	if ret := theReturn(t, db, full.ID); ret.DeliveryNode != srcSlot.Name {
		t.Errorf("payload evac returns to %q, want its claim source %s", ret.DeliveryNode, srcSlot.Name)
	}
}

// An EMPTY goes where the claims DECLARE empties go, and nowhere else. Each
// case on its own database: the walk is plant-wide by design
// ("another area where they are used"), so cases sharing one would find each
// other's declarations.
func TestCancelReturn_AnEmptyGoesWhereClaimsDeclareEmptiesGo(t *testing.T) {
	t.Parallel()

	t.Run("off a consumer line: that line's declared empties-out", func(t *testing.T) {
		t.Parallel()
		db := testdb.Open(t)
		eng := newTestEngine(t, db, testdb.NewTrackingBackend())
		line := &nodes.Node{Name: "CRE1-LINE", Enabled: true}
		testutil.MustNoErr(t, db.CreateNode(line), "create line")
		out, outSlot := storeGroupWithSlot(t, db, "CRE1-OUT")
		seedRoleClaim(t, db, "PROC-CRE1", line.Name, protocol.ClaimRoleConsume, "CRE1-P", "", out.Name)
		empty, _ := evacOff(t, db, "AMR-CRE1", "", line)
		cacheRobot(eng, loadedDispatchable("AMR-CRE1"))
		eng.sweepCarriedBins()
		if ret := theReturn(t, db, empty.ID); ret.DeliveryNode != outSlot.Name {
			t.Errorf("empty off the line returns to %q, want %s, the line's declared empties-out", ret.DeliveryNode, outSlot.Name)
		}
		if _, _, detail := lastBinAction(t, db, empty.ID); !strings.Contains(detail, "a declared place for an empty") {
			t.Errorf("audit detail %q does not say the place was declared", detail)
		}
	})

	t.Run("headed to a press: the press's declared empties-in", func(t *testing.T) {
		t.Parallel()
		db := testdb.Open(t)
		eng := newTestEngine(t, db, testdb.NewTrackingBackend())
		in, inSlot := storeGroupWithSlot(t, db, "CRE2-IN")
		seedRoleClaim(t, db, "PROC-CRE2", "CRE2-PRESS", protocol.ClaimRoleProduce, "CRE2-P", in.Name, "")
		empty, _ := seedCancelledCarry(t, db, "AMR-CRE2", "", "CRE2-PRESS")
		cacheRobot(eng, loadedDispatchable("AMR-CRE2"))
		eng.sweepCarriedBins()
		if ret := theReturn(t, db, empty.ID); ret.DeliveryNode != inSlot.Name {
			t.Errorf("empty headed to the press returns to %q, want %s, the press's declared empties-in", ret.DeliveryNode, inSlot.Name)
		}
	})

	t.Run("off a press: the press's own declared empties-in first", func(t *testing.T) {
		t.Parallel()
		db := testdb.Open(t)
		eng := newTestEngine(t, db, testdb.NewTrackingBackend())
		pressA := &nodes.Node{Name: "CRE5-PRESS-A", Enabled: true}
		testutil.MustNoErr(t, db.CreateNode(pressA), "create press A")
		// Two presses whose parts admit the cart (their payloads name no
		// carrier types), both under running styles. B's empties-in sorts
		// before A's by name, so name order alone would pick B's.
		inA, inASlot := storeGroupWithSlot(t, db, "CRE5-Z-IN-A")
		inB, _ := storeGroupWithSlot(t, db, "CRE5-A-IN-B")
		seedRoleClaim(t, db, "PROC-CRE5A", pressA.Name, protocol.ClaimRoleProduce, "CRE5-PA", inA.Name, "")
		seedRoleClaim(t, db, "PROC-CRE5B", "CRE5-PRESS-B", protocol.ClaimRoleProduce, "CRE5-PB", inB.Name, "")
		empty, _ := evacOff(t, db, "AMR-CRE5", "", pressA)
		cacheRobot(eng, loadedDispatchable("AMR-CRE5"))
		eng.sweepCarriedBins()
		if ret := theReturn(t, db, empty.ID); ret.DeliveryNode != inASlot.Name {
			t.Errorf("empty off press A returns to %q, want %s, press A's own declared empties-in", ret.DeliveryNode, inASlot.Name)
		}
	})

	t.Run("no claim declares an empties place: hold", func(t *testing.T) {
		t.Parallel()
		db := testdb.Open(t)
		eng := newTestEngine(t, db, testdb.NewTrackingBackend())
		// A kanban supporting the line is NOT a declaration.
		line := &nodes.Node{Name: "CRE3-LINE", Enabled: true}
		testutil.MustNoErr(t, db.CreateNode(line), "create line")
		empty, _ := evacOff(t, db, "AMR-CRE3", "", line)
		kanbanNode, _ := storeGroupWithSlot(t, db, "CRE3-KANBAN")
		testutil.MustNoErr(t, db.SetKanbanLevel(store.KanbanLevel{GroupNodeID: kanbanNode.ID, BinTypeID: empty.BinTypeID, Want: 3}), "level")
		testutil.MustNoErr(t, db.SetKanbanSupports(kanbanNode.ID, []int64{line.ID}), "supports the line")
		cacheRobot(eng, loadedDispatchable("AMR-CRE3"))
		eng.sweepCarriedBins()
		assertNoRecoveryOrder(t, db, empty.ID)
		if action, _, detail := lastBinAction(t, db, empty.ID); action != actionReturnHeld ||
			!strings.Contains(detail, "no claim declares a place for an empty") {
			t.Errorf("audit = %s %q, want a hold saying no claim declares a place", action, detail)
		}
	})

	t.Run("declared but fenced: hold naming the fence", func(t *testing.T) {
		t.Parallel()
		db := testdb.Open(t)
		eng := newTestEngine(t, db, testdb.NewTrackingBackend())
		press := &nodes.Node{Name: "CRE4-PRESS", Enabled: true}
		testutil.MustNoErr(t, db.CreateNode(press), "create press")
		other := &nodes.Node{Name: "CRE4-OTHER", Enabled: true}
		testutil.MustNoErr(t, db.CreateNode(other), "create the other press")
		strict, _ := storeGroupWithSlot(t, db, "CRE4-STRICT")
		testutil.MustNoErr(t, db.SetKanbanSupports(strict.ID, []int64{other.ID}), "supports another press only")
		testdb.KanbanStrict(t, db, strict.ID, true)
		seedRoleClaim(t, db, "PROC-CRE4", press.Name, protocol.ClaimRoleProduce, "CRE4-P", strict.Name, "")
		empty, _ := seedCancelledCarry(t, db, "AMR-CRE4", "", press.Name)
		cacheRobot(eng, loadedDispatchable("AMR-CRE4"))
		eng.sweepCarriedBins()
		assertNoRecoveryOrder(t, db, empty.ID)
		if action, _, detail := lastBinAction(t, db, empty.ID); action != actionReturnHeld ||
			!strings.Contains(detail, "a strict group that does not support "+press.Name) {
			t.Errorf("audit = %s %q, want a hold naming the fence", action, detail)
		}
	})
}

// ── 5. E13: the bin on the deck, not the order's part ───────────────────────

// A single-robot swap cancelled after its fourth step has the OLD bin on the
// deck while the order names the NEW part. The return follows the bin.
func TestCancelReturn_SwapCancelledAfterTheLiftReturnsTheOldPayload(t *testing.T) {
	t.Parallel()
	db := testdb.Open(t)
	eng := newTestEngine(t, db, testdb.NewTrackingBackend())

	oldSrc, oldSlot := storeGroupWithSlot(t, db, "CR5-OLD")
	newSrc, _ := storeGroupWithSlot(t, db, "CR5-NEW")
	seedClaim(t, db, "PROC-CR5", "STY-OLD", "LINE-CR5", "CR5-OLDP", oldSrc.Name, false)
	seedClaim(t, db, "PROC-CR5N", "STY-NEW", "LINE-CR5", "CR5-NEWP", newSrc.Name, true)

	bin, carrier := seedCancelledCarry(t, db, "AMR-CR5", "CR5-OLDP", "LINE-CR5")
	_, err := db.DB.Exec(`UPDATE orders SET payload_code='CR5-NEWP', order_type='complex' WHERE id=$1`, carrier.ID)
	testutil.MustNoErr(t, err, "the order names the new part")
	cacheRobot(eng, loadedDispatchable("AMR-CR5"))

	eng.sweepCarriedBins()
	if ret := theReturn(t, db, bin.ID); ret.DeliveryNode != oldSlot.Name {
		t.Errorf("return goes to %q, want %s — the OLD payload's source; the new part's InboundSource is for the bin "+
			"the swap was bringing, not the one on the deck", ret.DeliveryNode, oldSlot.Name)
	}
}

// ── 6. loader positions ─────────────────────────────────────────────────────

// A claim whose source is a loader's position: that loader's home for the
// payload when it is free, else one of that loader's buffers.
func TestCancelReturn_LoaderPositionSourceTakesHomeThenBuffer(t *testing.T) {
	t.Parallel()
	db := testdb.Open(t)
	eng := newTestEngine(t, db, testdb.NewTrackingBackend())

	loader := func(prefix, payload string) (home, buffer *nodes.Node) {
		home = &nodes.Node{Name: prefix + "-HOME", Enabled: true}
		testutil.MustNoErr(t, db.CreateNode(home), "create home")
		buffer = &nodes.Node{Name: prefix + "-BUF", Enabled: true}
		testutil.MustNoErr(t, db.CreateNode(buffer), "create buffer")
		id, err := db.CreateLoader(loaders.Loader{Name: prefix, Role: "produce",
			Layout: protocol.LoaderLayoutDedicatedPositions, Replenishment: "operator"})
		testutil.MustNoErr(t, err, "create loader")
		testutil.MustNoErr(t, db.UpsertLoaderHome(loaders.Home{LoaderID: id, PositionNodeID: home.ID,
			PayloadCode: payload, Kind: loaders.HomeKindHome}), "pin the home")
		testutil.MustNoErr(t, db.UpsertLoaderHome(loaders.Home{LoaderID: id, PositionNodeID: buffer.ID,
			Kind: loaders.HomeKindBuffer}), "add a buffer")
		return home, buffer
	}

	freeHome, _ := loader("CR6A", "CR6-P")
	seedClaim(t, db, "PROC-CR6A", "STY", "LINE-CR6A", "CR6-P", freeHome.Name, true)
	a, _ := seedCancelledCarry(t, db, "AMR-CR6A", "CR6-P", "LINE-CR6A")
	cacheRobot(eng, loadedDispatchable("AMR-CR6A"))
	eng.sweepCarriedBins()
	if ret := theReturn(t, db, a.ID); ret.DeliveryNode != freeHome.Name {
		t.Errorf("return goes to %q, want the free home %s", ret.DeliveryNode, freeHome.Name)
	}

	busyHome, buf := loader("CR6B", "CR6-Q")
	binAt(t, db, busyHome, "CR6-Q")
	seedClaim(t, db, "PROC-CR6B", "STY", "LINE-CR6B", "CR6-Q", busyHome.Name, true)
	b, _ := seedCancelledCarry(t, db, "AMR-CR6B", "CR6-Q", "LINE-CR6B")
	cacheRobot(eng, loadedDispatchable("AMR-CR6B"))
	eng.sweepCarriedBins()
	if ret := theReturn(t, db, b.ID); ret.DeliveryNode != buf.Name {
		t.Errorf("return goes to %q, want that loader's buffer %s — its home is occupied", ret.DeliveryNode, buf.Name)
	}
}

// ── 7. a busy lane holds the return at the mark, and its releasers ──────────
//
// Every lane is marked, so the return is sent to the group's mark and the gate
// holds it there; the properties below are held on that path.

// occupy puts a dispatched order inside lane, ending at endsAt in it: a robot
// in the corridor. Its route ends in the lane, as an occupant's does, so its
// terminal event finds the lane (LaneIDsForOrder).
func occupy(t *testing.T, db *store.DB, lane, endsAt *nodes.Node) *orders.Order {
	t.Helper()
	o := testdb.CreateOrder(t, db, func(o *orders.Order) {
		o.EdgeUUID = "occupant-" + lane.Name
		o.DeliveryNode = endsAt.Name
	}, testdb.FleetHas("sg-occupant-"+lane.Name))
	if _, err := reservations.AcquireOccupancy(db.DB, o.ID, lane.ID); err != nil {
		t.Fatalf("occupy %s: %v", lane.Name, err)
	}
	return o
}

// leave terminalizes an occupant (its occupancy goes in the same transaction)
// and emits the event that tells the gate its lane cleared.
func leave(t *testing.T, db *store.DB, eng *Engine, o *orders.Order) {
	t.Helper()
	if _, err := db.TerminalizeOrder(o.ID, protocol.StatusCancelled, "test: occupant leaves"); err != nil {
		t.Fatalf("terminalize occupant %d: %v", o.ID, err)
	}
	eng.Events.Emit(Event{Type: EventOrderCancelled, Payload: OrderCancelledEvent{OrderID: o.ID, EdgeUUID: o.EdgeUUID}})
}

// heldReturn returns a bin into a group whose every lane has a robot inside:
// the return is sent to the group's mark and held there with its cause.
// viaButton presses Recover instead of letting the watch order the return; both
// go through the button's door.
func heldReturn(t *testing.T, db *store.DB, eng *Engine, prefix string, nLanes int, viaButton bool) (*bins.Bin, *orders.Order, []*orders.Order, [][]*nodes.Node) {
	t.Helper()
	grp, lanes, slots := laneGroup(t, db, prefix, nLanes, 2)
	binAt(t, db, slots[0][1], prefix+"-P")
	seedClaim(t, db, "PROC-"+prefix, "STY", "LINE-"+prefix, prefix+"-P", grp.Name, true)
	bin, _ := seedCancelledCarry(t, db, "AMR-"+prefix, prefix+"-P", "LINE-"+prefix)
	cacheRobot(eng, loadedDispatchable("AMR-"+prefix))
	// Each occupant's route ends at its lane's deep slot, so the mouth slot is
	// still a choice: the lane is busy at the gate, not full at the chooser.
	var occupants []*orders.Order
	for i, l := range lanes {
		occupants = append(occupants, occupy(t, db, l, slots[i][1]))
	}
	if viaButton {
		_, _, err := eng.RecoverCarriedBin(bin.ID, "operator:test")
		testutil.MustNoErr(t, err, "press Recover")
	} else {
		eng.sweepCarriedBins()
	}
	ret := theReturn(t, db, bin.ID)
	if !dispatch.IsGateStaged(ret) {
		t.Fatalf("setup: the return is %s (wait index %d) aimed at %s, want it held at the group's mark "+
			"behind the busy lanes", ret.Status, ret.WaitIndex, ret.DeliveryNode)
	}
	if ret.QueueCause == "" {
		t.Fatal("the return is held at the mark with no cause on the row — a wait nobody can read")
	}
	return bin, ret, occupants, slots
}

// TestCancelReturn_ABusyLaneHoldsTheReturnAtTheMarkAndItsClearingReleasesIt: a
// return into a busy lane waits rather than fails, carrying the robot pin, and
// the lane clearing is what releases it (not the periodic sweep).
func TestCancelReturn_ABusyLaneHoldsTheReturnAtTheMarkAndItsClearingReleasesIt(t *testing.T) {
	t.Parallel()
	db := testdb.Open(t)
	backend := testdb.NewTrackingBackend()
	eng := newTestEngine(t, db, backend)
	_, ret, occupants, _ := heldReturn(t, db, eng, "CR7A", 1, false)

	reqs := backend.CreateRequests()
	if len(reqs) == 0 || reqs[len(reqs)-1].Vehicle != "AMR-CR7A" {
		t.Fatalf("the return went to the mark without the robot pin (requests %+v): only the robot "+
			"carrying the bin can set it down", reqs)
	}
	leave(t, db, eng, occupants[0])
	waitUntilOffTheMark(t, db, ret.EdgeUUID, 10*time.Second)
	done, err := db.GetOrder(ret.ID)
	testutil.MustNoErr(t, err, "re-read the return")
	if protocol.IsTerminal(done.Status) {
		t.Fatalf("the return is %s after its lane cleared, want it released into the lane", done.Status)
	}
}

// TestRecoveryOrder_ABusyLaneHoldsItAtTheMarkAndItsClearingReleasesIt is the
// same property for the button: a recovery into a busy lane waits at the mark
// with its cause, and the lane clearing releases it.
func TestRecoveryOrder_ABusyLaneHoldsItAtTheMarkAndItsClearingReleasesIt(t *testing.T) {
	t.Parallel()
	db := testdb.Open(t)
	eng := newTestEngine(t, db, testdb.NewTrackingBackend())
	_, ret, occupants, _ := heldReturn(t, db, eng, "CR7B", 1, true)

	leave(t, db, eng, occupants[0])
	waitUntilOffTheMark(t, db, ret.EdgeUUID, 10*time.Second)
	done, err := db.GetOrder(ret.ID)
	testutil.MustNoErr(t, err, "re-read the recovery order")
	if protocol.IsTerminal(done.Status) {
		t.Fatalf("the recovery order is %s after its lane cleared, want it released into the lane", done.Status)
	}
}

// TestCancelReturn_ADigWhileHeldAtTheMarkHoldsItUntilTheDigEnds: a dig taking
// the lane a held return is aimed at keeps it at the mark under the dig's cause,
// and the dig ending releases it.
//
// The retired pre-dispatch version pinned that the dig RE-AIMED the return: Core
// chose the slot, so a re-ask went elsewhere. On the gate path the verdict
// refuses a dug lane before the release-time re-bind runs (rebindGatedDropoff
// widens to the group only when the lane has no slot), so a held return waits
// for the dig instead. That is a question for the gate's verdict, not something
// this pin decides; what it pins is that the wait has its releaser.
func TestCancelReturn_ADigWhileHeldAtTheMarkHoldsItUntilTheDigEnds(t *testing.T) {
	t.Parallel()
	db := testdb.Open(t)
	eng := newTestEngine(t, db, testdb.NewTrackingBackend())
	_, ret, occupants, slots := heldReturn(t, db, eng, "CR7C", 1, false)

	lane := *slots[0][0].ParentID
	digger := testdb.CreateOrder(t, db, func(o *orders.Order) {
		o.EdgeUUID = "CR7C-dig"
		o.Status = protocol.StatusInTransit
		o.DeliveryNode = slots[0][1].Name
	})
	testutil.MustNoErr(t, reservations.AcquireLanes(db.DB, digger.ID, reservations.ModeDig,
		reservations.ByExcavation, lane), "dig the return's lane")
	leave(t, db, eng, occupants[0])

	held, err := db.GetOrder(ret.ID)
	testutil.MustNoErr(t, err, "re-read the return")
	if !dispatch.IsGateStaged(held) {
		t.Fatalf("the return left the mark into a lane being dug (status %s)", held.Status)
	}
	if held.QueueCause != string(dispatch.CauseLaneDigActive) {
		t.Errorf("held return's cause = %q, want %q: the row names what it waits for now", held.QueueCause,
			dispatch.CauseLaneDigActive)
	}

	testutil.MustNoErr(t, reservations.ReleaseLane(db.DB, digger.ID, lane), "the dig gives up the lane")
	leave(t, db, eng, digger)
	waitUntilOffTheMark(t, db, ret.EdgeUUID, 10*time.Second)
}

// ── 8. once per episode ─────────────────────────────────────────────────────

func TestCancelReturn_OneAttemptPerEpisode(t *testing.T) {
	t.Parallel()
	db := testdb.Open(t)
	eng := newTestEngine(t, db, testdb.NewTrackingBackend())

	// FAULTED AT THE CANCEL: nothing happens, and nothing is spent.
	g, _ := storeGroupWithSlot(t, db, "CR8")
	seedClaim(t, db, "PROC-CR8", "STY", "LINE-CR8", "CR8-P", g.Name, true)
	bin, carrier := seedCancelledCarry(t, db, "AMR-CR8", "CR8-P", "LINE-CR8")
	faulted := loadedDispatchable("AMR-CR8")
	faulted.IsError = true
	cacheRobot(eng, faulted)
	eng.sweepCarriedBins()
	assertNoRecoveryOrder(t, db, bin.ID)
	if eng.returnTried(bin.ID, carrier.ID) {
		t.Error("a faulted robot spent the episode's attempt — the gate must retry free")
	}
	// The fault clears: one attempt, on that status change, and only one.
	cacheRobot(eng, loadedDispatchable("AMR-CR8"))
	eng.sweepCarriedBins()
	eng.sweepStrandedBins()
	if n := len(onDeckOrders(t, db, bin.ID)); n != 1 {
		t.Errorf("%d on-deck orders, want exactly one return", n)
	}

	// A HOLD IS FINAL for the episode.
	held, _ := seedCancelledCarry(t, db, "AMR-CR8H", "CR8-NOCLAIM", "LINE-CR8")
	cacheRobot(eng, loadedDispatchable("AMR-CR8H"))
	eng.sweepCarriedBins()
	eng.sweepCarriedBins()
	if n := countBinActions(t, db, held.ID, actionReturnHeld); n != 1 {
		t.Errorf("%d hold rows after two sweeps, want one", n)
	}

	// A RESTART after a failed return does not retry: the order table, not the
	// map, is the record.
	failed, fcarrier := seedCancelledCarry(t, db, "AMR-CR8R", "CR8-P", "LINE-CR8")
	rec := fcarrier.ID
	dead := testdb.Holding(&orders.Order{EdgeUUID: "cr8-dead-return", OrderType: dispatch.OrderTypeMove, Status: protocol.StatusFailed,
		Quantity: 1, SourceNode: failed.NodeName, DeliveryNode: "CR8-SOMEWHERE",
		SourceIntent: dispatch.SourceIntentOnDeck, OriginClass: protocol.OriginClassNoDemand, RecoversOrderID: &rec}, failed.ID)
	testutil.MustNoErr(t, db.CreateOrder(dead), "a return that failed before the restart")
	forgetReturnAttempts(eng)
	cacheRobot(eng, loadedDispatchable("AMR-CR8R"))
	eng.sweepCarriedBins()
	if n := len(onDeckOrders(t, db, failed.ID)); n != 1 {
		t.Errorf("%d on-deck orders after the restart, want only the failed one", n)
	}
}

// ── 9. E15b: keyed on the episode ───────────────────────────────────────────

// A carrier whose failure leaves its bin to a person (a cargo mismatch) is not
// returned, and that decline is about that carrier. A later cancelled order
// for the same bin is a new episode.
func TestCancelReturn_TheRecordIsKeyedOnTheCarrier(t *testing.T) {
	t.Parallel()
	db := testdb.Open(t)
	eng := newTestEngine(t, db, testdb.NewTrackingBackend())

	g, slot := storeGroupWithSlot(t, db, "CR9")
	seedClaim(t, db, "PROC-CR9", "STY", "LINE-CR9", "CR9-P", g.Name, true)
	bin, first := seedCancelledCarry(t, db, "AMR-CR9", "CR9-P", "LINE-CR9")
	setCarrierTerminalRow(t, db, first, protocol.StatusFailed, codeCargoLedgerMismatch, "cargo does not match the ledger",
		clock.Now().UTC())
	cacheRobot(eng, loadedDispatchable("AMR-CR9"))
	eng.sweepCarriedBins()
	assertNoRecoveryOrder(t, db, bin.ID)

	second := testdb.Holding(&orders.Order{EdgeUUID: "cr9-second", StationUID: "edge.test", OrderType: "retrieve",
		Status: protocol.StatusCancelled, Quantity: 1, DeliveryNode: "LINE-CR9", ProcessNode: "LINE-CR9",
		PayloadCode: "CR9-P"}, bin.ID)
	testutil.MustNoErr(t, db.CreateOrder(second), "a later cancelled order for the same bin")
	eng.sweepCarriedBins()
	ret := theReturn(t, db, bin.ID)
	if ret.RecoversOrderID == nil || *ret.RecoversOrderID != second.ID || ret.DeliveryNode != slot.Name {
		t.Errorf("return %+v, want one recovering order %d into %s", ret, second.ID, slot.Name)
	}
}

// ── 10. E15a: two bins, one deck ────────────────────────────────────────────

func TestCancelReturn_TwoBinsOnOneCarrierNodeHold(t *testing.T) {
	t.Parallel()
	db := testdb.Open(t)
	eng := newTestEngine(t, db, testdb.NewTrackingBackend())

	g, _ := storeGroupWithSlot(t, db, "CR10")
	seedClaim(t, db, "PROC-CR10", "STY", "LINE-CR10", "CR10-P", g.Name, true)
	lifted, _ := seedCancelledCarry(t, db, "AMR-CR10", "CR10-P", "LINE-CR10")
	stale := &bins.Bin{BinTypeID: lifted.BinTypeID, Label: "stale-cr10", NodeID: lifted.NodeID, Status: "available"}
	testutil.MustNoErr(t, db.CreateBin(stale), "a stale bin left on the same carrier node")
	cacheRobot(eng, loadedDispatchable("AMR-CR10"))

	eng.sweepCarriedBins()

	assertNoRecoveryOrder(t, db, lifted.ID)
	assertNoRecoveryOrder(t, db, stale.ID)
	if action, _, detail := lastBinAction(t, db, lifted.ID); action != actionReturnHeld || !strings.Contains(detail, "another bin") {
		t.Errorf("audit = %s %q, want a hold naming the other bin on the node", action, detail)
	}
}

// ── 11. E14: only a deck that is certainly loaded, on a robot that let go ───

func TestCancelReturn_UncertainJackOrBusyRobotOrdersNothing(t *testing.T) {
	t.Parallel()
	db := testdb.Open(t)
	eng := newTestEngine(t, db, testdb.NewTrackingBackend())

	g, _ := storeGroupWithSlot(t, db, "CR11")
	seedClaim(t, db, "PROC-CR11", "STY", "LINE-CR11", "CR11-P", g.Name, true)
	bin, _ := seedCancelledCarry(t, db, "AMR-CR11", "CR11-P", "LINE-CR11")

	moving := loadedDispatchable("AMR-CR11")
	moving.JackState = 2 // mid-travel: no certain reading
	cacheRobot(eng, moving)
	eng.sweepCarriedBins()
	assertNoRecoveryOrder(t, db, bin.ID)

	busy := loadedDispatchable("AMR-CR11")
	busy.Busy = true // the terminate did not take
	cacheRobot(eng, busy)
	eng.sweepCarriedBins()
	assertNoRecoveryOrder(t, db, bin.ID)

	// And it was a stand-down, not a decline: the robot lets go, the return goes.
	cacheRobot(eng, loadedDispatchable("AMR-CR11"))
	eng.sweepCarriedBins()
	theReturn(t, db, bin.ID)
}

// ── 12. E12 and E15c: no deadlock, no double ────────────────────────────────

// A cancel emitted from INSIDE a fulfillment scan — under scanMu, the way a
// reshuffle dissolve cancels — runs the cancel handler synchronously under that
// lock. Nothing cancel-return does may run there: the bin is parked on its
// carrier by branch B, and the return comes from the watch afterwards.
func TestCancelReturn_ACancelUnderTheScannerLockDoesNotDeadlock(t *testing.T) {
	t.Parallel()
	db := testdb.Open(t)
	eng := newTestEngine(t, db, testdb.NewTrackingBackend())

	g, _ := storeGroupWithSlot(t, db, "CR12")
	seedClaim(t, db, "PROC-CR12", "STY", "LINE-CR12", "CR12-P", g.Name, true)
	// A live order carrying a lifted bin at _TRANSIT.
	bin, ord := seedStranded(t, db, "AMR-CR12")
	_, err := db.DB.Exec(`UPDATE bins SET payload_code='CR12-P', claimed_by=$1 WHERE id=$2`, ord.ID, bin.ID)
	testutil.MustNoErr(t, err, "the order holds the bin")
	_, err = db.DB.Exec(`UPDATE orders SET status='in_transit', delivery_node='LINE-CR12', process_node='LINE-CR12',
		payload_code='CR12-P' WHERE id=$1`, ord.ID)
	testutil.MustNoErr(t, err, "the order is live")
	cacheRobot(eng, loadedDispatchable("AMR-CR12"))

	// The scan fails a malformed queued order — under scanMu — and this
	// subscriber cancels the carrying order right there.
	var once sync.Once
	eventbus.SubscribeTyped(eng.Events, func(evt eventbus.TypedEvent[EventType, OrderFailedEvent]) {
		once.Do(func() {
			live, gerr := db.GetOrder(ord.ID)
			if gerr == nil {
				eng.dispatcher.Lifecycle().CancelOrder(live, "edge.test", "cancelled by test",
					dispatch.CancelCause{Code: protocol.TermOperatorCancelled, Actor: "operator:test"})
			}
		})
	}, EventOrderFailed)
	bad := &orders.Order{EdgeUUID: "cr12-bad", StationUID: "edge.test", OrderType: "retrieve",
		Status: protocol.StatusQueued, Quantity: 1, DeliveryNode: "LINE-CR12"}
	testutil.MustNoErr(t, db.CreateOrder(bad), "a queued order the scan will fail")

	done := make(chan struct{})
	go func() { eng.fulfillment.RunOnce(); close(done) }()
	select {
	case <-done:
	case <-time.After(30 * time.Second):
		t.Fatal("the scan did not return: a cancel under scanMu deadlocked")
	}
	c, err := db.GetOrder(ord.ID)
	testutil.MustNoErr(t, err, "re-read the carrying order")
	if c.Status != protocol.StatusCancelled {
		t.Fatalf("setup: the carrying order is %s — the in-scan cancel did not happen", c.Status)
	}
	if got := binNodeName(t, db, bin.ID); got != bins.CarrierNodePrefix+"AMR-CR12" {
		t.Fatalf("bin is at %q, want parked on the carrier by branch B", got)
	}
	assertNoRecoveryOrder(t, db, bin.ID)

	eng.sweepCarriedBins()
	theReturn(t, db, bin.ID)
}

// Both hosts at once: the poll's sweep and the reconciliation sweep race on
// the same bin. One return, and no concurrent map write (run under -race).
func TestCancelReturn_TwoHostsMakeOneReturn(t *testing.T) {
	t.Parallel()
	db := testdb.Open(t)
	eng := newTestEngine(t, db, testdb.NewTrackingBackend())

	g, _ := storeGroupWithSlot(t, db, "CR12B")
	seedClaim(t, db, "PROC-CR12B", "STY", "LINE-CR12B", "CR12B-P", g.Name, true)
	bin, _ := seedCancelledCarry(t, db, "AMR-CR12B", "CR12B-P", "LINE-CR12B")
	cacheRobot(eng, loadedDispatchable("AMR-CR12B"))

	var wg sync.WaitGroup
	for i := 0; i < 4; i++ {
		wg.Add(2)
		go func() { defer wg.Done(); eng.sweepCarriedBins() }()
		go func() { defer wg.Done(); eng.sweepStrandedBins() }()
	}
	wg.Wait()
	if n := len(onDeckOrders(t, db, bin.ID)); n != 1 {
		t.Errorf("%d on-deck orders from two racing hosts, want one", n)
	}
}

// ── 13 and 14. who is eligible ──────────────────────────────────────────────

// Through the watch: every cancelled producer returns — an abandon and a fleet
// stop alike — and so does a failure, while a cargo mismatch's failure and a
// skipped order keep the bin on the deck, and a cancel older than the window is
// not this deck's episode.
func TestCancelReturn_EligibilityThroughTheWatch(t *testing.T) {
	t.Parallel()
	db := testdb.Open(t)
	eng := newTestEngine(t, db, testdb.NewTrackingBackend())
	g, _ := storeGroupWithSlot(t, db, "CR13")
	// A slot for each case that returns, so one return never leaves the next
	// with nowhere to go.
	st := storNodeType(t, db)
	for _, s := range []string{"CR13-S2", "CR13-S3"} {
		testutil.MustNoErr(t, db.CreateNode(&nodes.Node{Name: s, NodeTypeID: &st.ID, ParentID: &g.ID, Enabled: true}),
			"another slot")
	}
	seedClaim(t, db, "PROC-CR13", "STY", "LINE-CR13", "CR13-P", g.Name, true)
	now := clock.Now().UTC()

	cases := []struct {
		robot  string
		status protocol.Status
		code   string
		detail string
		at     time.Time
		want   bool
	}{
		{"AMR-CR13-FAIL", protocol.StatusFailed, string(protocol.TermGraceTimeout), "grace timeout", now, true},
		{"AMR-CR13-CARGO", protocol.StatusFailed, codeCargoLedgerMismatch, "cargo does not match the ledger", now, false},
		{"AMR-CR13-SKIP", protocol.StatusSkipped, string(protocol.TermNotNeeded), "not needed", now, false},
		{"AMR-CR13-ABAN", protocol.StatusCancelled, "", "abandoned: stuck in in_transit past 30m0s", now, true},
		{"AMR-CR13-FLEET", protocol.StatusCancelled, "", "fleet order stopped", now, true},
		{"AMR-CR13-OLD", protocol.StatusCancelled, string(protocol.TermOperatorCancelled), "cancelled by operator", now.Add(-3 * time.Hour), false},
		{"AMR-CR13-FOLD", protocol.StatusFailed, string(protocol.TermGraceTimeout), "grace timeout", now.Add(-3 * time.Hour), false},
	}
	// A failure older than the window is held for a person, with the station
	// told; an old cancel is not this deck's episode and is left alone.
	heldWant := map[string]bool{"AMR-CR13-FOLD": true}
	for _, c := range cases {
		bin, carrier := seedCancelledCarry(t, db, c.robot, "CR13-P", "LINE-CR13")
		setCarrierTerminalRow(t, db, carrier, c.status, c.code, c.detail, c.at)
		cacheRobot(eng, loadedDispatchable(c.robot))
		eng.sweepCarriedBins()
		if got := len(onDeckOrders(t, db, bin.ID)) == 1; got != c.want {
			t.Errorf("%s (%s, %q, %q): returned=%v, want %v", c.robot, c.status, c.code, c.detail, got, c.want)
		}
		if c.want {
			continue
		}
		eng.sweepCarriedBins()
		got, _ := binReturnNotices(t, db, carrier.EdgeUUID)
		held := countBinActions(t, db, bin.ID, actionReturnHeld)
		if want := heldWant[c.robot]; (held == 1 && len(got) == 1 && got[0].State == protocol.BinReturnHeld) != want ||
			(!want && (held != 0 || len(got) != 0)) {
			t.Errorf("%s (%s): %d hold rows and notices %+v after two sweeps, want held once=%v", c.robot, c.status,
				held, got, want)
		}
		// The station's line names no place (the Edge's BinReturnLine): the
		// reason says where the bin is, and the durations as a person reads them.
		if want := fmt.Sprintf("on robot %s; order %d ended 3h 00m ago, outside the 2h 00m window", c.robot,
			carrier.ID); heldWant[c.robot] && len(got) == 1 && got[0].Reason != want {
			t.Errorf("%s: the held notice's reason is %q, want %q", c.robot, got[0].Reason, want)
		}
	}
}

// A dig cancelled while its first leg carries the blocker keeps that leg, and
// neither the stranded sweep nor the carried-bin watch decides anything about
// the bin it carries, with the robot's deck reading loaded and no claim naming
// the bin's part (so a return, were one tried, would have nowhere declared to
// go and be held): no carried_bin_return_held or _ordered row, no return
// order, the blocker still the leg's at _TRANSIT. The integration cell
// TestScenario_KeepStagedChangeover_CancelledWhileItsOwnFetchDigs runs the same
// cancel end to end with a claim naming the blocker's part.
func TestCancelReturn_AKeptDigLegsBinIsLeftToItsLeg(t *testing.T) {
	t.Parallel()
	db := testdb.Open(t)
	eng := newTestEngine(t, db, testdb.NewTrackingBackend())
	d := eng.Dispatcher()
	sc := testdb.SetupCompound(t, db, testdb.CompoundConfig{Prefix: "CR16"})
	d.HandleOrderRequest(testEnvelope(), &protocol.OrderRequest{OrderUUID: "cr16-dig",
		OrderType: dispatch.OrderTypeRetrieve, PayloadCode: sc.Payload.Code, SourceNode: sc.Grp.Name,
		DeliveryNode: sc.LineNode.Name, Quantity: 1})
	parent := testdb.RequireOrderStatus(t, db, "cr16-dig", dispatch.StatusReshuffling)
	legs, err := db.ListChildOrders(parent.ID)
	testutil.MustNoErr(t, err, "the dig's legs")
	if len(legs) < 2 || legs[0].VendorOrderID == "" {
		t.Fatalf("fixture: the dig planned %d leg(s), its first dispatched %v; want the blocker's leg out and the "+
			"target's behind it", len(legs), len(legs) > 0 && legs[0].VendorOrderID != "")
	}
	leg, blocker := legs[0], sc.Blockers[0]
	pick := ""
	for _, c := range leg.Carts {
		if c.BinID == blocker.ID && c.PickStep != nil {
			pick = domain.StepNode(leg, *c.PickStep)
		}
	}
	if pick == "" {
		t.Fatalf("fixture: leg %d names no pickup of the blocker %d", leg.ID, blocker.ID)
	}

	// The leg's robot lifts the blocker: its pickup on record, the bin at
	// _TRANSIT, the deck loaded at rest.
	const robot = "AMR-CR16"
	_, err = db.DB.Exec(`UPDATE orders SET robot_id=$1 WHERE id=$2`, robot, leg.ID)
	testutil.MustNoErr(t, err, "the leg's robot")
	_, err = db.DB.Exec(`INSERT INTO mission_events (order_id, old_state, new_state, blocks_json, detail, created_at)
		VALUES ($1, '', $2, $3, 'test pickup', $4)`, leg.ID, BlockLegState,
		fmt.Sprintf(`[{"blockId":"b1","location":%q,"binTask":"JackLoad"}]`, pick), clock.Now().UTC())
	testutil.MustNoErr(t, err, "the leg's pickup")
	transit, err := db.GetNodeByDotName("_TRANSIT")
	testutil.MustNoErr(t, err, "resolve _TRANSIT")
	testutil.MustNoErr(t, db.MoveBinToTransit(blocker.ID, transit.ID), "the blocker lifted")
	d.HandleTransitForLaneGate(leg.ID, sc.Slots[0].ID)
	cacheRobot(eng, loadedDispatchable(robot))

	d.HandleOrderCancel(testEnvelope(), &protocol.OrderCancel{OrderUUID: "cr16-dig", Reason: "changeover start"})
	cacheRobot(eng, loadedDispatchable(robot))
	eng.sweepStrandedBins()
	eng.sweepCarriedBins()

	for _, action := range []string{actionReturnHeld, actionReturnOrdered} {
		if n := countBinActions(t, db, blocker.ID, action); n != 0 {
			_, _, detail := lastBinAction(t, db, blocker.ID)
			t.Errorf("the watch decided on the kept leg's blocker: %d %s row(s), last %q", n, action, detail)
		}
	}
	if n := len(onDeckOrders(t, db, blocker.ID)); n != 0 {
		t.Errorf("%d return order(s) for the kept leg's blocker, want none", n)
	}
	kept, err := db.GetOrder(leg.ID)
	testutil.MustNoErr(t, err, "reload the leg")
	if protocol.IsTerminal(kept.Status) {
		t.Errorf("the lifted leg %d is %s (%s) after its parent's cancel, want it storing its blocker",
			kept.ID, kept.Status, kept.ErrorDetail)
	}
	b, err := db.GetBin(blocker.ID)
	testutil.MustNoErr(t, err, "reload the blocker")
	if b.NodeName != "_TRANSIT" || b.ClaimedBy == nil || *b.ClaimedBy != leg.ID {
		claimed := int64(0)
		if b.ClaimedBy != nil {
			claimed = *b.ClaimedBy
		}
		t.Errorf("the blocker is at %q claimed by order %d, want at _TRANSIT, the leg's (%d)", b.NodeName, claimed, leg.ID)
	}
}

// Two hosts, two bins, one payload, a source with exactly two free slots: a
// sim rig's shape, where the poll host and the reconciliation host each took
// one bin of a cancelled swap in the same instant, both chose one slot, and the
// loser's one attempt was spent on a lost reservation. Every round must end
// with two live returns to two different slots. Several rounds because the
// interleaving is the scheduler's to pick.
func TestCancelReturn_TwoHostsOnTwoBinsNeverChooseOneSlot(t *testing.T) {
	t.Parallel()
	db := testdb.Open(t)
	eng := newTestEngine(t, db, testdb.NewTrackingBackend())

	for round := 0; round < 6; round++ {
		prefix := fmt.Sprintf("CR15-%d", round)
		grp, _ := storeGroupWithSlot(t, db, prefix)
		st := storNodeType(t, db)
		second := &nodes.Node{Name: prefix + "-S2", NodeTypeID: &st.ID, ParentID: &grp.ID, Enabled: true}
		testutil.MustNoErr(t, db.CreateNode(second), "a second free slot")
		payload := prefix + "-P"
		seedClaim(t, db, "PROC-"+prefix, "STY", "LINE-"+prefix, payload, grp.Name, true)
		a, _ := seedCancelledCarry(t, db, "AMR-"+prefix+"A", payload, "LINE-"+prefix)
		b, _ := seedCancelledCarry(t, db, "AMR-"+prefix+"B", payload, "LINE-"+prefix)
		cacheRobot(eng, loadedDispatchable("AMR-"+prefix+"A"))
		cacheRobot(eng, loadedDispatchable("AMR-"+prefix+"B"))

		var wg sync.WaitGroup
		wg.Add(2)
		go func() { defer wg.Done(); eng.sweepCarriedBins() }()
		go func() { defer wg.Done(); eng.sweepStrandedBins() }()
		wg.Wait()

		ra, rb := theReturn(t, db, a.ID), theReturn(t, db, b.ID)
		if protocol.IsTerminal(ra.Status) || protocol.IsTerminal(rb.Status) || ra.DeliveryNode == rb.DeliveryNode {
			t.Fatalf("round %d: returns %d→%s (%s) and %d→%s (%s) — two hosts must not choose one slot",
				round, ra.ID, ra.DeliveryNode, ra.Status, rb.ID, rb.DeliveryNode, rb.Status)
		}
	}
}

// ── the overflow hop ─────────────────────────────────────────────────────────

// kanbanAtLevel is a kanban of one carrier type at its declared level
// (one slot holds the level's one empty, one slot stands free), DECLARED by the
// press's produce claim as where it draws empties, with `overflow` as the kanban's
// configured overflow destination ("" for none).
func kanbanAtLevel(t *testing.T, db *store.DB, prefix string, binTypeID int64, press *nodes.Node, overflow string) *nodes.Node {
	t.Helper()
	kanbanNode, full := storeGroupWithSlot(t, db, prefix)
	st := storNodeType(t, db)
	testutil.MustNoErr(t, db.CreateNode(&nodes.Node{Name: prefix + "-S2", NodeTypeID: &st.ID, ParentID: &kanbanNode.ID, Enabled: true}),
		"a free slot: the kanban refuses for its LEVEL, not for room")
	testutil.MustNoErr(t, db.CreateBin(&bins.Bin{BinTypeID: binTypeID, Label: prefix + "-resident",
		NodeID: &full.ID, Status: "available"}), "the empty that makes the level")
	testutil.MustNoErr(t, db.SetKanbanLevel(store.KanbanLevel{GroupNodeID: kanbanNode.ID, BinTypeID: binTypeID, Want: 1}),
		"a level of one")
	seedRoleClaim(t, db, "PROC-"+prefix, press.Name, protocol.ClaimRoleProduce, prefix+"-PART", kanbanNode.Name, "")
	return kanbanNode
}

// evacOff makes the carried bin an evacuation off `node` (a press or a line):
// its process is that node.
func evacOff(t *testing.T, db *store.DB, robot, payload string, node *nodes.Node) (*bins.Bin, *orders.Order) {
	t.Helper()
	b, o := seedCancelledCarry(t, db, robot, payload, "")
	_, err := db.DB.Exec(`UPDATE orders SET source_node=$1, delivery_node='OUTBOUND', process_node=$1,
		order_type='move' WHERE id=$2`, node.Name, o.ID)
	testutil.MustNoErr(t, err, "make it an evacuation off "+node.Name)
	return b, o
}

// Each case on its own database, because the empties walk is plant-wide.
func TestCancelReturn_AKanbanAtLevelHolds(t *testing.T) {
	t.Parallel()

	t.Run("at level with no overflow: hold, saying why", func(t *testing.T) {
		t.Parallel()
		db := testdb.Open(t)
		eng := newTestEngine(t, db, testdb.NewTrackingBackend())
		press := &nodes.Node{Name: "CR16B-PRESS", Enabled: true}
		testutil.MustNoErr(t, db.CreateNode(press), "create press")
		b, _ := evacOff(t, db, "AMR-CR16B", "", press)
		kanbanAtLevel(t, db, "CR16B-KANBAN", b.BinTypeID, press, "")
		cacheRobot(eng, loadedDispatchable("AMR-CR16B"))
		eng.sweepCarriedBins()
		assertNoRecoveryOrder(t, db, b.ID)
		if action, _, detail := lastBinAction(t, db, b.ID); action != actionReturnHeld ||
			!strings.Contains(detail, "at its declared level and it names no overflow") {
			t.Errorf("audit = %s %q, want a hold naming the level and the missing overflow", action, detail)
		}
	})

	t.Run("any other refusal: no hop", func(t *testing.T) {
		t.Parallel()
		db := testdb.Open(t)
		eng := newTestEngine(t, db, testdb.NewTrackingBackend())
		// A payload bin offered to a kanban is refused for what it
		// carries, not for the level — overflow or not.
		press := &nodes.Node{Name: "CR16C-PRESS", Enabled: true}
		testutil.MustNoErr(t, db.CreateNode(press), "create press")
		market, _ := storeGroupWithSlot(t, db, "CR16C-MKT")
		c, _ := evacOff(t, db, "AMR-CR16C", "CR16C-P", press)
		kanbanNode := kanbanAtLevel(t, db, "CR16C-KANBAN", c.BinTypeID, press, market.Name)
		seedClaim(t, db, "PROC-CR16C", "STY", "LINE-CR16C", "CR16C-P", kanbanNode.Name, true)
		cacheRobot(eng, loadedDispatchable("AMR-CR16C"))
		eng.sweepCarriedBins()
		assertNoRecoveryOrder(t, db, c.ID)
		if action, _, detail := lastBinAction(t, db, c.ID); action != actionReturnHeld ||
			strings.Contains(detail, "overflow") || !strings.Contains(detail, "empties-only") {
			t.Errorf("audit = %s %q, want a hold for the empties-only fence and no hop", action, detail)
		}
	})
}

// ── the drift guard: what this policy names is what the finder serves ───────

// Every place the declarations name, resolved to the concrete node the policy
// would set a bin down on, is a node at which the finder's own predicate finds
// that bin: BinSourceableSQL (via FindSourceBinFIFO) for a full (a consume
// claim's inbound source, a produce claim's outbound), the empty carrier
// predicate (FindEmptyCompatibleBin) for an empty. One fixture; the two
// halves — store/return_sources.go and the find SQL — pinned against each other.
func TestReturnSources_LandWhereTheFinderLooks(t *testing.T) {
	t.Parallel()
	db := testdb.Open(t)
	eng := newTestEngine(t, db, testdb.NewTrackingBackend())

	grp, _ := storeGroupWithSlot(t, db, "DG-SRC")
	seedRoleClaim(t, db, "PROC-DG1", "DG-LINE", protocol.ClaimRoleConsume, "DG-P", grp.Name, "")
	outGrp, _ := storeGroupWithSlot(t, db, "DG-OUT")
	seedRoleClaim(t, db, "PROC-DG2", "DG-LINE2", protocol.ClaimRoleConsume, "DG-Q", "", outGrp.Name)
	fgGrp, _ := storeGroupWithSlot(t, db, "DG-FG")
	seedRoleClaim(t, db, "PROC-DG3", "DG-LINE3", protocol.ClaimRoleProduce, "DG-R", "", fgGrp.Name)

	check := func(payload string, carrierNode string) {
		t.Helper()
		b, carrier := seedCancelledCarry(t, db, "AMR-DG-"+payload, payload, carrierNode)
		srcs, err := eng.dispatcher.HomeSources(b, carrier)
		testutil.MustNoErr(t, err, "returnSources")
		if len(srcs) == 0 {
			t.Fatalf("no declared place for %q — the fixture declares one", payload)
		}
		for _, s := range srcs {
			dest, why := eng.dispatcher.StoreInto(s.Node, b, nil)
			if dest == nil {
				t.Fatalf("%s refused (%s) in a fixture with room", s.Name, why)
			}
			// A carried full has units: counted to nothing it would be no stock
			// (helpers.BinCarriesSourceableStockSQL), and no finder's.
			_, err := db.DB.Exec(`UPDATE bins SET node_id=$1, status='available', manifest_confirmed=true,
				uop_remaining = CASE WHEN payload_code <> '' THEN 10 ELSE 0 END WHERE id=$2`, dest.ID, b.ID)
			testutil.MustNoErr(t, err, "stand the bin at "+dest.Name)
			var found *bins.Bin
			if payload != "" {
				found, err = db.FindSourceBinFIFO(payload, 0)
			} else {
				found, err = db.FindEmptyCompatibleBin("DG-Q", "", 0, bins.EmptyFence{}, reservations.Anyone, domain.Height{})
			}
			if err != nil || found == nil || found.ID != b.ID {
				t.Errorf("%s: the bin set down at %s (declared via %s) is not what the finder finds (got %v, %v) — "+
					"return_sources.go names a place the find predicate excludes", payload, dest.Name, s.Name, found, err)
			}
		}
	}
	check("DG-P", "DG-LINE")
	check("", "DG-LINE2")
	check("DG-R", "DG-LINE3")
}

// TestBinHome_EachRuleInItsOrder pins the one home chooser
// (dispatch.Dispatcher.BinHome), one case per rule. In each case the rules
// before it do not apply and a later rule would answer differently. The walk's
// answer, where nothing earlier applies, is BH-SRC-S1: the line's consume claim
// sources the part from BH-SRC-GRP. want "" is a refusal: the bin stays where it is.
func TestBinHome_EachRuleInItsOrder(t *testing.T) {
	t.Parallel()
	type setup func(t *testing.T, db *store.DB, binID int64)
	binSet := func(set string) setup {
		return func(t *testing.T, db *store.DB, binID int64) {
			_, err := db.DB.Exec(`UPDATE bins SET `+set+` WHERE id=$1`, binID)
			testutil.MustNoErr(t, err, "the bin: "+set)
		}
	}
	type claimAt struct {
		node                           string
		role                           protocol.ClaimRole
		inbound, outbound, contain, ph string
	}
	cases := []struct {
		name   string
		claims []claimAt
		lift   string // where the order first lifted the bin; "" for none
		drop   string // where its plan set it down; "" keeps BH-LINE
		proc   string // the order's process node; "" keeps BH-LINE
		setup  setup
		want   string
	}{
		{name: "0 on hold, to its line's containment", lift: "BH-LINE",
			claims: []claimAt{{node: "BH-LINE", role: protocol.ClaimRoleConsume, inbound: "BH-SRC-GRP", contain: "BH-CONT"}},
			setup:  binSet("quality_hold=true"),
			want:   "BH-CONT"},
		{name: "0 on hold with no route, on to its order's drop", lift: "BH-LINE", drop: "BH-DOCK",
			setup: binSet("quality_hold=true"), want: "BH-DOCK"},
		{name: "0 on hold with no route, stays", lift: "BH-LINE",
			setup: binSet("quality_hold=true")},
		{name: "1 set aside, back on its position", lift: "BH-LINE", want: "BH-LINE"},
		{name: "2 a partial off a produce line, to its partial home", lift: "BH-PL", drop: "BH-DOCK", proc: "BH-PL",
			claims: []claimAt{{node: "BH-PL", role: protocol.ClaimRoleProduce, outbound: "BH-OUT-GRP", ph: "BH-PH"}},
			setup:  binSet("uop_remaining=4"),
			want:   "BH-PH"},
		{name: "3 fetched off a group's slot, back to the group", lift: "BH-FET-S1", want: "BH-FET-S1"},
		{name: "3 fetched off a node, back to it", lift: "BH-SPOT", want: "BH-SPOT"},
		{name: "3 the node it was fetched off taken, by what it is", lift: "BH-SPOT",
			setup: func(t *testing.T, db *store.DB, _ int64) {
				spot, err := db.GetNodeByDotName("BH-SPOT")
				testutil.MustNoErr(t, err, "the spot")
				binAt(t, db, spot, "BH-P")
			},
			want: "BH-SRC-S1"},
		{name: "4 contained at its line, to containment", lift: "BH-LINE", drop: "BH-DOCK",
			claims: []claimAt{{node: "BH-LINE", role: protocol.ClaimRoleConsume, inbound: "BH-SRC-GRP", contain: "BH-CONT"}},
			setup: func(t *testing.T, db *store.DB, _ int64) {
				testutil.MustNoErr(t, db.SetPayloadContainment("BH-P", "alert", "tester", true), "contain the part")
			},
			want: "BH-CONT"},
		{name: "5 a finished full off a produce line, to its outbound", lift: "BH-PL", drop: "BH-DOCK", proc: "BH-PL",
			claims: []claimAt{{node: "BH-PL", role: protocol.ClaimRoleProduce, outbound: "BH-OUT-GRP"}},
			setup:  binSet("uop_remaining=10"),
			want:   "BH-OUT-S1"},
		{name: "5 a full of parts, to its line's inbound source", want: "BH-SRC-S1"},
		{name: "6 a part no claim names, stays",
			setup: binSet("payload_code='BH-NONE'")},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			t.Parallel()
			db := testdb.Open(t)
			eng := newTestEngine(t, db, testdb.NewTrackingBackend())
			testutil.MustNoErr(t, db.CreatePayload(&payloads.Payload{Code: "BH-P", Description: "home part",
				UOPCapacity: 10}), "payload")
			for _, g := range []string{"BH-SRC", "BH-FET", "BH-OUT"} {
				storeGroupWithSlot(t, db, g)
			}
			for _, n := range []string{"BH-LINE", "BH-PL", "BH-SPOT", "BH-CONT", "BH-PH", "BH-DOCK"} {
				testutil.MustNoErr(t, db.CreateNode(&nodes.Node{Name: n, Enabled: true}), "node "+n)
			}
			claims := c.claims
			if claims == nil || claims[0].node != "BH-LINE" {
				claims = append([]claimAt{{node: "BH-LINE", role: protocol.ClaimRoleConsume, inbound: "BH-SRC-GRP"}}, claims...)
			}
			for i, cl := range claims {
				proc := fmt.Sprintf("PROC-BH%d", i)
				testutil.MustNoErr(t, db.ReplacePlantClaims(proc,
					[]plantclaims.StyleRow{{ProcessID: proc, StyleID: "STY", ConfigGen: 1, IsActive: true}},
					[]plantclaims.ClaimRow{{ProcessID: proc, StyleID: "STY", CoreNodeName: cl.node, Role: cl.role,
						SwapMode: protocol.SwapModeSimple, PayloadCode: "BH-P", InboundSource: cl.inbound,
						OutboundDestination: cl.outbound, ContainmentDestination: cl.contain,
						PartialDestination: cl.ph}}, 0), "claim at "+cl.node)
			}
			bin, carrier := seedCancelledCarry(t, db, "AMR-BH", "BH-P", "BH-LINE")
			drop, proc := cmp.Or(c.drop, "BH-LINE"), cmp.Or(c.proc, "BH-LINE")
			_, err := db.DB.Exec(`UPDATE orders SET source_node=$1, delivery_node=$2, process_node=$3 WHERE id=$4`,
				c.lift, drop, proc, carrier.ID)
			testutil.MustNoErr(t, err, "the order's trip")
			if c.setup != nil {
				c.setup(t, db, bin.ID)
			}
			bin, err = db.GetBin(bin.ID)
			testutil.MustNoErr(t, err, "reload the bin")
			carrier, err = db.GetOrder(carrier.ID)
			testutil.MustNoErr(t, err, "reload the order")

			dest, why, err := eng.dispatcher.BinHome(bin, carrier)
			got := ""
			if err == nil {
				got = dest.Name
			}
			if got != c.want {
				t.Errorf("home %q (%s; refusal: %v), want %q", got, why, err, c.want)
			}
		})
	}
}

// TestTakeHome_WhereEachBinOnAKeptSpotGoes is where each way a bin can stand
// on a keep-staged spot goes when it is taken home (dispatch.Dispatcher.
// TakeHome), in both roles, beside where today's return sends it: the inbound
// source of the claim the spot was kept for, since what comes from inbound
// returns to inbound. A row whose home is not that names why, so a change of
// destination is a diff of this table. The plant: TH-LINE
// claims TH-A, sourced from TH-SRC-GRP; consume sends its empties to TH-OUT,
// produce finishes to TH-FG and keeps partials at TH-PH; TH-B is TH-LB's part,
// from TH-BSRC.
func TestTakeHome_WhereEachBinOnAKeptSpotGoes(t *testing.T) {
	t.Parallel()
	consume, produce := protocol.ClaimRoleConsume, protocol.ClaimRoleProduce
	const setAside = `[{"action":"pickup","node":"TH-LINE"},{"action":"dropoff","node":"TH-SPOT"},` +
		`{"action":"pickup","node":"TH-SPOT"},{"action":"dropoff","node":"TH-LINE"}]`
	cases := []struct {
		role  protocol.ClaimRole
		name  string
		part  string // what the bin holds, "" for an empty
		uop   int
		from  string // where the order that set it on the spot lifted it; "" for no order on record
		steps string // that order's plan, when it is not a plain move from to the spot
		moved bool   // the claim's inbound source became TH-SRC2-GRP after the bin landed
		today string // where today's return sends it
		want  string // where it goes home now: a group, or a node
		why   string // why want is not today; "" when they agree
	}{
		{role: consume, name: "a full spare its refill delivered", part: "TH-A", uop: 10, from: "TH-SRC-S1",
			today: "TH-SRC-GRP", want: "TH-SRC-GRP"},
		{role: consume, name: "a partial spare its refill delivered", part: "TH-A", uop: 4, from: "TH-SRC-S1",
			today: "TH-SRC-GRP", want: "TH-SRC-GRP"},
		{role: consume, name: "an empty an order brought from the empties' drop", from: "TH-OUT-S1",
			today: "TH-SRC-GRP", want: "TH-OUT-GRP",
			why: "back where its order fetched it, not into the market of full parts"},
		{role: consume, name: "another part's full its refill delivered", part: "TH-B", uop: 10, from: "TH-BSRC-S1",
			today: "TH-BSRC-GRP", want: "TH-BSRC-GRP"},
		{role: consume, name: "a full no order on record set down", part: "TH-A", uop: 10,
			today: "TH-SRC-GRP", want: "TH-SRC-GRP"},
		{role: consume, name: "an empty no order on record set down",
			today: "TH-SRC-GRP", want: "TH-OUT-GRP",
			why: "by what it is: an empty goes where the claim declares its empties go"},
		{role: consume, name: "a part-used full an order lifted off the line", part: "TH-A", uop: 4, from: "TH-LINE",
			today: "TH-SRC-GRP", want: "TH-SRC-GRP"},
		{role: consume, name: "the line's bin a tool change set aside, cut short", part: "TH-A", uop: 4,
			from: "TH-LINE", steps: setAside, today: "TH-SRC-GRP", want: "TH-LINE",
			why: "a set-aside bin goes back on the line it was lifted off"},
		{role: consume, name: "a full spare delivered before the claim's source moved", part: "TH-A", uop: 10,
			from: "TH-SRC-S1", moved: true, today: "TH-SRC2-GRP", want: "TH-SRC-GRP",
			why: "back where its refill fetched it, not the claim's source as it reads now"},

		{role: produce, name: "an empty spare its refill delivered", from: "TH-SRC-S1",
			today: "TH-SRC-GRP", want: "TH-SRC-GRP"},
		{role: produce, name: "a partial spare its partial home delivered", part: "TH-A", uop: 4, from: "TH-PH-S1",
			today: "TH-SRC-GRP", want: "TH-PH-GRP",
			why: "a bin with parts goes back to its partial home, not into the empties' source"},
		{role: produce, name: "a full of its part an order brought from finished goods", part: "TH-A", uop: 10,
			from: "TH-FG-S1", today: "TH-SRC-GRP", want: "TH-FG-GRP",
			why: "a bin with parts goes back where its order fetched it, not into the empties' source"},
		{role: produce, name: "another part's full an order delivered", part: "TH-B", uop: 10, from: "TH-BSRC-S1",
			today: "TH-SRC-GRP", want: "TH-BSRC-GRP",
			why: "a bin with parts goes back where its order fetched it, not into the empties' source"},
		{role: produce, name: "an empty no order on record set down",
			today: "TH-SRC-GRP", want: "TH-SRC-GRP"},
		{role: produce, name: "a full no order on record set down", part: "TH-A", uop: 10,
			today: "TH-SRC-GRP", want: "TH-FG-GRP",
			why: "by what it is: a finished full goes to the claim's outbound"},
		{role: produce, name: "a partial an order lifted off the line", part: "TH-A", uop: 4, from: "TH-LINE",
			today: "TH-SRC-GRP", want: "TH-PH-GRP",
			why: "a partial off a produce line goes to its partial home"},
		{role: produce, name: "the line's bin a tool change set aside, cut short", part: "TH-A", uop: 4,
			from: "TH-LINE", steps: setAside, today: "TH-SRC-GRP", want: "TH-LINE",
			why: "a set-aside bin goes back on the line it was lifted off"},
		{role: produce, name: "an empty spare delivered before the claim's source moved", from: "TH-SRC-S1",
			moved: true, today: "TH-SRC2-GRP", want: "TH-SRC-GRP",
			why: "back where its refill fetched it, not the claim's source as it reads now"},
	}
	for _, c := range cases {
		t.Run(string(c.role)+"/"+c.name, func(t *testing.T) {
			t.Parallel()
			if (c.want == c.today) != (c.why == "") {
				t.Fatalf("today %q, want %q, why %q: a row that changes the destination says why, and only such a row",
					c.today, c.want, c.why)
			}
			eng, db := takeHomePlant(t, c.role, c.moved)
			bin := takeHomeBin(t, db, c.part, c.uop)
			if c.from != "" {
				status := protocol.StatusConfirmed
				if c.steps != "" {
					status = protocol.StatusCancelled
				}
				o := &orders.Order{EdgeUUID: "th-" + bin.Label, StationUID: "edge.test", OrderType: protocol.OrderTypeMove,
					Status: status, Quantity: 1, SourceNode: c.from, DeliveryNode: "TH-SPOT", ProcessNode: "TH-LINE",
					PayloadCode: c.part, StepsJSON: c.steps}
				o.HoldFromBirth(bin.ID)
				testutil.MustNoErr(t, db.CreateOrder(o), "the order that set the bin on the spot")
			}
			bin, err := db.GetBin(bin.ID)
			testutil.MustNoErr(t, err, "reload the bin")

			dest, note, by, err := eng.dispatcher.TakeHome(bin)
			if (by == nil) != (c.from == "") {
				t.Errorf("TakeHome handed BinHome order %v, want the order that set the bin on the spot (none: %v)",
					by, c.from == "")
			}
			got := ""
			if err == nil {
				got = dest.Name
				if dest.ParentID != nil {
					if p, perr := db.GetNode(*dest.ParentID); perr == nil && p.NodeTypeCode == protocol.NodeClassNGRP {
						got = p.Name
					}
				}
			}
			if got != c.want {
				t.Errorf("taken home to %q (%s; refusal: %v), want %q", got, note, err, c.want)
			}
		})
	}
}

// A STATION'S TAKE-HOME IS A MOVE TO WHERE TAKEHOME SENDS THE BIN. The Edge
// names the bin and the spot it stands on and no destination
// (protocol.OrderTypeTakeHome); Core writes a move to the bin's home, or
// refuses in words the board shows: a bin not on the spot, one another order
// holds (that order moves it), one with no home.
// MUTATION: drop the take-home branch of Dispatcher.HandleOrderRequest: every
// row is refused as a type no planner serves.
func TestTakeHome_TheStationsAskIsAMoveToItsHome(t *testing.T) {
	t.Parallel()
	held := func(t *testing.T, db *store.DB, bin *bins.Bin) {
		o := &orders.Order{EdgeUUID: "th-holder", StationUID: "edge.test", OrderType: protocol.OrderTypeMove,
			Status: protocol.StatusQueued, Quantity: 1, SourceNode: "TH-SPOT", DeliveryNode: "TH-LINE"}
		o.HoldFromBirth(bin.ID)
		testutil.MustNoErr(t, db.CreateOrder(o), "an order holding the bin")
		testdb.ClaimBinForTest(t, db, bin.ID, o.ID)
		testdb.SeedDispatched(t, db, o.ID, "th-job")
	}
	homeless := func(t *testing.T, db *store.DB, bin *bins.Bin) {
		testutil.MustNoErr(t, db.CreatePayload(&payloads.Payload{Code: "TH-Z", Description: "TH-Z", UOPCapacity: 10}),
			"a part no claim names")
		_, err := db.DB.Exec(`UPDATE bins SET payload_code='TH-Z' WHERE id=$1`, bin.ID)
		testutil.MustNoErr(t, err, "the bin holds it")
	}
	cases := []struct {
		name   string
		source string // the node the station says the bin stands on
		setup  func(t *testing.T, db *store.DB, bin *bins.Bin)
		want   string // the move's destination group; "" for a refusal
		code   protocol.TermCode
		detail string
	}{
		{name: "a full spare goes back where its part comes from", source: "TH-SPOT", want: "TH-SRC-GRP"},
		{name: "a bin not on the spot", source: "TH-LINE", code: protocol.TermNoSourceBin, detail: "not at that source"},
		{name: "a bin another order holds", source: "TH-SPOT", setup: held, code: protocol.TermNoSourceBin,
			detail: "held for another order"},
		{name: "a bin with no home", source: "TH-SPOT", setup: homeless, code: protocol.TermNoStorage,
			detail: "no home with room"},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			t.Parallel()
			eng, db := takeHomePlant(t, protocol.ClaimRoleConsume, false)
			bin := takeHomeBin(t, db, "TH-A", 10)
			if c.setup != nil {
				c.setup(t, db, bin)
			}
			const uuid = "th-take-home"
			eng.dispatcher.HandleOrderRequest(testEnvelope(), &protocol.OrderRequest{OrderUUID: uuid,
				OrderType: protocol.OrderTypeTakeHome, SourceNode: c.source, BinID: bin.ID, ProcessNode: "TH-LINE"})
			order, oerr := db.GetOrderByUUID(uuid)
			refusal := takeHomeRefusal(t, db, uuid)
			if c.want == "" {
				if oerr == nil {
					t.Fatalf("order %d written for a refused take-home", order.ID)
				}
				if refusal == nil || refusal.ErrorCode != string(c.code) || !strings.Contains(refusal.Detail, c.detail) {
					t.Fatalf("refusal = %+v, want code %s with %q", refusal, c.code, c.detail)
				}
				return
			}
			testutil.MustNoErr(t, oerr, "the take-home's order")
			if refusal != nil {
				t.Fatalf("refused (%+v), want a move", refusal)
			}
			dest, err := db.GetNodeByDotName(order.DeliveryNode)
			testutil.MustNoErr(t, err, "its destination")
			got := dest.Name
			if dest.ParentID != nil {
				if p, perr := db.GetNode(*dest.ParentID); perr == nil {
					got = p.Name
				}
			}
			if order.OrderType != protocol.OrderTypeMove || order.SourceNode != "TH-SPOT" || got != c.want {
				t.Errorf("order = %s %s -> %s (in %s), want a move off TH-SPOT into %s", order.OrderType,
					order.SourceNode, order.DeliveryNode, got, c.want)
			}
			if cart, err := order.OnlyBin(); err != nil || cart == nil || *cart != bin.ID {
				t.Errorf("the move carries bin %v (%v), want %d", cart, err, bin.ID)
			}
		})
	}
}

// takeHomeRefusal is the order.error Core queued for uuid, nil for none.
func takeHomeRefusal(t *testing.T, db *store.DB, uuid string) *protocol.OrderError {
	t.Helper()
	rows, err := db.Query(`SELECT payload FROM outbox WHERE msg_type=$1`, string(protocol.TypeOrderError))
	testutil.MustNoErr(t, err, "read outbox")
	defer rows.Close()
	for rows.Next() {
		var raw []byte
		testutil.MustNoErr(t, rows.Scan(&raw), "scan outbox")
		var env protocol.Envelope
		testutil.MustNoErr(t, json.Unmarshal(raw, &env), "envelope")
		var e protocol.OrderError
		testutil.MustNoErr(t, json.Unmarshal(env.Payload, &e), "order.error")
		if e.OrderUUID == uuid {
			return &e
		}
	}
	testutil.MustNoErr(t, rows.Err(), "iterate outbox")
	return nil
}

// takeHomePlant is the plant TestTakeHome_WhereEachBinOnAKeptSpotGoes names,
// TH-LINE's claim in role, its source moved to TH-SRC2-GRP when moved, and an
// engine on it.
func takeHomePlant(t *testing.T, role protocol.ClaimRole, moved bool) (*Engine, *store.DB) {
	t.Helper()
	db := testdb.Open(t)
	eng := newTestEngine(t, db, testdb.NewTrackingBackend())
	for _, p := range []string{"TH-A", "TH-B"} {
		testutil.MustNoErr(t, db.CreatePayload(&payloads.Payload{Code: p, Description: p, UOPCapacity: 10}), "payload "+p)
	}
	for _, g := range []string{"TH-SRC", "TH-SRC2", "TH-OUT", "TH-FG", "TH-PH", "TH-BSRC"} {
		storeGroupWithSlot(t, db, g)
	}
	for _, n := range []string{"TH-LINE", "TH-SPOT", "TH-LB"} {
		testutil.MustNoErr(t, db.CreateNode(&nodes.Node{Name: n, Enabled: true}), "node "+n)
	}
	line := plantclaims.ClaimRow{ProcessID: "PROC-TH", StyleID: "STY", CoreNodeName: "TH-LINE", Role: role,
		SwapMode: protocol.SwapModeTwoRobot, PayloadCode: "TH-A", InboundSource: "TH-SRC-GRP",
		OutboundDestination: "TH-OUT-GRP"}
	if role == protocol.ClaimRoleProduce {
		line.OutboundDestination, line.PartialDestination = "TH-FG-GRP", "TH-PH-GRP"
	}
	if moved {
		line.InboundSource = "TH-SRC2-GRP"
	}
	for _, cl := range []plantclaims.ClaimRow{line, {ProcessID: "PROC-THB", StyleID: "STY", CoreNodeName: "TH-LB",
		Role: protocol.ClaimRoleConsume, SwapMode: protocol.SwapModeTwoRobot, PayloadCode: "TH-B",
		InboundSource: "TH-BSRC-GRP"}} {
		testutil.MustNoErr(t, db.ReplacePlantClaims(cl.ProcessID,
			[]plantclaims.StyleRow{{ProcessID: cl.ProcessID, StyleID: "STY", ConfigGen: 1, IsActive: true}},
			[]plantclaims.ClaimRow{cl}, 0), "claim at "+cl.CoreNodeName)
	}
	return eng, db
}

// takeHomeBin is bin TH-BIN on TH-SPOT holding uop of part ("" for an empty).
func takeHomeBin(t *testing.T, db *store.DB, part string, uop int) *bins.Bin {
	t.Helper()
	spot, err := db.GetNodeByDotName("TH-SPOT")
	testutil.MustNoErr(t, err, "the spot")
	bt := &bins.BinType{Code: "TH-CRT", Description: "cart"}
	testutil.MustNoErr(t, db.CreateBinType(bt), "bin type")
	bin := &bins.Bin{BinTypeID: bt.ID, Label: "TH-BIN", NodeID: &spot.ID, Status: "available"}
	testutil.MustNoErr(t, db.CreateBin(bin), "the bin on the spot")
	_, err = db.DB.Exec(`UPDATE bins SET payload_code=$1, uop_remaining=$2 WHERE id=$3`, part, uop, bin.ID)
	testutil.MustNoErr(t, err, "what the bin holds")
	return bin
}
