//go:build docker

package dispatch

import (
	"encoding/json"
	"fmt"
	"testing"

	"shingo/protocol"
	"shingo/protocol/testutil"
	"shingocore/internal/testdb"
	"shingocore/store"
	"shingocore/store/nodes"
	"shingocore/store/orders"
)

// mkSwapLeg creates a two-robot swap leg with the given uuid, sibling pointer,
// status, and node shape: the supply leg delivers to the line (delivery ==
// line); the evac leg delivers away. The legs carry steps, which decide a leg's
// role (legTakesLineBin).
func mkSwapLeg(t *testing.T, db *store.DB, uuid, sibUUID string, status protocol.Status, lineName, deliveryName, payload string) *orders.Order {
	t.Helper()
	steps := []resolvedStep{ // evac: lift the line's bin, carry it away
		{Action: protocol.ActionWait, Node: lineName},
		{Action: protocol.ActionPickup, Node: lineName},
		{Action: protocol.ActionDropoff, Node: deliveryName},
	}
	if deliveryName == lineName { // supply: fetch a fresh bin, set it on the line
		steps = []resolvedStep{
			{Action: protocol.ActionPickup, Node: "SWAP-SRC"},
			{Action: protocol.ActionDropoff, Node: lineName},
		}
	}
	return mkSwapLegWithSteps(t, db, uuid, sibUUID, status, lineName, deliveryName, payload, steps)
}

// mkSwapLegWithSteps is mkSwapLeg for shapes the supply/evac dichotomy can't
// express — notably a press-index R2, which sets a bin on the line and then
// carries on to re-index, so it is the SUPPLY while ending away from the line.
func mkSwapLegWithSteps(t *testing.T, db *store.DB, uuid, sibUUID string, status protocol.Status, lineName, deliveryName, payload string, steps []resolvedStep) *orders.Order {
	t.Helper()
	j, err := json.Marshal(steps)
	testutil.MustNoErr(t, err, "marshal steps "+uuid)
	o := &orders.Order{
		EdgeUUID: uuid, StationUID: "ST", OrderType: OrderTypeComplex, Status: status,
		Quantity: 1, PayloadCode: payload,
		ProcessNode: lineName, DeliveryNode: deliveryName, SiblingOrderUUID: sibUUID,
		StepsJSON: string(j),
	}
	testutil.MustNoErr(t, db.CreateOrder(o), "create swap leg "+uuid)
	return o
}

func hasSwapHalfAudit(t *testing.T, db *store.DB, orderID int64) bool {
	t.Helper()
	entries, err := db.ListEntityAudit("order", orderID)
	testutil.MustNoErr(t, err, "list audit")
	for _, e := range entries {
		if e.Action == "swap_half_completed" {
			return true
		}
	}
	return false
}

// TestSwapPeerTerminal_SupplyFails_CancelsLiveEvac: the supply dies while the
// evac is still in flight → the evac is cancelled so it can't pull the line's
// resident with no replacement coming (ALN_003 post-dispatch strand).
func TestSwapPeerTerminal_SupplyFails_CancelsLiveEvac(t *testing.T) {
	t.Parallel()
	db := testDBShared(t)
	_, lineNode, bp := testdb.SetupTestData(t, db)
	store1 := &nodes.Node{Name: "SWAP-STORE-1", Enabled: true}
	testutil.MustNoErr(t, db.CreateNode(store1), "create store node")
	d, _ := newTestDispatcher(t, db, testdb.NewTrackingBackend())

	mkSwapLeg(t, db, "sup1", "evac1", StatusFailed, lineNode.Name, lineNode.Name, bp.Code)
	supply, _ := db.GetOrderByUUID("sup1")
	mkSwapLeg(t, db, "evac1", "sup1", protocol.StatusInTransit, lineNode.Name, store1.Name, bp.Code)

	d.HandleSwapPeerTerminal(supply.ID, SwapTerminalFailed)

	got, _ := db.GetOrderByUUID("evac1")
	if got.Status != StatusCancelled {
		t.Fatalf("evac status = %q, want cancelled (line must keep its bin)", got.Status)
	}
}

// TestSwapPeerTerminal_EvacFails_CancelsLiveSupply: the evac dies while the
// supply is still in flight → the supply is cancelled so it can't drop a second
// bin onto the still-occupied line (collision).
func TestSwapPeerTerminal_EvacFails_CancelsLiveSupply(t *testing.T) {
	t.Parallel()
	db := testDBShared(t)
	_, lineNode, bp := testdb.SetupTestData(t, db)
	store1 := &nodes.Node{Name: "SWAP-STORE-2", Enabled: true}
	testutil.MustNoErr(t, db.CreateNode(store1), "create store node")
	d, _ := newTestDispatcher(t, db, testdb.NewTrackingBackend())

	mkSwapLeg(t, db, "sup2", "evac2", protocol.StatusInTransit, lineNode.Name, lineNode.Name, bp.Code)
	mkSwapLeg(t, db, "evac2", "sup2", StatusFailed, lineNode.Name, store1.Name, bp.Code)
	evac, _ := db.GetOrderByUUID("evac2")

	d.HandleSwapPeerTerminal(evac.ID, SwapTerminalFailed)

	got, _ := db.GetOrderByUUID("sup2")
	if got.Status != StatusCancelled {
		t.Fatalf("supply status = %q, want cancelled (no drop onto an un-cleared line)", got.Status)
	}
}

