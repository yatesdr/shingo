//go:build docker

package reservations_test

import (
	"fmt"
	"strings"
	"sync"
	"testing"

	"shingo/protocol"
	"shingo/protocol/testutil"
	"shingocore/internal/testdb"
	"shingocore/store"
	"shingocore/store/nodes"
	"shingocore/store/orders"
	"shingocore/store/reservations"
)

// laneWithSlots creates a LANE node with slotCount depth-ordered child slots and
// returns the lane's node id. slotCount==1 makes a depth-1 lane.
func laneWithSlots(t *testing.T, db *store.DB, laneName string, slotCount int) int64 {
	t.Helper()
	laneType, err := db.GetNodeTypeByCode(protocol.NodeClassLANE)
	testutil.MustNoErr(t, err, "get LANE node type")
	lane := &nodes.Node{Name: laneName, IsSynthetic: true, Enabled: true, NodeTypeID: &laneType.ID, ParentID: testdb.MarkedGroup(t, db, laneName+"-GRP")}
	if err := db.CreateNode(lane); err != nil {
		t.Fatalf("create lane %s: %v", laneName, err)
	}
	for i := 0; i < slotCount; i++ {
		d := i
		slot := &nodes.Node{
			Name:     fmt.Sprintf("%s-S%d", laneName, i),
			Enabled:  true,
			ParentID: &lane.ID,
			Depth:    &d,
		}
		if err := db.CreateNode(slot); err != nil {
			t.Fatalf("create slot %s-S%d: %v", laneName, i, err)
		}
	}
	return lane.ID
}

// holder creates an order as the hand holds it: a confirmed mouth row is
// a hard hold, taken for the fleet call, so the order rests pending with its ask
// open (holds-at-rest exempts an order Core is asking the fleet for). The job
// is named from the order's own unique EdgeUUID.
func holder(t *testing.T, db *store.DB) *orders.Order {
	t.Helper()
	return testdb.CreateOrder(t, db, func(o *orders.Order) {
		testdb.AskingFor(protocol.StatusPending, "sg-"+o.EdgeUUID)(o)
	})
}

func mouthCount(t *testing.T, db *store.DB, laneID int64) int {
	t.Helper()
	rows, err := reservations.ActiveMouthRows(db.DB, laneID)
	if err != nil {
		t.Fatalf("ActiveMouthRows(lane=%d): %v", laneID, err)
	}
	return len(rows)
}

// TestMouth_FreeLaneAdmits: a free lane admits an acquirer and one row lands.
func TestMouth_FreeLaneAdmits(t *testing.T) {
	t.Parallel()
	db := testdb.Open(t)
	testdb.SetupStandardData(t, db)
	lane := laneWithSlots(t, db, "LANE-FREE", 3)
	o := holder(t, db)

	testutil.MustNoErr(t, reservations.AcquireLanes(db.DB, o.ID, reservations.ModeInbound, "test", lane), "acquire on free lane")
	if got := mouthCount(t, db, lane); got != 1 {
		t.Fatalf("mouth rows after free acquire = %d, want 1", got)
	}
}

// TestMouth_SameModeShares: two different orders in the SAME mode both admit and
// both rows coexist — the press-left+right / store-behind-store case.
func TestMouth_SameModeShares(t *testing.T) {
	t.Parallel()
	db := testdb.Open(t)
	testdb.SetupStandardData(t, db)
	lane := laneWithSlots(t, db, "LANE-SHARE", 3)
	a := holder(t, db)
	b := holder(t, db)

	testutil.MustNoErr(t, reservations.AcquireLanes(db.DB, a.ID, reservations.ModeInbound, "test", lane), "A acquire inbound")
	testutil.MustNoErr(t, reservations.AcquireLanes(db.DB, b.ID, reservations.ModeInbound, "test", lane), "B acquire same-mode inbound must share, got")
	if got := mouthCount(t, db, lane); got != 2 {
		t.Fatalf("mouth rows after same-mode share = %d, want 2", got)
	}
}

