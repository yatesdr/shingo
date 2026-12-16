//go:build docker

package dispatch

import (
	"encoding/json"
	"errors"
	"fmt"
	"slices"
	"strings"
	"testing"

	"shingo/protocol"
	"shingo/protocol/testutil"
	"shingocore/internal/testdb"
	"shingocore/store"
	"shingocore/store/bins"
	"shingocore/store/nodes"
	"shingocore/store/orders"
	"shingocore/store/reservations"
)

// gateEntryIndexFor derives the lane-entry step index the way the candidate walk
// does, so a release driven from a test names the same step production would.
// Deriving it beats hardcoding one: a fixture whose plan shape changes then moves
// the index with it instead of silently re-pointing the wrong leg.
func gateEntryIndexFor(t *testing.T, o *orders.Order) int {
	t.Helper()
	var steps []resolvedStep
	testutil.MustNoErr(t, json.Unmarshal([]byte(o.StepsJSON), &steps), "gate entry index: steps_json")
	_, idx, _, ok := laneEntryAfterWait(steps, o.WaitIndex)
	if !ok {
		t.Fatalf("gate entry index: no actionable step after wait %d", o.WaitIndex)
	}
	return idx
}

// stageGatedStore dispatches a store into a gated lane and returns it
// reloaded. Whether it ends up gate-staged or released is the valve's decision —
// the caller asserts which.
func stageGatedStore(t *testing.T, db *store.DB, d *Dispatcher, line, slot *nodes.Node, apply func(*orders.Order)) *orders.Order {
	t.Helper()
	o := testdb.CreateOrder(t, db, func(ord *orders.Order) {
		ord.DeliveryNode = slot.Name
		ord.Status = "pending"
		if apply != nil {
			apply(ord)
		}
	})
	if _, err := d.DispatchDirect(o, line, slot); err != nil {
		t.Fatalf("DispatchDirect for %s: %v", slot.Name, err)
	}
	reloaded, err := db.GetOrder(o.ID)
	testutil.MustNoErr(t, err, "reload")
	return reloaded
}

// stageDeeperBlocker forms the deeper store that walls a shallower one: a
// store not yet sent to the fleet, holding its deep slot. stillComingToLane
// keeps three kinds of order (not dispatched, standing at this lane's mark,
// inside the corridor), and only the first is still coming without being in
// anybody's way: occupancy would wall a dig too, and gate-staging cannot be
// arranged, since the first store into an empty lane is admitted at once. A
// gated lane writes no destination mouth row, so no row states the blocker.
// The dispatched-dweller arm is TestLaneEntry_DwellingCandidateStillBlocks's.
func stageDeeperBlocker(t *testing.T, db *store.DB, d *Dispatcher, line, deepSlot *nodes.Node, vendor string) *orders.Order {
	t.Helper()
	_ = d
	_ = line
	_ = vendor
	deep := testdb.CreateOrder(t, db, func(o *orders.Order) {
		o.DeliveryNode = deepSlot.Name
		o.Status = "queued"
	})
	// A store that is coming holds its slot: a parked order that only names one
	// is a plan, not a presence, and walls nothing (stillComingToLane).
	testutil.MustNoErr(t, db.ReserveSlot(deepSlot.ID, deep.ID), "the deeper store holds its slot")
	return deep
}

// placeDeeperBlocker is the fixture's "it put its bin down" step in the terms
// stillComingToLane reads: the order is dispatched and neither standing at a
// mark nor inside the corridor. It stays non-terminal: this is
// placement-release, not completion-release, and a terminal blocker would clear
// the lane for a reason the tests are not about.
func placeDeeperBlocker(t *testing.T, db *store.DB, d *Dispatcher, orderID int64, slotName string) {
	t.Helper()
	// The row deletion stays: an unmarked lane still writes one, and skipping
	// it would stop covering that half.
	d.ReleaseInboundLaneForOrder(orderID, slotName)
	testutil.MustNoErr(t, db.UpdateOrderVendor(orderID, fmt.Sprintf("sg-placed-%d", orderID), "RUNNING", ""),
		"the blocker reaches the fleet and places")
	o, err := db.GetOrder(orderID)
	testutil.MustNoErr(t, err, "reload placed blocker")
	if protocol.IsTerminal(o.Status) {
		t.Fatalf("fixture: the blocker went terminal (%s) — that would prove completion-release, "+
			"not placement-release", o.Status)
	}
}

// candidateFor builds the gateCandidate a direct store release needs, from the
// same durable state the evaluator's own walk reads: the entry step's node (the
// pencil the release re-chooses) and the lane it stands in.
func candidateFor(t *testing.T, db *store.DB, o *orders.Order, entryIndex int) gateCandidate {
	t.Helper()
	name := o.DeliveryNode
	var steps []resolvedStep
	if json.Unmarshal([]byte(o.StepsJSON), &steps) == nil && entryIndex >= 0 && entryIndex < len(steps) {
		name = steps[entryIndex].Node
	}
	node, err := db.GetNodeByDotName(name)
	testutil.MustNoErr(t, err, "resolve the candidate's node")
	c := gateCandidate{order: o, node: node, entryIndex: entryIndex}
	if node != nil && node.ParentID != nil {
		lane, lErr := db.GetNode(*node.ParentID)
		testutil.MustNoErr(t, lErr, "resolve the candidate's lane")
		c.lane = lane
	}
	return c
}

// releaseGatedStore is a direct release of one gate-staged store, the way the
// group pass makes it (releaseStoreCandidate), the lane's admission asked as
// the pass asks it. lane is the lane the order waits for. It returns the lane
// the append left the order waiting at, ErrAppendNotOwed when the append was no
// longer owed, and an error naming the cause when the order was not released.
func releaseGatedStore(d *Dispatcher, db *store.DB, order *orders.Order, lane *nodes.Node, c gateCandidate) (int64, error) {
	c.lane = lane
	group, err := db.GetNode(*lane.ParentID)
	if err != nil || group == nil {
		return 0, fmt.Errorf("group of lane %s: %v", lane.Name, err)
	}
	in, next, why := d.releaseStoreCandidate(c, group, nil, nil, nil, "test release")
	if in {
		return next, nil
	}
	after, err := db.GetOrder(order.ID)
	if err != nil || after == nil {
		return 0, fmt.Errorf("reload order %d: %v", order.ID, err)
	}
	if !IsGateStaged(after) {
		return 0, ErrAppendNotOwed
	}
	return 0, fmt.Errorf("order %d not released: %s (%v)", order.ID, after.QueueCause, why)
}

