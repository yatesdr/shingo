//go:build docker

package dispatch

import (
	"testing"

	"shingo/protocol/testutil"
	"shingocore/internal/testdb"
	"shingocore/store"
	"shingocore/store/nodes"
	"shingocore/store/orders"
)

// A gated lane is single file, and its wait lands on a robot at the wait point,
// never on the press: a same-origin pair is dispatched together and only its
// entries serialize. The first test holds the mouth (one tail append per
// lane-clear); the second holds the dispatch (neither partner is refused before
// its fleet create). Both need Tier 1 live: a cross-origin second store would
// be refused by Tier 2 (deeper-pending) before the occupancy question, so the
// pair shares a real origin from the plant-claims mirror.

// pressOrigin seeds a (process, style) claim on a node, so two orders whose
// process_node is that node resolve to one origin key and Tier 1 lets both
// through. TestGateRelease_DeepestFirstAndTier1 seeds the same way.
func pressOrigin(t *testing.T, db *store.DB, press *nodes.Node, proc, style string) {
	t.Helper()
	if _, err := db.Exec(`INSERT INTO process_styles (process_id, style_id) VALUES ($1,$2) ON CONFLICT DO NOTHING`,
		proc, style); err != nil {
		t.Fatalf("seed process_styles: %v", err)
	}
	if _, err := db.Exec(`INSERT INTO style_claims (process_id, style_id, core_node_name, role, swap_mode, payload_code, allowed_payload_codes, uop_capacity, reorder_point, seq)
		VALUES ($1,$2,$3,'',' ','', '[]', 0, 0, 0)`, proc, style, press.Name); err != nil {
		t.Fatalf("seed style_claims: %v", err)
	}
}

// assertSameOrigin fails unless the two orders resolve to one non-empty origin
// key, so the tiers would admit both and only the occupancy question can hold
// the second partner back.
func assertSameOrigin(t *testing.T, d *Dispatcher, a, b *orders.Order) {
	t.Helper()
	oa, err := d.laneEntryOriginFor(a)
	if err != nil {
		t.Fatalf("origin for order %d: %v", a.ID, err)
	}
	ob, err := d.laneEntryOriginFor(b)
	if err != nil {
		t.Fatalf("origin for order %d: %v", b.ID, err)
	}
	if oa == "" || oa != ob {
		t.Fatalf("fixture: the pair must share ONE origin (got %q and %q) — otherwise Tier 2 "+
			"refuses the shallower partner and the occupancy question is never asked", oa, ob)
	}
}

