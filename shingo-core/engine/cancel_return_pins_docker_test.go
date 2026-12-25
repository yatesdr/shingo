//go:build docker

package engine

import (
	"errors"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"shingo/protocol"
	"shingo/protocol/testutil"
	"shingocore/dispatch"
	"shingocore/fleet"
	"shingocore/fleet/seerrds"
	"shingocore/internal/testdb"
	"shingocore/store"
	"shingocore/store/bins"
	"shingocore/store/nodes"
	"shingocore/store/orders"
	"shingocore/store/plantclaims"
)

// cancel_return_pins_docker_test.go — what the carried-bin door and the watch
// do at the base tree, written before the cancel-return build touches either.
//
// Each pin says what it expects to change, if anything, and why. A pin that a
// later commit edits is a pin that commit owes an explanation for.

// TestRecovery_ADropAnotherOrderHoldsRefusesItAtItsIssue: the recovery declares
// the drop its policy chose when it is one carrier's at a time (Need.Window,
// dispatch.OneCarrierAt), so another order holding it refuses the return at its
// issue with nothing written, and the window's refusal is the recovery's own
// (CarriedBinNotRecoverable), naming the drop. Core's own errand takes nothing.
func TestRecovery_ADropAnotherOrderHoldsRefusesItAtItsIssue(t *testing.T) {
	t.Parallel()
	db := testDB(t)
	eng := newTestEngine(t, db, testdb.NewTrackingBackend())
	_, slot := storeGroupWithSlot(t, db, "RWT")
	bin, _ := seedCancelledCarry(t, db, "AMR-RWT", "RWT-P", "LINE-RWT")
	cacheRobot(eng, loadedDispatchable("AMR-RWT"))
	holder := testdb.CreateOrder(t, db, func(o *orders.Order) {
		o.OrderType, o.DeliveryNode = protocol.OrderTypeMove, slot.Name
	}, testdb.FleetHas("sg-rwt-holder"))
	testutil.MustNoErr(t, db.ReserveSlot(slot.ID, holder.ID), "another order holds the slot")

	_, _, err := eng.orderCarriedBinDown(bin.ID, "", onDeckRequest{actor: "system:test", action: "carried_bin_returned",
		choose: func(*bins.Bin, *orders.Order) (*nodes.Node, string, error) {
			return slot, "the test's choice", nil
		}})
	var refused *CarriedBinNotRecoverable
	if !errors.As(err, &refused) || !strings.Contains(refused.Reason, slot.Name) {
		t.Fatalf("the return onto a held slot = %v, want CarriedBinNotRecoverable naming %s", err, slot.Name)
	}
	if o, gErr := db.GetOrderByUUID(recoveryEdgeUUID(bin.ID, "AMR-RWT")); gErr == nil && o != nil {
		t.Errorf("a return onto a held slot was issued: order %d (%s)", o.ID, o.Status)
	}
}

// ── fixtures, shared with cancel_return_docker_test.go ───────────────────────

// seedCancelledCarry is branch B's leftover: a bin carrying payload on a robot's
// carrier node, and the cancelled order that was carrying it. The order is
// born cancelled, so its birth history row IS its terminal row, written now —
// the fresh, uncoded cancel a person's terminate leaves behind.
func seedCancelledCarry(t *testing.T, db *store.DB, robotID, payload, processNode string) (*bins.Bin, *orders.Order) {
	t.Helper()
	carrier := &nodes.Node{Name: bins.CarrierNodePrefix + robotID, IsSynthetic: true, Enabled: true}
	testutil.MustNoErr(t, db.CreateNode(carrier), "create carrier node")
	bt := &bins.BinType{Code: "CRT-" + robotID, Description: "tote"}
	testutil.MustNoErr(t, db.CreateBinType(bt), "create bin type")
	bin := &bins.Bin{BinTypeID: bt.ID, Label: "carried-" + robotID, NodeID: &carrier.ID, Status: "available"}
	testutil.MustNoErr(t, db.CreateBin(bin), "create bin")
	_, err := db.DB.Exec(`UPDATE bins SET payload_code=$1 WHERE id=$2`, payload, bin.ID)
	testutil.MustNoErr(t, err, "stamp the bin's payload")
	bin.PayloadCode = payload

	ord := &orders.Order{
		EdgeUUID: "carry-" + robotID, StationUID: "edge.test", OrderType: "retrieve",
		Status: protocol.StatusCancelled, Quantity: 1, DeliveryNode: processNode,
		ProcessNode: processNode, PayloadCode: payload, RobotID: robotID,
	}
	ord.HoldFromBirth(bin.ID)
	testutil.MustNoErr(t, db.CreateOrder(ord), "create the cancelled carrier order")
	_, err = db.DB.Exec(`UPDATE orders SET robot_id=$1 WHERE id=$2`, robotID, ord.ID)
	testutil.MustNoErr(t, err, "stamp the carrier's robot")
	return bin, ord
}

