//go:build docker

package dispatch

// Tests for the reserve/confirm split (plan-time reserve + apply-as-confirm)
// against real Postgres.

import (
	"encoding/json"
	"errors"
	"strings"
	"testing"

	"shingo/protocol"
	"shingo/protocol/testutil"
	"shingocore/internal/testdb"
	"shingocore/store/nodes"
	"shingocore/store/orders"
	"shingocore/store/payloads"
	"shingocore/store/plantclaims"
	"shingocore/store/reservations"
)

// ── helpers ──────────────────────────────────────────────────────────────────

func reservesExactly(res []reservations.Reservation, binIDs ...int64) bool {
	if len(res) != len(binIDs) {
		return false
	}
	want := map[int64]bool{}
	for _, id := range binIDs {
		want[id] = true
	}
	for _, r := range res {
		if !want[r.BinID] {
			return false
		}
	}
	return true
}

func stateOf(res []reservations.Reservation, binID int64) string {
	for _, r := range res {
		if r.BinID == binID {
			return string(r.State)
		}
	}
	return ""
}

func mkComplexOrder(t *testing.T, db complexOrderStore, uuid, source, process, delivery, payload string, steps []resolvedStep) *orders.Order {
	t.Helper()
	j, _ := json.Marshal(steps)
	o := &orders.Order{
		EdgeUUID: uuid, StationUID: "line-1", OrderType: OrderTypeComplex, Status: StatusPending,
		Quantity: 1, PayloadCode: payload, SourceNode: source, ProcessNode: process,
		DeliveryNode: delivery, StepsJSON: string(j),
	}
	testutil.MustNoErr(t, db.CreateOrder(o), "create order "+uuid)
	return o
}

type complexOrderStore interface {
	CreateOrder(*orders.Order) error
}

// takeComplexHand confirms a complete reserve the way a dispatch pass does:
// handFromComplexPlan builds the hand from the reserve, and acquireHand takes
// every slot and bin of it with the order's ask, in one transaction. It
// returns the hand's refusal (a *HandRefusal for a wait), or nil. A taken
// hand leaves its ask open, standing for the create in flight: these tests read
// the holds, not the create.
func takeComplexHand(t *testing.T, d *Dispatcher, order *orders.Order, plan *ComplexPlan, assigned []reservedPickup) error {
	t.Helper()
	hand, st := d.handFromComplexPlan(order, plan, assigned, readAttemptNodes(d.db, plan.ResolvedSteps))
	if st.done {
		return st.err
	}
	if err := d.acquireHand(order, hand, nil, "sg-"+order.EdgeUUID); err != nil {
		return err
	}
	testdb.ExpectAskLeftOpen(t, "a taken hand stands for the create in flight")
	return nil
}

// handRefusedOnClaim reports whether err is the hand's claim-failed refusal:
// the wait a lost slot or bin hold leaves.
func handRefusedOnClaim(err error) bool {
	var hr *HandRefusal
	return errors.As(err, &hr) && hr.Cause == CauseClaimFailed
}

// ── reconcile keeps the order's own held bins ─────────────────────────────────

// TestReserveReconcileKeepsOwnHolds pins the reconcile against the per-bin
// unique-index landmine: an order holding bin A must NOT report A missing when it
// re-reserves need {A,B}. A naive "Acquire each need; conflict ⇒ missing" loop
// self-conflicts on A's own row (breaking retry by construction); the owner-aware
// reconcile reuses A and acquires only B.
func TestReserveReconcileKeepsOwnHolds(t *testing.T) {
	t.Parallel()
	db := testDBShared(t)
	_, lineNode, bp := testdb.SetupTestData(t, db)
	d, _ := newTestDispatcher(t, db, testdb.NewTrackingBackend())

	nodeA := &nodes.Node{Name: "SRC-A", Enabled: true}
	testutil.MustNoErr(t, db.CreateNode(nodeA), "node A")
	nodeB := &nodes.Node{Name: "SRC-B", Enabled: true}
	testutil.MustNoErr(t, db.CreateNode(nodeB), "node B")
	binA := testdb.CreateBinAtNode(t, db, bp.Code, nodeA.ID, "BIN-A")
	binB := testdb.CreateBinAtNode(t, db, bp.Code, nodeB.ID, "BIN-B")

	stepsAB := []resolvedStep{
		{Action: protocol.ActionPickup, Node: nodeA.Name},
		{Action: protocol.ActionDropoff, Node: lineNode.Name},
		{Action: protocol.ActionPickup, Node: nodeB.Name},
		{Action: protocol.ActionDropoff, Node: lineNode.Name},
	}
	order := mkComplexOrder(t, db, "reconcile-1", nodeA.Name, nodeA.Name, lineNode.Name, bp.Code, stepsAB)

	// Prior tick: the order already holds a PENDING reservation on A.
	testdb.ReserveBin(t, db, order.ID, binA.ID)

	planAB := BuildComplexPlan(stepsAB)
	_, outcome, err := d.allocator.reserveComplexPlan(order, planAB, d.db)
	testutil.MustNoErr(t, err, "reserve AB")
	if outcome != reserveComplete {
		t.Fatalf("outcome = %v, want reserveComplete (A kept, B acquired)", outcome)
	}
	res, err := db.ListReservationsByOrder(order.ID)
	testutil.MustNoErr(t, err, "list reservations")
	if !reservesExactly(res, binA.ID, binB.ID) {
		t.Fatalf("held = %+v, want exactly {A=%d, B=%d} (no sibling, no dropped A)", res, binA.ID, binB.ID)
	}
	if st := stateOf(res, binA.ID); st != "pending" {
		t.Errorf("bin A state = %q, want pending (reused hold untouched, no re-Acquire)", st)
	}

	// Re-resolve: the only need is now node C. A and B become strays → released; C acquired.
	nodeC := &nodes.Node{Name: "SRC-C", Enabled: true}
	testutil.MustNoErr(t, db.CreateNode(nodeC), "node C")
	binC := testdb.CreateBinAtNode(t, db, bp.Code, nodeC.ID, "BIN-C")
	stepsC := []resolvedStep{
		{Action: protocol.ActionPickup, Node: nodeC.Name},
		{Action: protocol.ActionDropoff, Node: lineNode.Name},
	}
	planC := BuildComplexPlan(stepsC)
	_, outcome2, err := d.allocator.reserveComplexPlan(order, planC, d.db)
	testutil.MustNoErr(t, err, "reserve C")
	if outcome2 != reserveComplete {
		t.Fatalf("outcome2 = %v, want reserveComplete", outcome2)
	}
	res2, _ := db.ListReservationsByOrder(order.ID)
	if !reservesExactly(res2, binC.ID) {
		t.Fatalf("held after re-resolve = %+v, want exactly {C=%d} (A, B released)", res2, binC.ID)
	}
}

