//go:build docker

package engine

import (
	"cmp"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"shingo/protocol"
	"shingo/protocol/clock"
	"shingo/protocol/testutil"
	"shingocore/dispatch"
	"shingocore/fleet"
	"shingocore/fleet/simulator"
	"shingocore/internal/testdb"
	"shingocore/scenerow/scenerowtest"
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

// ── 7b. a robot that still stands at the bin's home ─────────────────────────

// stillHome is a cancelled carry whose bin's home is the slot named home on the
// map (scenerowtest), under a robot last polled as robot stands. The slot is
// flat, or the mouth of a lane.
func stillHome(t *testing.T, eng *Engine, db *store.DB, home string, inLane bool, robot fleet.RobotStatus, polledAt time.Time) *bins.Bin {
	t.Helper()
	var grp, slot *nodes.Node
	if inLane {
		g, _, slots := laneGroup(t, db, "OUT", 1, 1)
		grp, slot = g, slots[0][0]
	} else {
		grp, slot = storeGroupWithSlot(t, db, "OUT")
	}
	_, err := db.DB.Exec(`UPDATE nodes SET name=$1 WHERE id=$2`, home, slot.ID)
	testutil.MustNoErr(t, err, "name the slot as the map does")
	seedClaim(t, db, "PROC-OUT", "STY", "LINE-OUT", "OUT-P", grp.Name, true)
	bin, _ := seedCancelledCarry(t, db, robot.VehicleID, "OUT-P", "LINE-OUT")
	cacheRobot(eng, robot)
	eng.robotsMu.Lock()
	eng.latestPoll, eng.latestPollAt = []fleet.RobotStatus{robot}, polledAt
	eng.robotsMu.Unlock()
	return bin
}

// TestBinHome_ARobotStillAtTheSpotIsSentOutFirst: an order that only sets a bin
// down goes to a mark in front of the spot first while its robot still stands
// at that spot, by the point the robot names or the last one it named, from the
// watch and from the Return button alike. In every other case it is the drop
// alone. Each case names what the robot is sent, stop by stop.
//
// Scar: the fleet plans from the robot's last finished task, the lift at the
// spot's own point. An order straight back to it had an empty way: the fleet set
// it running, sent the robot nothing, and the robot stood there with the bin.
// cost: 12 leaves, each its own cloned database: each sends its own order.
func TestBinHome_ARobotStillAtTheSpotIsSentOutFirst(t *testing.T) {
	t.Parallel()
	const spot = "SEP_1" // on AP21, entered from LM21 (scenerowtest)
	// behind is the map with SEP_1 entered from SEP_2's point and no mark.
	behind := func() []*domain.SceneEdge {
		edges := scenerowtest.Edges()
		for _, e := range edges {
			if e.FromName == "LM21" && e.ToName == "AP21" {
				e.FromName = "AP22"
			}
		}
		return edges
	}
	for name, tc := range map[string]struct {
		home          string // SEP_1 unless named
		current, last string
		button        bool
		inLane        bool
		noMap         bool
		edges         func() []*domain.SceneEdge
		pollAge       time.Duration
		want          []string
	}{
		"on the spot's point":                    {current: "AP21", last: "LM21", want: []string{"LM21", spot}},
		"half out, no point named":               {last: "AP21", want: []string{"LM21", spot}},
		"on the spot's point, the Return button": {current: "AP21", button: true, want: []string{"LM21", spot}},
		"half out, the Return button":            {last: "AP21", button: true, want: []string{"LM21", spot}},
		"two marks lead in, the first by name":   {home: "THRU_2", current: "AP32", want: []string{"LM31", "THRU_2"}},
		"at another point":                       {current: "LM21", last: "AP21", want: []string{spot}},
		"between two others":                     {last: "LM21", want: []string{spot}},
		"no point named at all":                  {want: []string{spot}},
		"no map":                                 {current: "AP21", noMap: true, want: []string{spot}},
		"a slot no mark leads into":              {current: "AP21", edges: behind, want: []string{spot}},
		"a stale reading":                        {current: "AP21", pollAge: polledRobotFresh + time.Second, want: []string{spot}},
		"a drop in a lane":                       {current: "AP21", inLane: true, want: []string{"OUT-GRP-WAIT"}},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			db := testdb.Open(t)
			backend := testdb.NewTrackingBackend()
			eng := newTestEngine(t, db, backend)
			if !tc.noMap {
				edges := scenerowtest.Edges
				if tc.edges != nil {
					edges = tc.edges
				}
				testutil.MustNoErr(t, db.ReplaceAreaScene(scenerowtest.Area, scenerowtest.Points(), edges()), "sync the map")
			}
			robot := loadedDispatchable("AMR-OUT")
			robot.CurrentStation, robot.LastStation = tc.current, tc.last
			bin := stillHome(t, eng, db, cmp.Or(tc.home, spot), tc.inLane, robot, time.Now().Add(-tc.pollAge))
			if tc.button {
				_, _, err := eng.RecoverCarriedBin(bin.ID, "operator:test")
				testutil.MustNoErr(t, err, "press Return")
			} else {
				eng.sweepCarriedBins()
			}

			reqs := backend.CreateRequests()
			if len(reqs) != 1 {
				t.Fatalf("orders sent = %d, want 1", len(reqs))
			}
			var got []string
			for _, b := range reqs[0].Blocks {
				got = append(got, b.Location)
			}
			if !slices.Equal(got, tc.want) {
				t.Errorf("the robot is sent %v, want %v", got, tc.want)
			}
		})
	}
}