// TestSwapPeerTerminal_SupplyFails_EvacDelivered_Surfaces: the worst case — the
// evac already DELIVERED (line's resident removed) and the supply then dies. The
// evac is terminal-success so it can't be cancelled; the handler surfaces the
// half-swap (audit) instead of silently stranding the line, and does NOT
// re-create anything (re-issue is operator-driven).
func TestSwapPeerTerminal_SupplyFails_EvacDelivered_Surfaces(t *testing.T) {
	t.Parallel()
	db := testDBShared(t)
	_, lineNode, bp := testdb.SetupTestData(t, db)
	store1 := &nodes.Node{Name: "SWAP-STORE-3", Enabled: true}
	testutil.MustNoErr(t, db.CreateNode(store1), "create store node")
	d, _ := newTestDispatcher(t, db, testdb.NewTrackingBackend())

	mkSwapLeg(t, db, "sup3", "evac3", StatusFailed, lineNode.Name, lineNode.Name, bp.Code)
	supply, _ := db.GetOrderByUUID("sup3")
	mkSwapLeg(t, db, "evac3", "sup3", protocol.StatusConfirmed, lineNode.Name, store1.Name, bp.Code)

	d.HandleSwapPeerTerminal(supply.ID, SwapTerminalFailed)

	got, _ := db.GetOrderByUUID("evac3")
	if got.Status != protocol.StatusConfirmed {
		t.Fatalf("delivered evac status = %q, want confirmed (must not be mutated)", got.Status)
	}
	if !hasSwapHalfAudit(t, db, got.ID) {
		t.Fatal("expected a swap_half_completed audit surface (line not silently stranded)")
	}
}

// TestSwapPeerTerminal_DoubleTerminal_NoAction: both legs terminal (near-
// simultaneous double-death) → the IsTerminal guard means no cancel and no
// surface (nothing half-done to unwind).
func TestSwapPeerTerminal_DoubleTerminal_NoAction(t *testing.T) {
	t.Parallel()
	db := testDBShared(t)
	_, lineNode, bp := testdb.SetupTestData(t, db)
	store1 := &nodes.Node{Name: "SWAP-STORE-4", Enabled: true}
	testutil.MustNoErr(t, db.CreateNode(store1), "create store node")
	d, _ := newTestDispatcher(t, db, testdb.NewTrackingBackend())

	mkSwapLeg(t, db, "sup4", "evac4", StatusFailed, lineNode.Name, lineNode.Name, bp.Code)
	supply, _ := db.GetOrderByUUID("sup4")
	mkSwapLeg(t, db, "evac4", "sup4", StatusFailed, lineNode.Name, store1.Name, bp.Code)

	d.HandleSwapPeerTerminal(supply.ID, SwapTerminalFailed)

	got, _ := db.GetOrderByUUID("evac4")
	if got.Status != StatusFailed {
		t.Fatalf("evac status = %q, want failed (unchanged — no action on a dead peer)", got.Status)
	}
	if hasSwapHalfAudit(t, db, got.ID) {
		t.Fatal("must NOT surface a half-swap when the peer also failed (clean double-abort)")
	}
}

// TestSwapPeerTerminal_EvacSkipped_LeavesSupply: a SKIPPED (moot) evac means the
// line's resident was already gone, so the supply legitimately proceeds — the
// handler must NOT cancel it.
func TestSwapPeerTerminal_EvacSkipped_LeavesSupply(t *testing.T) {
	t.Parallel()
	db := testDBShared(t)
	_, lineNode, bp := testdb.SetupTestData(t, db)
	store1 := &nodes.Node{Name: "SWAP-STORE-5", Enabled: true}
	testutil.MustNoErr(t, db.CreateNode(store1), "create store node")
	d, _ := newTestDispatcher(t, db, testdb.NewTrackingBackend())

	mkSwapLeg(t, db, "sup5", "evac5", protocol.StatusInTransit, lineNode.Name, lineNode.Name, bp.Code)
	mkSwapLeg(t, db, "evac5", "sup5", StatusSkipped, lineNode.Name, store1.Name, bp.Code)
	evac, _ := db.GetOrderByUUID("evac5")

	d.HandleSwapPeerTerminal(evac.ID, SwapTerminalSkipped)

	got, _ := db.GetOrderByUUID("sup5")
	if got.Status != protocol.StatusInTransit {
		t.Fatalf("supply status = %q, want in_transit (a moot evac must not cancel the supply)", got.Status)
	}
}