// TestPartialHoldRetriesToComplete pins the dispatch GO gate (the relay rule):
// a complex order needing {A,B} with only A present holds A and reports
// reserveHolding (NOT complete, NOT
// dispatched); once B appears the next reserve completes and confirm claims both.
func TestPartialHoldRetriesToComplete(t *testing.T) {
	t.Parallel()
	db := testDBShared(t)
	_, lineNode, bp := testdb.SetupTestData(t, db)
	d, _ := newTestDispatcher(t, db, testdb.NewTrackingBackend())

	nodeA := &nodes.Node{Name: "PH-A", Enabled: true}
	testutil.MustNoErr(t, db.CreateNode(nodeA), "node A")
	nodeB := &nodes.Node{Name: "PH-B", Enabled: true}
	testutil.MustNoErr(t, db.CreateNode(nodeB), "node B")
	binA := testdb.CreateBinAtNode(t, db, bp.Code, nodeA.ID, "PH-BIN-A")

	steps := []resolvedStep{
		{Action: protocol.ActionPickup, Node: nodeA.Name},
		{Action: protocol.ActionDropoff, Node: lineNode.Name},
		{Action: protocol.ActionPickup, Node: nodeB.Name},
		{Action: protocol.ActionDropoff, Node: lineNode.Name},
	}
	order := mkComplexOrder(t, db, "partial-1", nodeA.Name, nodeA.Name, lineNode.Name, bp.Code, steps)
	plan := BuildComplexPlan(steps)

	// Tick 1: only A available (B's node empty, and A is reserved so it's not moot).
	_, outcome1, err := d.allocator.reserveComplexPlan(order, plan, d.db)
	testutil.MustNoErr(t, err, "reserve tick 1")
	if outcome1 != reserveHolding {
		t.Fatalf("tick 1 outcome = %v, want reserveHolding", outcome1)
	}
	res1, _ := db.ListReservationsByOrder(order.ID)
	if !reservesExactly(res1, binA.ID) {
		t.Fatalf("tick 1 held = %+v, want just A=%d", res1, binA.ID)
	}

	// B appears.
	binB := testdb.CreateBinAtNode(t, db, bp.Code, nodeB.ID, "PH-BIN-B")

	// Tick 2: both available → complete → confirm claims both.
	assigned2, outcome2, err := d.allocator.reserveComplexPlan(order, plan, d.db)
	testutil.MustNoErr(t, err, "reserve tick 2")
	if outcome2 != reserveComplete {
		t.Fatalf("tick 2 outcome = %v, want reserveComplete", outcome2)
	}
	testutil.MustNoErr(t, takeComplexHand(t, d, order, plan, assigned2), "the hand")
	claimed, _ := db.ListBinsByClaim(order.ID)
	if len(claimed) != 2 {
		t.Fatalf("claimed %d bins, want 2 (A and B)", len(claimed))
	}
	gotA, _ := db.GetBin(binA.ID)
	gotB, _ := db.GetBin(binB.ID)
	if gotA.ClaimedBy == nil || *gotA.ClaimedBy != order.ID || gotB.ClaimedBy == nil || *gotB.ClaimedBy != order.ID {
		t.Errorf("both bins must be claimed by order %d: A=%v B=%v", order.ID, gotA.ClaimedBy, gotB.ClaimedBy)
	}
}

// TestConfirmZeroRowsSurfacesClaimFailed pins that the hand never claims without
// a reservation: if the pending hold vanished (TTL-reaped) between reserve and
// the hand, the hand is refused on claim_failed and the bin stays unclaimed; the
// next reserve and hand take it. The hand opens the order's ask in the same
// transaction, so a dispatched order is never handed twice.
func TestConfirmZeroRowsSurfacesClaimFailed(t *testing.T) {
	t.Parallel()
	db := testDBShared(t)
	_, lineNode, bp := testdb.SetupTestData(t, db)
	d, _ := newTestDispatcher(t, db, testdb.NewTrackingBackend())

	nodeA := &nodes.Node{Name: "CZ-A", Enabled: true}
	testutil.MustNoErr(t, db.CreateNode(nodeA), "node A")
	binA := testdb.CreateBinAtNode(t, db, bp.Code, nodeA.ID, "CZ-BIN-A")
	steps := []resolvedStep{
		{Action: protocol.ActionPickup, Node: nodeA.Name},
		{Action: protocol.ActionDropoff, Node: lineNode.Name},
	}
	order := mkComplexOrder(t, db, "confirm-zero-1", nodeA.Name, nodeA.Name, lineNode.Name, bp.Code, steps)
	plan := BuildComplexPlan(steps)

	assigned, outcome, err := d.allocator.reserveComplexPlan(order, plan, d.db)
	testutil.MustNoErr(t, err, "reserve")
	if outcome != reserveComplete {
		t.Fatalf("outcome = %v, want reserveComplete", outcome)
	}

	// Simulate the pending reservation vanishing (TTL reap) between reserve and confirm.
	testutil.MustNoErr(t, db.ReleaseReservation(order.ID, binA.ID), "reap pending")

	if cerr := takeComplexHand(t, d, order, plan, assigned); !handRefusedOnClaim(cerr) {
		t.Fatalf("the hand after the reap: got %v, want its claim_failed refusal", cerr)
	}
	gotA, _ := db.GetBin(binA.ID)
	if gotA.ClaimedBy != nil {
		t.Errorf("bin A claimed_by = %v, want nil — no claim without a reservation (seatbelt)", *gotA.ClaimedBy)
	}

	// The next pass re-reserves, and its hand takes the bin.
	assigned2, _, err := d.allocator.reserveComplexPlan(order, plan, d.db)
	testutil.MustNoErr(t, err, "re-reserve")
	testutil.MustNoErr(t, takeComplexHand(t, d, order, plan, assigned2), "the next hand")
	if gotA, _ = db.GetBin(binA.ID); gotA.ClaimedBy == nil || *gotA.ClaimedBy != order.ID {
		t.Errorf("bin A claimed_by = %v after the next hand, want order %d", gotA.ClaimedBy, order.ID)
	}
}

// TestConfirmHealsClaimedButPendingBin: a bin hard-claimed by the order while
// its reservation is still pending (a claim committed, its confirm not run) is
// healed by the next hand, pending to confirmed, because the hand's claim is
// owner-idempotent and claim and confirm run in one transaction.
//
// Scar: the claim CAS once required claimed_by IS NULL, so this half-state, left
// by a transient error or a restart between two writes, refused on claim_failed
// and requeued every tick; the order stayed live in `sourcing`, so no
// owner-liveness reaper ever fired.
func TestConfirmHealsClaimedButPendingBin(t *testing.T) {
	t.Parallel()
	db := testDBShared(t)
	_, lineNode, bp := testdb.SetupTestData(t, db)
	d, _ := newTestDispatcher(t, db, testdb.NewTrackingBackend())

	nodeA := &nodes.Node{Name: "HEAL-SRC", Enabled: true}
	testutil.MustNoErr(t, db.CreateNode(nodeA), "node A")
	binA := testdb.CreateBinAtNode(t, db, bp.Code, nodeA.ID, "HEAL-BIN")

	steps := []resolvedStep{
		{Action: protocol.ActionPickup, Node: nodeA.Name},
		{Action: protocol.ActionDropoff, Node: lineNode.Name},
	}
	order := mkComplexOrder(t, db, "heal-1", nodeA.Name, nodeA.Name, lineNode.Name, bp.Code, steps)
	plan := BuildComplexPlan(steps)

	// Seed the wedge: a PENDING reservation on binA AND the bin already hard-claimed
	// by the order (ClaimBin does not confirm the reservation) — claim committed,
	// confirm never ran.
	testdb.ReserveBin(t, db, order.ID, binA.ID)
	testutil.MustNoErr(t, db.ClaimBin(binA.ID, order.ID), "seed committed claim (reservation stays pending)")
	if seed, _ := db.ListReservationsByOrder(order.ID); stateOf(seed, binA.ID) != "pending" {
		t.Fatalf("seed reservation = %q, want pending (the wedge half-state)", stateOf(seed, binA.ID))
	}

	assigned, outcome, err := d.allocator.reserveComplexPlan(order, plan, d.db)
	testutil.MustNoErr(t, err, "reserve")
	if outcome != reserveComplete {
		t.Fatalf("outcome = %v, want reserveComplete", outcome)
	}
	if cerr := takeComplexHand(t, d, order, plan, assigned); cerr != nil {
		t.Fatalf("the hand over a claimed-but-pending bin must SUCCEED (heal the wedge), got %v", cerr)
	}

	// Reservation healed pending→confirmed.
	res, _ := db.ListReservationsByOrder(order.ID)
	if st := stateOf(res, binA.ID); st != "confirmed" {
		t.Errorf("bin A reservation = %q, want confirmed after heal", st)
	}
	// No second bin claimed; the order still owns exactly binA.
	claimed, _ := db.ListBinsByClaim(order.ID)
	if len(claimed) != 1 || claimed[0].ID != binA.ID {
		t.Fatalf("claimed = %+v, want exactly binA=%d (heal must not claim a second bin)", claimed, binA.ID)
	}
	gotA, _ := db.GetBin(binA.ID)
	if gotA.ClaimedBy == nil || *gotA.ClaimedBy != order.ID {
		t.Errorf("bin A claimed_by = %v, want order %d", gotA.ClaimedBy, order.ID)
	}
}