// TestGatePair_SameOriginPairSerializesAtTheMouth stages a same-origin store
// pair behind a deeper blocker at one gated lane; when the blocker places,
// exactly one partner's tail is appended, and the second goes in when the first
// partner's row is released. The tiers admit both (Tier 1), so the one append is
// the occupancy question's doing, and the held partner's cause is
// CauseLaneOccupied, not a tier cause.
//
// MUTATION: add an occupancy skip to skipsForGatedStoreEntry (honoured in
// admitLane); two appends land in one pass.
//
// Scar: plain and coordinated orders once took no occupancy row. On a lane with
// no mouth hold nothing recorded a plain order's presence, so a plain order
// drove into a lane a reshuffle leg was inside; a later comment called the
// coordinated order's write done while its ungated arm took no row, and every
// checker reading occupancy was blind to it.
func TestGatePair_SameOriginPairSerializesAtTheMouth(t *testing.T) {
	t.Parallel()
	db := testdb.Open(t)
	backend := testdb.NewSuccessBackend()
	d, _ := newTestDispatcher(t, db, backend)

	laneID, _, _ := gateChoreoLane(t, db, "GPSER", "GPSER-WAIT")
	// THREE slots: the blocker needs a slot deeper than both partners, or the pair
	// sails through the open valve at dispatch and never stages together.
	deepenLane(t, db, laneID, "GPSER", 3)
	slots := laneSlotsByDepth(t, db, laneID) // S0 shallow … S2 deepest
	lane, err := db.GetNode(laneID)
	if err != nil {
		t.Fatalf("get lane: %v", err)
	}

	press := lineNode(t, db, "GPSER-PRESS")
	pressOrigin(t, db, press, "GPSER-PROC", "GPSER-STYLE")

	// The blocker holds the deepest slot and is not dispatched: a queued store
	// holding its slot walls the pair (Tier 2) without being inside.
	blocker := testdb.CreateOrder(t, db, func(o *orders.Order) {
		o.DeliveryNode = slots[2].Name
		// Queued, not dispatched: stillComingToLane keeps it a wall.
		o.Status = "queued"
	})
	testutil.MustNoErr(t, db.ReserveSlot(slots[2].ID, blocker.ID), "the deeper store holds its slot (a plan alone walls nothing)")

	// Each partner is admitted (AcquireLanesForOrder) and created
	// (DispatchDirect), and stages at the wait point behind the blocker.
	pair := func(uuid string, slot *nodes.Node) *orders.Order {
		o := testdb.CreateOrder(t, db, func(ord *orders.Order) {
			ord.EdgeUUID = uuid
			ord.DeliveryNode = slot.Name
			ord.ProcessNode = press.Name
			ord.SourceNode = press.Name
			ord.Status = "pending"
		})
		if adm, cause, _, aErr := d.AcquireLanesForOrder(o, press, slot, EntryFreshBin); aErr != nil || !adm {
			t.Fatalf("%s refused pre-dispatch (%q, %v) — nothing is inside this lane yet", uuid, cause, aErr)
		}
		if _, dErr := d.DispatchDirect(o, press, slot); dErr != nil {
			t.Fatalf("DispatchDirect %s: %v", uuid, dErr)
		}
		reloaded, gErr := db.GetOrder(o.ID)
		if gErr != nil {
			t.Fatalf("reload %s: %v", uuid, gErr)
		}
		if !IsGateStaged(reloaded) {
			t.Fatalf("%s must be gate-staged behind the blocker (wait=%d vendor=%q)",
				uuid, reloaded.WaitIndex, reloaded.VendorOrderID)
		}
		markStaged(t, db, reloaded.ID)
		return reloaded
	}
	deepPartner := pair("gpser-deep", slots[1])
	shallowPartner := pair("gpser-shallow", slots[0])
	assertSameOrigin(t, d, deepPartner, shallowPartner)

	if n := len(backend.ReleaseCalls()); n != 0 {
		t.Fatalf("appends while the blocker still holds the lane = %d, want 0", n)
	}

	// The blocker places. The tiers would admit both partners in this pass, so
	// whatever holds the entries to one is not the tiers.
	placeDeeperBlocker(t, db, d, blocker.ID, slots[2].Name)
	d.EvaluateLaneReleases(laneID)

	if n := len(backend.ReleaseCalls()); n != 1 {
		t.Fatalf("appends in the pass that opened the lane = %d, want exactly 1. A gated lane is "+
			"single file: Tier 1 dispatches the pair together, it does not put two robots in one "+
			"corridor", n)
	}
	deepAfter, err := db.GetOrder(deepPartner.ID)
	testutil.MustNoErr(t, err, "db.GetOrder(deepPartner.ID)")
	if IsGateStaged(deepAfter) {
		t.Error("the deepest admissible partner was not released when the lane opened")
	}
	shallowAfter, err := db.GetOrder(shallowPartner.ID)
	testutil.MustNoErr(t, err, "db.GetOrder(shallowPartner.ID)")
	if !IsGateStaged(shallowAfter) {
		t.Fatal("the second partner entered a corridor its partner is already inside")
	}

	// gateEntryVerdict asks admission before the tiers, so the held partner's
	// cause names the physical question: lane-occupied, not a tier cause.
	v, err := d.gateEntryVerdict(lane, shallowAfter, slots[0], false)
	if err != nil {
		t.Fatalf("verdict for the held partner: %v", err)
	}
	if v.Admitted() || v.Cause() != CauseLaneOccupied {
		t.Fatalf("held partner: admitted=%v cause=%q, want refused with %q", v.Admitted(), v.Cause(), CauseLaneOccupied)
	}

	// Its releaser is named and ordinary: the partner places, its occupancy row
	// goes (wiring_block_completed.go → ReleaseLaneOccupancy), the evaluator
	// re-fires on that same event, and the second robot enters.
	d.ReleaseLaneOccupancy(deepAfter.ID)
	d.EvaluateLaneReleases(laneID)
	if n := len(backend.ReleaseCalls()); n != 2 {
		t.Fatalf("appends after the first partner placed = %d, want 2 — the gate wait has a "+
			"releaser or it is a wedge", n)
	}
	shallowFinal, err := db.GetOrder(shallowPartner.ID)
	testutil.MustNoErr(t, err, "db.GetOrder(shallowPartner.ID)")
	if IsGateStaged(shallowFinal) {
		t.Error("the second partner never entered, though the lane cleared")
	}
}