// markStaged puts a dispatched gated order into `staged`, the status the poller
// writes when RDS reports the robot WAITING at the gate.
func markStaged(t *testing.T, db *store.DB, orderID int64) {
	t.Helper()
	if _, err := db.Exec(`UPDATE orders SET status='staged' WHERE id=$1`, orderID); err != nil {
		t.Fatalf("mark staged: %v", err)
	}
}

// deepenLane adds slots to an existing lane until it has slotCount of them, so a
// fixture can have something DEEPER than the order under test — without which a
// two-slot lane cannot gate its own deepest order at all.
func deepenLane(t *testing.T, db *store.DB, laneID int64, name string, slotCount int) {
	t.Helper()
	existing, err := db.ListLaneSlots(laneID)
	testutil.MustNoErr(t, err, "list slots")
	for i := len(existing); i < slotCount; i++ {
		depth := i
		n := &nodes.Node{Name: fmt.Sprintf("%s-S%d", name, i), Enabled: true, ParentID: &laneID, Depth: &depth}
		if err := db.CreateNode(n); err != nil {
			t.Fatalf("create slot %d: %v", i, err)
		}
	}
}

// laneSlots returns a gated lane's slots ordered shallow → deep.
func laneSlotsByDepth(t *testing.T, db *store.DB, laneID int64) []*nodes.Node {
	t.Helper()
	slots, err := db.ListLaneSlots(laneID)
	testutil.MustNoErr(t, err, "list slots")
	byDepth := map[int]*nodes.Node{}
	maxD := -1
	for _, s := range slots {
		d, err := db.GetSlotDepth(s.ID)
		testutil.MustNoErr(t, err, "db.GetSlotDepth(s.ID)")
		byDepth[d] = s
		if d > maxD {
			maxD = d
		}
	}
	out := make([]*nodes.Node, 0, maxD+1)
	for i := 0; i <= maxD; i++ {
		if byDepth[i] == nil {
			t.Fatalf("lane %d has no slot at depth %d", laneID, i)
		}
		out = append(out, byDepth[i])
	}
	return out
}

// TestGateRelease_ReleasesWhenLaneClears is the core evaluator loop: a contended
// order dwells, and the moment its blocker places (not when the blocker's
// order completes) the evaluator appends its tail and seals it.
func TestGateRelease_ReleasesWhenLaneClears(t *testing.T) {
	t.Parallel()
	db := testdb.Open(t)
	backend := testdb.NewSuccessBackend()
	d, _ := newTestDispatcher(t, db, backend)

	laneID, s0, s1 := gateChoreoLane(t, db, "GRCLEAR", "GRCLEAR-WAIT")
	line := lineNode(t, db, "GRCLEAR-LINE")

	// Deeper blocker: queued, holding its slot, not yet placed.
	deep := testdb.CreateOrder(t, db, func(o *orders.Order) {
		o.DeliveryNode = s1.Name
		// Queued, not dispatched: stillComingToLane keeps it a wall
		// (stageDeeperBlocker).
		o.Status = "queued"
	})
	// A store that is coming holds its slot (a pending reservation): naming a
	// slot is not holding it before dispatch (nodes.SlotTakeableSQL).
	testutil.MustNoErr(t, db.ReserveSlot(s1.ID, deep.ID), "the blocker holds its slot")

	shallow := stageGatedStore(t, db, d, line, s0, nil)
	if !IsGateStaged(shallow) {
		t.Fatalf("shallow must be gate-staged behind the blocker (wait=%d vendor=%q)", shallow.WaitIndex, shallow.VendorOrderID)
	}
	markStaged(t, db, shallow.ID)
	if n := len(backend.ReleaseCalls()); n != 0 {
		t.Fatalf("append calls = %d before the lane cleared, want 0", n)
	}

	// A firing while still contended must change nothing.
	d.EvaluateLaneReleases(laneID)
	if n := len(backend.ReleaseCalls()); n != 0 {
		t.Fatalf("append calls = %d while still contended, want 0", n)
	}

	// The blocker places. Its order stays non-terminal.
	placeDeeperBlocker(t, db, d, deep.ID, s1.Name)
	stillDeep, err := db.GetOrder(deep.ID)
	testutil.MustNoErr(t, err, "db.GetOrder(deep.ID)")
	if protocol.IsTerminal(stillDeep.Status) {
		t.Fatalf("blocker went terminal (%s) — the test would prove completion-release, not placement-release", stillDeep.Status)
	}

	d.EvaluateLaneReleases(laneID)

	appends := backend.ReleaseCalls()
	if len(appends) != 1 {
		t.Fatalf("append calls after placement = %d, want 1", len(appends))
	}
	a := appends[0]
	if a.VendorOrderID != shallow.VendorOrderID {
		t.Errorf("append targeted %q, want the staged order %q", a.VendorOrderID, shallow.VendorOrderID)
	}
	if !a.Complete {
		t.Error("the released tail must SEAL the order")
	}
	if len(a.Blocks) != 1 || a.Blocks[0].Location != s0.Name {
		t.Fatalf("append blocks = %v, want [dropoff@%s]", a.Blocks, s0.Name)
	}

	released, err := db.GetOrder(shallow.ID)
	testutil.MustNoErr(t, err, "db.GetOrder(shallow.ID)")
	if released.WaitIndex != 1 {
		t.Errorf("wait_index = %d, want 1 after release", released.WaitIndex)
	}
	if IsGateStaged(released) {
		t.Error("a released order must no longer read as gate-staged")
	}
	if released.Status != StatusInTransit {
		t.Errorf("status = %s, want in_transit — staged→in_transit is the release edge (staged→dispatched is not in validTransitions)", released.Status)
	}
}