// TestConfirmPartialFailureConverges pins the multi-bin confirm: a complex
// order with three needs takes its hand, and a failure on #2 (its pending
// reservation reaped, the 0-rows path) refuses the whole hand, #1's claim
// rolled back with it; the next tick re-reserves the reaped need and converges:
// every bin claimed once, every reservation confirmed, no strays, order.BinID
// and order_bins correct.
func TestConfirmPartialFailureConverges(t *testing.T) {
	t.Parallel()
	db := testDBShared(t)
	_, lineNode, bp := testdb.SetupTestData(t, db)
	d, _ := newTestDispatcher(t, db, testdb.NewTrackingBackend())

	nodeA := &nodes.Node{Name: "PF-A", Enabled: true}
	nodeB := &nodes.Node{Name: "PF-B", Enabled: true}
	nodeC := &nodes.Node{Name: "PF-C", Enabled: true}
	testutil.MustNoErr(t, db.CreateNode(nodeA), "node A")
	testutil.MustNoErr(t, db.CreateNode(nodeB), "node B")
	testutil.MustNoErr(t, db.CreateNode(nodeC), "node C")
	binA := testdb.CreateBinAtNode(t, db, bp.Code, nodeA.ID, "PF-BIN-A")
	binB := testdb.CreateBinAtNode(t, db, bp.Code, nodeB.ID, "PF-BIN-B")
	binC := testdb.CreateBinAtNode(t, db, bp.Code, nodeC.ID, "PF-BIN-C")

	steps := []resolvedStep{
		{Action: protocol.ActionPickup, Node: nodeA.Name}, // process node → order.BinID
		{Action: protocol.ActionDropoff, Node: lineNode.Name},
		{Action: protocol.ActionPickup, Node: nodeB.Name}, // need #2 — forced to fail
		{Action: protocol.ActionDropoff, Node: lineNode.Name},
		{Action: protocol.ActionPickup, Node: nodeC.Name},
		{Action: protocol.ActionDropoff, Node: lineNode.Name},
	}
	order := mkComplexOrder(t, db, "partialfail-1", nodeA.Name, nodeA.Name, lineNode.Name, bp.Code, steps)
	plan := BuildComplexPlan(steps)

	// ── Tick 1: reserve all three, then force the confirm to fail on need #2. ──
	assigned1, outcome1, err := d.allocator.reserveComplexPlan(order, plan, d.db)
	testutil.MustNoErr(t, err, "reserve tick 1")
	if outcome1 != reserveComplete {
		t.Fatalf("tick 1 outcome = %v, want reserveComplete", outcome1)
	}
	// Reap need #2's (binB) pending reservation mid-tick: the hand's claim of binB
	// then sees 0 rows (seatbelt), after binA (#1) was claimed in the same
	// transaction, which the refusal rolls back.
	testutil.MustNoErr(t, db.ReleaseReservation(order.ID, binB.ID), "reap binB reservation")

	if cerr := takeComplexHand(t, d, order, plan, assigned1); !handRefusedOnClaim(cerr) {
		t.Fatalf("tick 1 hand: got %v, want its claim_failed refusal (requeue)", cerr)
	}
	for _, id := range []int64{binA.ID, binB.ID, binC.ID} {
		if g, _ := db.GetBin(id); g.ClaimedBy != nil {
			t.Fatalf("tick 1: bin %d claimed_by = %v after the refused hand, want nil — one transaction "+
				"takes every bin or none", id, *g.ClaimedBy)
		}
	}

	// ── Tick 2: re-reserve (re-acquires B) and the hand converges the whole set. ──
	assigned2, outcome2, err := d.allocator.reserveComplexPlan(order, plan, d.db)
	testutil.MustNoErr(t, err, "reserve tick 2")
	if outcome2 != reserveComplete {
		t.Fatalf("tick 2 outcome = %v, want reserveComplete", outcome2)
	}
	if cerr := takeComplexHand(t, d, order, plan, assigned2); cerr != nil {
		t.Fatalf("tick 2 hand must converge, got %v", cerr)
	}

	claimed, _ := db.ListBinsByClaim(order.ID)
	if len(claimed) != 3 {
		t.Fatalf("converged claims = %d, want 3 (A, B, C)", len(claimed))
	}
	for _, id := range []int64{binA.ID, binB.ID, binC.ID} {
		g, _ := db.GetBin(id)
		if g.ClaimedBy == nil || *g.ClaimedBy != order.ID {
			t.Errorf("bin %d claimed_by = %v, want order %d", id, g.ClaimedBy, order.ID)
		}
	}
	res, _ := db.ListReservationsByOrder(order.ID)
	if !reservesExactly(res, binA.ID, binB.ID, binC.ID) {
		t.Fatalf("held = %+v, want exactly {A,B,C} confirmed, no strays", res)
	}
	for _, id := range []int64{binA.ID, binB.ID, binC.ID} {
		if st := stateOf(res, id); st != "confirmed" {
			t.Errorf("bin %d reservation = %q, want confirmed", id, st)
		}
	}
	if !testdb.HasCartRow(t, db, order.ID, binA.ID) {
		t.Errorf("the order has no row for binA=%d (its claim at the process node)", binA.ID)
	}
	obs, _ := db.ListOrderBins(order.ID)
	if len(obs) != 3 {
		t.Errorf("order_bins rows = %d, want 3", len(obs))
	}
}

// TestReserveMootWhenAllSourcesEmpty pins that an order that can reserve NOTHING
// because every source node is empty is reserveMoot (→ the caller skips it and the
// changeover advances), not reserveHolding (which would hold forever).
func TestReserveMootWhenAllSourcesEmpty(t *testing.T) {
	t.Parallel()
	db := testDBShared(t)
	_, lineNode, bp := testdb.SetupTestData(t, db)
	d, _ := newTestDispatcher(t, db, testdb.NewTrackingBackend())

	empty := &nodes.Node{Name: "MOOT-SRC", Enabled: true}
	testutil.MustNoErr(t, db.CreateNode(empty), "empty node")
	steps := []resolvedStep{
		{Action: protocol.ActionPickup, Node: empty.Name},
		{Action: protocol.ActionDropoff, Node: lineNode.Name},
	}
	order := mkComplexOrder(t, db, "moot-1", empty.Name, empty.Name, lineNode.Name, bp.Code, steps)
	plan := BuildComplexPlan(steps)

	_, outcome, err := d.allocator.reserveComplexPlan(order, plan, d.db)
	testutil.MustNoErr(t, err, "reserve")
	if outcome != reserveMoot {
		t.Fatalf("outcome = %v, want reserveMoot (no bin at any source, work is void)", outcome)
	}
}