// TestGatePair_NeitherPartnerIsHeldBeforeTheFleetCreate sends a same-origin
// pair at a clear gated lane. The first partner's tail appends at once (the open
// valve) and takes its occupancy row; the second is still admitted before its
// fleet create, so its robot is sent and dwells at the wait point: a gated
// create stops at the wait point, and appendGateTail takes occupancy at the
// append (entryWhenGated).
//
// Scar: plain admission once refused such an order at dispatch for a corridor
// it was not about to enter, and the lane's wait landed back on the press.
func TestGatePair_NeitherPartnerIsHeldBeforeTheFleetCreate(t *testing.T) {
	t.Parallel()
	db := testdb.Open(t)
	backend := testdb.NewSuccessBackend()
	d, _ := newTestDispatcher(t, db, backend)

	laneID, s0, s1 := gateChoreoLane(t, db, "GPPRESS", "GPPRESS-WAIT")
	press := lineNode(t, db, "GPPRESS-PRESS")
	pressOrigin(t, db, press, "GPPRESS-PROC", "GPPRESS-STYLE")

	mk := func(uuid string, slot *nodes.Node) *orders.Order {
		return testdb.CreateOrder(t, db, func(ord *orders.Order) {
			ord.EdgeUUID = uuid
			ord.DeliveryNode = slot.Name
			ord.ProcessNode = press.Name
			ord.SourceNode = press.Name
			ord.Status = "pending"
		})
	}
	// Deepest first, as the press pair is dispatched.
	first, second := mk("gppress-1", s1), mk("gppress-2", s0)
	assertSameOrigin(t, d, first, second)

	// Partner 1 goes the whole way: admitted, created, and — the lane being clear
	// — its tail appends in the same call, so it now holds the lane.
	if adm, cause, _, err := d.AcquireLanesForOrder(first, press, s1, EntryFreshBin); err != nil || !adm {
		t.Fatalf("first partner refused on an empty lane (%q, %v)", cause, err)
	}
	if _, err := d.DispatchDirect(first, press, s1); err != nil {
		t.Fatalf("DispatchDirect first: %v", err)
	}
	if occ := occupantsOf(t, d, laneID); !containsID(occ, first.ID) {
		t.Fatalf("fixture: the first partner should be INSIDE the lane after its tail appended (occupants %v)", occ)
	}

	// Partner 2 is the assertion. Its lane is busy — and that is a gate question,
	// not a dispatch question.
	admitted, cause, laneName, err := d.AcquireLanesForOrder(second, press, s0, EntryFreshBin)
	if err != nil {
		t.Fatalf("AcquireLanesForOrder second: %v", err)
	}
	if !admitted {
		t.Fatalf("the second partner of a same-origin pair was held BEFORE the fleet create "+
			"(cause %q at %q). That puts the lane's wait back on the PRESS, which is the outcome "+
			"the single-file rule exists to avoid. A gated dispatch sends the robot to the GATE "+
			"POINT, outside the corridor — "+
			"the same reason appendGateTail takes occupancy at the append and not at the create. "+
			"Refusing here puts the lane's wait back on the press", cause, laneName)
	}
	if _, err := d.DispatchDirect(second, press, s0); err != nil {
		t.Fatalf("DispatchDirect second: %v", err)
	}

	// Both robots are en route: two creates, two vendor ids.
	if n := len(backend.CreateRequests()); n != 2 {
		t.Fatalf("fleet creates = %d, want 2 — the pair dispatches together", n)
	}
	reloadedSecond, err := db.GetOrder(second.ID)
	testutil.MustNoErr(t, err, "db.GetOrder(second.ID)")
	if reloadedSecond.VendorOrderID == "" {
		t.Fatal("the second partner has no fleet job — no robot went to the press for it")
	}

	// And the corridor is still single file: only the first partner's tail landed.
	if n := len(backend.ReleaseCalls()); n != 1 {
		t.Fatalf("appends = %d, want 1 — the second partner dwells at the gate, it does not enter", n)
	}
	if !IsGateStaged(reloadedSecond) {
		t.Fatal("the second partner entered a lane its partner is inside")
	}
}