// TestGateRelease_StaleCopyCannotDoubleAppend: two concurrent evaluator passes
// each load the staged set before either releases, so each holds a struct with
// wait_index 0; handing one stale struct to the release twice reproduces that
// deterministically. The reload stops the second append (the same blockId
// twice, which SEER rejects), and the IsGateStaged recheck makes the loser a
// silent no-op rather than an error out of splitSegment counted as an append
// failure. TestGateRelease_DoubleFireAppendsOnce covers the candidate filter,
// and passes with this guard removed.
func TestGateRelease_StaleCopyCannotDoubleAppend(t *testing.T) {
	t.Parallel()
	db := testdb.Open(t)
	backend := testdb.NewSuccessBackend()
	d, _ := newTestDispatcher(t, db, backend)

	laneID, s0, _ := gateChoreoLane(t, db, "GRSTALE", "GRSTALE-WAIT")
	line := lineNode(t, db, "GRSTALE-LINE")
	lane, err := db.GetNode(laneID)
	testutil.MustNoErr(t, err, "get lane")

	staged := stageGatedStore(t, db, d, line, s0, nil)
	if IsGateStaged(staged) {
		// The lane was clear, so the valve appended at dispatch. Force the staged
		// shape the race needs: rewind the tail so the order is awaiting release.
		t.Fatal("fixture: expected the open valve to have released this order")
	}
	if _, err := db.Exec(`UPDATE orders SET wait_index=0, status='staged' WHERE id=$1`, staged.ID); err != nil {
		t.Fatalf("rewind to staged: %v", err)
	}
	// The rewind stands for a tail the fleet never got, so the passes run against
	// a fleet that holds none of it: the first backend took the valve's append and
	// refuses a repeat of its blocks, as a real fleet does.
	backend = testdb.NewSuccessBackend()
	d, _ = newTestDispatcher(t, db, backend)
	stale, err := db.GetOrder(staged.ID)
	testutil.MustNoErr(t, err, "reload")
	if !IsGateStaged(stale) {
		t.Fatalf("fixture: order should read gate-staged (wait=%d vendor=%q)", stale.WaitIndex, stale.VendorOrderID)
	}
	before := len(backend.ReleaseCalls())
	entryIdx := gateEntryIndexFor(t, stale)

	// Pass A releases it.
	if _, err := releaseGatedStore(d, db, stale, lane, candidateFor(t, db, stale, entryIdx)); err != nil {
		t.Fatalf("first release: %v", err)
	}
	// Pass B, holding the SAME struct it loaded before pass A ran, must not append.
	staleCopy := *stale
	staleCopy.WaitIndex = 0 // what pass B still believes, having never re-read
	staleCopy.Status = StatusStaged
	if _, err := releaseGatedStore(d, db, &staleCopy, lane, candidateFor(t, db, &staleCopy, entryIdx)); !errors.Is(err, ErrAppendNotOwed) {
		t.Fatalf("second release should decline with ErrAppendNotOwed, got: %v", err)
	}

	if n := len(backend.ReleaseCalls()) - before; n != 1 {
		t.Fatalf("appends from two racing passes = %d, want exactly 1 — the stale copy double-appended (duplicate blockId at SEER)", n)
	}
	final, err := db.GetOrder(staged.ID)
	testutil.MustNoErr(t, err, "db.GetOrder(staged.ID)")
	if final.WaitIndex != 1 {
		t.Errorf("wait_index = %d, want 1 (advanced once, not twice)", final.WaitIndex)
	}
}

// TestGateRelease_DoubleFireAppendsOnce: repeated firings after a release find
// nothing to do, because the candidate filter (IsGateStaged over the
// freshly-read active set) no longer sees the order. The concurrent case is
// TestGateRelease_StaleCopyCannotDoubleAppend's.
func TestGateRelease_DoubleFireAppendsOnce(t *testing.T) {
	t.Parallel()
	db := testdb.Open(t)
	backend := testdb.NewSuccessBackend()
	d, _ := newTestDispatcher(t, db, backend)

	laneID, s0, _ := gateChoreoLane(t, db, "GRDBL", "GRDBL-WAIT")
	line := lineNode(t, db, "GRDBL-LINE")

	// Staged with an open lane: force the staged state directly so the evaluator
	// is the only thing that can append.
	o := testdb.CreateOrder(t, db, func(ord *orders.Order) {
		ord.DeliveryNode = s0.Name
		ord.Status = "pending"
	})
	blocker := testdb.CreateOrder(t, db, func(ord *orders.Order) {
		ord.DeliveryNode = laneSlotsByDepth(t, db, laneID)[1].Name
		ord.Status = "in_transit"
	})
	deepSlot := laneSlotsByDepth(t, db, laneID)[1]
	if adm, _, _, err := d.AcquireLanesForOrder(blocker, line, deepSlot, EntryFreshBin); err != nil || !adm {
		t.Fatalf("blocker mouth row: adm=%v err=%v", adm, err)
	}
	testutil.MustNoErr(t, db.UpdateOrderVendor(blocker.ID, "sg-grdbl-deep", "RUNNING", ""), "blocker vendor")
	if _, err := d.DispatchDirect(o, line, s0); err != nil {
		t.Fatalf("DispatchDirect: %v", err)
	}
	markStaged(t, db, o.ID)
	placeDeeperBlocker(t, db, d, blocker.ID, deepSlot.Name)

	for range 5 {
		d.EvaluateLaneReleases(laneID)
	}

	if n := len(backend.ReleaseCalls()); n != 1 {
		t.Fatalf("append calls after 5 firings = %d, want exactly 1 — the double-append guard did not hold", n)
	}
	released, err := db.GetOrder(o.ID)
	testutil.MustNoErr(t, err, "db.GetOrder(o.ID)")
	if released.WaitIndex != 1 {
		t.Errorf("wait_index = %d, want 1 (not advanced per firing)", released.WaitIndex)
	}
}

