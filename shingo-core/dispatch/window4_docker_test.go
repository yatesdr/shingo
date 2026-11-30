//go:build docker

package dispatch

import (
	"fmt"
	"testing"

	"shingo/protocol"
	"shingo/protocol/testutil"
	"shingocore/internal/testdb"
	"shingocore/store"
	"shingocore/store/nodes"
	"shingocore/store/payloads"
)

// A complex order's reserved bin gets buried, and the order recalculates
// rather than waiting on a bin behind a wall. Nothing else catches it: the
// burial guard permits burying a soft hold (hard claims only; a plan
// recalculates); widenSupplyPickups skips a need the order already holds (the
// finder is owner-blind and would park it on its own bin); and
// admitComplexLanes skips reachability. The reserve is a plan, and a plan out
// of date is redone: a substitute if the group's policy offers one, else the
// buried-bin dig the plain held-bin path uses.

// window4Dispatcher wires a real resolver, which newTestDispatcher does not: a
// fungible substitute for a group-anchored need is found through the finder's
// NGRP tier, which needs `f.resolver != nil`; without it the group falls to the
// node-local tier, reads no bins on the group node, and every recalculation
// would look like "no substitute" and dig.
func window4Dispatcher(t *testing.T, db *store.DB) *Dispatcher {
	t.Helper()
	d, _ := newTestDispatcher(t, db, testdb.NewSuccessBackend())
	return NewDispatcher(db, testdb.NewSuccessBackend(), &mockEmitter{}, "core", "shingo.dispatch",
		&DefaultResolver{DB: db, DebugLog: d.dbg})
}

// window4Lane builds an NGRP with one 3-deep lane plus a free direct child, and
// returns the pieces a complex need is built from.
func window4Lane(t *testing.T, db *store.DB, prefix string) (grp, lane *nodes.Node, slots []*nodes.Node, spare *nodes.Node, bp *payloads.Payload) {
	t.Helper()
	grpType, err := db.GetNodeTypeByCode("NGRP")
	testutil.MustNoErr(t, err, "db.GetNodeTypeByCode(\"NGRP\")")
	lanType, err := db.GetNodeTypeByCode("LANE")
	testutil.MustNoErr(t, err, "db.GetNodeTypeByCode(\"LANE\")")

	bp = &payloads.Payload{Code: prefix + "-P"}
	testutil.MustNoErr(t, db.CreatePayload(bp), "create payload")

	grp = &nodes.Node{Name: prefix + "-GRP", NodeTypeID: &grpType.ID, Enabled: true, IsSynthetic: true}
	testutil.MustNoErr(t, db.CreateNode(grp), "create group")

	testdb.MarkGroup(t, db, grp.ID)
	lane = &nodes.Node{Name: prefix + "-LANE", NodeTypeID: &lanType.ID, ParentID: &grp.ID, Enabled: true, IsSynthetic: true}
	testutil.MustNoErr(t, db.CreateNode(lane), "create lane")
	for d := 1; d <= 3; d++ {
		depth := d
		s := &nodes.Node{Name: fmt.Sprintf("%s-LANE-S%d", prefix, d), ParentID: &lane.ID, Enabled: true, Depth: &depth}
		testutil.MustNoErr(t, db.CreateNode(s), "create slot")
		slots = append(slots, s)
	}
	// A direct child of the group: reachable by construction, which is what makes
	// it a candidate substitute and also a parking spot for a dig.
	spare = &nodes.Node{Name: prefix + "-SPARE", ParentID: &grp.ID, Enabled: true}
	testutil.MustNoErr(t, db.CreateNode(spare), "create spare")
	extra := &nodes.Node{Name: prefix + "-SPARE2", ParentID: &grp.ID, Enabled: true}
	testutil.MustNoErr(t, db.CreateNode(extra), "create second spare")

	grpRaw, err := db.GetNode(grp.ID)
	grp = testutil.Must(t, grpRaw, err, "db.GetNode(grp.ID)")
	laneRaw, err := db.GetNode(lane.ID)
	lane = testutil.Must(t, laneRaw, err, "db.GetNode(lane.ID)")
	return grp, lane, slots, spare, bp
}