// TestSwapPeerTerminal_PressIndexR2Skipped_CancelsEvac: a 3-position
// press-index R2 is the supply (it sets the fresh bin on the press) and then
// re-indexes C into B, ending away from the line; legTakesLineBin reads it by
// its steps, so a skipped R2 is a lost replacement and the evac is cancelled.
//
// Scar: the role was once read as DeliveryNode != ProcessNode, which called R2
// an evac; its skip took the moot branch, R1 pulled the press's bin, and the
// line stranded.
func TestSwapPeerTerminal_PressIndexR2Skipped_CancelsEvac(t *testing.T) {
	t.Parallel()
	db := testDBShared(t)
	_, press, bp := testdb.SetupTestData(t, db)
	market := &nodes.Node{Name: "SWAP-STORE-6", Enabled: true}
	testutil.MustNoErr(t, db.CreateNode(market), "create market node")
	d, _ := newTestDispatcher(t, db, testdb.NewTrackingBackend())

	// R1 — the real evac: lifts the press bin, then stages a fresh carrier at C.
	mkSwapLegWithSteps(t, db, "pi-r1", "pi-r2", protocol.StatusInTransit, press.Name, "INDEX-C", bp.Code,
		[]resolvedStep{
			{Action: protocol.ActionWait, Node: press.Name},
			{Action: protocol.ActionPickup, Node: press.Name},
			{Action: protocol.ActionDropoff, Node: market.Name},
			{Action: protocol.ActionPickup, Node: market.Name},
			{Action: protocol.ActionDropoff, Node: "INDEX-C"},
		})

	// R2 — the real supply: drops a bin ON the press, then re-indexes C into B.
	// Its final dropoff is INDEX-B, which is what made it look like an evac.
	r2 := mkSwapLegWithSteps(t, db, "pi-r2", "pi-r1", StatusSkipped, press.Name, "INDEX-B", bp.Code,
		[]resolvedStep{
			{Action: protocol.ActionWait, Node: "INDEX-B"},
			{Action: protocol.ActionPickup, Node: "INDEX-B"},
			{Action: protocol.ActionDropoff, Node: press.Name},
			{Action: protocol.ActionPickup, Node: "INDEX-C"},
			{Action: protocol.ActionDropoff, Node: "INDEX-B"},
		})

	d.HandleSwapPeerTerminal(r2.ID, SwapTerminalSkipped)

	got, _ := db.GetOrderByUUID("pi-r1")
	if got.Status != StatusCancelled {
		t.Fatalf("R1 (evac) status = %q, want cancelled — R2 IS the supply leg (it drops a bin on the press); "+
			"a skipped supply means no replacement is coming, so the evac must not pull the press's bin", got.Status)
	}
}

// TestStillWorksTheProcess: when one leg of any swap ends, its partner is
// cancelled only while it is still the process's: a step it has still to run
// (from steps_done) sets a bin on, or lifts one from, the line or the position
// a claim pairs with it. An evac carrying the line's bin away, and
// a supply Core has sent home, finish; a supply carrying its bin to the line,
// and an Index Robot 1 still to set a refill on the back, are cancelled.
func TestStillWorksTheProcess(t *testing.T) {
	t.Parallel()
	db := testDBShared(t)
	_, line, bp := testdb.SetupTestData(t, db)
	d, _ := newTestDispatcher(t, db, testdb.NewTrackingBackend())
	back := "PAIR-BACK-" + line.Name
	if _, err := db.Exec(`INSERT INTO style_claims (process_id, style_id, core_node_name, role, swap_mode, paired_core_node)
		VALUES ('PAIR-PROC', 'S1', $1, 'consume', 'two_robot_press_index', $2)`, line.Name, back); err != nil {
		t.Fatalf("seed the pairing claim: %v", err)
	}
	evac := []resolvedStep{
		{Action: protocol.ActionWait, Node: line.Name},
		{Action: protocol.ActionPickup, Node: line.Name},
		{Action: protocol.ActionDropoff, Node: "PAIR-OUT"},
	}
	supply := []resolvedStep{
		{Action: protocol.ActionPickup, Node: "PAIR-IN"},
		{Action: protocol.ActionDropoff, Node: "PAIR-STG"},
		{Action: protocol.ActionWait, Node: "PAIR-STG"},
		{Action: protocol.ActionPickup, Node: "PAIR-STG"},
		{Action: protocol.ActionDropoff, Node: line.Name},
	}
	sentHome := []resolvedStep{
		{Action: protocol.ActionPickup, Node: "PAIR-IN"},
		{Action: protocol.ActionDropoff, Node: "PAIR-STG"},
		{Action: protocol.ActionWait, Node: "PAIR-STG"},
		{Action: protocol.ActionPickup, Node: "PAIR-STG"},
		{Action: protocol.ActionDropoff, Node: "PAIR-IN"},
	}
	r1Refill := append(append([]resolvedStep{}, evac...),
		resolvedStep{Action: protocol.ActionPickup, Node: "PAIR-IN"},
		resolvedStep{Action: protocol.ActionDropoff, Node: back})
	for i, tc := range []struct {
		name          string
		dead, partner []resolvedStep
		done          int
		wantCancelled bool
	}{
		{"an evac still to lift is cancelled", supply, evac, 1, true},
		{"an evac carrying the line's bin away finishes", supply, evac, 2, false},
		{"a supply carrying its bin to the line is cancelled", evac, supply, 4, true},
		{"a supply set down at staging is cancelled", evac, supply, 3, true},
		{"a supply sent home from staging finishes", evac, sentHome, 3, false},
		{"Robot 1 still to set a refill on the back is cancelled", supply, r1Refill, 2, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			dead := mkSwapLegWithSteps(t, db, fmt.Sprintf("stp-dead-%d", i), fmt.Sprintf("stp-live-%d", i),
				StatusFailed, line.Name, line.Name, bp.Code, tc.dead)
			live := mkSwapLegWithSteps(t, db, fmt.Sprintf("stp-live-%d", i), fmt.Sprintf("stp-dead-%d", i),
				protocol.StatusInTransit, line.Name, "PAIR-OUT", bp.Code, tc.partner)
			testutil.MustNoErr(t, db.AdvanceOrderStepsDone(live.ID, tc.done), "steps done")

			d.HandleSwapPeerTerminal(dead.ID, SwapTerminalFailed)

			got, err := db.GetOrder(live.ID)
			testutil.MustNoErr(t, err, "re-read the partner")
			if cancelled := got.Status == StatusCancelled; cancelled != tc.wantCancelled {
				t.Errorf("partner %s after its sibling failed; want cancelled %v", got.Status, tc.wantCancelled)
			}
		})
	}
}