// TestMouth_DifferentModeConflicts: an outbound acquirer is refused while an
// inbound holds the lane, and the refused take leaves no row.
func TestMouth_DifferentModeConflicts(t *testing.T) {
	t.Parallel()
	db := testdb.Open(t)
	testdb.SetupStandardData(t, db)
	lane := laneWithSlots(t, db, "LANE-MIX", 3)
	a := holder(t, db)
	b := testdb.CreateOrder(t, db)

	testutil.MustNoErr(t, reservations.AcquireLanes(db.DB, a.ID, reservations.ModeInbound, "test", lane), "A acquire inbound")
	if err := reservations.AcquireLanes(db.DB, b.ID, reservations.ModeOutbound, "test", lane); err != reservations.ErrReservationConflict {
		t.Fatalf("B acquire outbound: want ErrReservationConflict, got %v", err)
	}
	if got := mouthCount(t, db, lane); got != 1 {
		t.Fatalf("mouth rows after refused mix = %d, want 1 (only A)", got)
	}
}

// TestMouth_DigExcludesEveryone: a dig admits alone and refuses any other mode,
// and a dig is refused into an already-held lane — dig is exclusive both ways.
func TestMouth_DigExcludesEveryone(t *testing.T) {
	t.Parallel()
	db := testdb.Open(t)
	testdb.SetupStandardData(t, db)
	a := holder(t, db)
	b := testdb.CreateOrder(t, db)

	// dig admits on a free lane, then refuses an inbound.
	digLane := laneWithSlots(t, db, "LANE-DIG", 3)
	testutil.MustNoErr(t, reservations.AcquireLanes(db.DB, a.ID, reservations.ModeDig, "test", digLane), "A acquire dig on free lane")
	if err := reservations.AcquireLanes(db.DB, b.ID, reservations.ModeInbound, "test", digLane); err != reservations.ErrReservationConflict {
		t.Fatalf("inbound into dig-held lane: want conflict, got %v", err)
	}

	// A held inbound refuses a dig trying to enter.
	inLane := laneWithSlots(t, db, "LANE-INB", 3)
	testutil.MustNoErr(t, reservations.AcquireLanes(db.DB, a.ID, reservations.ModeInbound, "test", inLane), "A acquire inbound")
	if err := reservations.AcquireLanes(db.DB, b.ID, reservations.ModeDig, "test", inLane); err != reservations.ErrReservationConflict {
		t.Fatalf("dig into inbound-held lane: want conflict, got %v", err)
	}
}

// TestMouth_Idempotent: re-acquiring the same (owner, mode, lane) does not add a
// second row.
func TestMouth_Idempotent(t *testing.T) {
	t.Parallel()
	db := testdb.Open(t)
	testdb.SetupStandardData(t, db)
	lane := laneWithSlots(t, db, "LANE-IDEM", 3)
	a := holder(t, db)

	for i := 0; i < 3; i++ {
		if err := reservations.AcquireLanes(db.DB, a.ID, reservations.ModeInbound, "test", lane); err != nil {
			t.Fatalf("acquire #%d: %v", i, err)
		}
	}
	if got := mouthCount(t, db, lane); got != 1 {
		t.Fatalf("mouth rows after 3 idempotent acquires = %d, want 1", got)
	}
}

// TestMouth_AllOrNothingMultiLane: a multi-lane acquire that conflicts on one
// lane takes NONE of them (all-or-nothing), and the rolled-back tx leaves no
// advisory lock — a fresh acquire on the clean lane succeeds immediately.
func TestMouth_AllOrNothingMultiLane(t *testing.T) {
	t.Parallel()
	db := testdb.Open(t)
	testdb.SetupStandardData(t, db)
	clean := laneWithSlots(t, db, "LANE-CLEAN", 3)
	blocked := laneWithSlots(t, db, "LANE-BLOCKED", 3)
	a := holder(t, db)
	b := holder(t, db)

	// B holds the blocked lane outbound.
	testutil.MustNoErr(t, reservations.AcquireLanes(db.DB, b.ID, reservations.ModeOutbound, "test", blocked), "B acquire outbound on blocked lane")
	// A wants both clean+blocked inbound → conflict on blocked → neither taken.
	if err := reservations.AcquireLanes(db.DB, a.ID, reservations.ModeInbound, "test", clean, blocked); err != reservations.ErrReservationConflict {
		t.Fatalf("A multi-lane acquire: want conflict, got %v", err)
	}
	if got := mouthCount(t, db, clean); got != 0 {
		t.Fatalf("clean lane rows after rolled-back multi-acquire = %d, want 0 (all-or-nothing)", got)
	}
	// The rolled-back tx must have released its advisory lock on the clean lane —
	// a fresh single-lane acquire completes (would hang/fail if the lock leaked).
	testutil.MustNoErr(t, reservations.AcquireLanes(db.DB, a.ID, reservations.ModeInbound, "test", clean), "acquire clean lane after rollback (lock leak?)")
	if got := mouthCount(t, db, clean); got != 1 {
		t.Fatalf("clean lane rows after clean re-acquire = %d, want 1", got)
	}
}