// TestReserveFillerLegWithEmptySourceHoldsNotMoot is the other side of the moot
// boundary: a leg that places a bin on the line (a press-index R2, a two_robot
// supply) reads like a moot evac at the reserve (nothing reserved, source
// empty) but means the opposite. The evac's source is empty because its bin is
// gone; the filler's because the replacement is not staged yet, which is
// demand. It holds. Filler or evac is read from the steps (legPlacesLineBin).
//
// Scar: at Hopkinsville the skip deleted the order ~5 ms after creation and
// took its evac sibling down through the swap cascade. Only a concrete source
// could hit it, which is what every press-index and paired-position swap uses.
func TestReserveFillerLegWithEmptySourceHoldsNotMoot(t *testing.T) {
	t.Parallel()
	db := testDBShared(t)
	_, lineNode, bp := testdb.SetupTestData(t, db)
	d, _ := newTestDispatcher(t, db, testdb.NewTrackingBackend())

	// The index/staging position the filler collects from — created empty, i.e.
	// nothing has stocked it yet.
	index := &nodes.Node{Name: "INDEX-POS", Enabled: true}
	testutil.MustNoErr(t, db.CreateNode(index), "index node")
	steps := []resolvedStep{
		{Action: protocol.ActionWait, Node: index.Name},
		{Action: protocol.ActionPickup, Node: index.Name},
		{Action: protocol.ActionDropoff, Node: lineNode.Name},
	}
	// ProcessNode is the LINE — this leg fills the shared line position from the
	// index position. That is what makes it a filler rather than an evac, and it is
	// read from the steps (legPlacesLineBin), not from the node names.
	order := mkComplexOrder(t, db, "filler-1", index.Name, lineNode.Name, lineNode.Name, bp.Code, steps)
	plan := BuildComplexPlan(steps)

	_, outcome, err := d.allocator.reserveComplexPlan(order, plan, d.db)
	testutil.MustNoErr(t, err, "reserve")
	if outcome != reserveHolding {
		t.Fatalf("outcome = %v, want reserveHolding — an unstaged filler source is demand waiting for material, not void work", outcome)
	}
}

// TestReserve_ALegWithNothingToLiftIsDemandOrVoidByWhereItsBinGoes: on a line
// whose claim names a paired position, a leg that found nothing to lift holds
// where its bin was to go to that position (an index line's refill, its market
// dry), and is moot where it was to go anywhere else (that position's old bin,
// already gone).
//
// Scar: on a bare index line with a dry market the refill was skipped, its
// partner filled the line from the back, and nothing brought the back a bin.
func TestReserve_ALegWithNothingToLiftIsDemandOrVoidByWhereItsBinGoes(t *testing.T) {
	t.Parallel()
	db := testdb.Open(t)
	_, line, bp := testdb.SetupTestData(t, db)
	d, _ := newTestDispatcher(t, db, testdb.NewTrackingBackend())
	for _, name := range []string{"BACK", "MKT", "OUT"} {
		testutil.MustNoErr(t, db.CreateNode(&nodes.Node{Name: name, Enabled: true}), name)
	}
	testutil.MustNoErr(t, db.ReplacePlantClaims("PROC", []plantclaims.StyleRow{{ProcessID: "PROC", StyleID: "STY", ConfigGen: 1, IsActive: true}},
		[]plantclaims.ClaimRow{{ProcessID: "PROC", StyleID: "STY", CoreNodeName: line.Name, PairedCoreNode: "BACK",
			Role: protocol.ClaimRoleConsume, SwapMode: protocol.SwapModeTwoRobotPressIndex, PayloadCode: bp.Code, InboundSource: "MKT"}}, 0), "the claim mirror")
	for _, c := range []struct {
		name, from, to string
		want           reserveOutcome
	}{{"the back's refill, the market dry", "MKT", "BACK", reserveHolding}, {"the back's old bin, gone", "BACK", "OUT", reserveMoot}} {
		steps := []resolvedStep{{Action: protocol.ActionWait, Node: line.Name}, {Action: protocol.ActionPickup, Node: c.from}, {Action: protocol.ActionDropoff, Node: c.to}}
		order := mkComplexOrder(t, db, "void-"+c.from, c.from, line.Name, c.to, bp.Code, steps)
		_, got, err := d.allocator.reserveComplexPlan(order, BuildComplexPlan(steps), d.db)
		testutil.MustNoErr(t, err, c.name)
		if got != c.want {
			t.Errorf("%s: outcome %v, want %v", c.name, got, c.want)
		}
	}
}

// TestReservePresentButTakenHoldsNotMoot pins the moot/hold boundary: the
// moot-skip fires only when every unmet need is a concrete node verified empty.
// A node holding a bin another order claimed is present-but-taken, sourceable
// once that order finishes, so the reserve holds and retries; contrast
// TestReserveMootWhenAllSourcesEmpty. A group-scoped need that cannot resolve
// never reaches the reserve: reResolveComplexStepsFor runs first
// (prepareComplexSteps, complex_dispatch.go) and returns on ResolutionCapacity
// before reserveComplexPlan (reserveComplexSources runs after it), so the
// reserve only ever sees concrete nodes.
func TestReservePresentButTakenHoldsNotMoot(t *testing.T) {
	t.Parallel()
	db := testDBShared(t)
	_, lineNode, bp := testdb.SetupTestData(t, db)
	d, _ := newTestDispatcher(t, db, testdb.NewTrackingBackend())

	nodeA := &nodes.Node{Name: "PBT-SRC", Enabled: true}
	testutil.MustNoErr(t, db.CreateNode(nodeA), "node A")
	binA := testdb.CreateBinAtNode(t, db, bp.Code, nodeA.ID, "PBT-BIN")

	// Another order claims the sole bin at the source — present, but taken.
	other := &orders.Order{EdgeUUID: "pbt-other", StationUID: "s", OrderType: OrderTypeRetrieve, Status: StatusPending, Quantity: 1}
	testutil.MustNoErr(t, db.CreateOrder(other), "create other order")
	testdb.ClaimBinForTest(t, db, binA.ID, other.ID)

	steps := []resolvedStep{
		{Action: protocol.ActionPickup, Node: nodeA.Name},
		{Action: protocol.ActionDropoff, Node: lineNode.Name},
	}
	order := mkComplexOrder(t, db, "pbt-1", nodeA.Name, nodeA.Name, lineNode.Name, bp.Code, steps)
	plan := BuildComplexPlan(steps)

	assigned, outcome, err := d.allocator.reserveComplexPlan(order, plan, d.db)
	testutil.MustNoErr(t, err, "reserve")
	if outcome != reserveHolding {
		t.Fatalf("outcome = %v, want reserveHolding — a present-but-taken bin is sourceable, must NOT moot-skip", outcome)
	}
	if len(assigned) != 0 {
		t.Fatalf("assigned = %+v, want none (the only bin is taken)", assigned)
	}
	// It reserved nothing of its own — the taken bin stays the other order's.
	res, _ := db.ListReservationsByOrder(order.ID)
	if len(res) != 0 {
		t.Fatalf("held = %+v, want none — must not reserve a bin claimed by another", res)
	}
}