// TestSwapPeerTerminal_Abandoned_LeavesPartner: the operator abandons a supply
// Core parked for material, accepting the half-swap; the cancel carries
// protocol.CancelReasonAcceptHalfSwap, which the engine maps to
// SwapTerminalAbandoned. Unlike every other terminal kind, the partner evac is
// left to finish, and the half-swap is auditable on the surviving leg.
func TestSwapPeerTerminal_Abandoned_LeavesPartner(t *testing.T) {
	t.Parallel()
	db := testDBShared(t)
	_, lineNode, bp := testdb.SetupTestData(t, db)
	store1 := &nodes.Node{Name: "SWAP-STORE-AB", Enabled: true}
	testutil.MustNoErr(t, db.CreateNode(store1), "create store node")
	d, _ := newTestDispatcher(t, db, testdb.NewTrackingBackend())

	mkSwapLeg(t, db, "supab", "evacab", StatusCancelled, lineNode.Name, lineNode.Name, bp.Code)
	supply, _ := db.GetOrderByUUID("supab")
	mkSwapLeg(t, db, "evacab", "supab", protocol.StatusInTransit, lineNode.Name, store1.Name, bp.Code)

	d.HandleSwapPeerTerminal(supply.ID, SwapTerminalAbandoned)

	got, _ := db.GetOrderByUUID("evacab")
	if got.Status != protocol.StatusInTransit {
		t.Fatalf("evac status = %q, want in_transit untouched — an accepted half-swap must NOT cascade the cancel", got.Status)
	}
	entries, err := db.ListEntityAudit("order", got.ID)
	testutil.MustNoErr(t, err, "list evac audit")
	found := false
	for _, e := range entries {
		if e.Action == "swap_half_accepted" {
			found = true
		}
	}
	if !found {
		t.Error("no swap_half_accepted audit on the surviving evac — the half-swap must be traceable")
	}
}

// ── real 2-position press-index shapes ──────────────────────────────────────

// pressIndex2 returns BuildTwoRobotPressIndexSwapSteps' unflipped 2-position legs:
// R1 lifts the press's tote, takes it out, fetches the replacement and backfills
// the on-deck position; R2 shifts the on-deck carrier onto the press.
//
// The role read (legTakesLineBin) decides the moot arm, and these ask it of
// the legs a 2-position press builds.
func pressIndex2(press, back, out, inb string) (r1, r2 []resolvedStep) {
	r1 = []resolvedStep{
		{Action: protocol.ActionWait, Node: press},
		{Action: protocol.ActionPickup, Node: press},
		{Action: protocol.ActionDropoff, Node: out},
		{Action: protocol.ActionPickup, Node: inb},
		{Action: protocol.ActionDropoff, Node: back},
	}
	r2 = []resolvedStep{
		{Action: protocol.ActionWait, Node: back},
		{Action: protocol.ActionPickup, Node: back},
		{Action: protocol.ActionDropoff, Node: press},
	}
	return r1, r2
}

// TestSwapPeerTerminal_PressIndex2_EachDeathTakesThePartner: R1 fails → R2 is
// cancelled (it would set a carrier onto a press R1 never cleared); R2 fails →
// R1 is cancelled (it would take the press's tote with nothing indexed forward).
//
// MUTATION: in HandleSwapPeerTerminal, return early when the dead leg has more
// than one pickup; R1's death stops cancelling R2 and the first case fails.
func TestSwapPeerTerminal_PressIndex2_EachDeathTakesThePartner(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		name     string
		prefix   string
		r1Status protocol.Status
		r2Status protocol.Status
		dead     string // "r1" or "r2"
	}{
		{"R1 fails", "PI2F1", StatusFailed, protocol.StatusStaged, "r1"},
		{"R2 fails", "PI2F2", protocol.StatusStaged, StatusFailed, "r2"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			db := testDBShared(t)
			_, press, bp := testdb.SetupTestData(t, db)
			d, _ := newTestDispatcher(t, db, testdb.NewTrackingBackend())
			r1Steps, r2Steps := pressIndex2(press.Name, tc.prefix+"-BACK", tc.prefix+"-OUT", tc.prefix+"-IN")
			r1 := mkSwapLegWithSteps(t, db, tc.prefix+"-r1", tc.prefix+"-r2", tc.r1Status, press.Name,
				tc.prefix+"-BACK", bp.Code, r1Steps)
			r2 := mkSwapLegWithSteps(t, db, tc.prefix+"-r2", tc.prefix+"-r1", tc.r2Status, press.Name,
				press.Name, bp.Code, r2Steps)
			dead, live := r1, r2
			if tc.dead == "r2" {
				dead, live = r2, r1
			}

			d.HandleSwapPeerTerminal(dead.ID, SwapTerminalFailed)

			got, err := db.GetOrderByUUID(live.EdgeUUID)
			testutil.MustNoErr(t, err, "reload the live leg")
			if got.Status != StatusCancelled {
				t.Fatalf("%s is %q after its partner failed, want cancelled — a press-index pair is one job, "+
					"and the survivor's own work collides with (or strands) the press", live.EdgeUUID, got.Status)
			}
		})
	}
}