// TestMouth_ConcurrentRaceOneWinner: two orders race one lane in conflicting
// modes; the advisory lock serializes them so exactly one wins. Run under -race.
func TestMouth_ConcurrentRaceOneWinner(t *testing.T) {
	t.Parallel()
	db := testdb.Open(t)
	testdb.SetupStandardData(t, db)
	lane := laneWithSlots(t, db, "LANE-RACE", 3)
	a := holder(t, db)
	b := holder(t, db)

	var wg sync.WaitGroup
	errs := make([]error, 2)
	wg.Add(2)
	go func() {
		defer wg.Done()
		errs[0] = reservations.AcquireLanes(db.DB, a.ID, reservations.ModeInbound, "test", lane)
	}()
	go func() {
		defer wg.Done()
		errs[1] = reservations.AcquireLanes(db.DB, b.ID, reservations.ModeOutbound, "test", lane)
	}()
	wg.Wait()

	wins, conflicts := 0, 0
	for _, e := range errs {
		switch e {
		case nil:
			wins++
		case reservations.ErrReservationConflict:
			conflicts++
		default:
			t.Fatalf("unexpected acquire error: %v", e)
		}
	}
	if wins != 1 || conflicts != 1 {
		t.Fatalf("race outcome: wins=%d conflicts=%d, want 1/1", wins, conflicts)
	}
	if got := mouthCount(t, db, lane); got != 1 {
		t.Fatalf("mouth rows after race = %d, want 1", got)
	}
}

// TestMouth_ReleaseIsOwnerScoped: a release aimed with the wrong owner is a
// no-op; the owner's own release frees the lane.
func TestMouth_ReleaseIsOwnerScoped(t *testing.T) {
	t.Parallel()
	db := testdb.Open(t)
	testdb.SetupStandardData(t, db)
	lane := laneWithSlots(t, db, "LANE-REL", 3)
	a := testdb.CreateOrder(t, db)
	b := testdb.CreateOrder(t, db)

	testutil.MustNoErr(t, reservations.AcquireLanes(db.DB, a.ID, reservations.ModeInbound, "test", lane), "A acquire")
	// B releasing A's lane deletes nothing.
	testutil.MustNoErr(t, reservations.ReleaseLane(db.DB, b.ID, lane), "B release (no-op)")
	if got := mouthCount(t, db, lane); got != 1 {
		t.Fatalf("mouth rows after foreign release = %d, want 1 (A still holds)", got)
	}
	// A releasing its own lane frees it.
	testutil.MustNoErr(t, reservations.ReleaseLane(db.DB, a.ID, lane), "A release")
	if got := mouthCount(t, db, lane); got != 0 {
		t.Fatalf("mouth rows after owner release = %d, want 0", got)
	}
}