// TestBinHome_SentOutFirstTheBinLandsAtItsHome is the whole trip in the
// simulator: out to the mark, back in, the bin free at its home, and the order
// closed by the sweep that closes every trip home. The order's record names the
// mark as no step's: it moves nothing and counts nothing.
func TestBinHome_SentOutFirstTheBinLandsAtItsHome(t *testing.T) {
	t.Parallel()
	db := testdb.Open(t)
	sim := simulator.New()
	eng := newTestEngine(t, db, sim)
	testutil.MustNoErr(t, db.ReplaceAreaScene(scenerowtest.Area, scenerowtest.Points(), scenerowtest.Edges()), "sync the map")
	robot := loadedDispatchable("AMR-OUT")
	robot.CurrentStation = "AP21"
	bin := stillHome(t, eng, db, "SEP_1", false, robot, time.Now())
	eng.sweepCarriedBins()

	ret := theReturn(t, db, bin.ID)
	blocks := sim.BlocksForOrder(ret.VendorOrderID)
	if len(blocks) != 2 || blocks[0].Location != "LM21" || blocks[1].Location != "SEP_1" {
		t.Fatalf("the trip is %+v, want the mark LM21 and then SEP_1", blocks)
	}
	sim.DriveStateWithRobot(ret.VendorOrderID, "RUNNING", "AMR-OUT")
	finish := func(b simulator.BlockView) *orders.Order {
		t.Helper()
		sim.CompleteBlock(ret.VendorOrderID, b.BlockID, b.Location, b.BinTask, 1, 2)
		o, err := db.GetOrder(ret.ID)
		testutil.MustNoErr(t, err, "re-read the return")
		return o
	}
	o := finish(blocks[0])
	if action, recorded := o.BlockActions[blocks[0].BlockID]; !recorded || action != "" {
		t.Errorf("the order's record names the mark %q (recorded %v), want it recorded as no step's", action, recorded)
	}
	if o.StepsDone != 0 {
		t.Errorf("steps done after the mark = %d, want 0", o.StepsDone)
	}
	if at := binNodeName(t, db, bin.ID); at != bins.CarrierNodePrefix+"AMR-OUT" {
		t.Errorf("after the mark the bin is at %s, want it still on its robot", at)
	}
	finish(blocks[1])
	sim.DriveStateWithRobot(ret.VendorOrderID, "FINISHED", "AMR-OUT")
	if o := awaitOrderStatus(t, db, ret.ID, protocol.StatusDelivered); o.Status != protocol.StatusDelivered {
		t.Errorf("the return is %s after its trip, want it delivered", o.Status)
	}
	b, err := db.GetBin(bin.ID)
	testutil.MustNoErr(t, err, "the bin after")
	if b.NodeName != "SEP_1" || b.ClaimedBy != nil {
		t.Errorf("the bin is at %q (claimed %v), want it free at SEP_1", b.NodeName, b.ClaimedBy != nil)
	}
	_, err = db.DB.Exec(`UPDATE orders SET updated_at = updated_at - interval '1 hour' WHERE id=$1`, ret.ID)
	testutil.MustNoErr(t, err, "age the delivery")
	if n, err := eng.reconciliation.AutoConfirmStuckDeliveredOrders(30 * time.Minute); err != nil || n != 1 {
		t.Errorf("the sweep closed %d orders (%v), want the return", n, err)
	}
	if o := awaitOrderStatus(t, db, ret.ID, protocol.StatusConfirmed); o.Status != protocol.StatusConfirmed {
		t.Errorf("the return is %s after the sweep, want it over", o.Status)
	}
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

// TestCancelReturn_AHomeThatDoesNotReadIsAskedAgain: while a read of the bin's home
// fails, nothing is ordered, no hold is written and the station is told nothing;
// the button's answer is that read, not a refusal; and the watch that asks once it
// reads makes the return.
func TestCancelReturn_AHomeThatDoesNotReadIsAskedAgain(t *testing.T) {
	t.Parallel()
	db := testdb.Open(t)
	eng := newTestEngine(t, db, testdb.NewTrackingBackend())
	g, _ := storeGroupWithSlot(t, db, "CR8U")
	seedClaim(t, db, "PROC-CR8U", "STY", "LINE-CR8U", "CR8U-P", g.Name, true)
	bin, carrier := seedCancelledCarry(t, db, "AMR-CR8U", "CR8U-P", "LINE-CR8U")
	cacheRobot(eng, loadedDispatchable("AMR-CR8U"))
	withTableHidden(t, db, "kanban_levels", func() {
		eng.sweepCarriedBins()
		_, _, err := eng.RecoverCarriedBin(bin.ID, "tester")
		var refused *CarriedBinNotRecoverable
		if !errors.Is(err, dispatch.ErrHomeUnread) || errors.As(err, &refused) {
			t.Errorf("the button's answer is %v, want the read that failed", err)
		}
	})
	got, _ := binReturnNotices(t, db, carrier.EdgeUUID)
	if n, held := len(onDeckOrders(t, db, bin.ID)), countBinActions(t, db, bin.ID, actionReturnHeld); n+held+len(got) != 0 {
		t.Errorf("its home unread: %d orders, %d hold rows, notices %+v; want none", n, held, got)
	}
	eng.sweepCarriedBins()
	if n := len(onDeckOrders(t, db, bin.ID)); n != 1 {
		t.Errorf("%d on-deck orders once its home reads, want the return", n)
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
			dest, why, err := eng.dispatcher.StoreInto(s.Node, b, nil)
			testutil.MustNoErr(t, err, "StoreInto")
			if dest == nil {
				t.Fatalf("%s refused (%s) in a fixture with room", s.Name, why)
			}
			// A carried full has units: counted to nothing it would be no stock
			// (helpers.BinCarriesSourceableStockSQL), and no finder's.
			_, err = db.DB.Exec(`UPDATE bins SET node_id=$1, status='available', manifest_confirmed=true,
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
// before it do not apply, or their place has no room, and a later rule would
// answer differently. The walk's answer, where nothing earlier applies, is
// BH-SRC-S1: the line's consume claim sources the part from BH-SRC-GRP. want ""
// is a refusal: the bin stays where it is, and says names each place tried.
// Then the door asks: the jack watch, over the robot that carries it, makes the
// return to that place and no other, or none and one hold. A home a read fails on
// the way to is never none (neverNowhere).
// cost: 15 leaves, each its own cloned database: each rule is a read of claims, slots and room.
func TestBinHome_EachRuleInItsOrder(t *testing.T) {
	t.Parallel()
	type setup func(t *testing.T, db *store.DB, binID int64)
	binSet := func(set string) setup {
		return func(t *testing.T, db *store.DB, binID int64) {
			_, err := db.DB.Exec(`UPDATE bins SET `+set+` WHERE id=$1`, binID)
			testutil.MustNoErr(t, err, "the bin: "+set)
		}
	}
	// taken stands another bin on each node, beside set.
	taken := func(set setup, names ...string) setup {
		return func(t *testing.T, db *store.DB, binID int64) {
			set(t, db, binID)
			for _, name := range names {
				n, err := db.GetNodeByDotName(name)
				testutil.MustNoErr(t, err, name)
				binAt(t, db, n, "BH-P")
			}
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
		says   []string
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
		{name: "2 the partial home taken, by what it is", lift: "BH-PL", drop: "BH-DOCK", proc: "BH-PL",
			claims: []claimAt{{node: "BH-PL", role: protocol.ClaimRoleProduce, outbound: "BH-OUT-GRP", ph: "BH-PH"}},
			setup:  taken(binSet("uop_remaining=4"), "BH-PH"),
			want:   "BH-OUT-S1"},
		{name: "2 the partial home it stands on", lift: "BH-PL", drop: "BH-DOCK", proc: "BH-PL",
			claims: []claimAt{{node: "BH-PL", role: protocol.ClaimRoleProduce, outbound: "BH-OUT-GRP", ph: "BH-PH"}},
			setup:  binSet("uop_remaining=4, node_id=(SELECT id FROM nodes WHERE name='BH-PH')"),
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
		{name: "6 a partial with no room anywhere, stays", lift: "BH-PL", drop: "BH-DOCK", proc: "BH-PL",
			claims: []claimAt{{node: "BH-PL", role: protocol.ClaimRoleProduce, outbound: "BH-OUT-GRP", ph: "BH-PH"}},
			setup:  taken(binSet("uop_remaining=4"), "BH-PH", "BH-OUT-S1", "BH-SRC-S1"),
			says:   []string{"BH-PH has no room", "BH-OUT-GRP: ", "BH-SRC-GRP: "}},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			t.Parallel()
			db, counter := openCounted(t)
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
			if c.want != "" {
				neverNowhere(t, db, counter, c.want, func() error { _, _, err := eng.dispatcher.BinHome(bin, carrier); return err })
			}
			for _, say := range c.says {
				if err == nil || !strings.Contains(err.Error(), say) {
					t.Errorf("the refusal is %v, want it to say %q", err, say)
				}
			}

			if bin.NodeName == c.want {
				return // it stands there: the watch has no bin aboard to ask about
			}
			cacheRobot(eng, loadedDispatchable("AMR-BH"))
			eng.sweepCarriedBins()
			var sent []string
			for _, o := range onDeckOrders(t, db, bin.ID) {
				sent = append(sent, o.DeliveryNode)
			}
			if c.want == "" {
				if held := countBinActions(t, db, bin.ID, actionReturnHeld); len(sent) != 0 || held != 1 {
					t.Errorf("the door sent the bin to %q with %d holds, want no order and one hold", sent, held)
				}
			} else if !slices.Equal(sent, []string{c.want}) {
				t.Errorf("the door sent the bin to %q, want one return to %s", sent, c.want)
			}
		})
	}
}

// TestTakeHome_WhereEachBinOnAKeptSpotGoes is where each way a bin can stand on a
// keep-staged spot goes when it is taken home (dispatch.Dispatcher.TakeHome), in
// both roles, beside where today's return sends it: the inbound source of the
// claim the spot was kept for. A row whose home is not that names why, so a change
// of destination is a diff of this table. A home a read fails on the way to is
// never none (neverNowhere). The plant: TH-LINE claims TH-A, sourced from
// TH-SRC-GRP; consume sends its empties to TH-OUT, produce finishes to TH-FG and
// keeps partials at TH-PH; TH-B is TH-LB's part, from TH-BSRC.
// cost: 18 leaves, each its own cloned database: the home is read from claims, slots and room.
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
			db, counter := openCounted(t)
			eng := takeHomePlantOn(t, db, c.role, c.moved)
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

			dest, note, err := eng.dispatcher.TakeHome(bin)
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
			neverNowhere(t, db, counter, dest.Name, func() error { _, _, err := eng.dispatcher.TakeHome(bin); return err })
		})
	}
}

// openCounted is a test database whose statements are counted, and can be failed.
func openCounted(t *testing.T) (*store.DB, *store.QueryCounter) {
	t.Helper()
	_, cfg := testdb.OpenWithConfig(t)
	db, counter, err := store.OpenCounting(cfg)
	testutil.MustNoErr(t, err, "open the counting store")
	t.Cleanup(func() { db.Close() })
	return db, counter
}

// neverNowhere asks for a home once for each read of the search, that read failing,
// with the plant as it is and with home the one place left: the answer is a home,
// or that it did not read (dispatch.ErrHomeUnread), never that there is none.
func neverNowhere(t *testing.T, db *store.DB, counter *store.QueryCounter, home string, ask func() error) {
	t.Helper()
	for _, plant := range []string{"the plant as it is", "its home the one place left"} {
		eachReadFails(counter, func(n int, failed *string) {
			if err := ask(); err != nil && !errors.Is(err, dispatch.ErrHomeUnread) {
				t.Errorf("%s, read %d failed, and the bin has no home: %v\n   %s", plant, n, err, *failed)
			}
		})
		_, err := db.DB.Exec(`UPDATE nodes SET enabled=false WHERE NOT is_synthetic AND name<>$1`, home)
		testutil.MustNoErr(t, err, "switch off the other places")
	}
	_, err := db.DB.Exec(`UPDATE nodes SET enabled=true`)
	testutil.MustNoErr(t, err, "switch the places on")
}

// eachReadFails runs ask while its nth statement fails, for every n it has, the
// engine's own passes going on beside it (store.QueryCounter.FailWhen):
// database/sql asks for the statement again at once, and that fails too. failed is
// the statement, "" for the last ask, when none is left to fail.
func eachReadFails(counter *store.QueryCounter, ask func(n int, failed *string)) {
	for n, more := 1, true; more; n++ {
		asked, failed, again := 0, "", false
		counter.FailWhen(func(sql string) bool {
			if again = again && sql == failed; again {
				return true
			}
			if asked++; asked == n {
				failed, again = sql, true
			}
			return again
		})
		ask(n, &failed)
		counter.FailWhen(nil)
		more = failed != ""
	}
}

// TestTakeHome_AFirstChoiceThatDoesNotReadIsPassedOver: with two places for the
// bin, a read of the first that fails sends it to the second, as a first with no
// room does; one of the second, not asked, changes nothing.
func TestTakeHome_AFirstChoiceThatDoesNotReadIsPassedOver(t *testing.T) {
	t.Parallel()
	db, counter := openCounted(t)
	eng := takeHomePlantOn(t, db, protocol.ClaimRoleConsume, false)
	seedClaim(t, db, "PROC-TH2", "STY", "TH-LINE2", "TH-A", "TH-SRC2-GRP", true)
	bin, err := db.GetBin(takeHomeBin(t, db, "TH-A", 10).ID)
	testutil.MustNoErr(t, err, "the bin")
	went := map[string]int{}
	eachReadFails(counter, func(n int, failed *string) {
		dest, _, err := eng.dispatcher.TakeHome(bin)
		switch {
		case err == nil:
			went[dest.Name]++
		case len(went) > 0 || !errors.Is(err, dispatch.ErrHomeUnread):
			t.Errorf("read %d failed, of a place: %v, want the other place\n   %s", n, err, *failed)
		}
	})
	if went["TH-SRC-S1"] == 0 || went["TH-SRC2-S1"] == 0 || len(went) != 2 {
		t.Errorf("it went %v, want TH-SRC-S1, and TH-SRC2-S1 when a read of the first failed", went)
	}
}

// takeHomePlant is the plant TestTakeHome_WhereEachBinOnAKeptSpotGoes names,
// TH-LINE's claim in role, its source moved to TH-SRC2-GRP when moved, and an
// engine on it.
func takeHomePlant(t *testing.T, role protocol.ClaimRole, moved bool, fleet ...simulator.Option) (*Engine, *store.DB) {
	t.Helper()
	db := testdb.Open(t)
	return takeHomePlantOn(t, db, role, moved, fleet...), db
}

func takeHomePlantOn(t *testing.T, db *store.DB, role protocol.ClaimRole, moved bool, fleet ...simulator.Option) *Engine {
	t.Helper()
	eng := newTestEngine(t, db, simulator.New(fleet...))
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
	return eng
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

// keepSpare asks Core once what TH-SPOT needs, as TH-LINE's station.
func keepSpare(t *testing.T, eng *Engine, req protocol.SpareKeepRequest) protocol.SpareKeepResponse {
	t.Helper()
	got, err := eng.dispatcher.KeepSpare("line-1", req)
	testutil.MustNoErr(t, err, "spare.keep")
	return got
}

// spareOrders is every order spare.keep made, by its own prefix.
func spareOrders(t *testing.T, db *store.DB) []string {
	t.Helper()
	rows, err := db.Query(`SELECT edge_uuid FROM orders WHERE edge_uuid LIKE $1 ORDER BY id`, dispatch.SpareEdgeUUIDPrefix+"%")
	testutil.MustNoErr(t, err, "the orders spare.keep made")
	defer rows.Close()
	var out []string
	for rows.Next() {
		var id string
		testutil.MustNoErr(t, rows.Scan(&id), "scan")
		out = append(out, id)
	}
	testutil.MustNoErr(t, rows.Err(), "iterate")
	return out
}

// spareSwap sends TH-LINE's pair: the supply leg by way of TH-SPOT, its new bin
// fetched from TH-SRC-S1, and the leg that clears the line.
func spareSwap(t *testing.T, eng *Engine) {
	t.Helper()
	fetch := pinPick("TH-SRC-S1")
	fetch.SpareNode = "TH-SPOT"
	pinSwapLegs(&pinRig{t: t, eng: eng}, "TH-A", "TH-LINE", "th-supply", "th-evac",
		[]protocol.ComplexOrderStep{fetch, {Action: protocol.ActionDropoff, Node: "TH-SPOT", ExclusiveSlot: true},
			pinStationWait("TH-SPOT"), pinPick("TH-SPOT"), pinDrop("TH-LINE")},
		[]protocol.ComplexOrderStep{pinStationWait("TH-LINE"), pinPick("TH-LINE"), pinDrop("TH-OUT-S1")})
}

// indexPair sends TH-LINE's index swap with TH-SPOT its back position, for the
// episode origin ("" for none): one leg clears the line and refills the back,
// the other brings the back's bin up.
func indexPair(t *testing.T, eng *Engine, role protocol.ClaimRole, origin string) {
	t.Helper()
	indexPairFrom(t, eng, role, origin, "")
}

// indexPairFrom is indexPair with its lift at the back naming where to fetch
// from (ElseFrom), blank for an Edge that names nowhere.
func indexPairFrom(t *testing.T, eng *Engine, role protocol.ClaimRole, origin, elseFrom string) {
	t.Helper()
	fetch := func(node string) protocol.ComplexOrderStep {
		return protocol.ComplexOrderStep{Action: protocol.ActionPickup, Node: node, Empty: role == protocol.ClaimRoleProduce}
	}
	lift := fetch("TH-SPOT")
	lift.ElseFrom = elseFrom
	class := ""
	if origin != "" {
		class = protocol.OriginClassAttached
	}
	for _, leg := range []struct {
		uuid, partner string
		steps         []protocol.ComplexOrderStep
	}{
		{"th-refill", "th-index", []protocol.ComplexOrderStep{pinStationWait("TH-LINE"), pinPick("TH-LINE"), pinDrop("TH-OUT-S1"),
			fetch("TH-SRC-S1"), pinDrop("TH-SPOT")}},
		{"th-index", "th-refill", []protocol.ComplexOrderStep{pinStationWait("TH-SPOT"), lift, pinDrop("TH-LINE")}},
	} {
		eng.dispatcher.HandleComplexOrderRequest(testEnvelope(), &protocol.ComplexOrderRequest{OrderUUID: leg.uuid,
			PayloadCode: "TH-A", Quantity: 1, ProcessNode: "TH-LINE", SiblingOrderUUID: leg.partner, Steps: leg.steps,
			OriginID: origin, OriginClass: class})
	}
}

// indexPlant is takeHomePlant with TH-LINE an index line fed from TH-SPOT: its
// old bin on the line, and a right bin at each place its pair fetches from
// (TH-SRC2, the claim's source, and TH-SRC, the refill's).
func indexPlant(t *testing.T, role protocol.ClaimRole, fleet ...simulator.Option) (*Engine, *store.DB) {
	t.Helper()
	eng, db := takeHomePlant(t, role, true, fleet...)
	fedClaim(t, db, role, protocol.SwapModeTwoRobotPressIndex, "TH-SPOT")
	right := map[protocol.ClaimRole]string{protocol.ClaimRoleConsume: "TH-A", protocol.ClaimRoleProduce: ""}[role]
	for node, part := range map[string]string{"TH-LINE": "TH-A", "TH-SRC-S1": right, "TH-SRC2-S1": right} {
		binOn(t, db, node, part)
	}
	return eng, db
}

// fedClaim makes TH-LINE's claim one of mode, its paired position paired, and
// partners each a core node of the same style beside it.
func fedClaim(t *testing.T, db *store.DB, role protocol.ClaimRole, mode protocol.SwapMode, paired string, partners ...string) {
	t.Helper()
	claim := func(node, paired string) plantclaims.ClaimRow {
		c := plantclaims.ClaimRow{ProcessID: "PROC-TH", StyleID: "STY", CoreNodeName: node, Role: role, SwapMode: mode,
			PayloadCode: "TH-A", InboundSource: "TH-SRC2-GRP", OutboundDestination: "TH-OUT-GRP", PairedCoreNode: paired}
		if role == protocol.ClaimRoleProduce {
			c.OutboundDestination = "TH-FG-GRP"
		}
		return c
	}
	rows := []plantclaims.ClaimRow{claim("TH-LINE", paired)}
	for _, p := range partners {
		rows = append(rows, claim(p, "TH-LINE"))
	}
	_, err := db.ReplacePlantClaimsFromStation("PROC-TH", "line-1",
		[]plantclaims.StyleRow{{ProcessID: "PROC-TH", StyleID: "STY", ConfigGen: 2, IsActive: true}}, rows, nil, 0)
	testutil.MustNoErr(t, err, "TH-LINE's claim")
}

// binOn stands a bin of part ("" for an empty) on node, labelled AT-<node>.
func binOn(t *testing.T, db *store.DB, node, part string) *bins.Bin {
	t.Helper()
	n, err := db.GetNodeByDotName(node)
	testutil.MustNoErr(t, err, node)
	return testdb.CreateBinAtNode(t, db, part, n.ID, "AT-"+node)
}

// cellEpisode opens TH-LINE's demand episode, which its swap's legs carry.
func cellEpisode(t *testing.T, db *store.DB, role protocol.ClaimRole) string {
	t.Helper()
	return testdb.OpenEpisode(t, db, protocol.EpisodeKindCell, protocol.CellEpisodeKey("PROC-TH", "TH-A", role))
}

// wrongOnTheBack is a part that is wrong on the back of TH-LINE in role:
// another part, or a full where an empty belongs.
var wrongOnTheBack = map[protocol.ClaimRole]string{protocol.ClaimRoleConsume: "TH-B", protocol.ClaimRoleProduce: "TH-A"}

// pairWaits fails unless both legs of the index pair wait, unsent, for outside
// material, saying say when it is not blank.
func pairWaits(t *testing.T, db *store.DB, say string) {
	t.Helper()
	for _, uuid := range []string{"th-refill", "th-index"} {
		o := testdb.RequireOrder(t, db, uuid)
		if !o.AwaitingFleet() || o.QueueCode != string(protocol.QueueWaitingForOutside) || (say != "" && o.QueueReason != say) {
			t.Errorf("%s is %q on %q saying %q, want it to wait for outside material saying %q", uuid, o.Status, o.QueueCode,
				o.QueueReason, say)
		}
	}
}

// WHAT A KEPT SPOT NEEDS, DONE ONCE. Each row stands a floor, asks spare.keep three times, and says what the first ask
// made (a retrieve to the spot, a move off it, or nothing), what Core said, and what the later asks say. No row makes a
// second order, and a spot Core can do nothing for costs no order row at all.
// MUTATION: strip no hold in Dispatcher.wouldTake: "the right bin, held by the line's own swap" is taken for a wrong
// one.
// MUTATION: read a queued order as sent in orderAtSpot: the wrong bin stays under the swap that waits to set down on
// it.
// MUTATION: count the last set-down as done in domain.SpotUseOf: a second refill is made as the first one lands.
// cost: 27 leaves, each its own cloned database, three asks each: that asking again makes nothing is the rows the ask
// before it left.
func TestSpareKeep_WhatTheSpotNeeds(t *testing.T) {
	t.Parallel()
	type floor struct {
		t   *testing.T
		eng *Engine
		db  *store.DB
	}
	stock := func(f floor, node, part string) *bins.Bin {
		n, err := f.db.GetNodeByDotName(node)
		testutil.MustNoErr(f.t, err, node)
		return testdb.CreateBinAtNode(f.t, f.db, part, n.ID, "AT-"+node)
	}
	set := func(f floor, sql string, args ...any) {
		_, err := f.db.DB.Exec(sql, args...)
		testutil.MustNoErr(f.t, err, sql)
	}
	full := protocol.SpareKeepRequest{Spot: "TH-SPOT", Line: "TH-LINE", PayloadCode: "TH-A", Fill: true, Source: "TH-SRC-GRP"}
	with := func(edit func(*protocol.SpareKeepRequest)) protocol.SpareKeepRequest {
		r := full
		edit(&r)
		return r
	}
	idle := with(func(r *protocol.SpareKeepRequest) { r.Fill = false })
	gone := with(func(r *protocol.SpareKeepRequest) { r.PayloadCode = "" })
	empty := with(func(r *protocol.SpareKeepRequest) { r.Empty = true })
	const retrieve, home = "retrieve", "home"
	for _, c := range []struct {
		name   string
		role   protocol.ClaimRole // blank: consume
		floor  func(f floor)
		req    protocol.SpareKeepRequest
		made   string
		say    string // the first answer's sentence
		again  string // the later answers'
		person bool   // it needs a person
	}{
		{name: "bare, with stock", floor: func(f floor) { stock(f, "TH-SRC-S1", "TH-A") }, req: full, made: retrieve},
		{name: "bare, the source dry", req: full, made: retrieve},
		{name: "bare, produce", role: protocol.ClaimRoleProduce, req: empty, made: retrieve},
		{name: "bare, nothing to be brought", req: idle},
		{name: "bare, kept by no line", req: gone},
		{name: "bare, kept by no line, a refill still coming", floor: func(f floor) {
			f.eng.dispatcher.HandleOrderRequest(testEnvelope(), &protocol.OrderRequest{OrderUUID: "th-refill-before",
				OrderType: protocol.OrderTypeRetrieve, PayloadCode: "TH-A", SourceNode: "TH-SRC-GRP", DeliveryNode: "TH-SPOT", Quantity: 1})
		}, req: gone, say: "is still bringing a bin to TH-SPOT.", again: "is still bringing a bin to TH-SPOT."},
		// Its set-down is counted at the block, its bin recorded there at delivery.
		{name: "bare, a refill's robot just done there, not yet delivered", floor: func(f floor) {
			stock(f, "TH-SRC-S1", "TH-A")
			f.eng.dispatcher.HandleOrderRequest(testEnvelope(), &protocol.OrderRequest{OrderUUID: "th-refill-before",
				OrderType: protocol.OrderTypeRetrieve, PayloadCode: "TH-A", SourceNode: "TH-SRC-GRP", DeliveryNode: "TH-SPOT", Quantity: 1})
			o := testdb.RequireOrder(f.t, f.db, "th-refill-before")
			testutil.MustNoErr(f.t, f.db.AdvanceOrderStepsDone(o.ID, len(domain.OrderPlan(o))), "its last block finished")
		}, req: full},
		{name: "bare, the line's queued swap to set down there", floor: func(f floor) { stock(f, "TH-LINE", "TH-A"); spareSwap(f.t, f.eng) },
			req: full, made: retrieve},
		{name: "bare, the line's swap on its way to set down there", floor: func(f floor) {
			stock(f, "TH-SRC-S1", "TH-A")
			stock(f, "TH-LINE", "TH-A")
			spareSwap(f.t, f.eng)
		}, req: full, say: "is still bringing a bin to TH-SPOT.", again: "is still bringing a bin to TH-SPOT."},
		{name: "the right bin", floor: func(f floor) { stock(f, "TH-SPOT", "TH-A") }, req: full},
		{name: "the right bin, held by the line's own swap", floor: func(f floor) {
			stock(f, "TH-SPOT", "TH-A")
			stock(f, "TH-LINE", "TH-A")
			spareSwap(f.t, f.eng)
			if o := testdb.RequireOrder(f.t, f.db, "th-supply"); o.VendorOrderID == "" {
				f.t.Fatalf("fixture: the swap did not go: %q (%s)", o.Status, o.QueueReason)
			}
		}, req: full},
		{name: "the right empty, produce", role: protocol.ClaimRoleProduce, floor: func(f floor) { takeHomeBin(f.t, f.db, "", 0) }, req: empty},
		{name: "another part", floor: func(f floor) { stock(f, "TH-SPOT", "TH-B") }, req: full, made: home,
			again: "is taking bin AT-TH-SPOT off TH-SPOT."},
		{name: "another part, nothing to be brought", floor: func(f floor) { stock(f, "TH-SPOT", "TH-B") }, req: idle, made: home,
			again: "is taking bin AT-TH-SPOT off TH-SPOT."},
		{name: "the line's part, kept by no line", floor: func(f floor) { stock(f, "TH-SPOT", "TH-A") }, req: gone, made: home,
			again: "is taking bin AT-TH-SPOT off TH-SPOT."},
		{name: "a full where an empty belongs", role: protocol.ClaimRoleProduce, floor: func(f floor) { stock(f, "TH-SPOT", "TH-A") },
			req: empty, made: home, again: "is taking bin AT-TH-SPOT off TH-SPOT."},
		{name: "another part, the line's queued swap to set down there", floor: func(f floor) {
			stock(f, "TH-SPOT", "TH-B")
			stock(f, "TH-LINE", "TH-A")
			spareSwap(f.t, f.eng)
		}, req: full, made: home, again: "is taking bin AT-TH-SPOT off TH-SPOT."},
		{name: "another part, a robot on its way to set down there", floor: func(f floor) {
			stock(f, "TH-SRC-S1", "TH-A")
			stock(f, "TH-LINE", "TH-A")
			spareSwap(f.t, f.eng)
			if o := testdb.RequireOrder(f.t, f.db, "th-supply"); o.VendorOrderID == "" {
				f.t.Fatalf("fixture: the swap did not go: %q (%s)", o.Status, o.QueueReason)
			}
			stock(f, "TH-SPOT", "TH-B")
		}, req: full, say: "is still bringing a bin to TH-SPOT.", again: "is still bringing a bin to TH-SPOT."},
		// TH-SPOT as an index line's back position: one leg lifts it for the line,
		// the other sets the new bin down on it.
		{name: "an index back with another part, its pair queued", floor: func(f floor) {
			stock(f, "TH-SPOT", "TH-B")
			stock(f, "TH-LINE", "TH-A")
			indexPair(f.t, f.eng, protocol.ClaimRoleConsume, "")
		}, req: full, made: home, again: "is taking bin AT-TH-SPOT off TH-SPOT."},
		{name: "a bare index back, its pair queued", floor: func(f floor) { stock(f, "TH-LINE", "TH-A"); indexPair(f.t, f.eng, protocol.ClaimRoleConsume, "") },
			req: full, made: retrieve},
		{name: "another part with no home", floor: func(f floor) {
			testutil.MustNoErr(f.t, f.db.CreatePayload(&payloads.Payload{Code: "TH-Z", Description: "TH-Z", UOPCapacity: 10}), "payload")
			stock(f, "TH-SPOT", "TH-Z")
		}, req: full, say: "Bin AT-TH-SPOT on TH-SPOT has nowhere to go. Move it by hand.",
			again: "Bin AT-TH-SPOT on TH-SPOT has nowhere to go. Move it by hand.", person: true},
		{name: "the right part, on quality hold", floor: func(f floor) {
			set(f, `UPDATE bins SET quality_hold=true WHERE id=$1`, stock(f, "TH-SPOT", "TH-A").ID)
		}, req: full, say: "Bin AT-TH-SPOT on TH-SPOT is on quality hold. Move it by hand.",
			again: "Bin AT-TH-SPOT on TH-SPOT is on quality hold. Move it by hand.", person: true},
		{name: "a locked bin", floor: func(f floor) {
			set(f, `UPDATE bins SET locked=true WHERE id=$1`, stock(f, "TH-SPOT", "TH-B").ID)
		}, req: full, say: "Bin AT-TH-SPOT on TH-SPOT is locked. Move it by hand.", again: "Bin AT-TH-SPOT on TH-SPOT is locked. Move it by hand.", person: true},
		{name: "the spot switched off", floor: func(f floor) { set(f, `UPDATE nodes SET enabled=false WHERE name='TH-SPOT'`) },
			req: full, say: "TH-SPOT is switched off.", again: "TH-SPOT is switched off."},
		{name: "a spot Core does not have", req: with(func(r *protocol.SpareKeepRequest) { r.Spot = "TH-NOWHERE" }),
			say: "Core has no node TH-NOWHERE.", again: "Core has no node TH-NOWHERE."},
		{name: "a source Core does not have", req: with(func(r *protocol.SpareKeepRequest) { r.Source = "TH-NOWHERE" }),
			say:   "Core has no node TH-NOWHERE to fetch a bin for TH-SPOT from.",
			again: "Core has no node TH-NOWHERE to fetch a bin for TH-SPOT from."},
		{name: "a source switched off", floor: func(f floor) { set(f, `UPDATE nodes SET enabled=false WHERE name='TH-SRC-S1'`) },
			req: full, say: "No bin for TH-SPOT can come from TH-SRC-GRP. Check that source's setup.",
			again: "No bin for TH-SPOT can come from TH-SRC-GRP. Check that source's setup."},
	} {
		t.Run(c.name, func(t *testing.T) {
			t.Parallel()
			eng, db := takeHomePlant(t, cmp.Or(c.role, protocol.ClaimRoleConsume), false)
			if c.floor != nil {
				c.floor(floor{t, eng, db})
			}
			said := func(got, want string) bool { return (got == "") == (want == "") && strings.Contains(got, want) }
			got := keepSpare(t, eng, c.req)
			made := spareOrders(t, db)
			if !slices.Equal(got.Made, append([]string{}, made...)) || (len(made) == 1) != (c.made != "") || !said(got.Say, c.say) {
				t.Fatalf("answered %+v and Core has %v, want %q made and %q said", got, made, c.made, c.say)
			}
			if _, person := protocol.ReadStuckBin(got.Say); person != c.person {
				t.Errorf("%q reads as needing a person: %v, want %v", got.Say, person, c.person)
			}
			for range 2 {
				if again := keepSpare(t, eng, c.req); len(again.Made) != 0 || !said(again.Say, c.again) {
					t.Errorf("asked again it answered %+v, want nothing made and %q said", again, c.again)
				}
			}
			if after := spareOrders(t, db); !slices.Equal(after, made) {
				t.Errorf("three asks left %v, want %v", after, made)
			}
			if c.made == "" {
				return
			}
			o := testdb.RequireOrder(t, db, made[0])
			switch {
			case protocol.IsTerminal(o.Status):
				t.Errorf("the order made is %q: %s", o.Status, o.ErrorDetail)
			case c.made == retrieve && (o.DeliveryNode != "TH-SPOT" || dispatch.SourcesEmpty(o.SourceIntent) != c.req.Empty ||
				o.OrderType == protocol.OrderTypeMove):
				t.Errorf("made %s %s to %s, want a retrieve to TH-SPOT", o.OrderType, o.SourceNode, o.DeliveryNode)
			case c.made == home && (o.OrderType != protocol.OrderTypeMove || o.SourceNode != "TH-SPOT"):
				t.Errorf("made %s off %s, want a move off TH-SPOT", o.OrderType, o.SourceNode)
			}
		})
	}
}

// TWO ASKS AT ONCE MAKE ONE ORDER: the second finds the first one's order on
// Core's rows.
// MUTATION: run Dispatcher.KeepSpare outside door.
func TestSpareKeep_AsksAtOnceMakeOneOrder(t *testing.T) {
	t.Parallel()
	eng, db := takeHomePlant(t, protocol.ClaimRoleConsume, false)
	var wg sync.WaitGroup
	for range 8 {
		wg.Go(func() {
			if _, err := eng.dispatcher.KeepSpare("line-1", protocol.SpareKeepRequest{Spot: "TH-SPOT", Line: "TH-LINE",
				PayloadCode: "TH-A", Fill: true, Source: "TH-SRC-GRP"}); err != nil {
				t.Errorf("spare.keep: %v", err)
			}
		})
	}
	wg.Wait()
	if made := spareOrders(t, db); len(made) != 1 {
		t.Errorf("eight asks at once made %d orders, want 1", len(made))
	}
}

// A REQUEST READ WHILE CORE CATCHES UP MOVES NO ROBOT until what waited is
// read: with its cancel behind it, none ever goes, and with none it goes when the
// wait ends (Engine.caughtUp), a home's clear too, and not at a later tick.
// Core names the orders of a loader's request and of a clear, so what ends one is
// a changeover's act at its position, or the cancel of the pull a clear waits on.
// MUTATION: drop CatchingUp from acquireBorn, from Scanner.scan, from
// clearLoaderHomeLocked, or from RerunClearsFor; or drop a line of caughtUp.
// cost: 12 leaves, each its own cloned database: whether a robot goes is what the pass reads off the rows the
// request and its cancel left.
func TestCatchingUp_ACancelBehindItsRequestSendsNoRobot(t *testing.T) {
	t.Parallel()
	takeHome := func(t *testing.T) (*Engine, *store.DB) { return takeHomePlant(t, protocol.ClaimRoleConsume, false) }
	cancels := func(uuids ...string) func(*testing.T, *Engine) {
		return func(_ *testing.T, eng *Engine) {
			for _, uuid := range uuids {
				eng.dispatcher.HandleOrderCancel(testEnvelope(), &protocol.OrderCancel{OrderUUID: uuid, Reason: "cancelled by operator"})
			}
		}
	}
	changeoverAt := func(station, node string) func(*testing.T, *Engine) {
		return func(t *testing.T, eng *Engine) {
			picked, err := eng.dispatcher.ChangeoverOrders(station, protocol.ChangeoverAsk{Process: "P", Nodes: []string{node}}, true)
			if err != nil || len(picked) != 1 {
				t.Fatalf("fixture: the changeover at %s took %+v (%v), want the one order", node, picked, err)
			}
		}
	}
	clearHome := func(home string) func(*testing.T, *Engine, *store.DB) {
		return func(t *testing.T, eng *Engine, _ *store.DB) {
			if ans := eng.ClearLoaderHome(clearStation, protocol.ClearHomeRequest{HomeNode: home}, ClearPress{}); ans.Status != http.StatusOK || ans.Body.DeltaEpoch == 0 || ans.Body.Arm != "" {
				t.Fatalf("the clear: %d %+v, want it recorded and no arm named", ans.Status, ans.Body)
			}
		}
	}
	for _, req := range []struct {
		name   string
		behind func(t *testing.T, eng *Engine)
		plant  func(t *testing.T) (*Engine, *store.DB)
		ask    func(t *testing.T, eng *Engine, db *store.DB)
		left   int // robots sent for what the cancel did not end
	}{
		{"a loader's empty", changeoverAt("line-1", "TH-WIN"), takeHome, func(t *testing.T, eng *Engine, db *store.DB) {
			win := &nodes.Node{Name: "TH-WIN", Enabled: true}
			testutil.MustNoErr(t, db.CreateNode(win), "window")
			id, err := db.CreateLoader(loaders.Loader{Name: "TH-LD", Role: "produce", Layout: protocol.LoaderLayoutDedicatedPositions,
				Replenishment: "operator", InboundSource: "TH-SRC-GRP"})
			testutil.MustNoErr(t, err, "loader")
			testutil.MustNoErr(t, db.UpsertLoaderHome(loaders.Home{LoaderID: id, PositionNodeID: win.ID, PayloadCode: "TH-A", Kind: loaders.HomeKindHome}), "its home")
			binOn(t, db, "TH-SRC-S1", "")
			cfg, _, err := eng.dispatcher.LoadReplenishConfig(id)
			testutil.MustNoErr(t, err, "the loader as Core reads it")
			res, err := eng.dispatcher.ReplenishLoader(dispatch.ReplenishRequest{Origin: dispatch.ReplenishByOperator,
				OrderType: dispatch.OrderTypeRetrieveEmpty, StationID: "line-1", LoaderID: id, PayloadCode: "TH-A", Want: 1}, cfg)
			if err != nil || len(res.Created) != 1 {
				t.Fatalf("fixture: the request made %d orders (%q, %v), want one", len(res.Created), res.Skipped, err)
			}
		}, 0},
		{"a home's clear, its empty moved off", changeoverAt(clearStation, "CUS-H"), func(t *testing.T) (*Engine, *store.DB) {
			r := newClearRig(t, "CUS", true)
			return r.eng, r.db
		}, clearHome("CUS-H"), 0},
		{"a home's clear, its empty for a waiting pull", cancels("cud-pull"), func(t *testing.T) (*Engine, *store.DB) {
			r := newClearRig(t, "CUD", false)
			testutil.MustNoErr(t, r.db.CreateNode(&nodes.Node{Name: "CUD-FAR", Enabled: true}), "far node")
			r.d.HandleOrderRequest(testEnvelope(), &protocol.OrderRequest{OrderUUID: "cud-pull",
				OrderType: dispatch.OrderTypeRetrieveEmpty, DeliveryNode: "CUD-FAR", Quantity: 1})
			return r.eng, r.db
		}, clearHome("CUD-H"), 2}, // the pull is ended; the clear goes on, by two robots
		{"one bin", cancels("th-one"), takeHome, func(t *testing.T, eng *Engine, db *store.DB) {
			binOn(t, db, "TH-SRC-S1", "TH-A")
			eng.dispatcher.HandleOrderRequest(testEnvelope(), &protocol.OrderRequest{OrderUUID: "th-one",
				OrderType: protocol.OrderTypeRetrieve, PayloadCode: "TH-A", SourceNode: "TH-SRC-GRP", DeliveryNode: "TH-SPOT", Quantity: 1})
		}, 0},
		{"a swap", cancels("th-supply", "th-evac"), takeHome, func(t *testing.T, eng *Engine, db *store.DB) {
			binOn(t, db, "TH-SRC-S1", "TH-A")
			binOn(t, db, "TH-LINE", "TH-A")
			spareSwap(t, eng)
		}, 0},
		{"a buried bin", cancels("th-dig"), takeHome, func(t *testing.T, eng *Engine, db *store.DB) {
			laneGroup(t, db, "TH-DEEP", 2, 2)
			binOn(t, db, "TH-DEEP-L0-S1", "TH-B")
			binOn(t, db, "TH-DEEP-L0-S2", "TH-A")
			eng.dispatcher.HandleComplexOrderRequest(testEnvelope(), &protocol.ComplexOrderRequest{OrderUUID: "th-dig",
				PayloadCode: "TH-A", Quantity: 1, ProcessNode: "TH-LINE",
				Steps: []protocol.ComplexOrderStep{pinPick("TH-DEEP-GRP"), pinDrop("TH-LINE")}})
		}, 0},
	} {
		for _, cancelled := range []bool{true, false} {
			t.Run(fmt.Sprintf("%s, cancelled=%t", req.name, cancelled), func(t *testing.T) {
				t.Parallel()
				eng, db := req.plant(t)
				sent := func() (n int) {
					testutil.MustNoErr(t, db.QueryRow(`SELECT count(*) FROM orders WHERE vendor_order_id <> ''`).Scan(&n), "robots sent")
					return n
				}
				var catchingUp atomic.Bool
				catchingUp.Store(true)
				floor := func() {
					eng.RunFulfillmentScan()
					eng.dispatcher.RerunClears()
				}
				eng.fulfillment.Door(func() { eng.fulfillment.HoldWhile(catchingUp.Load) })

				req.ask(t, eng, db)
				floor()
				if n := sent(); n != 0 {
					t.Fatalf("%d robots sent before Core had read what waited", n)
				}
				if cancelled {
					req.behind(t, eng)
					eng.after.settle()
					if n := sent(); n != 0 {
						t.Fatalf("%d robots sent as the cancel was read, before Core had read what waited", n)
					}
				}
				catchingUp.Store(false)
				eng.caughtUp()
				eng.after.settle()
				if cancelled {
					eng.RunFulfillmentScan()
				}
				for deadline := time.Now().Add(10 * time.Second); !cancelled && sent() == 0 && time.Now().Before(deadline); {
					time.Sleep(10 * time.Millisecond)
				}
				if n := sent(); cancelled && n != req.left || !cancelled && n == 0 {
					t.Errorf("%d robots sent once Core had caught up, cancelled=%t; want %d when cancelled and some when not", n, cancelled, req.left)
				}
			})
		}
	}
}

// A DIG THAT ENDS WHILE CORE CATCHES UP SENDS ITS ORDER'S NEXT ROBOT AFTER THE
// WAIT: the order's cancel may be behind what ended the dig.
// MUTATION: have resumeAcquire ask without the hold.
func TestCatchingUp_ADigThatEndsSendsNoRobotBeforeItsOrdersCancelIsRead(t *testing.T) {
	t.Parallel()
	for _, cancelled := range []bool{true, false} {
		t.Run(fmt.Sprintf("cancelled=%t", cancelled), func(t *testing.T) {
			t.Parallel()
			eng, db := takeHomePlant(t, protocol.ClaimRoleConsume, false)
			grp, _, _ := laneGroup(t, db, "TH-DEEP", 2, 4)
			testutil.MustNoErr(t, db.CreateNode(&nodes.Node{Name: "TH-DEEP-PARK", ParentID: &grp.ID, Enabled: true}), "parking")
			binOn(t, db, "TH-DEEP-L0-S3", "TH-B")
			binOn(t, db, "TH-DEEP-L0-S4", "TH-A")
			eng.dispatcher.HandleComplexOrderRequest(testEnvelope(), &protocol.ComplexOrderRequest{OrderUUID: "th-dig",
				PayloadCode: "TH-A", Quantity: 1, ProcessNode: "TH-LINE",
				Steps: []protocol.ComplexOrderStep{pinPick("TH-DEEP-GRP"), pinDrop("TH-LINE")}})
			dig := func() *orders.Order { return testdb.RequireOrder(t, db, "th-dig") }
			legs, err := db.ListChildOrders(dig().ID)
			if err != nil || len(legs) != 1 || legs[0].VendorOrderID == "" {
				t.Fatalf("fixture: the dig has legs %+v (%v), want one, sent", legs, err)
			}
			var catchingUp atomic.Bool
			catchingUp.Store(true)
			eng.fulfillment.Door(func() { eng.fulfillment.HoldWhile(catchingUp.Load) })

			driveLegRunToFinish(t, db, eng.fleet.(*simulator.SimulatorBackend), legs[0].ID, legs[0].VendorOrderID)
			for deadline := time.Now().Add(10 * time.Second); dig().Status == protocol.StatusReshuffling && time.Now().Before(deadline); {
				time.Sleep(10 * time.Millisecond)
			}
			eng.after.settle()
			if o := dig(); o.VendorOrderID != "" || o.Status != protocol.StatusPending {
				t.Fatalf("its dig ended, the order is %s with robot %q before Core had read what waited; want pending and none", o.Status, o.VendorOrderID)
			}
			if cancelled {
				eng.dispatcher.HandleOrderCancel(testEnvelope(), &protocol.OrderCancel{OrderUUID: "th-dig", Reason: "cancelled by operator"})
			}
			catchingUp.Store(false)
			eng.caughtUp()
			eng.RunFulfillmentScan()
			if o := dig(); (o.VendorOrderID == "") != cancelled {
				t.Errorf("once Core had caught up the order is %s with robot %q, cancelled=%t", o.Status, o.VendorOrderID, cancelled)
			}
		})
	}
}

// A REFILL WITH NO BIN YET HOLDS THE SPOT AGAINST NOBODY: the line's own swap,
// staged there, is sent past it.
// MUTATION: hold the spot from the refill's issue (Need.Window), as a loader's
// ask holds its window: the swap waits for the spot.
func TestSpareKeep_ARefillWithNoBinDoesNotHoldTheSpot(t *testing.T) {
	t.Parallel()
	eng, db := takeHomePlant(t, protocol.ClaimRoleConsume, false)
	made := keepSpare(t, eng, protocol.SpareKeepRequest{Spot: "TH-SPOT", Line: "TH-LINE", PayloadCode: "TH-A", Fill: true,
		Source: "TH-SRC2-GRP"}).Made
	if len(made) != 1 || !testdb.RequireOrder(t, db, made[0]).AwaitingFleet() {
		t.Fatalf("fixture: made %v, want one refill waiting on a dry source", made)
	}
	for _, name := range []string{"TH-SRC-S1", "TH-LINE"} {
		n, err := db.GetNodeByDotName(name)
		testutil.MustNoErr(t, err, name)
		testdb.CreateBinAtNode(t, db, "TH-A", n.ID, "AT-"+name)
	}
	spareSwap(t, eng)
	if o := testdb.RequireOrder(t, db, "th-supply"); o.VendorOrderID == "" {
		t.Errorf("the line's swap is %q (%s: %s) behind a refill that has no bin", o.Status, o.QueueCause, o.QueueReason)
	}
}

// A TAKE-HOME THAT FAILED IS NOT ASKED AGAIN, and one a person cancelled is.
// MUTATION: answer false from Dispatcher.failedTakeHome: a failed order row an ask.
func TestSpareKeep_AFailedTakeHomeIsSaidNotRepeated(t *testing.T) {
	t.Parallel()
	for _, failed := range []bool{true, false} {
		t.Run(fmt.Sprintf("failed=%t", failed), func(t *testing.T) {
			t.Parallel()
			eng, db := takeHomePlant(t, protocol.ClaimRoleConsume, false)
			takeHomeBin(t, db, "TH-B", 10)
			req := protocol.SpareKeepRequest{Spot: "TH-SPOT", Line: "TH-LINE", PayloadCode: "TH-A", Fill: true, Source: "TH-SRC-GRP"}
			first := testdb.RequireOrder(t, db, keepSpare(t, eng, req).Made[0])
			want, say := 1, "Bin TH-BIN was not taken off TH-SPOT. Move it by hand."
			if failed {
				testutil.MustNoErr(t, eng.dispatcher.Lifecycle().Fail(first, "line-1", "robot_fault", "the robot faulted"), "fail it")
			} else {
				eng.dispatcher.CancelOrderWithCascade(first, "line-1", "cancelled by a person", dispatch.CancelCause{})
				want, say = 2, ""
			}
			if got := keepSpare(t, eng, req); got.Say != say {
				t.Errorf("said %q, want %q", got.Say, say)
			}
			if made := spareOrders(t, db); len(made) != want {
				t.Errorf("%d orders, want %d", len(made), want)
			}
		})
	}
}

// THE WHOLE WALK, ONE ASK A SWEEP: the wrong bin goes home, the next ask brings
// the spare, the next finds it standing. Core confirms each order as its robot
// sets the bin down, with no word from the station, and the spare is then held
// by nobody, for the line's own fetch to take.
// MUTATION: drop the core-ks- arm from landedReceipt: each order rests
// delivered, and holds its bin.
func TestSpareKeep_FromAWrongBinToTheSpare(t *testing.T) {
	t.Parallel()
	eng, db := takeHomePlant(t, protocol.ClaimRoleConsume, false)
	wrong := takeHomeBin(t, db, "TH-B", 10)
	src, err := db.GetNodeByDotName("TH-SRC-S1")
	testutil.MustNoErr(t, err, "the source")
	right := testdb.CreateBinAtNode(t, db, "TH-A", src.ID, "TH-RIGHT")
	req := protocol.SpareKeepRequest{Spot: "TH-SPOT", Line: "TH-LINE", PayloadCode: "TH-A", Fill: true, Source: "TH-SRC-GRP"}
	for _, step := range []struct {
		bin *bins.Bin
		to  string
	}{{wrong, "TH-BSRC-S1"}, {right, "TH-SPOT"}} {
		got := keepSpare(t, eng, req)
		if len(got.Made) != 1 {
			t.Fatalf("answered %+v, want one order for bin %s", got, step.bin.Label)
		}
		o := testdb.RequireOrder(t, db, got.Made[0])
		for _, state := range []string{"RUNNING", "FINISHED"} {
			eng.fleet.(*simulator.SimulatorBackend).DriveState(o.VendorOrderID, state)
		}
		if after := awaitOrderStatus(t, db, o.ID, protocol.StatusConfirmed); after.Status != protocol.StatusConfirmed {
			t.Errorf("the order for bin %s is %q with its bin set down, want confirmed", step.bin.Label, after.Status)
		}
		b, err := db.GetBin(step.bin.ID)
		testutil.MustNoErr(t, err, "the bin after")
		if b.NodeName != step.to || b.ClaimedBy != nil || b.HasPendingReservation {
			t.Fatalf("bin %s stands at %q, held %t, want it free at %s", step.bin.Label, b.NodeName,
				b.ClaimedBy != nil || b.HasPendingReservation, step.to)
		}
	}
	if got := keepSpare(t, eng, req); len(got.Made) != 0 || got.Say != "" {
		t.Errorf("the spare stands on the spot and it answered %+v", got)
	}
}

// A WRONG BIN ON AN INDEX LINE'S BACK GOES HOME FOR THE PAIR IT HOLDS, the
// station having sent the pair alone. Core makes one take-home, however many
// passes ask, and the pair waits for it as for a station's own move off. Once
// the bin is lifted the pair fetches from the claim's source and goes. The same for
// a changeover's pair whose lift says where to fetch from: an entering style's
// claim is not active yet, and Core does not ask it.
// MUTATION: leave ComplexPlan.InTheWay unset in missPickup: no take-home, and
// the pair rests on the wrong bin.
func TestFedPosition_AWrongBinGoesHomeAndThePairGoes(t *testing.T) {
	t.Parallel()
	for _, c := range []struct {
		role       protocol.ClaimRole
		home       string
		changeover bool
	}{
		{protocol.ClaimRoleConsume, "TH-BSRC-S1", false}, {protocol.ClaimRoleProduce, "TH-FG-S1", false},
		{protocol.ClaimRoleConsume, "TH-BSRC-S1", true}, {protocol.ClaimRoleProduce, "TH-FG-S1", true},
	} {
		role, home := c.role, c.home
		t.Run(string(role)+map[bool]string{true: "/changeover"}[c.changeover], func(t *testing.T) {
			t.Parallel()
			eng, db := indexPlant(t, role)
			wrong := binOn(t, db, "TH-SPOT", wrongOnTheBack[role])
			origin, elseFrom := cellEpisode(t, db, role), ""
			if c.changeover {
				origin, elseFrom = testdb.OpenEpisode(t, db, protocol.EpisodeKindChangeover, "changeover|TH-"+string(role)), "TH-SRC2-GRP"
			}
			indexPairFrom(t, eng, role, origin, elseFrom)
			for range 3 {
				eng.RunFulfillmentScan()
			}
			made := spareOrders(t, db)
			if len(made) != 1 {
				t.Fatalf("Core made %v, want one take-home", made)
			}
			o := testdb.RequireOrder(t, db, made[0])
			if o.OrderType != protocol.OrderTypeMove || o.SourceNode != "TH-SPOT" || o.DeliveryNode != home ||
				o.ProcessNode != "TH-LINE" || o.OriginID != origin || o.VendorOrderID == "" {
				t.Errorf("made %s %s to %s for %s, origin %q, job %q; want the bin's move home, sent, for TH-LINE's episode",
					o.OrderType, o.SourceNode, o.DeliveryNode, o.ProcessNode, o.OriginID, o.VendorOrderID)
			}
			pairWaits(t, db, "")
			for _, state := range []string{"RUNNING", "FINISHED"} {
				eng.fleet.(*simulator.SimulatorBackend).DriveState(o.VendorOrderID, state)
			}
			awaitOrderStatus(t, db, o.ID, protocol.StatusConfirmed)
			eng.RunFulfillmentScan()
			index := testdb.RequireOrder(t, db, "th-index")
			if index.VendorOrderID == "" || testdb.RequireOrder(t, db, "th-refill").VendorOrderID == "" ||
				!strings.Contains(index.StepsJSON, "TH-SRC2-S1") {
				t.Errorf("with the back bare the pair is %q (%s), its lift at %s; want it sent, lifting at the claim's source",
					index.Status, index.QueueReason, index.StepsJSON)
			}
			if b, err := db.GetBin(wrong.ID); err != nil || b.NodeName != home {
				t.Errorf("the wrong bin is at %q (%v), want %s", b.NodeName, err, home)
			}
			if after := spareOrders(t, db); len(after) != 1 {
				t.Errorf("Core made %v, want the one take-home", after)
			}
		})
	}
}

// WHAT CORE CANNOT DO IS THE PAIR'S OWN WAIT, in the operator's sentence, on
// both legs, and no pass makes an order row for it.
// MUTATION: drop Say from the wait reserveComplexSources writes.
// cost: 6 leaves, each its own cloned database: the wait is written on both legs' rows, and that no order is
// made is read there.
func TestFedPosition_WhatCoreCannotDoIsSaidOnThePair(t *testing.T) {
	t.Parallel()
	exec := func(t *testing.T, db *store.DB, sql string, args ...any) {
		_, err := db.DB.Exec(sql, args...)
		testutil.MustNoErr(t, err, sql)
	}
	for _, c := range []struct {
		name  string
		part  string
		floor func(t *testing.T, eng *Engine, db *store.DB, bin *bins.Bin)
		say   string
		made  int
	}{
		{name: "nowhere to go", part: "TH-Z", say: "Bin AT-TH-SPOT on TH-SPOT has nowhere to go. Move it by hand."},
		{name: "on quality hold", part: "TH-A", floor: func(t *testing.T, _ *Engine, db *store.DB, bin *bins.Bin) {
			exec(t, db, `UPDATE bins SET quality_hold=true WHERE id=$1`, bin.ID)
		}, say: "Bin AT-TH-SPOT on TH-SPOT is on quality hold. Move it by hand."},
		{name: "locked", part: "TH-B", floor: func(t *testing.T, _ *Engine, db *store.DB, bin *bins.Bin) {
			exec(t, db, `UPDATE bins SET locked=true WHERE id=$1`, bin.ID)
		}, say: "Bin AT-TH-SPOT on TH-SPOT is locked. Move it by hand."},
		{name: "locked, the line's own part", part: "TH-A", floor: func(t *testing.T, _ *Engine, db *store.DB, bin *bins.Bin) {
			exec(t, db, `UPDATE bins SET locked=true WHERE id=$1`, bin.ID)
		}, say: "Bin AT-TH-SPOT on TH-SPOT is locked. Move it by hand."},
		{name: "held by another order", part: "TH-B", floor: func(t *testing.T, _ *Engine, db *store.DB, bin *bins.Bin) {
			other := testdb.CreateOrder(t, db, func(o *orders.Order) { o.EdgeUUID, o.StationUID = "th-other", "line-1" })
			testdb.SeedDispatched(t, db, other.ID, "sg-th-other")
			exec(t, db, `UPDATE bins SET claimed_by=$1 WHERE id=$2`, other.ID, bin.ID)
		}, say: "An order holds bin AT-TH-SPOT on TH-SPOT."},
		{name: "a take-home that failed", part: "TH-B", floor: func(t *testing.T, eng *Engine, db *store.DB, _ *bins.Bin) {
			first := testdb.RequireOrder(t, db, keepSpare(t, eng, protocol.SpareKeepRequest{Spot: "TH-SPOT", Line: "TH-LINE",
				PayloadCode: "TH-A"}).Made[0])
			testutil.MustNoErr(t, eng.dispatcher.Lifecycle().Fail(first, "line-1", "robot_fault", "the robot faulted"), "fail it")
		}, say: "Bin AT-TH-SPOT was not taken off TH-SPOT. Move it by hand.", made: 1},
	} {
		t.Run(c.name, func(t *testing.T) {
			t.Parallel()
			eng, db := indexPlant(t, protocol.ClaimRoleConsume)
			testutil.MustNoErr(t, db.CreatePayload(&payloads.Payload{Code: "TH-Z", Description: "TH-Z", UOPCapacity: 10}), "a part no line runs")
			bin := binOn(t, db, "TH-SPOT", c.part)
			if c.floor != nil {
				c.floor(t, eng, db, bin)
			}
			indexPair(t, eng, protocol.ClaimRoleConsume, cellEpisode(t, db, protocol.ClaimRoleConsume))
			for range 3 {
				eng.RunFulfillmentScan()
			}
			pairWaits(t, db, c.say)
			if made := spareOrders(t, db); len(made) != c.made {
				t.Errorf("Core has the take-homes %v, want %d", made, c.made)
			}
		})
	}
}

// ONLY THE POSITION A LINE IS FED FROM, FOR A STEADY SWAP, where the lift does
// not say where to fetch from (an older Edge's): the same wrong bin under the
// same lift stays where it stands when the node is no fed position of the line's
// claim, and under a leg whose episode is a changeover's or unknown, which Core
// would not fetch for once the position is bare.
// MUTATION: set InTheWay whatever dependentSource answers: every row.
// MUTATION: answer fetch true for every kind in Allocator.elseFrom: the last two.
// cost: 5 leaves, each its own cloned database: what Core leaves alone is read off its order rows after the
// passes.
func TestFedPosition_NoTakeHomeAnywhereElse(t *testing.T) {
	t.Parallel()
	const role = protocol.ClaimRoleConsume
	for name, floor := range map[string]func(t *testing.T, db *store.DB) (origin string){
		"a 2-Robot line": func(t *testing.T, db *store.DB) string {
			fedClaim(t, db, role, protocol.SwapModeTwoRobot, "")
			return cellEpisode(t, db, role)
		},
		"a 1-Robot line": func(t *testing.T, db *store.DB) string {
			fedClaim(t, db, role, protocol.SwapModeSingleRobot, "")
			return cellEpisode(t, db, role)
		},
		"a Sequential line's other side": func(t *testing.T, db *store.DB) string {
			fedClaim(t, db, role, protocol.SwapModeSequential, "TH-SPOT", "TH-SPOT")
			return cellEpisode(t, db, role)
		},
		"a changeover's leg": func(t *testing.T, db *store.DB) string {
			return testdb.OpenEpisode(t, db, protocol.EpisodeKindChangeover, "changeover|TH-1")
		},
		"a leg with no episode": func(*testing.T, *store.DB) string { return "" },
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			eng, db := indexPlant(t, role)
			wrong := binOn(t, db, "TH-SPOT", wrongOnTheBack[role])
			indexPair(t, eng, role, floor(t, db))
			for range 3 {
				eng.RunFulfillmentScan()
			}
			if made := spareOrders(t, db); len(made) != 0 {
				t.Errorf("Core made %v, want no take-home", made)
			}
			if b, err := db.GetBin(wrong.ID); err != nil || b.NodeName != "TH-SPOT" || b.ClaimedBy != nil || b.HasPendingReservation {
				t.Errorf("the bin is at %q, held by %v (%v), want it left on TH-SPOT", b.NodeName, b.ClaimedBy, err)
			}
			for _, uuid := range []string{"th-refill", "th-index"} {
				if o := testdb.RequireOrder(t, db, uuid); !o.AwaitingFleet() || o.QueueCode != string(protocol.QueueWaitingForMaterial) {
					t.Errorf("%s is %q on %q, want it to wait for material", uuid, o.Status, o.QueueCode)
				}
			}
		})
	}
}

// AN EDGE THAT STILL SENDS ITS OWN CLEAR FIRST, alone or with the prime behind
// it, gets no second move and no second bin: the pair waits for the station's,
// in the words it waits in today.
// MUTATION: ask no LiveNamedMoveOff in missPickup's arm: the tile names the
// order taking the bin off.
func TestFedPosition_TheStationsOwnClearIsTheOnlyMove(t *testing.T) {
	t.Parallel()
	for _, prime := range []bool{false, true} {
		t.Run(fmt.Sprintf("with a prime=%t", prime), func(t *testing.T) {
			t.Parallel()
			eng, db := indexPlant(t, protocol.ClaimRoleConsume)
			wrong := binOn(t, db, "TH-SPOT", "TH-B")
			eng.dispatcher.HandleOrderRequest(testEnvelope(), &protocol.OrderRequest{OrderUUID: "th-clear", OrderType: protocol.OrderTypeMove,
				Quantity: 1, SourceNode: "TH-SPOT", DeliveryNode: "TH-BSRC-GRP", BinID: wrong.ID, ProcessNode: "TH-LINE"})
			if prime {
				eng.dispatcher.HandleOrderRequest(testEnvelope(), &protocol.OrderRequest{OrderUUID: "th-prime",
					OrderType: protocol.OrderTypeRetrieve, PayloadCode: "TH-A", Quantity: 1, SourceNode: "TH-SRC2-GRP",
					DeliveryNode: "TH-SPOT", ProcessNode: "TH-LINE"})
			}
			indexPair(t, eng, protocol.ClaimRoleConsume, cellEpisode(t, db, protocol.ClaimRoleConsume))
			for range 3 {
				eng.RunFulfillmentScan()
			}
			if made := spareOrders(t, db); len(made) != 0 {
				t.Errorf("Core made %v beside the station's own clear", made)
			}
			if o := testdb.RequireOrder(t, db, "th-clear"); o.VendorOrderID == "" || protocol.IsTerminal(o.Status) {
				t.Errorf("the station's clear is %q (%s), want it sent", o.Status, o.ErrorDetail)
			}
			pairWaits(t, db, "Waiting for outside material: TH-A")
		})
	}
}

// THE PAIR ENDED WITH ITS TAKE-HOME STILL WAITING FOR A ROBOT. A changeover's
// START ends both, the pair first, so no pass between the two makes the
// take-home again. The pair cancelled alone leaves the take-home to finish: the
// back ends bare, which the next pair fetches for. The act's audit row stands on
// each order it ended, not on the leg the pair rule ended first.
// MUTATION: cancel newest first in ChangeoverOrders: the take-home ends first.
func TestFedPosition_ThePairEndedBeforeItsTakeHomeIsSent(t *testing.T) {
	t.Parallel()
	for _, start := range []bool{true, false} {
		t.Run(fmt.Sprintf("a START=%t", start), func(t *testing.T) {
			t.Parallel()
			eng, db := indexPlant(t, protocol.ClaimRoleConsume, simulator.WithCreateFailure())
			binOn(t, db, "TH-SPOT", "TH-B")
			indexPair(t, eng, protocol.ClaimRoleConsume, cellEpisode(t, db, protocol.ClaimRoleConsume))
			made := spareOrders(t, db)
			if len(made) != 1 || !testdb.RequireOrder(t, db, made[0]).AwaitingFleet() {
				t.Fatalf("fixture: made %v, want one take-home no robot has", made)
			}
			if start {
				did, err := eng.dispatcher.ChangeoverOrders("line-1", protocol.ChangeoverAsk{Process: "PROC-TH", Changeover: 1,
					Origin: "7b0f3c1e-52a4-4c1d-9a53-0d3e6b8f2a10", Nodes: []string{"TH-LINE", "TH-SPOT"}}, true)
				testutil.MustNoErr(t, err, "START's act")
				if len(did) != 3 {
					t.Errorf("START's act picked %+v, want the pair and the take-home", did)
				}
			} else {
				eng.dispatcher.CancelOrderWithCascade(testdb.RequireOrder(t, db, "th-refill"), "line-1", "cancelled by a person",
					dispatch.CancelCause{})
			}
			eng.RunFulfillmentScan()
			if after := spareOrders(t, db); len(after) != 1 {
				t.Errorf("Core made %v, want no second take-home", after)
			}
			for _, uuid := range []string{"th-refill", "th-index", made[0]} {
				o := testdb.RequireOrder(t, db, uuid)
				if want := start || uuid != made[0]; protocol.IsTerminal(o.Status) != want {
					t.Errorf("%s is %q, want it ended: %t", uuid, o.Status, want)
				}
			}
			var last string
			testutil.MustNoErr(t, db.QueryRow(`SELECT o.edge_uuid FROM order_history h JOIN orders o ON o.id = h.order_id
				WHERE h.status = 'cancelled' ORDER BY h.id DESC LIMIT 1`).Scan(&last), "the last order cancelled")
			if start && last != made[0] {
				t.Errorf("%s was cancelled last, want the take-home %s, after the pair that would ask for it again", last, made[0])
			}
			var ended, audited string
			testutil.MustNoErr(t, db.QueryRow(`SELECT
				(SELECT COALESCE(string_agg(o.edge_uuid, ' ' ORDER BY o.id), '') FROM order_history h JOIN orders o ON o.id = h.order_id
					WHERE h.status = 'cancelled' AND h.code = $1),
				(SELECT COALESCE(string_agg(o.edge_uuid, ' ' ORDER BY o.id), '') FROM audit_log a JOIN orders o ON o.id = a.entity_id
					WHERE a.entity_type = 'order' AND a.action = 'changeover_cancelled')`, string(protocol.TermNotNeeded)).
				Scan(&ended, &audited), "what the act ended, and its rows")
			if audited != ended || (ended != "") != start {
				t.Errorf("the act ended %q and wrote its row on %q, want the same orders", ended, audited)
			}
		})
	}
}

// A CHANGEOVER THAT IS CANCELLED KEEPS THE SPARE: the take-home asked for a spot
// the entering style leaves is made under the changeover's episode, so its
// CANCEL ends it while no robot has it, another changeover's does not, and the
// staying style's next ask finds its spare standing.
// MUTATION: leave OriginID off the move spotTakeHome makes: no CANCEL finds it.
func TestSpareKeep_AChangeoversCancelEndsItsTakeHome(t *testing.T) {
	t.Parallel()
	const episode, another = "7b0f3c1e-52a4-4c1d-9a53-0d3e6b8f2a10", "0e9a5c77-1f0b-4c52-8c1e-6f1d2b3a4c5d"
	eng, db := takeHomePlant(t, protocol.ClaimRoleConsume, false, simulator.WithCreateFailure())
	spot, err := db.GetNodeByDotName("TH-SPOT")
	testutil.MustNoErr(t, err, "the spot")
	spare := testdb.CreateBinAtNode(t, db, "TH-A", spot.ID, "TH-SPARE")
	made := keepSpare(t, eng, protocol.SpareKeepRequest{Spot: "TH-SPOT", Line: "TH-LINE",
		OriginID: episode, OriginClass: protocol.OriginClassAttached}).Made
	if len(made) != 1 || !testdb.RequireOrder(t, db, made[0]).AwaitingFleet() {
		t.Fatalf("fixture: made %v, want one take-home no robot has", made)
	}
	cancel := func(origin string) []protocol.ChangeoverOrder {
		did, err := eng.dispatcher.ChangeoverOrders("line-1", protocol.ChangeoverAsk{Process: "PROC-TH", Changeover: 1,
			Origin: origin, OnlyOrigin: true, Nodes: []string{"TH-LINE", "TH-SPOT"}}, true)
		testutil.MustNoErr(t, err, "the CANCEL's act")
		return did
	}
	if did := cancel(another); len(did) != 0 {
		t.Errorf("another changeover's CANCEL took %+v", did)
	}
	if did := cancel(episode); len(did) != 1 || did[0].OrderUUID != made[0] || did[0].Verdict != protocol.ChangeoverCancel {
		t.Errorf("the changeover's CANCEL did %+v, want the take-home cancelled", did)
	}
	testdb.AssertOrderStatus(t, db, made[0], protocol.StatusCancelled)
	if got := keepSpare(t, eng, protocol.SpareKeepRequest{Spot: "TH-SPOT", Line: "TH-LINE", PayloadCode: "TH-A", Fill: true,
		Source: "TH-SRC-GRP"}); len(got.Made) != 0 || got.Say != "" {
		t.Errorf("with the spare standing it answered %+v, want nothing to do", got)
	}
	if b, err := db.GetBin(spare.ID); err != nil || b.NodeName != "TH-SPOT" || b.ClaimedBy != nil || b.HasPendingReservation {
		t.Errorf("the spare is at %q, held by %v (%v), want it free on the spot", b.NodeName, b.ClaimedBy, err)
	}
}

// WHAT THE STATION HEARS: each order spare.keep makes reaches it whole, with the
// spot as the refill's delivery node and as the take-home's source node, the
// line's episode as sent, and no order number of its own to have known.
func TestSpareKeep_WhatTheStationHears(t *testing.T) {
	t.Parallel()
	const episode = "7b0f3c1e-52a4-4c1d-9a53-0d3e6b8f2a10"
	for _, c := range []struct {
		name     string
		role     protocol.ClaimRole
		standing string // the part standing on the spot, "" for bare
		want     protocol.OrderProjection
	}{
		{name: "a full", role: protocol.ClaimRoleConsume, want: protocol.OrderProjection{OrderType: protocol.OrderTypeRetrieve,
			SourceNode: "TH-SRC-GRP", DeliveryNode: "TH-SPOT", PayloadCode: "TH-A"}},
		{name: "an empty", role: protocol.ClaimRoleProduce, want: protocol.OrderProjection{OrderType: protocol.OrderTypeRetrieveEmpty,
			SourceNode: "TH-SRC-GRP", DeliveryNode: "TH-SPOT", PayloadCode: "TH-A", RetrieveEmpty: true}},
		{name: "a take-home", role: protocol.ClaimRoleConsume, standing: "TH-B", want: protocol.OrderProjection{
			OrderType: protocol.OrderTypeMove, SourceNode: "TH-SPOT", DeliveryNode: "TH-BSRC-S1", PayloadCode: "TH-B",
			PayloadDesc: "bin TH-BIN off TH-SPOT"}},
	} {
		t.Run(c.name, func(t *testing.T) {
			t.Parallel()
			eng, db := takeHomePlant(t, c.role, false)
			if c.standing != "" {
				takeHomeBin(t, db, c.standing, 10)
			}
			made := keepSpare(t, eng, protocol.SpareKeepRequest{Spot: "TH-SPOT", Line: "TH-LINE", PayloadCode: "TH-A", Fill: true,
				Empty: c.role == protocol.ClaimRoleProduce, Source: "TH-SRC-GRP", OriginID: episode, OriginClass: protocol.OriginClassAttached}).Made
			if len(made) != 1 {
				t.Fatalf("made %v, want one order", made)
			}
			var raw []byte
			testutil.MustNoErr(t, db.DB.QueryRow(`SELECT payload FROM outbox WHERE dst_station='line-1' AND msg_type=$1`,
				"data."+protocol.SubjectOrderProjected).Scan(&raw), "the one projection")
			var env protocol.Envelope
			testutil.MustNoErr(t, json.Unmarshal(raw, &env), "envelope")
			var data protocol.Data
			testutil.MustNoErr(t, json.Unmarshal(env.Payload, &data), "data")
			var got protocol.OrderProjection
			testutil.MustNoErr(t, json.Unmarshal(data.Body, &got), "projection")
			want := c.want
			want.OrderUUID, want.Quantity, want.OriginID, want.OriginClass = made[0], 1, episode, protocol.OriginClassAttached
			want.Status, want.Version = got.Status, got.Version
			if got != want {
				t.Errorf("projected %+v, want %+v", got, want)
			}
			o := testdb.RequireOrder(t, db, made[0])
			if o.StationUnaware || o.SkipAutoConfirm || o.ProcessNode != "TH-LINE" {
				t.Errorf("station unaware %t, a person must confirm %t, for %q; want a row the station owns, confirmed on arrival, for TH-LINE",
					o.StationUnaware, o.SkipAutoConfirm, o.ProcessNode)
			}
		})
	}
}