// TestSwapPeerTerminal_PressIndex2_R1SkippedLeavesR2: a SKIPPED R1 found no tote
// on the press to lift. That is moot, not a death — the press is empty and R2 is
// exactly what should put a carrier on it. R1's shape has two pickups and ends
// at the on-deck position, so it is also the shape most likely to be misread.
//
// MUTATION: make legTakesLineBin require the leg to end away from the process
// node's lane; R1 reads as a supply, its skip cancels R2, and this fails.
func TestSwapPeerTerminal_PressIndex2_R1SkippedLeavesR2(t *testing.T) {
	t.Parallel()
	db := testDBShared(t)
	_, press, bp := testdb.SetupTestData(t, db)
	d, _ := newTestDispatcher(t, db, testdb.NewTrackingBackend())
	r1Steps, r2Steps := pressIndex2(press.Name, "PI2S-BACK", "PI2S-OUT", "PI2S-IN")
	r1 := mkSwapLegWithSteps(t, db, "PI2S-r1", "PI2S-r2", StatusSkipped, press.Name, "PI2S-BACK", bp.Code, r1Steps)
	mkSwapLegWithSteps(t, db, "PI2S-r2", "PI2S-r1", protocol.StatusStaged, press.Name, press.Name, bp.Code, r2Steps)

	d.HandleSwapPeerTerminal(r1.ID, SwapTerminalSkipped)

	got, err := db.GetOrderByUUID("PI2S-r2")
	testutil.MustNoErr(t, err, "reload R2")
	if got.Status != protocol.StatusStaged {
		t.Fatalf("R2 is %q after a MOOT R1, want staged untouched — the press was already empty, and R2 is "+
			"the leg that refills it", got.Status)
	}
}

// TestSwapPeerPin_LegsWithNoProcessNode_EveryTerminalIsADeath: two
// sibling-linked plain moves with no process node, each lifting before a bare
// vacate wait and dropping where the other lifts (the shape a home clear's
// trade gives its two children). With no process node no leg takes a line's
// bin (legTakesLineBin), so the moot arm never fires: a skip, a failure and a
// cancel of either leg each cancel the live other, coded TermPeerTerminal.
func TestSwapPeerPin_LegsWithNoProcessNode_EveryTerminalIsADeath(t *testing.T) {
	t.Parallel()
	db := testDBShared(t)
	d, _ := newTestDispatcher(t, db, testdb.NewTrackingBackend())
	leg := func(uuid, sib, from, to string, status protocol.Status) *orders.Order {
		steps := []resolvedStep{{Action: protocol.ActionPickup, Node: from},
			{Action: protocol.ActionWait, WaitKind: WaitKindVacate}, {Action: protocol.ActionDropoff, Node: to}}
		j, err := json.Marshal(steps)
		testutil.MustNoErr(t, err, "marshal "+uuid)
		o := &orders.Order{EdgeUUID: uuid, StationUID: "ST", OrderType: OrderTypeMove, Status: status, Quantity: 1,
			SourceNode: from, DeliveryNode: to, SiblingOrderUUID: sib, StepsJSON: string(j)}
		testutil.MustNoErr(t, db.CreateOrder(o), "create "+uuid)
		return o
	}
	for _, c := range []struct {
		kind string
		dead protocol.Status
	}{{SwapTerminalSkipped, StatusSkipped}, {SwapTerminalFailed, StatusFailed}, {SwapTerminalCancelled, StatusCancelled}} {
		for _, deadIsFirst := range []bool{true, false} {
			p := fmt.Sprintf("npn-%s-%v", c.kind, deadIsFirst)
			first, second := p+"-1", p+"-2"
			deadUUID, liveUUID := first, second
			if !deadIsFirst {
				deadUUID, liveUUID = second, first
			}
			status := func(u string) protocol.Status {
				if u == deadUUID {
					return c.dead
				}
				return protocol.StatusInTransit
			}
			leg(first, second, "NPN-S", "NPN-H", status(first))
			leg(second, first, "NPN-H", "NPN-S", status(second))
			dead, err := db.GetOrderByUUID(deadUUID)
			testutil.MustNoErr(t, err, "dead leg")
			d.HandleSwapPeerTerminal(dead.ID, c.kind)
			live, err := db.GetOrderByUUID(liveUUID)
			testutil.MustNoErr(t, err, "live leg")
			if live.Status != StatusCancelled {
				t.Errorf("%s: the other leg is %s after a %s, want cancelled", p, live.Status, c.kind)
				continue
			}
			h, err := db.LatestOrderHistoryForStatus(live.ID, StatusCancelled)
			testutil.MustNoErr(t, err, "history of "+liveUUID)
			if h == nil || h.Code != string(protocol.TermPeerTerminal) {
				t.Errorf("%s: the other leg's cancel = %+v, want coded %s", p, h, protocol.TermPeerTerminal)
			}
		}
	}
}