// TestMouth_Depth1IsGatedLikeAnyOtherLane pins that a single-slot lane takes a
// mouth row and refuses an opposing mode like any other lane, a dig included.
//
// Scar: single-slot lanes were once exempt, on "nothing can be buried in a lane
// with one slot". That is true of the lane a dig excavates and false of the lane
// it parks a blocker in: the lane-stress seed's single-slot lanes were its
// cheapest shuffle destinations, so digs visited them constantly, ungated.
func TestMouth_Depth1IsGatedLikeAnyOtherLane(t *testing.T) {
	t.Parallel()
	db := testdb.Open(t)
	testdb.SetupStandardData(t, db)
	lane := laneWithSlots(t, db, "LANE-D1", 1)
	a := holder(t, db)
	b := testdb.CreateOrder(t, db)

	testutil.MustNoErr(t, reservations.AcquireLanes(db.DB, a.ID, reservations.ModeInbound, "test", lane), "A acquire on depth-1 lane")
	if got := mouthCount(t, db, lane); got != 1 {
		t.Fatalf("mouth rows on depth-1 lane = %d, want 1 — a one-slot lane still has a corridor, "+
			"and the row arbitrates the corridor rather than the slot", got)
	}
	if err := reservations.AcquireLanes(db.DB, b.ID, reservations.ModeOutbound, "test", lane); err != reservations.ErrReservationConflict {
		t.Fatalf("B acquire opposite mode on a depth-1 lane: want ErrReservationConflict, got %v — "+
			"a robot parking a blocker meets a robot coming out with a bin regardless of how many "+
			"slots the lane has", err)
	}

	// A DIG TAKES ONE TOO, which is the arm the exemption actually cost: a dig
	// parking a blocker in a single-slot lane held nothing there at all.
	digLane := laneWithSlots(t, db, "LANE-D1-DIG", 1)
	dig := holder(t, db)
	testutil.MustNoErr(t, reservations.AcquireLanes(db.DB, dig.ID, reservations.ModeDig, "test", digLane), "dig acquire on depth-1 lane")
	if got := mouthCount(t, db, digLane); got != 1 {
		t.Fatalf("dig mouth rows on depth-1 lane = %d, want 1", got)
	}
}

// TestMouth_TerminalizeOrderDeletesRow: the kind-blind per-order release in
// TerminalizeOrder deletes a mouth row alongside everything else.
func TestMouth_TerminalizeOrderDeletesRow(t *testing.T) {
	t.Parallel()
	db := testdb.Open(t)
	testdb.SetupStandardData(t, db)
	lane := laneWithSlots(t, db, "LANE-TERM", 3)
	a := testdb.CreateOrder(t, db)

	testutil.MustNoErr(t, reservations.AcquireLanes(db.DB, a.ID, reservations.ModeInbound, "test", lane), "acquire")
	// TerminalizeOrder is a compare-and-swap that reports whether this call
	// landed the terminal write. The order is live and uncontended, so a
	// declined swap means the terminal path never ran and the row count below
	// would pass for the wrong reason.
	swapped, err := db.TerminalizeOrder(a.ID, protocol.StatusConfirmed, "")
	testutil.MustNoErr(t, err, "TerminalizeOrder")
	if !swapped {
		t.Fatal("TerminalizeOrder declined the swap on a live, uncontended order")
	}
	if got := mouthCount(t, db, lane); got != 0 {
		t.Fatalf("mouth rows after TerminalizeOrder = %d, want 0", got)
	}
}

// TestLaneForNode: the one-hop parent walk resolves a lane slot to its LANE,
// and returns nil for non-lane-slot nodes.
func TestLaneForNode(t *testing.T) {
	t.Parallel()
	db := testdb.Open(t)
	testdb.SetupStandardData(t, db)

	// A real lane with slots: a slot resolves to the lane.
	laneType, err := db.GetNodeTypeByCode(protocol.NodeClassLANE)
	testutil.MustNoErr(t, err, "get LANE type")
	lane := &nodes.Node{Name: "LANE-WALK", IsSynthetic: true, Enabled: true, NodeTypeID: &laneType.ID, ParentID: testdb.MarkedGroup(t, db, "LANE-WALK-GRP")}
	testutil.MustNoErr(t, db.CreateNode(lane), "create lane")
	d0 := 0
	slot := &nodes.Node{Name: "LANE-WALK-S0", Enabled: true, ParentID: &lane.ID, Depth: &d0}
	testutil.MustNoErr(t, db.CreateNode(slot), "create slot")
	got, err := db.LaneForNode(slot.ID)
	testutil.MustNoErr(t, err, "LaneForNode(slot)")
	if got == nil || got.ID != lane.ID {
		t.Fatalf("LaneForNode(slot) = %v, want lane %d", got, lane.ID)
	}

	// A node parented by a non-LANE (NGRP) resolves to nil.
	ngrpType, err := db.GetNodeTypeByCode(protocol.NodeClassNGRP)
	testutil.MustNoErr(t, err, "get NGRP type")
	ngrp := &nodes.Node{Name: "NGRP-WALK", IsSynthetic: true, Enabled: true, NodeTypeID: &ngrpType.ID}
	testutil.MustNoErr(t, db.CreateNode(ngrp), "create ngrp")
	direct := &nodes.Node{Name: "NGRP-WALK-DIRECT", Enabled: true, ParentID: &ngrp.ID}
	testutil.MustNoErr(t, db.CreateNode(direct), "create ngrp-direct")
	got, err = db.LaneForNode(direct.ID)
	testutil.MustNoErr(t, err, "LaneForNode(ngrp-direct)")
	if got != nil {
		t.Fatalf("LaneForNode(ngrp-direct) = %v, want nil", got)
	}

	// A parentless node resolves to nil.
	got, err = db.LaneForNode(ngrp.ID)
	testutil.MustNoErr(t, err, "LaneForNode(root)")
	if got != nil {
		t.Fatalf("LaneForNode(root) = %v, want nil", got)
	}
}