// TestWindow4_FungibleNeedBuried_SourcesASubstitute: the order softly holds a
// bin now walled in, and another bin of the same payload stands in the open,
// so the recalculation shops it. The group is set to COST ("oldest accessible
// bin, reshuffle only when none is"): the recalculation re-asks the policy the
// plant configured, and FIFO's different answer is the sibling test's.
//
// MUTATION: make heldNeedUnreachable always return (nil, nil); the step is
// never rewritten and the rewritten-node assertion fires.
func TestWindow4_FungibleNeedBuried_SourcesASubstitute(t *testing.T) {
	t.Parallel()
	db := testDBShared(t)
	grp, _, slots, spare, bp := window4Lane(t, db, "W4-SUB")
	testutil.MustNoErr(t, db.SetNodeProperty(grp.ID, "retrieve_algorithm", "COST"), "set COST")
	d := window4Dispatcher(t, db)

	// The order's reserved bin sits at depth 2, reachable when it reserved.
	held := createTestBinAtNode(t, db, bp.Code, slots[1].ID, "W4-SUB-HELD")
	// A fungible alternative, out in the open.
	substitute := createTestBinAtNode(t, db, bp.Code, spare.ID, "W4-SUB-ALT")

	order := mkComplexOrder(t, db, "w4-sub", grp.Name, "", "W4-SUB-LINE", bp.Code,
		[]resolvedStep{{Action: protocol.ActionPickup, Node: slots[1].Name, Group: grp.Name}})
	testdb.ReserveBin(t, db, order.ID, held.ID)

	// A store buries it. The guard permits this: the hold is soft.
	createTestBinAtNode(t, db, bp.Code, slots[0].ID, "W4-SUB-WALL")

	steps := []resolvedStep{{Action: protocol.ActionPickup, Node: slots[1].Name, Group: grp.Name}}
	out, changed, hold := d.widenSupplyPickups(order, steps)

	if hold != nil {
		t.Fatalf("the order was held (%v) — a fungible need with an unburied alternative should "+
			"re-source, not wait and not dig", hold.QueueCause)
	}
	if !changed {
		t.Fatal("nothing changed — the step still points at a bin behind a wall")
	}
	if out[0].Node != spare.Name {
		t.Fatalf("step node = %s, want %s (the substitute). The reserve is a plan; when the plan "+
			"stops being reachable the cheapest correction is another bin, not an excavation",
			out[0].Node, spare.Name)
	}

	// The stale hold is gone: leaving it would hold two bins for one need, the
	// first still on the books pointing at something walled in.
	rows, err := db.ListReservationsByOrder(order.ID)
	testutil.MustNoErr(t, err, "list reservations")
	for _, r := range rows {
		if r.BinID == held.ID {
			t.Errorf("the order still holds the buried bin %d (%s) — one need, two books", held.ID, r.State)
		}
	}
	_ = substitute
}

// TestWindow4_NoSubstitute_TriggersTheDig: nothing else of the payload exists,
// so the buried bin is the one needed; it gets the buried-bin planner the
// plain path uses, and the parent resumes after.
//
// MUTATION: return (false, nil) instead of the reshuffle result; the order
// neither digs nor re-sources and the hold assertion fires.
func TestWindow4_NoSubstitute_TriggersTheDig(t *testing.T) {
	t.Parallel()
	db := testDBShared(t)
	grp, lane, slots, _, bp := window4Lane(t, db, "W4-DIG")
	d := window4Dispatcher(t, db)

	// The ONLY bin of this payload, and it is about to be walled in.
	held := createTestBinAtNode(t, db, bp.Code, slots[1].ID, "W4-DIG-HELD")

	order := mkComplexOrder(t, db, "w4-dig", grp.Name, "", "W4-DIG-LINE", bp.Code,
		[]resolvedStep{{Action: protocol.ActionPickup, Node: slots[1].Name, Group: grp.Name}})
	testdb.ReserveBin(t, db, order.ID, held.ID)

	// The wall is a DIFFERENT payload, so it can never be mistaken for a substitute.
	other := &payloads.Payload{Code: "W4-DIG-OTHER"}
	testutil.MustNoErr(t, db.CreatePayload(other), "create other payload")
	createTestBinAtNode(t, db, other.Code, slots[0].ID, "W4-DIG-WALL")

	steps := []resolvedStep{{Action: protocol.ActionPickup, Node: slots[1].Name, Group: grp.Name}}
	_, _, hold := d.widenSupplyPickups(order, steps)

	if hold == nil {
		t.Fatal("no hold returned — with no substitute anywhere, the order must ask for a dig; " +
			"otherwise it waits on a bin behind a wall with nothing coming to move it")
	}
	if MapFinderOutcome(*hold) != OutcomeReshuffle {
		t.Fatalf("outcome = %v, want OutcomeReshuffle — the caller routes exactly that to "+
			"handleComplexBuriedOnReplay, the same planner the plain path uses",
			MapFinderOutcome(*hold))
	}
	if hold.Buried == nil || hold.Buried.Bin.ID != held.ID {
		t.Fatalf("the dig names bin %v, want the held bin %d", hold.Buried, held.ID)
	}
	if hold.Buried.LaneID != lane.ID {
		t.Errorf("dig lane = %d, want %d", hold.Buried.LaneID, lane.ID)
	}

	// And the planner accepts it: a reshuffle result the planner refuses would
	// be a wait wearing a dig's clothes.
	if _, pe := d.planner.planBuriedReshuffle(order, hold.Buried); pe != nil {
		t.Fatalf("the dig this window asks for cannot be planned (%s: %s)", pe.Code, pe.Detail)
	}
}