// TestSwapPeerTerminal_EvacDies_ASupplyThatSetItsBinDownIsSurfaced: the evac
// dies after the supply has set its bin on the line, so the supply's half is
// done: it is left to its confirm and the half-swap is surfaced
// (swap_half_completed). In the landed half the supply still reads in_transit,
// its bin on the line and its claim released: the bins are asked, not the
// status. A supply whose bin is not yet set down is cancelled.
func TestSwapPeerTerminal_EvacDies_ASupplyThatSetItsBinDownIsSurfaced(t *testing.T) {
	t.Parallel()
	for _, c := range []struct {
		name, prefix string
		status       protocol.Status
		at           string // where the supply's bin stands: "line", "transit" or "pickup"
		claimed      bool
		surfaced     bool
	}{
		{"delivered", "SPSD-DLV", protocol.StatusDelivered, "line", false, true},
		{"landed, still in_transit", "SPSD-LND", protocol.StatusInTransit, "line", false, true},
		{"carrying its bin", "SPSD-CAR", protocol.StatusInTransit, "transit", true, false},
		{"not lifted", "SPSD-NOT", protocol.StatusInTransit, "pickup", true, false},
	} {
		t.Run(c.name, func(t *testing.T) {
			t.Parallel()
			db := testDBShared(t)
			_, lineNode, bp := testdb.SetupTestData(t, db)
			pickup := &nodes.Node{Name: c.prefix + "-SRC", Enabled: true}
			testutil.MustNoErr(t, db.CreateNode(pickup), "create the supply's pickup")
			out := &nodes.Node{Name: c.prefix + "-OUT", Enabled: true}
			testutil.MustNoErr(t, db.CreateNode(out), "create the evac's drop")
			transit, err := db.GetNodeByDotName("_TRANSIT")
			testutil.MustNoErr(t, err, "resolve _TRANSIT")
			d, emitter := newTestDispatcher(t, db, testdb.NewTrackingBackend())

			supply := mkSwapLegWithSteps(t, db, c.prefix+"-sup", c.prefix+"-evac", c.status, lineNode.Name,
				lineNode.Name, bp.Code, []resolvedStep{
					{Action: protocol.ActionPickup, Node: pickup.Name},
					{Action: protocol.ActionDropoff, Node: lineNode.Name},
				})
			at := map[string]*nodes.Node{"line": lineNode, "transit": transit, "pickup": pickup}[c.at]
			bin := testdb.CreateBinAtNode(t, db, bp.Code, at.ID, c.prefix+"-BIN")
			testdb.SeedCartRow(t, db, supply.ID, bin.ID, 0, 1)
			if c.claimed {
				testdb.ClaimBinForTest(t, db, bin.ID, supply.ID)
			}
			evac := mkSwapLeg(t, db, c.prefix+"-evac", c.prefix+"-sup", StatusCancelled, lineNode.Name, out.Name, bp.Code)

			d.HandleSwapPeerTerminal(evac.ID, SwapTerminalCancelled)

			got, err := db.GetOrder(supply.ID)
			testutil.MustNoErr(t, err, "reload the supply")
			var cancels int
			for _, e := range emitter.cancelled {
				if e.orderID == supply.ID {
					cancels++
				}
			}
			t.Logf("record: supply %d %s (%q), cancels emitted %d, half-swap audited %v", got.ID, got.Status,
				got.ErrorDetail, cancels, hasSwapHalfAudit(t, db, got.ID))
			if c.surfaced {
				if got.Status != c.status || cancels != 0 || !hasSwapHalfAudit(t, db, got.ID) {
					t.Errorf("supply is %q (%q), %d cancel(s) emitted, half-swap audited %v; want it left %q for "+
						"its CONFIRM, nothing cancelled, the half-swap audited", got.Status, got.ErrorDetail, cancels,
						hasSwapHalfAudit(t, db, got.ID), c.status)
				}
				return
			}
			if got.Status != StatusCancelled || hasSwapHalfAudit(t, db, got.ID) {
				t.Errorf("supply is %q (%q), half-swap audited %v; want it cancelled as before, no half-swap",
					got.Status, got.ErrorDetail, hasSwapHalfAudit(t, db, got.ID))
			}
		})
	}
}