// TestAuditLaneGeometry: a clean LANE+slots and a flat position (depth 1 under a
// group) draw no warning; an NGRP-direct tiered node and a lane nested under a
// lane each draw one.
func TestAuditLaneGeometry(t *testing.T) {
	t.Parallel()
	db := testdb.Open(t)
	testdb.SetupStandardData(t, db)

	// Clean lane — must NOT appear in the audit.
	laneWithSlots(t, db, "LANE-OK", 3)
	warnings, err := db.AuditLaneGeometry()
	testutil.MustNoErr(t, err, "audit (clean)")
	for _, w := range warnings {
		if strings.Contains(w, "LANE-OK") {
			t.Fatalf("clean lane flagged by audit: %q", w)
		}
	}

	// NGRP-direct tiered node — a depth above 1 on a non-lane child. The node
	// writes keep it at 1 (nodes.flattenOffLaneSQL), so it is written the way a
	// row from before v177 or from outside the store arrives: by hand.
	ngrpType, _ := db.GetNodeTypeByCode(protocol.NodeClassNGRP)
	ngrp := &nodes.Node{Name: "NGRP-BAD", IsSynthetic: true, Enabled: true, NodeTypeID: &ngrpType.ID}
	testutil.MustNoErr(t, db.CreateNode(ngrp), "create ngrp")
	tiered := &nodes.Node{Name: "NGRP-BAD-TIER", Enabled: true, ParentID: &ngrp.ID}
	testutil.MustNoErr(t, db.CreateNode(tiered), "create tiered ngrp child")
	if _, err := db.Exec(`UPDATE nodes SET depth = 3 WHERE id = $1`, tiered.ID); err != nil {
		t.Fatalf("tier the ngrp child by hand: %v", err)
	}
	one := 1
	flat := &nodes.Node{Name: "NGRP-FLAT", Enabled: true, ParentID: &ngrp.ID, Depth: &one}
	testutil.MustNoErr(t, db.CreateNode(flat), "create flat ngrp child")

	// Lane nested under a lane.
	laneType, _ := db.GetNodeTypeByCode(protocol.NodeClassLANE)
	outer := &nodes.Node{Name: "LANE-OUTER", IsSynthetic: true, Enabled: true, NodeTypeID: &laneType.ID, ParentID: testdb.MarkedGroup(t, db, "LANE-OUTER-GRP")}
	testutil.MustNoErr(t, db.CreateNode(outer), "create outer lane")
	testdb.MarkGroup(t, db, outer.ID)
	inner := &nodes.Node{Name: "LANE-INNER", IsSynthetic: true, Enabled: true, NodeTypeID: &laneType.ID, ParentID: &outer.ID}
	testutil.MustNoErr(t, db.CreateNode(inner), "create nested lane")

	warnings, err = db.AuditLaneGeometry()
	testutil.MustNoErr(t, err, "audit (bad)")
	var sawTier, sawNest bool
	for _, w := range warnings {
		if strings.Contains(w, "NGRP-FLAT") {
			t.Errorf("a flat position (depth 1 under a group) was flagged: %q", w)
		}
		if strings.Contains(w, "NGRP-BAD-TIER") {
			sawTier = true
		}
		if strings.Contains(w, "LANE-INNER") {
			sawNest = true
		}
	}
	if !sawTier {
		t.Errorf("audit did not flag the NGRP-direct tiered node; warnings=%v", warnings)
	}
	if !sawNest {
		t.Errorf("audit did not flag the nested lane; warnings=%v", warnings)
	}
}