// TestWindow4_ReachableHeldNeedIsUntouched guards the own-hold skip the fix is
// built on: the finder is owner-blind, so re-resolving a held need would reject
// its own bin and self-park. When the answer is "still reachable" nothing
// changes: no release, no re-resolve, no rewrite.
func TestWindow4_ReachableHeldNeedIsUntouched(t *testing.T) {
	t.Parallel()
	db := testDBShared(t)
	grp, _, slots, _, bp := window4Lane(t, db, "W4-OK")
	d := window4Dispatcher(t, db)

	// At the mouth: nothing in front of it.
	held := createTestBinAtNode(t, db, bp.Code, slots[0].ID, "W4-OK-HELD")
	createTestBinAtNode(t, db, bp.Code, slots[2].ID, "W4-OK-DECOY")

	order := mkComplexOrder(t, db, "w4-ok", grp.Name, "", "W4-OK-LINE", bp.Code,
		[]resolvedStep{{Action: protocol.ActionPickup, Node: slots[0].Name, Group: grp.Name}})
	testdb.ReserveBin(t, db, order.ID, held.ID)

	steps := []resolvedStep{{Action: protocol.ActionPickup, Node: slots[0].Name, Group: grp.Name}}
	out, changed, hold := d.widenSupplyPickups(order, steps)

	if hold != nil {
		t.Fatalf("a reachable held need was held (%v) — this is the self-park the own-hold skip "+
			"exists to prevent", hold.QueueCause)
	}
	if changed || out[0].Node != slots[0].Name {
		t.Errorf("the step moved to %s — a reachable hold must be left completely alone", out[0].Node)
	}
	rows, err := db.ListReservationsByOrder(order.ID)
	testutil.MustNoErr(t, err, "list reservations")
	found := false
	for _, r := range rows {
		if r.BinID == held.ID {
			found = true
		}
	}
	if !found {
		t.Error("the order's hold on its still-reachable bin was released — the recalculation fired " +
			"when nothing was wrong, and the order now has to win a race for a bin it already had")
	}
}

// TestWindow4_FIFOStillDigsForTheOlderBin: the recalculation re-asks the
// group, which answers with its configured policy; under FIFO that is
// oldest-first including buried bins (skipBuriedIfAccessible is clear), so a
// buried bin older than every accessible one is dug for, and a reachable
// substitute does not automatically win. Preferring any reachable bin here
// would be a second sourcing policy overriding the configured one.
func TestWindow4_FIFOStillDigsForTheOlderBin(t *testing.T) {
	t.Parallel()
	db := testDBShared(t)
	grp, _, slots, spare, bp := window4Lane(t, db, "W4-FIFO") // default algorithm: FIFO
	d := window4Dispatcher(t, db)

	// The held bin is created FIRST, so it is the oldest — the one FIFO wants.
	held := createTestBinAtNode(t, db, bp.Code, slots[1].ID, "W4-FIFO-HELD")
	createTestBinAtNode(t, db, bp.Code, spare.ID, "W4-FIFO-NEWER")

	order := mkComplexOrder(t, db, "w4-fifo", grp.Name, "", "W4-FIFO-LINE", bp.Code,
		[]resolvedStep{{Action: protocol.ActionPickup, Node: slots[1].Name, Group: grp.Name}})
	testdb.ReserveBin(t, db, order.ID, held.ID)
	createTestBinAtNode(t, db, bp.Code, slots[0].ID, "W4-FIFO-WALL")

	steps := []resolvedStep{{Action: protocol.ActionPickup, Node: slots[1].Name, Group: grp.Name}}
	_, _, hold := d.widenSupplyPickups(order, steps)

	if hold == nil {
		t.Fatal("the recalculation took the newer accessible bin under FIFO — that overrides the " +
			"group's configured sourcing policy from inside a recovery path, which is a second " +
			"policy nobody asked for")
	}
	if MapFinderOutcome(*hold) != OutcomeReshuffle {
		t.Fatalf("outcome = %v, want OutcomeReshuffle — FIFO wants the oldest bin and is willing to "+
			"dig for it", MapFinderOutcome(*hold))
	}
}