// TestGateRelease_DeepestFirstAndTier1 pins the two ordering rules in one pass:
// three staged orders behind a blocker, a deep cross-origin store and a
// same-origin pair at the two shallower slots. When the lane clears, the deep
// one is appended before the shallower ones (or its target would be walled),
// and the pair goes together in the same pass. Origin comes from the
// plant-claims mirror keyed on the order's process_node, so an order naming no
// press has none and Tier 1 cannot reach it.
func TestGateRelease_DeepestFirstAndTier1(t *testing.T) {
	t.Parallel()
	db := testdb.Open(t)
	backend := testdb.NewSuccessBackend()
	d, _ := newTestDispatcher(t, db, backend)

	laneID, _, _ := gateChoreoLane(t, db, "GRORD", "GRORD-WAIT")
	slots := laneSlotsByDepth(t, db, laneID) // S0 shallow, S1 deep

	// A press node whose (process, style) claim gives both partners one origin.
	press := lineNode(t, db, "GRORD-PRESS")
	if _, err := db.Exec(`INSERT INTO process_styles (process_id, style_id) VALUES ($1,$2) ON CONFLICT DO NOTHING`,
		"GRORD-PROC", "GRORD-STYLE"); err != nil {
		t.Fatalf("seed process_styles: %v", err)
	}
	if _, err := db.Exec(`INSERT INTO style_claims (process_id, style_id, core_node_name, role, swap_mode, payload_code, allowed_payload_codes, uop_capacity, reorder_point, seq)
		VALUES ($1,$2,$3,'',' ','', '[]', 0, 0, 0)`, "GRORD-PROC", "GRORD-STYLE", press.Name); err != nil {
		t.Fatalf("seed style_claims: %v", err)
	}

	// The blocker occupies the deepest slot and has not placed.
	blocker := testdb.CreateOrder(t, db, func(o *orders.Order) {
		o.DeliveryNode = slots[1].Name
		// Queued, not dispatched: stillComingToLane keeps it a wall
		// (stageDeeperBlocker).
		o.Status = "queued"
	})
	testutil.MustNoErr(t, db.ReserveSlot(slots[1].ID, blocker.ID), "the deeper store holds its slot (a plan alone walls nothing)")

	// The pair stages behind it, both bound to the one remaining slot's lane. Use
	// the shallow slot for one and let the other re-bind — both share an origin.
	pairA := stageGatedStore(t, db, d, press, slots[0], func(o *orders.Order) { o.ProcessNode = press.Name })
	if !IsGateStaged(pairA) {
		t.Fatalf("pairA must be gate-staged (wait=%d)", pairA.WaitIndex)
	}
	markStaged(t, db, pairA.ID)

	before := len(backend.ReleaseCalls())
	placeDeeperBlocker(t, db, d, blocker.ID, slots[1].Name)
	d.EvaluateLaneReleases(laneID)
	after := backend.ReleaseCalls()

	if len(after)-before != 1 {
		t.Fatalf("appends on release = %d, want 1", len(after)-before)
	}
	rel, err := db.GetOrder(pairA.ID)
	testutil.MustNoErr(t, err, "db.GetOrder(pairA.ID)")
	if IsGateStaged(rel) {
		t.Error("the staged order was not released once the lane cleared")
	}
	// The origin must actually have resolved, or Tier 1 was never exercised.
	origin, err := d.laneEntryOriginFor(rel)
	testutil.MustNoErr(t, err, "origin resolve")
	if origin == "" {
		t.Error("origin did not resolve from the plant-claims mirror — Tier 1 cannot fire, so a same-origin pair would be depth-gated against itself")
	}
	t.Logf("origin for the press-fed store resolved to %q", origin)
}

// TestGateRelease_RebindKeepsItsOwnSlot: re-binding at release re-resolves the
// dropoff against the lane as it stands, owner-aware. The owner-blind
// FindStoreSlotInLane would not see a staged order's own slot (its claim, its
// reservation and its delivery_node all point at it) and would hand back a
// shallower one, undoing back-to-front packing. The order keeps its slot.
func TestGateRelease_RebindKeepsItsOwnSlot(t *testing.T) {
	t.Parallel()
	db := testdb.Open(t)
	backend := testdb.NewSuccessBackend()
	d, _ := newTestDispatcher(t, db, backend)

	laneID, _, _ := gateChoreoLane(t, db, "GRBIND", "GRBIND-WAIT")
	// Three slots: a two-slot lane cannot gate its own deepest order, so the
	// order would pass the open valve and the re-bind would never run.
	deepenLane(t, db, laneID, "GRBIND", 3)
	slots := laneSlotsByDepth(t, db, laneID) // S0 shallow … S2 deepest
	line := lineNode(t, db, "GRBIND-LINE")

	// The blocker takes the DEEPEST slot and has not placed, so our order (middle
	// slot) is gated behind it and must survive a re-bind when it is released.
	blocker := testdb.CreateOrder(t, db, func(o *orders.Order) {
		o.DeliveryNode = slots[2].Name
		// Queued, not dispatched: stillComingToLane keeps it a wall
		// (stageDeeperBlocker).
		o.Status = "queued"
	})
	// A store that is coming holds its slot (a pending reservation): naming a
	// slot is not holding it before dispatch (nodes.SlotTakeableSQL).
	testutil.MustNoErr(t, db.ReserveSlot(slots[2].ID, blocker.ID), "the blocker holds its slot")

	deep := testdb.CreateOrder(t, db, func(o *orders.Order) {
		o.DeliveryNode = slots[1].Name
		o.Status = "pending"
	})
	// Give it the real holds a dispatched store carries, so the resolver has
	// something to be confused by.
	if dest := d.ReserveStorageDropoff(deep); dest.Refused() {
		t.Fatalf("reserve deep slot: %v (%s)", dest.Err, dest.Cause)
	}
	testutil.MustNoErr(t, d.confirmDropoffSlot(deep, slots[1]), "confirm deep slot")

	// The owner-blind resolve cannot see the order's own slot, asserted directly.
	if blind, err := db.FindStoreSlotInLane(laneID); err == nil && blind.ID == slots[1].ID {
		t.Fatal("fixture is wrong: the blind resolver should NOT be able to return a slot this order already holds")
	}
	// Owner-AWARE resolve returns it.
	aware, err := db.FindStoreSlotInLaneExcluding(laneID, deep.ID)
	testutil.MustNoErr(t, err, "owner-aware resolve found nothing — a staged order cannot see its own slot")
	if aware.ID != slots[1].ID {
		t.Fatalf("owner-aware resolve returned %s, want the order's own deep slot %s — re-binding would move it shallower",
			aware.Name, slots[1].Name)
	}

	// End to end: the order stages behind the deeper blocker, or the re-bind
	// path is never reached.
	if _, err := d.DispatchDirect(deep, line, slots[1]); err != nil {
		t.Fatalf("DispatchDirect: %v", err)
	}
	stagedDeep, err := db.GetOrder(deep.ID)
	testutil.MustNoErr(t, err, "db.GetOrder(deep.ID)")
	if !IsGateStaged(stagedDeep) {
		t.Fatalf("fixture: the middle-slot order must stage behind the deeper blocker (wait=%d) — otherwise the re-bind never runs",
			stagedDeep.WaitIndex)
	}
	markStaged(t, db, deep.ID)
	placeDeeperBlocker(t, db, d, blocker.ID, slots[2].Name)
	d.EvaluateLaneReleases(laneID)

	rel, err := db.GetOrder(deep.ID)
	testutil.MustNoErr(t, err, "db.GetOrder(deep.ID)")
	// It is released: owner-blind, this order sees no slot (its own is hidden
	// by its own holds, the other is the blocker's) and the release is refused,
	// so asserting the release is what discriminates.
	if IsGateStaged(rel) {
		t.Fatal("the order was never released — re-bind found no slot, which is what an owner-BLIND resolve does to an order that already holds one")
	}
	if rel.DeliveryNode != slots[1].Name {
		t.Errorf("delivery_node re-bound to %s, want it to KEEP its own deep slot %s", rel.DeliveryNode, slots[1].Name)
	}
	appends := backend.ReleaseCalls()
	if len(appends) == 0 {
		t.Fatal("no tail was appended — the order was not released into the lane")
	}
	last := appends[len(appends)-1]
	if len(last.Blocks) != 1 || last.Blocks[0].Location != slots[1].Name {
		t.Errorf("appended tail targets %v, want the deep slot %s", last.Blocks, slots[1].Name)
	}
}