// TestStagingRegrabsNotTreatedAsMissing pins the relay rule end-to-end at the
// reserve: a plan that re-picks a bin at staging (a later pickup at a node it
// dropped to earlier) reserves only the DISTINCT source; the empty staging node is
// a re-grab, not a missing need, so the order completes with just its real bin.
// One that names its bin (plan.Floor.Aside) is a need: gone from there, it holds.
func TestStagingRegrabsNotTreatedAsMissing(t *testing.T) {
	t.Parallel()
	db := testDBShared(t)
	_, lineNode, bp := testdb.SetupTestData(t, db)
	d, _ := newTestDispatcher(t, db, testdb.NewTrackingBackend())

	src := &nodes.Node{Name: "RG-SRC", Enabled: true}
	testutil.MustNoErr(t, db.CreateNode(src), "src")
	staging := &nodes.Node{Name: "RG-STAGE", Enabled: true} // empty at reserve — the relay target
	testutil.MustNoErr(t, db.CreateNode(staging), "staging")
	binSrc := testdb.CreateBinAtNode(t, db, bp.Code, src.ID, "RG-BIN")

	steps := []resolvedStep{
		{Action: protocol.ActionPickup, Node: src.Name},                               // true source
		{Action: protocol.ActionDropoff, Node: staging.Name},                          // park at staging
		{Action: protocol.ActionPickup, Takes: protocol.TakesOwn, Node: staging.Name}, // RE-GRAB (relay, not a need)
		{Action: protocol.ActionDropoff, Node: lineNode.Name},
	}
	order := mkComplexOrder(t, db, "regrab-1", src.Name, src.Name, lineNode.Name, bp.Code, steps)
	plan := BuildComplexPlan(steps)

	assigned, outcome, err := d.allocator.reserveComplexPlan(order, plan, d.db)
	testutil.MustNoErr(t, err, "reserve")
	if outcome != reserveComplete {
		t.Fatalf("outcome = %v, want reserveComplete — the empty staging pickup is a re-grab, not a miss", outcome)
	}
	if len(assigned) != 1 || assigned[0].binID != binSrc.ID {
		t.Fatalf("assigned = %+v, want exactly the source bin %d", assigned, binSrc.ID)
	}

	aside := []resolvedStep{{Action: protocol.ActionPickup, Takes: protocol.TakesOwn, Node: staging.Name, BinID: binSrc.ID},
		{Action: protocol.ActionDropoff, Node: lineNode.Name}}
	moved := mkComplexOrder(t, db, "aside-gone", staging.Name, staging.Name, lineNode.Name, bp.Code, aside)
	if got, outcome, err := d.allocator.reserveComplexPlan(moved, BuildComplexPlan(aside), d.db); err != nil || outcome == reserveComplete {
		t.Errorf("a lift whose named bin is gone from %s: %+v, outcome %v, err %v; want it held", staging.Name, got, outcome, err)
	}
}

// ── the reconcile wire ────────────────────────────────────────────────

// TestComplexHoldingSlotsAsReservationsAcrossTicks: an incomplete complex order
// (its source bin not yet available) holds its destination slot as a revocable
// reservation while it waits before dispatch, not as a hard nodes.claimed_by,
// so bins and slots are both reservations until the complete set confirms
// together.
func TestComplexHoldingSlotsAsReservationsAcrossTicks(t *testing.T) {
	t.Parallel()
	db := testDBShared(t)
	_, _, bp := testdb.SetupTestData(t, db)
	d, _ := newTestDispatcher(t, db, testdb.NewTrackingBackend())

	// A concrete storage-dropoff slot (child of an NGRP) and an EMPTY source node.
	grpType, err := db.GetNodeTypeByCode("NGRP")
	testutil.MustNoErr(t, err, "NGRP type")
	grp := &nodes.Node{Name: "SBR-NGRP", Enabled: true, IsSynthetic: true, NodeTypeID: &grpType.ID}
	testutil.MustNoErr(t, db.CreateNode(grp), "create NGRP")
	slot := &nodes.Node{Name: "SBR-SLOT", Enabled: true, ParentID: &grp.ID}
	testutil.MustNoErr(t, db.CreateNode(slot), "create slot")
	src := &nodes.Node{Name: "SBR-SRC", Enabled: true}
	testutil.MustNoErr(t, db.CreateNode(src), "create src")
	// A bin at src that is already TAKEN by another order — the bin need is
	// present-but-taken, so the order HOLDS and retries (not moot-skips, which would
	// correctly release the slot). This exercises the waiting-with-partials state.
	takenBin := testdb.CreateBinAtNode(t, db, bp.Code, src.ID, "SBR-TAKEN")
	other := testdb.CreateOrder(t, db)
	testdb.ClaimBinForTest(t, db, takenBin.ID, other.ID)

	steps := []resolvedStep{
		{Action: protocol.ActionPickup, Node: src.Name},
		{Action: protocol.ActionDropoff, Node: slot.Name},
	}
	order := mkComplexOrder(t, db, "split-brain-1", src.Name, src.Name, slot.Name, bp.Code, steps)

	// Dispatch: the slot reserve completes, the bin reserve is incomplete
	// (taken source), so the order holds (`pending`; no scanner parks it here).
	if derr := d.DispatchPreparedComplex(order); derr == nil {
		t.Fatal("order dispatched; expected a hold (bin source empty)")
	}

	// The slot is held as a reservation, not a hard claim, while waiting.
	slotN, _ := db.GetNode(slot.ID)
	if slotN.ClaimedBy != nil {
		t.Fatalf("slot claimed_by=%d while acquiring — the split-brain: an incomplete order must hold slots as RESERVATIONS, not hard nodes.claimed_by", *slotN.ClaimedBy)
	}
	held, _ := db.ListReservationsByOrder(order.ID)
	slotReserved := false
	for _, r := range held {
		if r.Kind == reservations.KindSlot && r.NodeID == slot.ID {
			slotReserved = true
		}
	}
	if !slotReserved {
		t.Fatalf("order holds no slot reservation on %s while waiting; held=%+v", slot.Name, held)
	}
	if got, _ := db.GetOrder(order.ID); got.Status != StatusPending {
		t.Errorf("order status=%q, want pending (holding partials)", got.Status)
	}
}

// TestDeclaredStagingDropoffIsReserved: a staging dropoff the plan declares
// (ExclusiveSlot) is reserved like a storage dropoff; undeclared, it is not. A
// staging node is a station with no parent, which isStorageDropoff never
// reaches, and Core cannot tell a staging station from a line (the staging
// designation lives in the Edge's cell config); gating lines re-creates a
// deadlock, so the author declares it. The arms differ only in the flag.
//
// MUTATION: drop the `!s.ExclusiveSlot &&` clause from slotNeedsOver; the
// declared arm stops reserving and fails.
func TestDeclaredStagingDropoffIsReserved(t *testing.T) {
	t.Parallel()

	// run builds the fixture once and reports whether the dropoff node ended up
	// reserved. `declared` is the ONLY thing that differs between the two arms.
	run := func(t *testing.T, tag string, declared bool) bool {
		t.Helper()
		db := testDBShared(t)
		_, _, bp := testdb.SetupTestData(t, db)
		d, _ := newTestDispatcher(t, db, testdb.NewTrackingBackend())

		// A staging node, built the way the seeder builds one: a station with no
		// parent, which the storage rule bails on before it asks about LANE/NGRP.
		staging := &nodes.Node{Name: tag + "-STAGING", Enabled: true}
		testutil.MustNoErr(t, db.CreateNode(staging), "create staging node")
		if staging.ParentID != nil {
			t.Fatal("the staging fixture has a parent — then the storage rule might cover " +
				"it structurally and this test proves nothing about the declaration")
		}
		src := &nodes.Node{Name: tag + "-SRC", Enabled: true}
		testutil.MustNoErr(t, db.CreateNode(src), "create src")

		// A bin already taken at the source, so the order holds acquiring and the
		// slot reserve's result stays observable (as in
		// TestComplexHoldingSlotsAsReservationsAcrossTicks).
		takenBin := testdb.CreateBinAtNode(t, db, bp.Code, src.ID, tag+"-TAKEN")
		other := testdb.CreateOrder(t, db)
		testdb.ClaimBinForTest(t, db, takenBin.ID, other.ID)

		steps := []resolvedStep{
			{Action: protocol.ActionPickup, Node: src.Name},
			{Action: protocol.ActionDropoff, Node: staging.Name, ExclusiveSlot: declared},
		}
		order := mkComplexOrder(t, db, tag+"-order", src.Name, src.Name, staging.Name, bp.Code, steps)
		_ = d.DispatchPreparedComplex(order) // holds; the reserve is what we read

		held, lerr := db.ListReservationsByOrder(order.ID)
		testutil.MustNoErr(t, lerr, "list reservations")
		for _, r := range held {
			if r.Kind == reservations.KindSlot && r.NodeID == staging.ID {
				return true
			}
		}
		return false
	}

	t.Run("declared — the node is reserved", func(t *testing.T) {
		if !run(t, "DECL", true) {
			t.Fatal("a DECLARED staging dropoff reserved nothing. Nothing then stops a second order " +
				"taking the node, and the first robot arrives to find it occupied")
		}
	})

	t.Run("undeclared — unchanged, and deliberately so", func(t *testing.T) {
		if run(t, "PLAIN", false) {
			t.Fatal("an UNDECLARED station dropoff was reserved. That is the LINE node case: a " +
				"supply leg delivers to a node its sibling evac is on the way to clear, and " +
				"reserving it re-creates the deadlock 2b05dce fixed. Absent must stay exactly " +
				"today's behaviour")
		}
	})
}