// loadedDispatchable is a robot the fleet will take an order for, at rest, with
// a bin on the deck: the state the trigger fires on.
func loadedDispatchable(id string) fleet.RobotStatus {
	r := dispatchableRobot(id)
	r.JackState, r.JackIsFull, r.IsLoaded, r.LiftHeight = 1, true, true, 0.0601
	return r
}

// storeGroupWithSlot is a node group with one free flat storage child.
func storeGroupWithSlot(t *testing.T, db *store.DB, prefix string) (grp, slot *nodes.Node) {
	t.Helper()
	ngrpType, err := db.GetNodeTypeByCode(protocol.NodeClassNGRP)
	testutil.MustNoErr(t, err, "get NGRP type")
	storType := storNodeType(t, db)
	grp = &nodes.Node{Name: prefix + "-GRP", NodeTypeID: &ngrpType.ID, Enabled: true, IsSynthetic: true}
	testutil.MustNoErr(t, db.CreateNode(grp), "create group")
	slot = &nodes.Node{Name: prefix + "-S1", NodeTypeID: &storType.ID, ParentID: &grp.ID, Enabled: true}
	testutil.MustNoErr(t, db.CreateNode(slot), "create slot")
	return grp, slot
}

// storNodeType returns the STOR node type, creating it on a fresh database.
func storNodeType(t *testing.T, db *store.DB) *nodes.NodeType {
	t.Helper()
	if nt, err := db.GetNodeTypeByCode("STOR"); err == nil && nt != nil {
		return nt
	}
	nt := &nodes.NodeType{Code: "STOR", Name: "Storage Slot"}
	if err := db.CreateNodeType(nt); err != nil {
		existing, rerr := db.GetNodeTypeByCode("STOR")
		testutil.MustNoErr(t, rerr, "resolve STOR node type")
		return existing
	}
	return nt
}

// seedClaim mirrors one consume claim: process `proc` running style `style`
// pulls `payload` at `line` from `source`.
func seedClaim(t *testing.T, db *store.DB, proc, style, line, payload, source string, active bool) {
	t.Helper()
	testutil.MustNoErr(t, db.ReplacePlantClaims(proc,
		[]plantclaims.StyleRow{{ProcessID: proc, StyleID: style, ConfigGen: 1, IsActive: active}},
		[]plantclaims.ClaimRow{{ProcessID: proc, StyleID: style, CoreNodeName: line,
			Role: protocol.ClaimRoleConsume, SwapMode: protocol.SwapModeSimple,
			PayloadCode: payload, InboundSource: source}}, 0),
		"seed claim "+proc+"/"+style)
}

// seedRoleClaim mirrors one claim with a role and both of its legs: a consume
// claim's inbound is where its fulls come from and its outbound where its spent
// carriers go; a produce claim's inbound is where it draws empties.
func seedRoleClaim(t *testing.T, db *store.DB, proc, node string, role protocol.ClaimRole, payload, inbound, outbound string) {
	t.Helper()
	testutil.MustNoErr(t, db.ReplacePlantClaims(proc,
		[]plantclaims.StyleRow{{ProcessID: proc, StyleID: "STY", ConfigGen: 1, IsActive: true}},
		[]plantclaims.ClaimRow{{ProcessID: proc, StyleID: "STY", CoreNodeName: node,
			Role: role, SwapMode: protocol.SwapModeSimple, PayloadCode: payload,
			InboundSource: inbound, OutboundDestination: outbound}}, 0),
		"seed claim "+proc)
}

func onDeckOrders(t *testing.T, db *store.DB, binID int64) []*orders.Order {
	t.Helper()
	ords, err := db.ListOrdersByBin(binID, 20)
	testutil.MustNoErr(t, err, "list orders by bin")
	var out []*orders.Order
	for _, o := range ords {
		if o.SourceIntent == dispatch.SourceIntentOnDeck {
			out = append(out, o)
		}
	}
	return out
}

// ── the pins ─────────────────────────────────────────────────────────────────