// TestGateRelease_AppendFailureStaysStaged: a fleet that rejects the append must
// leave the order exactly as it was — still staged, wait_index untouched — so the
// next firing retries. Advancing on a failed append would strand the robot with a
// waybill that was never sealed and an order that thinks it was.
func TestGateRelease_AppendFailureStaysStaged(t *testing.T) {
	t.Parallel()
	db := testdb.Open(t)
	backend := testdb.NewSuccessBackend()
	d, _ := newTestDispatcher(t, db, backend)

	laneID, s0, s1 := gateChoreoLane(t, db, "GRFAIL", "GRFAIL-WAIT")
	line := lineNode(t, db, "GRFAIL-LINE")

	blocker := testdb.CreateOrder(t, db, func(o *orders.Order) {
		o.DeliveryNode = s1.Name
		// Queued, not dispatched: stillComingToLane keeps it a wall
		// (stageDeeperBlocker).
		o.Status = "queued"
	})
	testutil.MustNoErr(t, db.ReserveSlot(s1.ID, blocker.ID), "the deeper store holds its slot (a plan alone walls nothing)")
	staged := stageGatedStore(t, db, d, line, s0, nil)
	if !IsGateStaged(staged) {
		t.Fatal("order must be gate-staged")
	}
	markStaged(t, db, staged.ID)
	placeDeeperBlocker(t, db, d, blocker.ID, s1.Name)

	// Swap in a fleet that rejects everything, then fire past the queue threshold.
	failing := testdb.NewFailingBackend()
	d.backend = failing
	for range laneGateRetryQueueThreshold {
		d.EvaluateLaneReleases(laneID)
	}

	held, err := db.GetOrder(staged.ID)
	testutil.MustNoErr(t, err, "db.GetOrder(staged.ID)")
	if held.WaitIndex != 0 {
		t.Errorf("wait_index = %d after failed appends, want 0 — it must only advance on success", held.WaitIndex)
	}
	if !IsGateStaged(held) {
		t.Error("a failed append must leave the order gate-staged for the next firing")
	}
	if held.QueueCode != string(protocol.QueueFleetUnavailable) {
		t.Errorf("queue_code = %q, want %q after repeated append failures — the wait must become operator-visible",
			held.QueueCode, protocol.QueueFleetUnavailable)
	}

	// Fleet recovers: the very next firing releases it, no manual intervention.
	d.backend = backend
	d.EvaluateLaneReleases(laneID)
	recovered, err := db.GetOrder(staged.ID)
	testutil.MustNoErr(t, err, "db.GetOrder(staged.ID)")
	if IsGateStaged(recovered) {
		t.Error("once the fleet recovered, the next firing must release the order")
	}
	if recovered.QueueCode != "" {
		t.Errorf("queue_code = %q after a successful release, want cleared", recovered.QueueCode)
	}
}

// swapGateCase is swapGateFixture's handles: a struct, since the waybill
// tests and the junction test each read a different subset.
type swapGateCase struct {
	order     *orders.Order
	lane      *nodes.Node
	press     *nodes.Node
	emptySrc  *nodes.Node
	fullBin   *bins.Bin // picked at the press, destined for the lane
	emptyBin  *bins.Bin // picked out of the lane, destined back to the press
	allocSlot *nodes.Node
}