// TestDeclaredStagingSlotConflictHolds: a reservation is worth having only if
// the second order cannot have the node. A staging dropoff is fixed-concrete
// (no NGRP group to re-resolve within), so the loser holds rather than reverts
// (contrast TestSlotConflictRevertsToNGRP) and stays queued until the node
// frees: the order waits in a list instead of a robot in an aisle.
func TestDeclaredStagingSlotConflictHolds(t *testing.T) {
	t.Parallel()
	db := testDBShared(t)
	_, _, bp := testdb.SetupTestData(t, db)
	d, _ := newTestDispatcher(t, db, testdb.NewTrackingBackend())

	staging := &nodes.Node{Name: "CONF-STAGING", Enabled: true}
	testutil.MustNoErr(t, db.CreateNode(staging), "create staging node")
	src := &nodes.Node{Name: "CONF-SRC", Enabled: true}
	testutil.MustNoErr(t, db.CreateNode(src), "create src")

	takenBin := testdb.CreateBinAtNode(t, db, bp.Code, src.ID, "CONF-TAKEN")
	blocker := testdb.CreateOrder(t, db)
	testdb.ClaimBinForTest(t, db, takenBin.ID, blocker.ID)

	steps := func() []resolvedStep {
		return []resolvedStep{
			{Action: protocol.ActionPickup, Node: src.Name},
			{Action: protocol.ActionDropoff, Node: staging.Name, ExclusiveSlot: true},
		}
	}
	first := mkComplexOrder(t, db, "conf-first", src.Name, src.Name, staging.Name, bp.Code, steps())
	_ = d.DispatchPreparedComplex(first)

	second := mkComplexOrder(t, db, "conf-second", src.Name, src.Name, staging.Name, bp.Code, steps())
	_ = d.DispatchPreparedComplex(second)

	// Exactly one holder.
	owners := 0
	for _, id := range []int64{first.ID, second.ID} {
		held, lerr := db.ListReservationsByOrder(id)
		testutil.MustNoErr(t, lerr, "list reservations")
		for _, r := range held {
			if r.Kind == reservations.KindSlot && r.NodeID == staging.ID {
				owners++
			}
		}
	}
	if owners != 1 {
		t.Fatalf("%d orders hold a slot reservation on the staging node, want exactly 1 — the "+
			"per-node unique index is what makes the declaration mean anything, and without it "+
			"this is bookkeeping rather than arbitration", owners)
	}
}

// TestDeclaredStagingOccupiedByABinQueues: the slot reservation arbitrates
// between orders and cannot see a bin standing on the node with no order behind
// it (a manual move, a parked blocker); only CheckDropoffCapacity reads the
// bins, so both gates run. Here the staging node is order.DeliveryNode with
// nothing after it, which the DeliveryNode arm skips (staging is no storage
// dropoff); the declared loop composes on what was asked (finalChecked), not on
// which node it was, so it still checks it.
//
// MUTATION: guard the loop with `s.Node == order.DeliveryNode` without the
// finalChecked term; the order dispatches onto an occupied staging node.
func TestDeclaredStagingOccupiedByABinQueues(t *testing.T) {
	t.Parallel()
	db := testDBShared(t)
	_, _, bp := testdb.SetupTestData(t, db)
	d, _ := newTestDispatcher(t, db, testdb.NewTrackingBackend())

	staging := &nodes.Node{Name: "OCC-STAGING", Enabled: true}
	testutil.MustNoErr(t, db.CreateNode(staging), "create staging node")
	src := &nodes.Node{Name: "OCC-SRC", Enabled: true}
	testutil.MustNoErr(t, db.CreateNode(src), "create src")

	// A bin the order path knows nothing about, standing on the staging node.
	// No reservation exists for it, so the slot reserve would hand the node out.
	testdb.CreateBinAtNode(t, db, bp.Code, staging.ID, "OCC-SQUATTER")
	// And a free source bin, so nothing else holds this order back.
	testdb.CreateBinAtNode(t, db, bp.Code, src.ID, "OCC-SOURCE")

	steps := []resolvedStep{
		{Action: protocol.ActionPickup, Node: src.Name},
		{Action: protocol.ActionDropoff, Node: staging.Name, ExclusiveSlot: true},
	}
	order := mkComplexOrder(t, db, "occ-order", src.Name, src.Name, staging.Name, bp.Code, steps)

	err := d.DispatchPreparedComplex(order)
	if err == nil {
		t.Fatal("the order dispatched onto a staging node with a bin already standing on it. " +
			"The reservation table is empty for that bin — nothing but the capacity check reads " +
			"the floor, and this is the 48-minute stall with the robot already committed")
	}
	if !strings.Contains(err.Error(), "dropoff capacity") {
		t.Fatalf("order was held by %q, want the dropoff-capacity gate — a different reason "+
			"means this fixture stopped exercising the arm it is named after", err)
	}
	got, gerr := db.GetOrder(order.ID)
	testutil.MustNoErr(t, gerr, "reload order")
	if got.Status == StatusDispatched || got.Status == StatusInTransit {
		t.Errorf("order status=%q — it must park, not proceed", got.Status)
	}
}

// TestChoreographyRefillsANodeItEmptiesItself: a plan that empties a node and
// refills it (the keep-staged shape: pickup staging, dropoff source, pickup
// source, dropoff staging) dispatches, though the staging node is occupied at
// dispatch by the bin step 1 removes. The plan is in hand, so binsAtStep counts
// the node as it will stand at the step; a gate reading the floor as it stands
// would park the order on a node only it would clear. The reservation still
// happens: the exemption is about the floor, not other orders.
//
// MUTATION: make binsAtStep count the node as it stands now (skip nothing the
// plan takes); the order parks on dropoff-occupied and never dispatches.
func TestChoreographyRefillsANodeItEmptiesItself(t *testing.T) {
	t.Parallel()
	db := testDBShared(t)
	_, _, bp := testdb.SetupTestData(t, db)
	d, _ := newTestDispatcher(t, db, testdb.NewTrackingBackend())

	staging := &nodes.Node{Name: "CHOREO-STAGING", Enabled: true}
	testutil.MustNoErr(t, db.CreateNode(staging), "create staging node")
	market := &nodes.Node{Name: "CHOREO-MARKET", Enabled: true}
	testutil.MustNoErr(t, db.CreateNode(market), "create market")

	// A bin standing on the staging node at dispatch, which step 1 takes away:
	// the occupancy a floor-only gate trips over.
	testdb.CreateBinAtNode(t, db, bp.Code, staging.ID, "CHOREO-KEPT")
	// And the changeover material the order picks up at step 3.
	testdb.CreateBinAtNode(t, db, bp.Code, market.ID, "CHOREO-NEW")

	steps := []resolvedStep{
		{Action: protocol.ActionPickup, Node: staging.Name},
		{Action: protocol.ActionDropoff, Node: market.Name},
		{Action: protocol.ActionPickup, Node: market.Name},
		{Action: protocol.ActionDropoff, Node: staging.Name, ExclusiveSlot: true},
	}
	order := mkComplexOrder(t, db, "choreo", staging.Name, staging.Name, staging.Name, bp.Code, steps)

	if err := d.DispatchPreparedComplex(order); err != nil &&
		strings.Contains(err.Error(), "dropoff capacity") {
		t.Fatalf("the order was parked on dropoff capacity: %v\n"+
			"Its step 4 places onto a node its OWN step 1 empties. Gating that is a self-wedge — "+
			"the order waits for a node only the parked order would have cleared, so it waits "+
			"forever. A choreography that refills what it empties is not a conflict", err)
	}

	// The exemption is about the floor, not about other orders: the staging
	// node is still reserved, or a second order can walk into the choreography.
	held, lerr := db.ListReservationsByOrder(order.ID)
	testutil.MustNoErr(t, lerr, "list reservations")
	reserved := false
	for _, r := range held {
		if r.Kind == reservations.KindSlot && r.NodeID == staging.ID {
			reserved = true
		}
	}
	if !reserved {
		t.Errorf("the order holds no reservation on %s. Exempting the node from the CAPACITY check "+
			"must not exempt it from arbitration between orders — the choreography still owns that "+
			"node for its duration", staging.Name)
	}
}