// TestSwapPeerPin_TheDeathRuleByWhereThePartnerStands: HandleSwapPeerTerminal for each dead leg (two-
// robot supply or evac, trade leg) and terminal kind against where the partner and its bin stand. A
// partner delivered, confirmed or with its bin on its last drop, unclaimed, gets only
// swap_half_completed. A live partner still the process's is cancelled (peer_terminal), a supply set
// down on staging included; an evac carrying the line's bin away finishes (swap_partner_departed). A
// trade leg (no process node) is cancelled until its vacate wait, then kept (trade_leg_kept). An
// abandoned leg leaves every partner (swap_half_accepted); a skipped evac leaves every supply partner.
// cost: 92 leaves, each its own cloned database: where the partner's bin stands is Core's rows.
func TestSwapPeerPin_TheDeathRuleByWhereThePartnerStands(t *testing.T) {
	t.Parallel()
	const (
		cancelled = "cancelled"
		surfaced  = "left, swap_half_completed"
		accepted  = "left, swap_half_accepted"
		kept      = "left, trade_leg_kept"
		untouched = "left, nothing written"
		departed  = "left, swap_partner_departed"
	)
	type stand struct {
		name    string
		status  protocol.Status
		wait    int    // the partner's wait_index
		done    int    // its steps_done: the steps the fleet has reported finished, as the stand has them
		at      string // where its bin stands: "" (no bin), "pickup", "transit", "short", "drop"
		claimed bool
		death   string // the partner's outcome when its sibling's end is a death
	}
	// shape is the partner's plan (and so the dead leg's role): "supply" (a
	// staged two-robot supply; its sibling, the evac, died), "evac" (the
	// supply died) or "trade" (a home clear's trade leg; the other trade leg
	// died).
	shapes := []struct {
		shape  string
		stands []stand
	}{
		{"supply", []stand{
			{"queued", protocol.StatusQueued, 0, 0, "", false, cancelled},
			{"dispatched, its bin not lifted", StatusDispatched, 0, 0, "pickup", true, cancelled},
			{"carrying its bin to staging", protocol.StatusInTransit, 0, 1, "transit", true, cancelled},
			{"at its station wait, its bin set down on staging", StatusStaged, 0, 2, "short", true, cancelled},
			{"released, carrying its bin to the line", protocol.StatusInTransit, 1, 4, "transit", true, cancelled},
			{"its bin set down on the line, still in_transit", protocol.StatusInTransit, 1, 5, "drop", false, surfaced},
			{"delivered", StatusDelivered, 1, 5, "drop", false, surfaced},
			{"confirmed", protocol.StatusConfirmed, 1, 5, "drop", false, surfaced},
			{"already cancelled", StatusCancelled, 0, 0, "pickup", false, untouched},
		}},
		{"evac", []stand{
			{"queued", protocol.StatusQueued, 0, 0, "", false, cancelled},
			{"dispatched, the line's bin not lifted", StatusDispatched, 0, 0, "pickup", true, cancelled},
			{"at its station wait, the line's bin not lifted", StatusStaged, 0, 0, "pickup", true, cancelled},
			{"released, carrying the line's bin", protocol.StatusInTransit, 1, 2, "transit", true, departed},
			{"the line's bin set down at its drop, still in_transit", protocol.StatusInTransit, 1, 3, "drop", false, surfaced},
			{"delivered", StatusDelivered, 1, 3, "drop", false, surfaced},
			{"confirmed", protocol.StatusConfirmed, 1, 3, "drop", false, surfaced},
			{"already failed", StatusFailed, 0, 0, "pickup", false, untouched},
		}},
		{"trade", []stand{
			{"carrying its bin at its vacate wait", StatusStaged, 0, 1, "transit", true, cancelled},
			{"its drop appended, carrying its bin", protocol.StatusInTransit, 1, 1, "transit", true, kept},
			{"its bin set down at its drop, still in_transit", protocol.StatusInTransit, 1, 3, "drop", false, kept},
			{"delivered", StatusDelivered, 1, 3, "drop", false, kept},
			{"confirmed", protocol.StatusConfirmed, 1, 3, "drop", false, surfaced},
			{"already cancelled", StatusCancelled, 0, 0, "pickup", false, untouched},
		}},
	}
	kinds := []struct {
		kind string
		dead protocol.Status
	}{
		{SwapTerminalFailed, StatusFailed}, {SwapTerminalCancelled, StatusCancelled},
		{SwapTerminalSkipped, StatusSkipped}, {SwapTerminalAbandoned, StatusCancelled},
	}
	n := 0
	for _, sh := range shapes {
		for _, st := range sh.stands {
			for _, k := range kinds {
				n++
				want := st.death
				switch {
				case k.kind == SwapTerminalAbandoned:
					want = accepted
				case sh.shape == "supply" && k.kind == SwapTerminalSkipped:
					want = untouched // the dead leg is the evac
				}
				p := fmt.Sprintf("DRM%02d", n)
				t.Run(sh.shape+"/"+st.name+"/"+k.kind, func(t *testing.T) {
					t.Parallel()
					db := testDBShared(t)
					_, _, bp := testdb.SetupTestData(t, db)
					node := func(suffix string) *nodes.Node {
						nd := &nodes.Node{Name: p + "-" + suffix, Enabled: true}
						testutil.MustNoErr(t, db.CreateNode(nd), "create node "+nd.Name)
						return nd
					}
					line, src, stage, out := node("LINE"), node("SRC"), node("STAGE"), node("OUT")
					transit, err := db.GetNodeByDotName("_TRANSIT")
					testutil.MustNoErr(t, err, "resolve _TRANSIT")
					supplySteps := []resolvedStep{vsPick(src.Name), vsDrop(stage.Name),
						rlWait(stage.Name, WaitKindStation), vsPick(stage.Name), vsDrop(line.Name)}
					evacSteps := []resolvedStep{rlWait(line.Name, WaitKindStation), vsPick(line.Name), vsDrop(out.Name)}
					trade := func(from, to string) []resolvedStep {
						return []resolvedStep{vsPick(from), {Action: protocol.ActionWait, WaitKind: WaitKindVacate}, vsDrop(to)}
					}
					var peerSteps, deadSteps []resolvedStep
					var pickup, drop *nodes.Node
					var parent *int64
					process, orderType := line.Name, OrderTypeComplex
					switch sh.shape {
					case "supply":
						peerSteps, deadSteps, pickup, drop = supplySteps, evacSteps, src, line
					case "evac":
						peerSteps, deadSteps, pickup, drop = evacSteps, supplySteps, line, out
					case "trade":
						peerSteps, deadSteps, pickup, drop = trade(src.Name, out.Name), trade(out.Name, src.Name), src, out
						process, orderType = "", OrderTypeMove
						clear := testdb.CreateOrder(t, db, func(o *orders.Order) { o.EdgeUUID = p + "-clear" })
						parent = &clear.ID // a trade leg is a compound child (heldTradePlan)
					}
					leg := func(uuid, sib string, status protocol.Status, steps []resolvedStep) *orders.Order {
						j, err := json.Marshal(steps)
						testutil.MustNoErr(t, err, "marshal "+uuid)
						return testdb.CreateOrder(t, db, func(o *orders.Order) {
							o.EdgeUUID, o.StationUID, o.OrderType, o.Status = uuid, "ST", orderType, status
							o.PayloadCode, o.ProcessNode, o.SiblingOrderUUID, o.StepsJSON = bp.Code, process, sib, string(j)
							o.ParentOrderID = parent
							if status == StatusDispatched {
								o.VendorOrderID = "V-" + uuid
							}
						})
					}
					peer := leg(p+"-peer", p+"-dead", st.status, peerSteps)
					dead := leg(p+"-dead", p+"-peer", k.dead, deadSteps)
					if st.wait > 0 {
						testutil.MustNoErr(t, db.UpdateOrderWaitIndex(peer.ID, 0, st.wait), "stand the partner past its wait")
					}
					if st.done > 0 {
						testutil.MustNoErr(t, db.AdvanceOrderStepsDone(peer.ID, st.done), "the partner's finished steps")
					}
					if st.at != "" {
						at := map[string]*nodes.Node{"pickup": pickup, "transit": transit, "short": stage, "drop": drop}[st.at]
						bin := testdb.CreateBinAtNode(t, db, bp.Code, at.ID, p+"-BIN")
						testdb.HoldCart(t, db, peer.ID, bin.ID)
						if st.claimed {
							testdb.ClaimBinForTest(t, db, bin.ID, peer.ID)
						}
					}
					historyBefore, err := db.ListOrderHistory(peer.ID)
					testutil.MustNoErr(t, err, "the partner's history before")
					d, emitter := newTestDispatcher(t, db, testdb.NewTrackingBackend())

					d.HandleSwapPeerTerminal(dead.ID, k.kind)

					got := prReload(t, db, peer.ID)
					audits, err := db.ListEntityAudit("order", peer.ID)
					testutil.MustNoErr(t, err, "the partner's audit")
					var rows []string
					for _, a := range audits {
						switch a.Action {
						case "swap_half_completed", "swap_half_accepted", "trade_leg_kept", "swap_partner_departed":
							rows = append(rows, a.Action)
						}
					}
					historyAfter, err := db.ListOrderHistory(peer.ID)
					testutil.MustNoErr(t, err, "the partner's history after")
					var cancels int
					for _, e := range emitter.cancelled {
						if e.orderID == peer.ID {
							cancels++
						}
					}
					outcome := untouched
					switch {
					case got.Status == StatusCancelled && st.status != StatusCancelled:
						outcome = cancelled
					case len(rows) == 1:
						outcome = "left, " + rows[0]
					case len(rows) > 1:
						outcome = fmt.Sprintf("left, %v", rows)
					}
					if outcome != want {
						t.Fatalf("the partner (%s) after its sibling ended %s: %s (status %s, %q); want %s",
							st.name, k.kind, outcome, got.Status, got.ErrorDetail, want)
					}
					if outcome == cancelled {
						h, err := db.LatestOrderHistoryForStatus(peer.ID, StatusCancelled)
						testutil.MustNoErr(t, err, "the partner's cancelled row")
						if h == nil || h.Code != string(protocol.TermPeerTerminal) || cancels != 1 || len(rows) != 0 {
							t.Errorf("the partner's cancel: row %+v, %d cancel(s) emitted, audit %v; want one cancel "+
								"coded %s and no half-swap row", h, cancels, rows, protocol.TermPeerTerminal)
						}
						return
					}
					if got.Status != st.status || len(historyAfter) != len(historyBefore) || cancels != 0 {
						t.Errorf("a partner left (%s) was written to: status %s (was %s), history %d rows (was %d), "+
							"%d cancel(s) emitted", outcome, got.Status, st.status, len(historyAfter), len(historyBefore), cancels)
					}
				})
			}
		}
	}
}