// swapGateFixture builds the swap shape the two waybill tests share: store a
// full bin in a gated lane, pick an empty out of it, return the empty to a press.
//
//	[wait station, pickup press, wait LANE, dropoff <lane>, pickup <empty>, dropoff <press>]
//	                                        ^ index 3, the gate's leg          ^ index 5
//
// delivery_node names the final destination (the press), the live state
// before a re-bind. One builder serves both tests: they assert what Core
// remembers (steps_json) and what the fleet is handed (the blocks) about the
// same order, and a copied fixture could let those drift.
func swapGateFixture(t *testing.T, db *store.DB, tag string) swapGateCase {
	t.Helper()
	gateWait := tag + "-WAIT"
	laneID, _, _ := gateChoreoLane(t, db, tag, gateWait)
	deepenLane(t, db, laneID, tag, 3)
	slots := laneSlotsByDepth(t, db, laneID) // S0 shallow … S2 deepest
	lane, err := db.GetNode(laneID)
	testutil.MustNoErr(t, err, "load lane")
	press := lineNode(t, db, tag+"-PRESS")
	emptySrc := lineNode(t, db, tag+"-EMPTIES")

	plan := fmt.Sprintf(`[{"action":"wait","node":%q,"wait_kind":"station"},`+
		`{"action":"pickup","node":%q},`+
		`{"action":"wait","node":%q,"wait_kind":"lane","wait_lane":%d},`+
		`{"action":"dropoff","node":%q},`+
		`{"action":"pickup","node":%q,"empty":true},`+
		`{"action":"dropoff","node":%q}]`,
		press.Name, press.Name, gateWait, laneID, slots[0].Name, emptySrc.Name, press.Name)

	swap := testdb.CreateOrder(t, db, func(o *orders.Order) {
		o.OrderType = "complex"
		o.SourceNode = press.Name
		o.DeliveryNode = press.Name
		o.Status = StatusStaged
		o.StepsJSON = plan
		o.WaitIndex = 1 // parked at the LANE wait, the second wait in the plan
		// A gate-staged order always has one: the create sent the robot to the
		// gate point unsealed. IsGateStaged reads it, so the release-driven test
		// cannot reach the append without it. Inert for the rebind-only test.
		o.VendorOrderID = "sg-gate-" + tag
	})
	// steps_json/wait_index/vendor_order_id are all set here rather than trusted to
	// the struct: orders.Create's INSERT column list carries none of the three, so a
	// fixture that only set them on the value would reload as a non-gate-staged
	// order and the release would no-op silently.
	if _, err := db.Exec(`UPDATE orders SET steps_json=$2, wait_index=1, vendor_order_id=$3 WHERE id=$1`,
		swap.ID, plan, swap.VendorOrderID); err != nil {
		t.Fatalf("persist plan: %v", err)
	}

	// THE CARTS, written the way the allocator writes them: one row per lift, its
	// pick step and its drop step in the plan.
	bt := &bins.BinType{Code: tag + "-BT", Description: "tote"}
	testutil.MustNoErr(t, db.CreateBinType(bt), "create bin type")
	fullBin := &bins.Bin{BinTypeID: bt.ID, Label: tag + "-FULL", NodeID: &press.ID, Status: "available"}
	testutil.MustNoErr(t, db.CreateBin(fullBin), "create full bin")
	emptyBin := &bins.Bin{BinTypeID: bt.ID, Label: tag + "-EMPTY", NodeID: &emptySrc.ID, Status: "available"}
	testutil.MustNoErr(t, db.CreateBin(emptyBin), "create empty bin")
	// step 1 = pickup at the press (the full bin) → step 3, the lane slot.
	// step 4 = pickup at the empties node        → step 5, back at the press.
	testdb.SeedCartRow(t, db, swap.ID, fullBin.ID, 1, 3)
	testdb.SeedCartRow(t, db, swap.ID, emptyBin.ID, 4, 5)

	swap, err = db.GetOrder(swap.ID)
	testutil.MustNoErr(t, err, "reload")
	return swapGateCase{
		order: swap, lane: lane, press: press, emptySrc: emptySrc,
		fullBin: fullBin, emptyBin: emptyBin, allocSlot: slots[0],
	}
}

// destNodeFor is where one cart's last lift sets it down: its row's drop step
// in the order's plan (testdb.CartDropNodes).
func destNodeFor(t *testing.T, db *store.DB, orderID, binID int64) string {
	t.Helper()
	drops := testdb.CartDropNodes(t, db, orderID)[binID]
	if len(drops) == 0 {
		t.Fatalf("no cart row for bin %d on order %d", binID, orderID)
	}
	return drops[len(drops)-1]
}

// TestGateRebind_SwapPatchesLaneEntryNotFinalDropoff: the gate re-binds the
// dropoff it speaks for, the lane entry, and leaves the plan's later legs
// alone. This is the ledger half; TestGateRelease_SwapBlocksKeepPressAsFinalDropoff
// is the wire half.
//
// MUTATION: point patchChosenDrop at a last-dropoff scan; the index-5
// assertion fires, the empty aimed at the lane slot.
//
// Scar: a re-bind patching "the last dropoff" once sent a swap's empty into
// the lane, both its bins into one slot, and the press starved.
func TestGateRebind_SwapPatchesLaneEntryNotFinalDropoff(t *testing.T) {
	t.Parallel()
	db := testdb.Open(t)
	backend := testdb.NewSuccessBackend()
	d, _ := newTestDispatcher(t, db, backend)

	tc := swapGateFixture(t, db, "SWAPRB")
	swap, lane, press, emptySrc := tc.order, tc.lane, tc.press, tc.emptySrc

	// The index under test is DERIVED the way production derives it, so this
	// asserts the plumbing too: a candidate walk that stopped carrying the index
	// would fail here rather than silently re-point the wrong leg.
	entryIdx := gateEntryIndexFor(t, swap)
	if entryIdx != 3 {
		t.Fatalf("lane entry index = %d, want 3 (the first dropoff after the lane wait) — "+
			"the candidate walk no longer names the leg the gate speaks for", entryIdx)
	}

	// The release chooses the drop through the one chooser
	// (releaseStoreCandidate) and patches the entry step; the slot it bound is
	// the one that step names.
	if _, err := releaseGatedStore(d, db, swap, lane, candidateFor(t, db, swap, entryIdx)); err != nil {
		t.Fatalf("release: %v", err)
	}
	var bound []resolvedStep
	if after, err := db.GetOrder(swap.ID); err != nil || json.Unmarshal([]byte(after.StepsJSON), &bound) != nil || len(bound) < 4 {
		t.Fatalf("read the plan after the release: %v", err)
	}
	rebound, err := db.GetNodeByDotName(bound[3].Node)
	if err != nil || rebound == nil {
		t.Fatalf("resolve the bound slot %q: %v", bound[3].Node, err)
	}
	if rebound.ParentID == nil || *rebound.ParentID != lane.ID {
		t.Fatalf("the swap's lane drop was bound to %s, outside its lane %s: a drop with no group stamp is "+
			"asked of its own lane only (D13 Q-NAMED)", rebound.Name, lane.Name)
	}

	reloaded, err := db.GetOrder(swap.ID)
	testutil.MustNoErr(t, err, "reload after rebind")
	var steps []resolvedStep
	testutil.MustNoErr(t, json.Unmarshal([]byte(reloaded.StepsJSON), &steps), "steps after rebind")
	if len(steps) != 6 {
		t.Fatalf("plan has %d steps after rebind, want 6 — the patch rewrote the plan's shape", len(steps))
	}

	// The gate's own leg carries the re-bound slot.
	if steps[3].Node != rebound.Name {
		t.Errorf("lane-entry dropoff (step 3) = %s, want the re-bound slot %s — the gate patched a step it does not speak for",
			steps[3].Node, rebound.Name)
	}
	// The empty still goes back to the press.
	if steps[5].Node != press.Name {
		t.Errorf("final dropoff (step 5) = %s, want the press %s — the re-bind clobbered the empty's "+
			"return leg, which is what drove both of the order's bins into one lane slot (PLAN §R.5)",
			steps[5].Node, press.Name)
	}
	// And the empty's PICKUP is untouched: only the named step may move.
	if steps[4].Node != emptySrc.Name {
		t.Errorf("empty pickup (step 4) = %s, want %s — the patch touched a step outside its index",
			steps[4].Node, emptySrc.Name)
	}

	// ── no third copy ─────────────────────────────────────────────────────
	// order_bins holds the drop step, not a node, so the cart's set-down is the
	// plan's.
	if got := destNodeFor(t, db, swap.ID, tc.fullBin.ID); got != rebound.Name {
		t.Errorf("full bin's set-down = %s, want the re-bound slot %s — the record still "+
			"names the slot allocation picked, so the settle would place the bin where the robot "+
			"did not go (PLAN §R.25, D2)", got, rebound.Name)
	}
	// And the OTHER row is the rows' version of the step-5 assertion above: the
	// re-bind must not drag the empty's leg along.
	if got := destNodeFor(t, db, swap.ID, tc.emptyBin.ID); got != press.Name {
		t.Errorf("empty bin's set-down = %s, want the press %s — the re-bind moved a "+
			"leg the gate does not speak for", got, press.Name)
	}
}