// TestMouth_BeneficiaryOwnHoldDoesNotRefuseItsOwnDig pins the rule at the row
// layer: a dig raised on behalf of an order is not refused by that order's own
// mouth hold, and is still refused by anybody else's. Two owners, two rows, one
// lane: the dweller is staged at the mouth, not inside the lane.
// MUTATION: widen the exemption to every holder; the owner-blind precondition
// fires. TestDigAdmissible_AgreesWithTheAcquireAboutTheBeneficiary is where the
// widening trips a real assertion.
//
// Scar: on the lane-stress rig, lane LS_C5 held one outbound row of a
// gate-staged order; 16,947 heal parents were created and cancelled against it
// and no dig started, because the acquire refused the rescue for the hold of
// the very order it rescued.
func TestMouth_BeneficiaryOwnHoldDoesNotRefuseItsOwnDig(t *testing.T) {
	t.Parallel()
	db := testdb.Open(t)
	testdb.SetupStandardData(t, db)
	lane := laneWithSlots(t, db, "LANE-BENEF", 3)

	dweller := holder(t, db)
	digParent := holder(t, db)
	stranger := testdb.CreateOrder(t, db)

	testutil.MustNoErr(t, reservations.AcquireLanes(db.DB, dweller.ID, reservations.ModeOutbound, "test", lane), "dweller acquire outbound")

	// Owner-blind, this is the refusal that ran 16,947 times.
	if err := reservations.AcquireLanes(db.DB, digParent.ID, reservations.ModeDig, "test", lane); err != reservations.ErrReservationConflict {
		t.Fatalf("owner-blind dig into the dweller's lane: want conflict, got %v — the fixture is not "+
			"reproducing LS_C5", err)
	}

	// On the dweller's behalf, it admits.
	benef := reservations.AskerFor(dweller.ID, dweller.ID)
	testutil.MustNoErr(t, reservations.AcquireLanesFor(db.DB, digParent.ID, reservations.ModeDig, benef, nil, "test", lane), "dig raised FOR the dweller must admit past the dweller's own row, got")
	if got := mouthCount(t, db, lane); got != 2 {
		t.Fatalf("mouth rows = %d, want 2 (the dweller's outbound and the dig) — the exemption admits "+
			"the dig beside the hold, it does not evict it", got)
	}

	// And the exemption is exactly one order wide: a dig for a THIRD order is
	// still refused by the dweller's row.
	other := laneWithSlots(t, db, "LANE-BENEF2", 3)
	testutil.MustNoErr(t, reservations.AcquireLanes(db.DB, dweller.ID, reservations.ModeOutbound, "test", other), "dweller acquire outbound on second lane")
	if err := reservations.AcquireLanesFor(db.DB, digParent.ID, reservations.ModeDig,
		reservations.AskerFor(stranger.ID, stranger.ID), nil, "test", other); err != reservations.ErrReservationConflict {
		t.Fatalf("dig for an unrelated order: want conflict, got %v — only the rescued order's own "+
			"holds are exempt", err)
	}
}