// TestSlotConflictRevertsToNGRP pins the escape valve: a FUNGIBLE dropoff (a concrete
// slot carrying its NGRP group) whose slot is already reserved by another order
// reverts its step Node back to the group, so the next tick re-resolves to a free
// child. Fixed-concrete dropoffs (no group) instead hold — that contrast is the ABBA
// port above.
func TestSlotConflictRevertsToNGRP(t *testing.T) {
	t.Parallel()
	db := testDBShared(t)
	_, _, bp := testdb.SetupTestData(t, db)
	d, _ := newTestDispatcher(t, db, testdb.NewTrackingBackend())

	grpType, err := db.GetNodeTypeByCode("NGRP")
	testutil.MustNoErr(t, err, "NGRP type")
	grp := &nodes.Node{Name: "RVT-NGRP", Enabled: true, IsSynthetic: true, NodeTypeID: &grpType.ID}
	testutil.MustNoErr(t, db.CreateNode(grp), "create NGRP")
	slot := &nodes.Node{Name: "RVT-SLOT", Enabled: true, ParentID: &grp.ID}
	testutil.MustNoErr(t, db.CreateNode(slot), "create slot")

	// Another order already holds the slot's reservation.
	other := testdb.CreateOrder(t, db)
	testutil.MustNoErr(t, db.ReserveSlot(slot.ID, other.ID), "other reserves slot")

	// Our order's dropoff resolved to the (taken) concrete slot but carries its NGRP
	// group — fungible, so a conflict reverts to the group.
	steps := []resolvedStep{
		{Action: protocol.ActionPickup, Node: "RVT-SRC"},
		{Action: protocol.ActionDropoff, Node: slot.Name, Group: grp.Name},
	}
	order := mkComplexOrder(t, db, "revert-1", "RVT-SRC", "RVT-SRC", slot.Name, bp.Code, steps)

	outcome, err := d.allocator.reserveComplexSlots(order, steps, d.db)
	testutil.MustNoErr(t, err, "reserve slots")
	if outcome != reserveHolding {
		t.Fatalf("outcome = %v, want reserveHolding (fungible slot conflict)", outcome)
	}
	// The step reverted to the NGRP group in-place for the next tick's re-resolution.
	if steps[1].Node != grp.Name {
		t.Fatalf("step Node = %q, want reverted to NGRP %q (escape valve)", steps[1].Node, grp.Name)
	}
	// ...and persisted.
	if got, _ := db.GetOrder(order.ID); !strings.Contains(got.StepsJSON, grp.Name) {
		t.Errorf("persisted StepsJSON did not record the revert to %s: %s", grp.Name, got.StepsJSON)
	}
	// The other order's reservation is untouched.
	oHeld, _ := db.ListReservationsByOrder(other.ID)
	if len(oHeld) != 1 || oHeld[0].NodeID != slot.ID {
		t.Errorf("other order's slot reservation disturbed: %+v", oHeld)
	}
}

// TestEvacMismatchedPressBin_DispatchesCompleteAndSurfaces: a two_robot press
// index R1 leg has two pickups, the spent bin on the press and a fresh carrier
// from the market. When the press bin carries another payload, the evac binds
// it by node regardless (an evac removes whatever is resident), so the order
// dispatches complete with the press pickup bound to the press bin, never the
// carrier, and the mismatch is surfaced (audit and log).
//
// Scar: under a payload-filtered pickup only the market bin was claimed, so
// order.BinID fell back to the empty carrier; Edge bound the empty tote to the
// press and drove its UOP tile to 0 at Hopkinsville.
func TestEvacMismatchedPressBin_DispatchesCompleteAndSurfaces(t *testing.T) {
	t.Parallel()
	db := testDBShared(t)
	_, lineNode, bp := testdb.SetupTestData(t, db)
	d, _ := newTestDispatcher(t, db, testdb.NewTrackingBackend())

	// The press (process node) and the market.
	press := &nodes.Node{Name: "PMM-PRESS", Enabled: true}
	testutil.MustNoErr(t, db.CreateNode(press), "press node")
	market := &nodes.Node{Name: "PMM-MARKET", Enabled: true}
	testutil.MustNoErr(t, db.CreateNode(market), "market node")

	// A DIFFERENT payload — this is the mis-stamp. The bin sitting on the press
	// carries it, so it cannot be claimed for an order whose payload is bp.Code.
	other := &payloads.Payload{Code: "PART-WRONG", Description: "mis-stamped", UOPCapacity: 1000}
	testutil.MustNoErr(t, db.CreatePayload(other), "other payload")

	pressBin := testdb.CreateBinAtNode(t, db, other.Code, press.ID, "PMM-PRESS-BIN") // unclaimable
	marketBin := testdb.CreateBinAtNode(t, db, bp.Code, market.ID, "PMM-MARKET-BIN") // claimable

	// R1: clear the press → store it → fetch a fresh carrier → stage it.
	steps := []resolvedStep{
		{Action: protocol.ActionPickup, Node: press.Name},
		{Action: protocol.ActionDropoff, Node: lineNode.Name},
		{Action: protocol.ActionPickup, Node: market.Name},
		{Action: protocol.ActionDropoff, Node: lineNode.Name},
	}
	order := mkComplexOrder(t, db, "pmm-1", press.Name, press.Name, lineNode.Name, bp.Code, steps)

	// Drive the real dispatch entry point. The evac binds the resident
	// off-payload press bin, so the order dispatches complete instead of a 1-of-2
	// partial that stamps the empty market carrier as the press's bin.
	if derr := d.DispatchPreparedComplex(order); derr != nil {
		t.Fatalf("DispatchPreparedComplex returned %v — an evac must bind the resident bin regardless of its payload, not wedge on a mismatch", derr)
	}
	got, gerr := db.GetOrder(order.ID)
	testutil.MustNoErr(t, gerr, "reload order")

	// COMPLETE, not partial: both pickups bound their bins.
	pb, _ := db.GetBin(pressBin.ID)
	if pb.ClaimedBy == nil || *pb.ClaimedBy != order.ID {
		t.Fatalf("press bin claimed_by = %v, want evac order %d — the removal must bind the resident bin by node, payload-agnostic", pb.ClaimedBy, order.ID)
	}
	mb, _ := db.GetBin(marketBin.ID)
	if mb.ClaimedBy == nil || *mb.ClaimedBy != order.ID {
		t.Fatalf("market bin claimed_by = %v, want evac order %d — a complete reserve claims BOTH pickups", mb.ClaimedBy, order.ID)
	}

	// The press pickup is bound to the press bin, never the empty carrier
	// (order.BinID falling back to the market tote is what drove the press UOP
	// tile to 0).
	obs, _ := db.ListOrderBins(order.ID)
	if len(obs) != 2 {
		t.Fatalf("order_bins rows = %d, want 2 — a complete evac records both pickups; a 1-of-2 partial is exactly the HK damage", len(obs))
	}
	var pressRowBin int64 = -1
	for _, l := range testdb.CartLifts(t, db, order.ID) {
		if l.From == press.Name {
			pressRowBin = l.BinID
		}
	}
	if pressRowBin != pressBin.ID {
		t.Fatalf("press pickup bound bin %d, want the resident press bin %d — never the empty carrier (HK 2026-07-14 drove the press to 0 by stamping the market tote here)", pressRowBin, pressBin.ID)
	}

	// It dispatched — the whole point is no wedge.
	if got.VendorOrderID == "" {
		t.Error("no vendor order created — a complete evac must dispatch, not hold")
	}

	// And the mismatch was SURFACED, not silently swallowed.
	entries, _ := db.ListEntityAudit("bin", pressBin.ID)
	surfaced := false
	for _, e := range entries {
		if e.Action == "evac_payload_mismatch" {
			surfaced = true
		}
	}
	if !surfaced {
		t.Error("no evac_payload_mismatch audit entry — an off-payload evac must surface the anomaly for operator follow-up")
	}
}