// TestGateRelease_SwapBlocksKeepPressAsFinalDropoff pins the waybill, the
// blocks the fleet is handed, for the swap whose plan the test above pins:
// what Core remembers and what the robot is told are two facts, and no query
// on steps_json can see a rewrite made in memory on the way to stepsToBlocks.
//
// MUTATION: restore d.patchRedirectSegments(segment, order, moreWaits) in
// appendGateTail; the final-block assertion fires: two JackUnload blocks
// naming one node.
//
// Scar: with the plan on disk fixed, appendGateTail still re-aimed each swap's
// press leg at the lane slot it had just filled, in memory; three gated swaps
// on the rig did it in four hours while steps_json read clean.
func TestGateRelease_SwapBlocksKeepPressAsFinalDropoff(t *testing.T) {
	t.Parallel()
	db := testdb.Open(t)
	backend := testdb.NewSuccessBackend()
	d, _ := newTestDispatcher(t, db, backend)

	tc := swapGateFixture(t, db, "SWAPWIRE")
	swap, lane, press, emptySrc := tc.order, tc.lane, tc.press, tc.emptySrc

	entryIdx := gateEntryIndexFor(t, swap)
	if _, err := releaseGatedStore(d, db, swap, lane, candidateFor(t, db, swap, entryIdx)); err != nil {
		t.Fatalf("gated release: %v", err)
	}

	calls := backend.ReleaseCalls()
	if len(calls) != 1 {
		t.Fatalf("fleet appends = %d, want 1 — the gated swap's tail never reached the fleet", len(calls))
	}
	blocks := calls[0].Blocks
	if len(blocks) != 3 {
		t.Fatalf("blocks = %d, want 3 ([dropoff lane, pickup empty, dropoff press]): %+v", len(blocks), blocks)
	}

	// The re-bind's own record of the slot it chose, read from the plan's entry
	// step rather than recomputed or read from delivery_node, which is the
	// press and is asserted below.
	reloaded, err := db.GetOrder(swap.ID)
	testutil.MustNoErr(t, err, "reload after release")
	var steps []resolvedStep
	testutil.MustNoErr(t, json.Unmarshal([]byte(reloaded.StepsJSON), &steps), "steps after release")
	rebound := steps[entryIdx].Node
	if reloaded.DeliveryNode != press.Name {
		t.Errorf("delivery_node = %s, want the press %s — the re-bind wrote its interior lane drop into "+
			"the order's final destination (C2a A.5)", reloaded.DeliveryNode, press.Name)
	}

	if blocks[0].Location != rebound || blocks[0].BinTask != "JackUnload" {
		t.Errorf("entry block = %s/%s, want JackUnload at the re-bound slot %s — the lane entry is the "+
			"one leg the gate speaks for", blocks[0].Location, blocks[0].BinTask, rebound)
	}
	if blocks[1].Location != emptySrc.Name || blocks[1].BinTask != "JackLoad" {
		t.Errorf("middle block = %s/%s, want JackLoad at %s — a step outside the gate's leg moved on the wire",
			blocks[1].Location, blocks[1].BinTask, emptySrc.Name)
	}

	// The empty still goes back to the press.
	if blocks[2].Location != press.Name || blocks[2].BinTask != "JackUnload" {
		t.Errorf("final block = %s/%s, want JackUnload at the press %s — the emit path re-aimed the "+
			"empty's return leg at the lane slot, which is what drove both of the order's bins into one "+
			"slot on the wire while steps_json stayed clean (PLAN §R.5, D1)",
			blocks[2].Location, blocks[2].BinTask, press.Name)
	}
	// Stated separately and directly, because this is the shape a reader can grep a
	// captured fleet payload for: a swap that unloads twice at one node is the
	// clobber, whichever writer produced it.
	if blocks[0].Location == blocks[2].Location {
		t.Errorf("both dropoff blocks name %s — two JackUnload blocks at one node is the clobber signature",
			blocks[0].Location)
	}
}

// confirmDropoffSlot hard-claims a storage slot for an order the test has
// already dispatched. No product path calls it: a pre-dispatch order confirms
// its slot in its hand (acquireHand), the gate release's drop in
// ConfirmReleaseDrop, and a release's re-point by contents reserves and claims
// its own (repointAtRelease). Owner-idempotent: a slot this order already
// claims is confirmed in place (ConfirmSlotReservation); otherwise
// ConfirmSlotClaim runs the reservation-guarded hard claim (claim and confirm
// in one transaction, with the NOT EXISTS bins seatbelt).
func (d *Dispatcher) confirmDropoffSlot(order *orders.Order, destNode *nodes.Node) error {
	if destNode.ClaimedBy != nil && *destNode.ClaimedBy == order.ID {
		return d.db.ConfirmSlotReservation(destNode.ID, order.ID)
	}
	return d.db.ConfirmSlotClaim(destNode.ID, order.ID, nil)
}