// TestMouth_PlainDigUpgradesTheOwnersOwnHold pins the same rule where owner and
// beneficiary are one order (planBuriedReshuffle re-parents the demand onto its
// own excavation): the owner's outbound row is upgraded to dig, one owner, one
// lane, one row. Owner-blind it is a wedge, not a wait: admitMouth refuses one
// owner two modes on one lane, so the demand could never dig its own lane.
// MUTATION: disable the admitUpgrade arm; the acquire returns "order N already
// holds lane L as outbound, cannot also hold as dig".
func TestMouth_PlainDigUpgradesTheOwnersOwnHold(t *testing.T) {
	t.Parallel()
	db := testdb.Open(t)
	testdb.SetupStandardData(t, db)
	lane := laneWithSlots(t, db, "LANE-UPGRADE", 3)
	demand := testdb.CreateOrder(t, db)

	testutil.MustNoErr(t, reservations.AcquireLanes(db.DB, demand.ID, reservations.ModeOutbound, "test", lane), "demand acquire outbound")
	// Owner-blind, its own row wedges it out of its own dig.
	err := reservations.AcquireLanes(db.DB, demand.ID, reservations.ModeDig, "test", lane)
	if err == nil {
		t.Fatal("owner-blind, one owner holding one lane in two modes must be refused — the fixture " +
			"is not reproducing the wedge")
	}
	if !strings.Contains(err.Error(), "cannot also hold as") {
		t.Fatalf("owner-blind refusal should be the loud two-modes error, got: %v", err)
	}

	self := reservations.AskerFor(demand.ID, demand.ID)
	testutil.MustNoErr(t, reservations.AcquireLanesFor(db.DB, demand.ID, reservations.ModeDig, self, nil, "lanelock", lane), "a demand digging the lane it holds must upgrade its own row, got")
	rows, err := reservations.ActiveMouthRows(db.DB, lane)
	testutil.MustNoErr(t, err, "read mouth rows")
	if len(rows) != 1 {
		t.Fatalf("mouth rows = %d, want 1 — one owner on one lane is ONE row, not two", len(rows))
	}
	if rows[0].OrderID != demand.ID || rows[0].Mode != reservations.ModeDig {
		t.Fatalf("row = %+v, want order %d in mode dig", rows[0], demand.ID)
	}
	// And the upgraded row still excludes everyone else, which is what makes it
	// a real dig claim rather than a relabelled outbound hold.
	other := testdb.CreateOrder(t, db)
	if err := reservations.AcquireLanes(db.DB, other.ID, reservations.ModeOutbound, "test", lane); err != reservations.ErrReservationConflict {
		t.Fatalf("outbound into the upgraded dig's lane: want conflict, got %v", err)
	}
}

// TestDigAdmissible_AgreesWithTheAcquireAboutTheBeneficiary pins the pre-check
// and the acquire to one answer, in both directions: the beneficiary's own hold
// admits, a stranger's refuses. MUTATION: revert DigAdmissible to
// `len(holders) == 0`; the beneficiary arm fires. MUTATION: widen the exemption
// to every holder; the stranger arm fires.
//
// Scar: the heal-dig path pre-checked with LaneLock.IsLocked (dig rows only),
// then created the dig's parent and acquired, which refuses any other owner's
// row; on a lane an ordinary order held the pre-check said go and the acquire
// said no every time, with a durable order insert between them.
func TestDigAdmissible_AgreesWithTheAcquireAboutTheBeneficiary(t *testing.T) {
	t.Parallel()
	db := testdb.Open(t)
	testdb.SetupStandardData(t, db)
	lane := laneWithSlots(t, db, "LANE-PRECHECK", 3)
	dweller := holder(t, db)
	stranger := testdb.CreateOrder(t, db)

	testutil.MustNoErr(t, reservations.AcquireLanes(db.DB, dweller.ID, reservations.ModeOutbound, "test", lane), "dweller acquire outbound")

	blind, err := reservations.DigAdmissible(db.DB, lane, reservations.Anyone, nil)
	testutil.MustNoErr(t, err, "DigAdmissible(Anyone)")
	if blind {
		t.Error("Anyone must keep the owner-blind answer: a held lane is not admissible")
	}

	forDweller, err := reservations.DigAdmissible(db.DB, lane, reservations.AskerFor(dweller.ID, dweller.ID), nil)
	testutil.MustNoErr(t, err, "DigAdmissible(dweller)")
	if !forDweller {
		t.Error("a dig raised for the order holding the lane must be admissible — this is the " +
			"pre-check half of the LS_C5 two-cycle")
	}

	forStranger, err := reservations.DigAdmissible(db.DB, lane, reservations.AskerFor(stranger.ID, stranger.ID), nil)
	testutil.MustNoErr(t, err, "DigAdmissible(stranger)")
	if forStranger {
		t.Error("a dig raised for an unrelated order must still be refused")
	}
}