// TestReserveHonoursTheStepsOwnPayload is the allocator half of
// TestResolvedStepPayload_TheStepWinsOverTheOrder: reserveComplexPlan chooses
// the bin for a leg with the step's payload, as node resolution (plan.StepNode)
// does. The order carries the outgoing style, right for its opening pickup;
// the refill leg names the incoming style on the step and claims the incoming
// bin.
//
// Scar: bin selection once used order.PayloadCode, found the incoming bin,
// called it unavailable, and the changeover sat in awaiting_material for its
// whole window with both incoming carriers unclaimed in front of it.
func TestReserveHonoursTheStepsOwnPayload(t *testing.T) {
	t.Parallel()
	db := testDBShared(t)
	_, lineNode, outgoing := testdb.SetupTestData(t, db)
	d, _ := newTestDispatcher(t, db, testdb.NewTrackingBackend())

	incoming := &payloads.Payload{Code: "INCOMING-STYLE", UOPCapacity: 20}
	testutil.MustNoErr(t, db.CreatePayload(incoming), "incoming payload")

	market := &nodes.Node{Name: "STEP-PAYLOAD-MARKET", Enabled: true}
	testutil.MustNoErr(t, db.CreateNode(market), "market node")

	// Both styles are present. Only the step says which one this leg wants.
	outBin := testdb.CreateBinAtNode(t, db, outgoing.Code, market.ID, "SP-OUTGOING")
	inBin := testdb.CreateBinAtNode(t, db, incoming.Code, market.ID, "SP-INCOMING")

	steps := []resolvedStep{
		{Action: protocol.ActionPickup, Node: market.Name, PayloadCode: incoming.Code},
		{Action: protocol.ActionDropoff, Node: lineNode.Name},
	}
	// The ORDER carries the OUTGOING style, exactly as a changeover swap does.
	order := mkComplexOrder(t, db, "step-payload-1", market.Name, lineNode.Name, lineNode.Name,
		outgoing.Code, steps)
	plan := BuildComplexPlan(steps)

	assigned, outcome, err := d.allocator.reserveComplexPlan(order, plan, d.db)
	testutil.MustNoErr(t, err, "reserve")

	if outcome == reserveHolding {
		t.Fatalf("outcome = reserveHolding — the leg named %s, a %s bin is sitting at %s "+
			"unclaimed, and the reserve could not see it. That is the changeover starve: bin "+
			"selection resolved against the order's %s instead of the step's own payload.",
			incoming.Code, incoming.Code, market.Name, outgoing.Code)
	}
	if len(assigned) != 1 {
		t.Fatalf("assigned %d pickups, want 1", len(assigned))
	}
	if assigned[0].binID != inBin.ID {
		t.Errorf("reserved bin %d, want %d (%s). Reserving %d would be the OUTGOING style — "+
			"restocking a changed-over cell with the part it just stopped running.",
			assigned[0].binID, inBin.ID, incoming.Code, outBin.ID)
	}
}

// TestComplexDropOnAStandaloneStorNodeIsHeldAsAPlainDropThereIs: a complex
// step dropping on a standalone STOR node (STOR-typed, no group parent)
// reserves its slot exactly as a plain order's drop there does: one rule,
// storageDropoffOf. The fixture is TestDeclaredStagingDropoffIsReserved's: a
// source bin already taken, so the order holds acquiring and its slot reserve
// stays observable.
func TestComplexDropOnAStandaloneStorNodeIsHeldAsAPlainDropThereIs(t *testing.T) {
	t.Parallel()
	db := testDBShared(t)
	_, _, bp := testdb.SetupTestData(t, db)
	d, _ := newTestDispatcher(t, db, testdb.NewTrackingBackend())
	stor, err := db.GetNodeTypeByCode("STOR")
	testutil.MustNoErr(t, err, "the STOR type")
	holds := func(orderID, nodeID int64) bool {
		held, err := db.ListReservationsByOrder(orderID)
		testutil.MustNoErr(t, err, "list reservations")
		for _, r := range held {
			if r.Kind == reservations.KindSlot && r.NodeID == nodeID {
				return true
			}
		}
		return false
	}
	newStor := func(name string) *nodes.Node {
		n := &nodes.Node{Name: name, Enabled: true, NodeTypeID: &stor.ID}
		testutil.MustNoErr(t, db.CreateNode(n), "create "+name)
		if n.ParentID != nil {
			t.Fatalf("%s has a parent: the decision is about a standalone STOR node", name)
		}
		return n
	}

	plainDrop := newStor("CSTOR-PLAIN-DROP")
	plain := testdb.CreateOrder(t, db, func(o *orders.Order) {
		o.EdgeUUID, o.OrderType, o.DeliveryNode, o.Status = "cstor-plain", OrderTypeMove, plainDrop.Name, StatusQueued
	})
	if dest := d.ReserveStorageDropoff(plain); dest.Refused() {
		t.Fatalf("fixture: the plain drop on %s was refused: %v", plainDrop.Name, dest.Err)
	}
	if !holds(plain.ID, plainDrop.ID) {
		t.Fatalf("fixture: a plain order's drop on the standalone STOR node %s holds nothing", plainDrop.Name)
	}

	cpxDrop := newStor("CSTOR-CPX-DROP")
	src := &nodes.Node{Name: "CSTOR-SRC", Enabled: true}
	testutil.MustNoErr(t, db.CreateNode(src), "create src")
	takenBin := testdb.CreateBinAtNode(t, db, bp.Code, src.ID, "CSTOR-TAKEN")
	other := testdb.CreateOrder(t, db)
	testdb.ClaimBinForTest(t, db, takenBin.ID, other.ID)
	steps := []resolvedStep{
		{Action: protocol.ActionPickup, Node: src.Name},
		{Action: protocol.ActionDropoff, Node: cpxDrop.Name},
	}
	order := mkComplexOrder(t, db, "cstor-complex", src.Name, src.Name, cpxDrop.Name, bp.Code, steps)
	_ = d.DispatchPreparedComplex(order) // holds; the reserve is what we read
	if !holds(order.ID, cpxDrop.ID) {
		t.Fatalf("a complex step dropping on the standalone STOR node %s reserved nothing, where a plain "+
			"order's drop on %s holds its slot: one rule, two answers", cpxDrop.Name, plainDrop.Name)
	}
}