// TestValve_ACreateIsRankedWithTheGroupsWaiters: a store created into a group
// whose lane has room is released at create only in its turn. An older store
// already waits at the group's mark, its lane freed without an event that ran
// the pass; the create's valve runs the group's pass, so the older store goes
// in first and the new one waits behind it. Released at create outside the
// ranking, the newcomer took the lane ahead of the store that had waited.
func TestValve_ACreateIsRankedWithTheGroupsWaiters(t *testing.T) {
	t.Parallel()
	db := testdb.Open(t)
	d, _ := newTestDispatcher(t, db, testdb.NewSuccessBackend())
	wall, _, w, _, _ := clearLaneFixture(t, db, "VRANK")
	line := lineNode(t, db, "VRANK-LINE")
	only := onlyItsLaneTakes(t, db, wall)

	occupant := c2cOccupy(t, db, "vrank-in", wall, lineNode(t, db, "VRANK-AWAY"))
	older := stageGatedStore(t, db, d, line, w[0], only)
	if !IsGateStaged(older) {
		t.Fatalf("fixture: the older store must wait behind the robot in the lane (wait_index=%d)", older.WaitIndex)
	}
	markStaged(t, db, older.ID)
	// The robot leaves with no event: nothing has run the group's pass since.
	testutil.MustNoErr(t, reservations.ReleaseOccupancy(db.DB, occupant.ID, wall.ID), "the robot leaves the lane")

	newer := stageGatedStore(t, db, d, line, w[0], only)

	older, err := db.GetOrder(older.ID)
	testutil.MustNoErr(t, err, "reload the older store")
	if IsGateStaged(older) || !IsGateStaged(newer) {
		t.Fatalf("after the create: the older store gate-staged=%v (cause %q), the new one gate-staged=%v; "+
			"want the older one in and the new one waiting behind it", IsGateStaged(older), older.QueueCause,
			IsGateStaged(newer))
	}
}

// hrStoreBehindARobot is a store standing at its lane's mark while another
// order's robot is inside the lane, with the occupant.
func hrStoreBehindARobot(t *testing.T, db *store.DB, d *Dispatcher, prefix string) (wall *nodes.Node,
	order, occupant *orders.Order) {
	t.Helper()
	wall, _, w, _, _ := clearLaneFixture(t, db, prefix)
	only := onlyItsLaneTakes(t, db, wall)
	occupant = c2cOccupy(t, db, strings.ToLower(prefix)+"-in", wall, lineNode(t, db, prefix+"-AWAY"))
	order = stageGatedStore(t, db, d, lineNode(t, db, prefix+"-LINE"), w[0], only)
	if !IsGateStaged(order) {
		t.Fatalf("fixture: the store must wait behind the robot in the lane (wait_index=%d)", order.WaitIndex)
	}
	markStaged(t, db, order.ID)
	return wall, order, occupant
}

// TestHardRelease_AtALaneWaitRunsTheGroupsPass: the engineer's release of a
// store waiting behind a robot inside its lane runs the group's pass and reports
// its answer. Held, the store stays at its mark with nothing booked, and the
// engineer is told the lane's cause and the order inside. Once that robot has
// left, the same release lets the store in, once, booked as the lane's turn
// books it.
func TestHardRelease_AtALaneWaitRunsTheGroupsPass(t *testing.T) {
	t.Parallel()
	db := testdb.Open(t)
	backend := testdb.NewSuccessBackend()
	d, _ := newTestDispatcher(t, db, backend)
	wall, order, occupant := hrStoreBehindARobot(t, db, d, "HRPASS")

	err := d.HardReleaseStagedOrder(order.ID, "test-engineer")
	held, rErr := db.GetOrder(order.ID)
	testutil.MustNoErr(t, rErr, "reload the store")
	occ, rErr := reservations.OccupantsOf(db.DB, wall.ID)
	testutil.MustNoErr(t, rErr, "read the lane's occupants")
	if err == nil || !strings.Contains(err.Error(), string(CauseLaneOccupied)) ||
		!strings.Contains(err.Error(), fmt.Sprintf("with order %d inside it", occupant.ID)) || !IsGateStaged(held) ||
		len(backend.ReleaseCalls()) != 0 || slices.Contains(occ, order.ID) {
		t.Fatalf("the engineer's release behind a robot in the lane: err %v, gate-staged=%v, %d appends, "+
			"occupants %v; want it held at its mark with nothing booked, the error naming %s and order %d inside",
			err, IsGateStaged(held), len(backend.ReleaseCalls()), occ, CauseLaneOccupied, occupant.ID)
	}

	testutil.MustNoErr(t, reservations.ReleaseOccupancy(db.DB, occupant.ID, wall.ID), "the robot leaves the lane")
	testutil.MustNoErr(t, d.HardReleaseStagedOrder(order.ID, "test-engineer"), "the engineer's release once the lane is clear")
	if again := d.HardReleaseStagedOrder(order.ID, "test-engineer"); again == nil {
		t.Errorf("a second press after the store went answered nil, want it told the order is past its wait")
	}
	after, rErr := db.GetOrder(order.ID)
	testutil.MustNoErr(t, rErr, "reload the store")
	occ, rErr = reservations.OccupantsOf(db.DB, wall.ID)
	testutil.MustNoErr(t, rErr, "read the lane's occupants")
	drop, rErr := db.GetNodeByDotName(after.DeliveryNode)
	testutil.MustNoErr(t, rErr, "read the store's drop")
	if IsGateStaged(after) || len(backend.ReleaseCalls()) != 1 || !slices.Contains(occ, order.ID) ||
		drop == nil || drop.ClaimedBy == nil || *drop.ClaimedBy != order.ID {
		t.Fatalf("the engineer's release on a clear lane: gate-staged=%v, %d appends, occupants %v, drop %s "+
			"claimed_by %v; want it let in once, its occupancy and slot booked", IsGateStaged(after),
			len(backend.ReleaseCalls()), occ, after.DeliveryNode, drop.ClaimedBy)
	}
}