// TestPin_Watch_LoadedDeckAfterACancelOrdersTheReturn: the watch, on a loaded
// deck after a cancel, with a dispatchable robot at rest and a claim naming
// where the payload is sourced from, orders the bin back into the claim's
// source, and still marks the deck.
func TestPin_Watch_LoadedDeckAfterACancelOrdersTheReturn(t *testing.T) {
	t.Parallel()
	db := testdb.Open(t)
	backend := testdb.NewTrackingBackend()
	eng := newTestEngine(t, db, backend)

	grp, slot := storeGroupWithSlot(t, db, "PIN-W")
	seedClaim(t, db, "PROC-PIN-W", "STYLE-A", "LINE-PIN-W", "PART-PIN-W", grp.Name, true)
	bin, _ := seedCancelledCarry(t, db, "AMR-PIN-W", "PART-PIN-W", "LINE-PIN-W")
	cacheRobot(eng, loadedDispatchable("AMR-PIN-W"))

	eng.sweepCarriedBins()

	ret := onDeckOrders(t, db, bin.ID)
	if len(ret) != 1 || ret[0].DeliveryNode != slot.Name {
		t.Fatalf("on-deck orders = %d, want one return into %s", len(ret), slot.Name)
	}
	if got := binNodeName(t, db, bin.ID); got != bins.CarrierNodePrefix+"AMR-PIN-W" {
		t.Errorf("bin moved to %q on a loaded deck — the return's arrival places it, not the watch", got)
	}
	eng.dropObsMu.Lock()
	_, marked := eng.deckSeenLoaded[bin.ID]
	eng.dropObsMu.Unlock()
	if !marked {
		t.Error("the loaded arm did not record the witness")
	}
}

// personDrivingRow is a robot a person drives, as the fleet reports it: a
// captured row, its names and numbers blanked and its flags as recorded
// (fleet/seerrds/testdata), read through the adapter Core reads the fleet with.
func personDrivingRow(t *testing.T) fleet.RobotStatus {
	t.Helper()
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		http.ServeFile(w, r, "../fleet/seerrds/testdata/robotsstatus_person_driving_2026-12-23.json")
	}))
	defer srv.Close()
	rows, err := seerrds.New(seerrds.Config{BaseURL: srv.URL, Timeout: 5 * time.Second}).GetRobotsStatus()
	testutil.MustNoErr(t, err, "read the captured row")
	if len(rows) != 1 || !rows[0].HeldByPerson() {
		t.Fatalf("captured rows %+v, want one robot a person holds", rows)
	}
	return rows[0]
}

// TestPin_Watch_ARobotAPersonHoldsIsNotSentHome: a cancelled order's bin on the
// deck of a robot a person drives stays there, driving or stopped, and the
// return is ordered once the controls are given back: a robot a person has is
// never dispatchable (robotCanTakeARecoveryOrder), and the watch asks again.
func TestPin_Watch_ARobotAPersonHoldsIsNotSentHome(t *testing.T) {
	t.Parallel()
	db := testdb.Open(t)
	eng := newTestEngine(t, db, testdb.NewTrackingBackend())

	grp, slot := storeGroupWithSlot(t, db, "PIN-H")
	seedClaim(t, db, "PROC-PIN-H", "STYLE-A", "LINE-PIN-H", "PART-PIN-H", grp.Name, true)
	bin, _ := seedCancelledCarry(t, db, "AMR-PIN-H", "PART-PIN-H", "LINE-PIN-H")

	person := personDrivingRow(t)
	held := loadedDispatchable("AMR-PIN-H")
	held.Available, held.Busy, held.Undispatchable = person.Available, person.Busy, person.Undispatchable
	for _, busy := range []bool{person.Busy, false} {
		held.Busy = busy
		cacheRobot(eng, held)
		eng.sweepCarriedBins()
		assertNoRecoveryOrder(t, db, bin.ID)
	}

	cacheRobot(eng, loadedDispatchable("AMR-PIN-H"))
	eng.sweepCarriedBins()
	if ret := onDeckOrders(t, db, bin.ID); len(ret) != 1 || ret[0].DeliveryNode != slot.Name {
		t.Fatalf("on-deck orders once the controls were given back = %d, want one return into %s", len(ret), slot.Name)
	}
}

// PIN: the reconciliation host runs the same watch. sweepStrandedBins places a
// carried bin whose deck it watched go loaded → empty, with no poll involved.
//
// EXPECTED UNCHANGED. The trigger rides both hosts because this is true.
func TestPin_ReconciliationHostRunsTheCarriedWatch(t *testing.T) {
	t.Parallel()
	db := testdb.Open(t)
	eng := newUnstartedEngine(t, db, testdb.NewTrackingBackend())

	dest := &nodes.Node{Name: "PIN-RECON-DEST", Enabled: true}
	testutil.MustNoErr(t, db.CreateNode(dest), "create destination")
	bin := seedCarried(t, db, "AMR-PIN-R", "")

	cacheRobot(eng, loadedDeck("AMR-PIN-R"))
	eng.sweepStrandedBins()
	cacheRobot(eng, atPoint("AMR-PIN-R", dest.Name, 1, 1))
	eng.sweepStrandedBins()

	if got := binNodeName(t, db, bin.ID); got != dest.Name {
		t.Errorf("bin is at %q, want %s — the reconciliation host's sweep is the watch too", got, dest.Name)
	}
}
